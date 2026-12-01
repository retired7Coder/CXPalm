package antigravityacp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cxpalm/internal/attachments"
	"cxpalm/internal/config"
	"cxpalm/internal/desktop"
	"cxpalm/internal/store"
)

type pipeTransport struct {
	clientWrite *io.PipeWriter
	clientRead  *io.PipeReader
	serverRead  *io.PipeReader
	serverWrite *io.PipeWriter
	closeOnce   sync.Once
}

func newPipeTransport() *pipeTransport {
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	return &pipeTransport{
		clientWrite: cw,
		clientRead:  cr,
		serverRead:  sr,
		serverWrite: sw,
	}
}

func (p *pipeTransport) Stdin() io.WriteCloser { return p.clientWrite }
func (p *pipeTransport) Stdout() io.Reader     { return p.clientRead }
func (p *pipeTransport) StderrTail() string    { return "" }
func (p *pipeTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.clientWrite.Close()
		_ = p.clientRead.Close()
		_ = p.serverRead.Close()
		_ = p.serverWrite.Close()
	})
	return nil
}

type fakeACPServer struct {
	t                 *testing.T
	protocolVersion   int
	authRequired      bool
	requirePermission bool
	mu                sync.Mutex
	cancelled         bool
	approvedOption    string
	lastConfigSet     map[string]string
	promptCount       int
	permWaitCh        chan string
}

func (f *fakeACPServer) serve(tr *pipeTransport) {
	defer tr.Close()
	scanner := bufio.NewScanner(tr.serverRead)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var writeMu sync.Mutex
	send := func(v any) {
		raw, _ := json.Marshal(v)
		raw = append(raw, '\n')
		writeMu.Lock()
		_, _ = tr.serverWrite.Write(raw)
		writeMu.Unlock()
	}
	for scanner.Scan() {
		var env rpcEnvelope
		if json.Unmarshal(scanner.Bytes(), &env) != nil {
			continue
		}
		if env.Method == "" {
			// Response from client (e.g. session/request_permission).
			var permRes struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(env.Result, &permRes)
			f.mu.Lock()
			f.approvedOption = permRes.Outcome.OptionID
			ch := f.permWaitCh
			f.mu.Unlock()
			if ch != nil {
				select {
				case ch <- permRes.Outcome.Outcome + ":" + permRes.Outcome.OptionID:
				default:
				}
			}
			continue
		}
		switch env.Method {
		case "initialize":
			pv := f.protocolVersion
			if pv == 0 {
				pv = SupportedProtocolVersion
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result": map[string]any{
					"protocolVersion": pv,
					"agentInfo":       map[string]any{"name": "antigravity-cli", "version": "test"},
				},
			})
		case "session/new", "session/resume":
			if f.authRequired {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      env.ID,
					"error":   map[string]any{"code": -32000, "message": "Authentication required"},
				})
				continue
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result": map[string]any{
					"sessionId": "acp-sess-1",
					"configOptions": []any{
						map[string]any{
							"id":           "model",
							"name":         "Model",
							"category":     "model",
							"currentValue": "gemini-pro",
							"options": []any{
								map[string]any{"value": "gemini-flash", "name": "Gemini Flash"},
								map[string]any{"value": "gemini-pro", "name": "Gemini Pro"},
							},
						},
						map[string]any{
							"id":           "thought_level",
							"name":         "Thinking level",
							"category":     "thought_level",
							"currentValue": "high",
							"options": []any{
								map[string]any{"value": "low", "name": "Low"},
								map[string]any{"value": "high", "name": "High"},
							},
						},
					},
				},
			})
		case "session/set_config_option":
			var p struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			_ = json.Unmarshal(env.Params, &p)
			f.mu.Lock()
			if f.lastConfigSet == nil {
				f.lastConfigSet = map[string]string{}
			}
			f.lastConfigSet[p.ConfigID] = p.Value
			f.mu.Unlock()
			send(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{}})
		case "session/cancel":
			f.mu.Lock()
			f.cancelled = true
			ch := f.permWaitCh
			f.mu.Unlock()
			if ch != nil {
				select {
				case ch <- "cancelled:":
				default:
				}
			}
		case "session/prompt":
			f.mu.Lock()
			f.promptCount++
			reqPerm := f.requirePermission
			if reqPerm && f.permWaitCh == nil {
				f.permWaitCh = make(chan string, 1)
			}
			waitCh := f.permWaitCh
			f.mu.Unlock()

			go func(reqID json.RawMessage) {
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-sess-1",
						"update": map[string]any{
							"sessionUpdate": "agent_thought_chunk",
							"content":       map[string]any{"type": "text", "text": "Checking files"},
						},
					},
				})
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-sess-1",
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "tc-1",
							"title":         "go test ./...",
							"kind":          "execute",
							"status":        "in_progress",
						},
					},
				})
				if reqPerm {
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      "perm-99",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": "acp-sess-1",
							"toolCall": map[string]any{
								"toolCallId": "tc-1",
								"title":      "go test ./...",
								"kind":       "execute",
								"rawInput":   map[string]any{"cmd": "go test ./..."},
							},
							"options": []any{
								map[string]any{"optionId": "opt-allow-once", "name": "Allow once", "kind": "allow_once"},
								map[string]any{"optionId": "opt-allow-always", "name": "Allow always", "kind": "allow_always"},
								map[string]any{"optionId": "opt-reject-once", "name": "Deny", "kind": "reject_once"},
							},
						},
					})
					outcome := <-waitCh
					if strings.HasPrefix(outcome, "cancelled:") {
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "cancelled"},
						})
						return
					}
				}
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-sess-1",
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "tc-1",
							"status":        "completed",
							"content":       map[string]any{"type": "text", "text": "PASS ok"},
						},
					},
				})
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-sess-1",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "All tests passed. See [report.md](report.md)."},
						},
					},
				})
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      reqID,
					"result":  map[string]any{"stopReason": "end_turn"},
				})
			}(env.ID)
		}
	}
}

func waitForState(t *testing.T, ch <-chan desktop.State, pred func(desktop.State) bool) desktop.State {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for {
		select {
		case st := <-ch:
			if pred(st) {
				return st
			}
		case <-deadline:
			t.Fatal("timed out waiting for expected Antigravity state")
		}
	}
}

func TestAntigravityACPEndToEndApprovalHistoryAndFiles(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "repo")
	if err := os.MkdirAll(ws, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "report.md"), []byte("# Report\nok\n"), 0600); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Config{
		Listen:                "127.0.0.1:18789",
		Origin:                "https://cx.example",
		DataDir:               filepath.Join(root, "data"),
		CodexHome:             filepath.Join(root, "codex"),
		AntigravityWorkspaces: []string{ws},
	}
	uploads := &attachments.Manager{Root: filepath.Join(cfg.DataDir, "uploads")}
	b := NewBackend(cfg, db, uploads, nil)
	defer b.Close()

	fake := &fakeACPServer{t: t, requirePermission: true}
	b.SetLauncher(func(ctx context.Context, bin string, args []string, cwd string) (Transport, error) {
		if cwd != ws {
			t.Errorf("unexpected cwd: got %q want %q", cwd, ws)
		}
		tr := newPipeTransport()
		go fake.serve(tr)
		return tr, nil
	})

	// Reject arbitrary project outside allowlist.
	if _, err := b.CreateChat(context.Background(), "/etc/passwd", desktop.Options{}); err == nil {
		t.Fatal("arbitrary project path was accepted")
	}

	// Discover allowlisted project id via Browse.
	page, err := b.Browse(context.Background(), "", false, "", 20, 0)
	if err != nil || len(page.Projects) != 1 {
		t.Fatalf("expected 1 allowlisted project, got %+v err=%v", page.Projects, err)
	}
	projID := page.Projects[0].ID

	created, err := b.CreateChat(context.Background(), projID, desktop.Options{Model: "gemini-pro"})
	if err != nil {
		t.Fatal(err)
	}
	sessionID := created["id"].(string)
	if !strings.HasPrefix(sessionID, "agv:") {
		t.Fatalf("expected agv: prefix, got %q", sessionID)
	}

	states, stopSub, err := b.Subscribe(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer stopSub()

	// Send prompt -> should pause on permission request with only scoped decisions (never allow_always).
	if _, err := b.ControlActionFiles(context.Background(), sessionID, "op-1", "chat.send", "Run tests", "", nil, desktop.Options{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	var permID string
	waitForState(t, states, func(s desktop.State) bool {
		var doc struct {
			Requests []struct {
				ID     string `json:"id"`
				Method string `json:"method"`
				Params struct {
					AvailableDecisions []string `json:"availableDecisions"`
				} `json:"params"`
			} `json:"requests"`
		}
		if json.Unmarshal(s.Snapshot, &doc) == nil && len(doc.Requests) == 1 {
			req := doc.Requests[0]
			if req.Method != "acp/session/request_permission" {
				t.Errorf("unexpected approval method: %s", req.Method)
			}
			for _, d := range req.Params.AvailableDecisions {
				if d == "acceptForSession" || d == "allow_always" {
					t.Errorf("permanent/session approval leaked: %v", req.Params.AvailableDecisions)
				}
			}
			permID = req.ID
			return true
		}
		return false
	})

	// Reject disallowed decision.
	if _, err := b.ControlActionFiles(context.Background(), sessionID, "op-bad", "chat.approve", "", permID, json.RawMessage(`"acceptForSession"`), desktop.Options{}, nil, nil); err == nil {
		t.Fatal("disallowed acceptForSession decision accepted")
	}

	// Approve once -> turn completes.
	if _, err := b.ControlActionFiles(context.Background(), sessionID, "op-2", "chat.approve", "", permID, json.RawMessage(`"accept"`), desktop.Options{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	finalState := waitForState(t, states, func(s desktop.State) bool {
		var doc struct {
			Runtime struct {
				Type string `json:"type"`
			} `json:"threadRuntimeStatus"`
			Turns []struct {
				Status string `json:"status"`
			} `json:"turns"`
		}
		return json.Unmarshal(s.Snapshot, &doc) == nil && doc.Runtime.Type == "idle" && len(doc.Turns) == 1 && doc.Turns[0].Status == "completed"
	})

	fake.mu.Lock()
	approved := fake.approvedOption
	fake.mu.Unlock()
	if approved != "opt-allow-once" {
		t.Fatalf("expected opt-allow-once sent to ACP, got %q", approved)
	}

	// Verify projected PhoneState has reasoning, tool item, and file reference for report.md.
	projected := b.PhoneState(finalState)
	var projDoc struct {
		Turns []struct {
			TurnID string `json:"turnId"`
			Items  []struct {
				ID    string `json:"id"`
				Type  string `json:"type"`
				Text  string `json:"text"`
				Files []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"files"`
			} `json:"items"`
		} `json:"turns"`
	}
	if err := json.Unmarshal(projected.Snapshot, &projDoc); err != nil {
		t.Fatal(err)
	}
	if len(projDoc.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(projDoc.Turns))
	}
	var turnID, msgID, fileID, toolID string
	turnID = projDoc.Turns[0].TurnID
	for _, item := range projDoc.Turns[0].Items {
		if item.Type == "commandExecution" {
			toolID = item.ID
		}
		if item.Type == "agentMessage" && len(item.Files) == 1 {
			msgID = item.ID
			fileID = item.Files[0].ID
		}
	}
	if fileID == "" || toolID == "" {
		t.Fatalf("expected tool item and file reference in projected snapshot: %s", string(projected.Snapshot))
	}

	// Verify rooted file download succeeds for report.md.
	bytes, name, err := b.File(context.Background(), sessionID, turnID, msgID, fileID)
	if err != nil || name != "report.md" || !strings.Contains(string(bytes), "# Report") {
		t.Fatalf("unexpected file read: name=%q err=%v", name, err)
	}

	// Verify lazy item fetch and history pagination work even from a brand-new Backend instance (persistence).
	b2 := NewBackend(cfg, db, uploads, nil)
	defer b2.Close()
	hist, err := b2.HistoryPageLean(context.Background(), sessionID, "latest", 0, 10)
	if err != nil || hist.Total != 1 || len(hist.Questions) != 1 {
		t.Fatalf("unexpected persisted history: %+v err=%v", hist, err)
	}
	if _, err := b2.Item(context.Background(), sessionID, turnID, toolID); err != nil {
		t.Fatalf("expected persisted tool item lookup to succeed: %v", err)
	}

	// Verify settings update via session/set_config_option.
	if _, err := b.ControlActionFiles(context.Background(), sessionID, "op-3", "chat.settings", "", "", nil, desktop.Options{Model: "gemini-flash", Effort: "low"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	gotModel := fake.lastConfigSet["model"]
	gotEffort := fake.lastConfigSet["thought_level"]
	fake.mu.Unlock()
	if gotModel != "gemini-flash" || gotEffort != "low" {
		t.Fatalf("expected config options updated, got model=%q effort=%q", gotModel, gotEffort)
	}

	// Verify catalog exposes observed ACP models.
	cat, err := b.Catalog(context.Background(), ws)
	if err != nil || len(cat.Models) != 2 {
		t.Fatalf("expected 2 ACP catalog models, got %+v err=%v", cat, err)
	}
}

func TestAntigravityACPFailClosedProtocolAndAuthError(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Config{
		Listen:    "127.0.0.1:18789",
		Origin:    "https://cx.example",
		DataDir:   filepath.Join(root, "data"),
		CodexHome: filepath.Join(root, "codex"),
	}

	// 1. Unsupported protocol version must fail closed.
	b := NewBackend(cfg, db, nil, nil)
	defer b.Close()
	b.SetLauncher(func(ctx context.Context, bin string, args []string, cwd string) (Transport, error) {
		tr := newPipeTransport()
		go (&fakeACPServer{t: t, protocolVersion: 99}).serve(tr)
		return tr, nil
	})
	res, err := b.CreateChat(context.Background(), "none", desktop.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if ready, _ := res["desktopReady"].(bool); ready {
		t.Fatal("unsupported protocol version reported ready")
	}
	if msg, _ := res["message"].(string); !strings.Contains(msg, ErrUnsupported.Error()) {
		t.Fatalf("expected unsupported protocol error, got %q", msg)
	}

	// 2. Authentication required (-32000) returns actionable guidance without touching credentials.
	bAuth := NewBackend(cfg, db, nil, nil)
	defer bAuth.Close()
	bAuth.SetLauncher(func(ctx context.Context, bin string, args []string, cwd string) (Transport, error) {
		tr := newPipeTransport()
		go (&fakeACPServer{t: t, authRequired: true}).serve(tr)
		return tr, nil
	})
	res2, err := bAuth.CreateChat(context.Background(), "none", desktop.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if msg, _ := res2["message"].(string); !strings.Contains(msg, "agy acp --login") {
		t.Fatalf("expected login guidance, got %q", msg)
	}

	// 3. Stale steer turn rejected deterministically.
	var rejected *desktop.Rejected
	_, err = bAuth.ControlActionFiles(context.Background(), res2["id"].(string), "op-steer", "chat.steer", "hi", "", nil, desktop.Options{ExpectedTurn: "turn-old"}, nil, nil)
	if !errors.As(err, &rejected) || rejected.Code != "steer_turn_changed" {
		t.Fatalf("expected steer_turn_changed rejection, got %v", err)
	}
}
