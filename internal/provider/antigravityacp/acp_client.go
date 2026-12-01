package antigravityacp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

const SupportedProtocolVersion = 1

var (
	ErrAuthRequired = errors.New("Antigravity CLI 尚未登录，请先在本机终端运行 `agy` 或 `agy acp --login` 完成官方认证")
	ErrUnsupported  = errors.New("unsupported ACP protocol version")
)

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == -32000 || strings.Contains(strings.ToLower(e.Message), "authentication required") {
		return ErrAuthRequired.Error()
	}
	return fmt.Sprintf("ACP error (%d): %s", e.Code, e.Message)
}

// Transport represents a bidirectional line-delimited JSON-RPC pipe (process stdio or in-memory test pipe).
type Transport interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	StderrTail() string
	Close() error
}

// Launcher starts an ACP subprocess or test double in a rooted working directory.
type Launcher func(ctx context.Context, bin string, args []string, cwd string) (Transport, error)

type execTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedBuffer
	once   sync.Once
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		b.max = 8192
	}
	if len(p) >= b.max {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.max:])
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.max {
		excess := b.buf.Len() + len(p) - b.max
		b.buf.Next(excess)
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

func defaultLauncher(ctx context.Context, bin string, args []string, cwd string) (Transport, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cwd
	configureProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	stderr := &boundedBuffer{max: 8192}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	return &execTransport{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

func (t *execTransport) Stdin() io.WriteCloser { return t.stdin }
func (t *execTransport) Stdout() io.Reader     { return t.stdout }
func (t *execTransport) StderrTail() string    { return t.stderr.String() }
func (t *execTransport) Close() error {
	var err error
	t.once.Do(func() {
		_ = t.stdin.Close()
		if t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		if t.cmd != nil {
			err = t.cmd.Wait()
		}
	})
	return err
}

// ACPClient manages one JSON-RPC 2.0 ACP connection.
type ACPClient struct {
	transport Transport
	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[string]chan rpcEnvelope
	nextID    atomic.Uint64
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error

	onUpdate     func(params json.RawMessage)
	onPermission func(id json.RawMessage, params json.RawMessage)
	onClosed     func(err error)

	ProtocolVersion int
	AgentInfo       map[string]any
	Capabilities    map[string]any
}

func newACPClient(transport Transport, onUpdate func(json.RawMessage), onPermission func(json.RawMessage, json.RawMessage), onClosed func(error)) *ACPClient {
	c := &ACPClient{
		transport:    transport,
		pending:      map[string]chan rpcEnvelope{},
		done:         make(chan struct{}),
		onUpdate:     onUpdate,
		onPermission: onPermission,
		onClosed:     onClosed,
	}
	go c.readLoop()
	return c
}

func (c *ACPClient) Done() <-chan struct{} { return c.done }

func (c *ACPClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.transport.Close()
		c.failPending(errors.New("ACP connection closed"))
		close(c.done)
	})
	return err
}

func (c *ACPClient) failPending(err error) {
	c.mu.Lock()
	c.closeErr = err
	pending := c.pending
	c.pending = map[string]chan rpcEnvelope{}
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- rpcEnvelope{Error: &rpcError{Code: -32001, Message: err.Error()}}
		close(ch)
	}
}

func (c *ACPClient) readLoop() {
	scanner := bufio.NewScanner(c.transport.Stdout())
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var env rpcEnvelope
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.Method != "" {
			if len(env.ID) == 0 || string(env.ID) == "null" {
				// JSON-RPC notification from agent.
				if env.Method == "session/update" && c.onUpdate != nil {
					c.onUpdate(env.Params)
				}
			} else {
				// Bidirectional JSON-RPC request from agent to client.
				switch env.Method {
				case "session/request_permission":
					if c.onPermission != nil {
						c.onPermission(env.ID, env.Params)
					} else {
						_ = c.RespondResult(env.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
					}
				default:
					// Fail closed on unallowlisted client callbacks (e.g. fs/terminal overrides).
					_ = c.RespondError(env.ID, -32601, "client method not supported by CXPalm gateway")
				}
			}
			continue
		}
		if len(env.ID) == 0 {
			continue
		}
		key := canonicalID(env.ID)
		c.mu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ch != nil {
			ch <- env
			close(ch)
		}
	}
	err := scanner.Err()
	if err == nil {
		tail := c.transport.StderrTail()
		if tail != "" {
			err = fmt.Errorf("ACP subprocess exited: %s", tail)
		} else {
			err = errors.New("ACP subprocess exited")
		}
	}
	c.failPending(err)
	c.closeOnce.Do(func() {
		_ = c.transport.Close()
		close(c.done)
	})
	if c.onClosed != nil {
		c.onClosed(err)
	}
}

func canonicalID(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return strings.TrimSpace(string(raw))
	}
	return fmt.Sprint(v)
}

func (c *ACPClient) writeMessage(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.transport.Stdin().Write(raw)
	return err
}

func (c *ACPClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	key := fmt.Sprint(id)
	ch := make(chan rpcEnvelope, 1)
	c.mu.Lock()
	if c.closeErr != nil {
		err := c.closeErr
		c.mu.Unlock()
		return nil, err
	}
	c.pending[key] = ch
	c.mu.Unlock()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		req["params"] = params
	}
	if err := c.writeMessage(req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		select {
		case resp, ok := <-ch:
			if ok && resp.Error == nil {
				return resp.Result, nil
			}
			if ok && resp.Error != nil {
				return nil, resp.Error
			}
		default:
		}
		c.mu.Lock()
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("ACP connection closed")
		}
		return nil, err
	case resp, ok := <-ch:
		if !ok {
			return nil, errors.New("ACP response channel closed")
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

func (c *ACPClient) Notify(method string, params any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	return c.writeMessage(msg)
}

func (c *ACPClient) RespondResult(id json.RawMessage, result any) error {
	return c.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func (c *ACPClient) RespondError(id json.RawMessage, code int, message string) error {
	return c.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (c *ACPClient) Initialize(ctx context.Context, clientVersion string) error {
	raw, err := c.Call(ctx, "initialize", map[string]any{
		"protocolVersion": SupportedProtocolVersion,
		"clientInfo": map[string]any{
			"name":    "cxpalm",
			"title":   "CXPalm Gateway",
			"version": clientVersion,
		},
		"clientCapabilities": map[string]any{},
	})
	if err != nil {
		return err
	}
	var resp struct {
		ProtocolVersion   int            `json:"protocolVersion"`
		AgentInfo         map[string]any `json:"agentInfo"`
		AgentCapabilities map[string]any `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("invalid ACP initialize response: %w", err)
	}
	if resp.ProtocolVersion != SupportedProtocolVersion {
		return fmt.Errorf("%w: got %d, supported %d", ErrUnsupported, resp.ProtocolVersion, SupportedProtocolVersion)
	}
	c.ProtocolVersion = resp.ProtocolVersion
	c.AgentInfo = resp.AgentInfo
	c.Capabilities = resp.AgentCapabilities
	return nil
}
