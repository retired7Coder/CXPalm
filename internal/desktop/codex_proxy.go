package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cxpalm/internal/store"
)

type nativeRPC struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params map[string]any  `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type proxyCall struct {
	request nativeRPC
	result  chan nativeRPC
}

type proxyPeer struct {
	conn      net.Conn
	write     sync.Mutex
	id        string
	following map[string]bool
	eventMu   sync.Mutex
	latest    map[string]Frame
	events    chan struct{}
	done      chan struct{}
}

type codexProxy struct {
	ctx           context.Context
	cancel        context.CancelFunc
	compatibility CodexCompatibility
	owner         string
	input         io.WriteCloser
	output        io.Writer
	inputMu       sync.Mutex
	outputMu      sync.Mutex
	mu            sync.Mutex
	ready         bool
	pending       map[string]proxyCall
	threads       map[string]map[string]any
	requests      map[string]nativeRPC
	settled       map[string]time.Time
	resolved      map[string]chan struct{}
	starting      map[string]bool
	peers         map[*proxyPeer]bool
	serial        atomic.Uint64
	actions       sync.Map
}

// RunCodexProxy is a transparent CLI replacement. It only adapts the single
// app-server started by the desktop. Every other CLI invocation passes through.
func RunCodexProxy(ctx context.Context, args []string) error {
	path, desktopVersion, err := resolveProxyCLI()
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, path, args...)
	quietProcess(command)
	command.Stderr = os.Stderr
	if !proxyAppServerArguments(args) {
		command.Stdin, command.Stdout = os.Stdin, os.Stdout
		return command.Run()
	}
	versionCommand := exec.CommandContext(ctx, path, "--version")
	quietProcess(versionCommand)
	version, versionErr := versionCommand.Output()
	compatibility, compatibilityErr := codexCompatibility(desktopVersion, strings.TrimSpace(string(version)))
	if versionErr != nil || compatibilityErr != nil || compatibility.Transport == "legacy-ipc" {
		if compatibilityErr != nil {
			fmt.Fprintln(os.Stderr, "CXPalm compatibility:", compatibilityErr)
		}
		command.Stdin, command.Stdout = os.Stdin, os.Stdout
		return command.Run()
	}
	input, err := command.StdinPipe()
	if err != nil {
		return err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	if err = command.Start(); err != nil {
		return err
	}
	proxy := newCodexProxy(ctx, input, os.Stdout, compatibility)
	defer proxy.cancel()
	listener, listenErr := listenProxyIPC(proxyIPCPath())
	if listenErr == nil {
		defer listener.Close()
		go proxy.accept(listener)
	} else {
		// A bridge failure must never prevent the official desktop from starting.
		fmt.Fprintln(os.Stderr, "CXPalm IPC listener:", listenErr)
	}
	legacyPath := defaultUnixIPCPath()
	if runtime.GOOS == "windows" {
		legacyPath = `\\.\pipe\codex-ipc`
	}
	if legacy, err := listenProxyIPC(legacyPath); err == nil {
		// Preserve compatibility with existing gateways using the standard IPC
		// address. An existing native listener is never removed or replaced.
		defer legacy.Close()
		go proxy.accept(legacy)
	}
	go func() {
		proxy.relayDesktop(os.Stdin)
		input.Close()
	}()
	proxy.relayNative(output)
	return command.Wait()
}

func proxyAppServerArguments(args []string) bool {
	for index := 0; index < len(args); index++ {
		argument := args[index]
		switch argument {
		case "-c", "--config", "--enable", "--disable", "-p", "--profile", "-m", "--model", "-C", "--cd", "-s", "--sandbox", "-a", "--ask-for-approval", "-i", "--image", "--add-dir":
			index++
			continue
		case "app-server":
			if index+1 < len(args) && !strings.HasPrefix(args[index+1], "-") {
				return false
			}
			for next := index + 1; next < len(args); next++ {
				if args[next] == "--print-startup-config" {
					return false
				}
				if args[next] == "--listen" && next+1 < len(args) && args[next+1] != "stdio://" {
					return false
				}
				if strings.HasPrefix(args[next], "--listen=") && args[next] != "--listen=stdio://" {
					return false
				}
			}
			return true
		}
		if !strings.HasPrefix(argument, "-") {
			return false
		}
	}
	return false
}

func newCodexProxy(ctx context.Context, input io.WriteCloser, output io.Writer, compatibility CodexCompatibility) *codexProxy {
	ctx, cancel := context.WithCancel(ctx)
	return &codexProxy{ctx: ctx, cancel: cancel, input: input, output: output,
		compatibility: compatibility, owner: "cxpalm-app-server-" + store.Secret()[:24],
		pending: map[string]proxyCall{}, threads: map[string]map[string]any{}, requests: map[string]nativeRPC{},
		settled: map[string]time.Time{}, resolved: map[string]chan struct{}{}, starting: map[string]bool{}, peers: map[*proxyPeer]bool{}}
}

func scanNative(input io.Reader, consume func([]byte, nativeRPC) error) error {
	reader := bufio.NewReaderSize(input, 64<<10)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 {
			if readErr == io.EOF {
				return nil
			}
			return readErr
		}
		line = bytes.TrimSuffix(line, []byte{'\n'})
		var message nativeRPC
		// Unknown or oversized messages still pass through to the desktop.
		// Their contents never establish CXPalm write authority.
		if len(line) <= maxFrame {
			if json.Unmarshal(line, &message) != nil {
				message = nativeRPC{}
			}
		}
		if err := consume(line, message); err != nil {
			return err
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (p *codexProxy) writeNative(message any) error {
	bytes, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return p.writeInput(bytes)
}

func (p *codexProxy) writeInput(line []byte) error {
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	return writeAll(p.input, append(append([]byte(nil), line...), '\n'))
}

func (p *codexProxy) writeDesktop(line []byte) error {
	p.outputMu.Lock()
	defer p.outputMu.Unlock()
	return writeAll(p.output, append(append([]byte(nil), line...), '\n'))
}

func (p *codexProxy) relayDesktop(input io.Reader) error {
	return scanNative(input, func(line []byte, message nativeRPC) error {
		p.mu.Lock()
		if message.Method != "" && len(message.ID) > 0 {
			p.pending[string(message.ID)] = proxyCall{request: message}
			if message.Method == "turn/start" {
				p.starting[fmtID(message.Params["threadId"])] = true
			}
		}
		if message.Method == "" && len(message.ID) > 0 {
			key := string(message.ID)
			if _, settled := p.settled[key]; settled {
				p.mu.Unlock()
				return nil // Desktop and phone can race to answer one approval.
			}
			if request, exists := p.requests[key]; exists {
				delete(p.requests, key)
				p.settled[key] = time.Now()
				p.publishLocked(fmtID(request.Params["threadId"]))
			}
		}
		p.mu.Unlock()
		return p.writeInput(line)
	})
}

func (p *codexProxy) relayNative(input io.Reader) error {
	defer p.cancel()
	return scanNative(input, func(line []byte, message nativeRPC) error {
		p.mu.Lock()
		call, found := p.pending[string(message.ID)]
		if found && message.Method == "" {
			delete(p.pending, string(message.ID))
			p.observeResponseLocked(call.request, message)
		}
		if message.Method != "" {
			p.observeEventLocked(message)
		}
		p.mu.Unlock()
		if found && call.result != nil && message.Method == "" {
			call.result <- message
			return nil
		}
		return p.writeDesktop(line)
	})
}

func (p *codexProxy) call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	return p.callChecked(ctx, method, params, nil)
}

func (p *codexProxy) callChecked(ctx context.Context, method string, params map[string]any, check func() error) (json.RawMessage, error) {
	id, _ := json.Marshal(p.owner + ":" + fmt.Sprint(p.serial.Add(1)))
	request := nativeRPC{ID: id, Method: method, Params: params}
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	result := make(chan nativeRPC, 1)
	p.inputMu.Lock()
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		p.inputMu.Unlock()
		return nil, err
	}
	if !p.ready {
		p.mu.Unlock()
		p.inputMu.Unlock()
		return nil, errors.New("official desktop initialization is not complete")
	}
	if check != nil {
		if err := check(); err != nil {
			p.mu.Unlock()
			p.inputMu.Unlock()
			return nil, err
		}
	}
	if method == "turn/start" && p.starting[fmtID(params["threadId"])] {
		p.mu.Unlock()
		p.inputMu.Unlock()
		return nil, errors.New("a desktop turn is already being started")
	}
	p.pending[string(id)] = proxyCall{request: request, result: result}
	if method == "turn/start" {
		p.starting[fmtID(params["threadId"])] = true
	}
	p.mu.Unlock()
	err = writeAll(p.input, append(encoded, '\n'))
	p.inputMu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case response := <-result:
		if len(response.Error) > 0 && string(response.Error) != "null" {
			return nil, fmt.Errorf("Codex %s: %s", method, response.Error)
		}
		return response.Result, nil
	case <-ctx.Done():
		// Keep the request identity until its response arrives. An unknown
		// mutation outcome is never resent or converted into a new operation.
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, errors.New("official desktop backend disconnected")
	}
}

func (p *codexProxy) accept(listener net.Listener) {
	go func() { <-p.ctx.Done(); listener.Close() }()
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		peer := &proxyPeer{conn: connection, following: map[string]bool{}, latest: map[string]Frame{}, events: make(chan struct{}, 1), done: make(chan struct{})}
		p.mu.Lock()
		p.peers[peer] = true
		p.mu.Unlock()
		go p.servePeer(peer)
		go func() {
			for {
				select {
				case <-peer.events:
					peer.eventMu.Lock()
					frames := peer.latest
					peer.latest = map[string]Frame{}
					peer.eventMu.Unlock()
					for _, frame := range frames {
						if peer.send(frame) != nil {
							peer.conn.Close()
							return
						}
					}
				case <-peer.done:
					return
				case <-p.ctx.Done():
					peer.conn.Close()
					return
				}
			}
		}()
	}
}

func (peer *proxyPeer) queue(id string, frame Frame) {
	peer.eventMu.Lock()
	peer.latest[id] = frame
	peer.eventMu.Unlock()
	select {
	case peer.events <- struct{}{}:
	default:
	}
}

func (peer *proxyPeer) send(frame Frame) error {
	bytes, err := json.Marshal(frame)
	if err != nil || len(bytes) > maxFrame {
		return errors.New("invalid bridge frame")
	}
	peer.write.Lock()
	defer peer.write.Unlock()
	peer.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	header := make([]byte, 4)
	binary.LittleEndian.PutUint32(header, uint32(len(bytes)))
	if err := writeAll(peer.conn, header); err != nil {
		return err
	}
	return writeAll(peer.conn, bytes)
}

func (p *codexProxy) servePeer(peer *proxyPeer) {
	defer peer.conn.Close()
	defer close(peer.done)
	defer func() { p.mu.Lock(); delete(p.peers, peer); p.mu.Unlock() }()
	for {
		var header [4]byte
		if _, err := io.ReadFull(peer.conn, header[:]); err != nil {
			return
		}
		size := binary.LittleEndian.Uint32(header[:])
		if size == 0 || size > maxFrame {
			return
		}
		bytes := make([]byte, size)
		if _, err := io.ReadFull(peer.conn, bytes); err != nil {
			return
		}
		var frame Frame
		if json.Unmarshal(bytes, &frame) != nil {
			return
		}
		if frame.Method == "initialize" && frame.Type == "request" {
			p.mu.Lock()
			ready := p.ready
			if peer.id == "" {
				peer.id = store.Secret()[:24]
			}
			p.mu.Unlock()
			if !ready {
				peer.send(Frame{Type: "response", RequestID: frame.RequestID, ResultType: "error", Error: mustJSON("Codex desktop initialization is pending")})
				continue
			}
			peer.send(Frame{Type: "response", RequestID: frame.RequestID, ResultType: "success", Result: mustJSON(map[string]any{"clientId": peer.id, "compatibility": p.compatibility})})
			continue
		}
		if peer.id == "" || frame.Source != peer.id {
			return
		}
		if frame.Type == "broadcast" && frame.Method == "thread-stream-following-changed" && frame.Version == 1 {
			var params struct {
				Host      string `json:"hostId"`
				ID        string `json:"conversationId"`
				Following bool   `json:"following"`
			}
			if json.Unmarshal(frame.Params, &params) != nil || params.Host != "local" || !threadID.MatchString(params.ID) {
				continue
			}
			p.mu.Lock()
			peer.following[params.ID] = params.Following
			p.publishLocked(params.ID)
			p.mu.Unlock()
			if params.Following {
				go p.refresh(params.ID)
			}
			continue
		}
		if frame.Type != "request" {
			continue
		}
		go func(frame Frame) {
			timeout := time.Duration(frame.TimeoutMS) * time.Millisecond
			if timeout <= 0 || timeout > 45*time.Second {
				timeout = 45 * time.Second
			}
			ctx, cancel := context.WithTimeout(p.ctx, timeout)
			defer cancel()
			result, err := p.controlRequest(ctx, peer, frame)
			response := Frame{Type: "response", RequestID: frame.RequestID, Source: p.owner, ResultType: "success", Result: result}
			if err != nil {
				response.ResultType, response.Error = "error", mustJSON(map[string]any{"message": err.Error()})
			}
			peer.send(response)
		}(frame)
	}
}
