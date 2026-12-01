package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cxpalm/internal/provider/antigravityacp"
	"cxpalm/internal/store"
	"github.com/coder/websocket"
)

type testPipeTransport struct {
	cw   *io.PipeWriter
	cr   *io.PipeReader
	sr   *io.PipeReader
	sw   *io.PipeWriter
	once sync.Once
}

func newTestPipeTransport() *testPipeTransport {
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	return &testPipeTransport{cw: cw, cr: cr, sr: sr, sw: sw}
}

func (p *testPipeTransport) Stdin() io.WriteCloser { return p.cw }
func (p *testPipeTransport) Stdout() io.Reader     { return p.cr }
func (p *testPipeTransport) StderrTail() string    { return "" }
func (p *testPipeTransport) Close() error {
	p.once.Do(func() {
		_ = p.cw.Close()
		_ = p.cr.Close()
		_ = p.sr.Close()
		_ = p.sw.Close()
	})
	return nil
}

func startFakeACP(tr *testPipeTransport) {
	defer tr.Close()
	scanner := bufio.NewScanner(tr.sr)
	scanner.Buffer(make([]byte, 0, 64<<10), 2<<20)
	var mu sync.Mutex
	send := func(v any) {
		raw, _ := json.Marshal(v)
		raw = append(raw, '\n')
		mu.Lock()
		_, _ = tr.sw.Write(raw)
		mu.Unlock()
	}
	for scanner.Scan() {
		var env struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &env) != nil || env.Method == "" {
			continue
		}
		switch env.Method {
		case "initialize":
			send(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"protocolVersion": 1}})
		case "session/new", "session/resume":
			send(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"sessionId": "acp-ws-1"}})
		case "session/prompt":
			go func(id json.RawMessage) {
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-ws-1",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "Hello from Antigravity [notes.txt](notes.txt)"},
						},
					},
				})
				send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
			}(env.ID)
		}
	}
}

func TestAntigravityWebSocketWorkflowAndAttachments(t *testing.T) {
	s, ts, token := fixture(t)
	s.Antigravity.SetLauncher(func(ctx context.Context, bin string, args []string, cwd string) (antigravityacp.Transport, error) {
		_ = os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte("antigravity file payload"), 0600)
		tr := newTestPipeTransport()
		go startFakeACP(tr)
		return tr, nil
	})
	defer s.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Host: "cx.example",
		HTTPHeader: http.Header{
			"Origin":        {"https://cx.example"},
			"Authorization": {"Bearer " + token},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	// 1. Verify hello advertises providers.multi and both Codex & Antigravity providers.
	_, rawHello, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hello struct {
		Type string `json:"type"`
		Data struct {
			Capabilities []string `json:"capabilities"`
			Providers    []struct {
				ID        string `json:"id"`
				Available bool   `json:"available"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawHello, &hello); err != nil || hello.Type != "hello" {
		t.Fatalf("unexpected hello: %s err=%v", string(rawHello), err)
	}
	foundMulti := false
	for _, cap := range hello.Data.Capabilities {
		if cap == "providers.multi" {
			foundMulti = true
		}
	}
	if !foundMulti {
		t.Fatalf("expected providers.multi capability, got %v", hello.Data.Capabilities)
	}
	foundAGV := false
	for _, p := range hello.Data.Providers {
		if p.ID == "antigravity" && p.Available {
			foundAGV = true
		}
	}
	if !foundAGV {
		t.Fatalf("expected available antigravity provider in hello, got %+v", hello.Data.Providers)
	}

	callWS := func(cmd map[string]any) map[string]any {
		raw, _ := json.Marshal(cmd)
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatal(err)
		}
		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var ev map[string]any
			if json.Unmarshal(msg, &ev) != nil {
				continue
			}
			if ev["id"] == cmd["id"] {
				return ev
			}
		}
	}

	// 2. Create Antigravity session via sessions.create with provider="antigravity".
	createResp := callWS(map[string]any{
		"id":       "op-create-agv",
		"method":   "sessions.create",
		"provider": "antigravity",
		"project":  "none",
	})
	if createResp["type"] != "result" {
		t.Fatalf("create failed: %+v", createResp)
	}
	receiptBytes, _ := json.Marshal(createResp["data"])
	var receipt store.Receipt
	_ = json.Unmarshal(receiptBytes, &receipt)
	if receipt.Status != "confirmed" {
		t.Fatalf("expected confirmed receipt, got %+v", receipt)
	}
	var created struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
	}
	_ = json.Unmarshal(receipt.Result, &created)
	if !strings.HasPrefix(created.ID, "agv:") || created.Provider != "antigravity" {
		t.Fatalf("unexpected created session: %+v", created)
	}

	// 3. Upload attachment scoped to Antigravity session.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "sample.txt")
	_, _ = fw.Write([]byte("attached context"))
	_ = mw.Close()
	upReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/attachments?thread="+created.ID, &body)
	upReq.Host = "cx.example"
	upReq.Header.Set("Origin", "https://cx.example")
	upReq.Header.Set("Authorization", "Bearer "+token)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil || upResp.StatusCode != 201 {
		t.Fatalf("attachment upload failed: status=%v err=%v", upResp, err)
	}
	var uploaded struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&uploaded)
	upResp.Body.Close()
	if uploaded.ID == "" {
		t.Fatal("missing uploaded attachment id")
	}

	// 4. Subscribe, send message with attachment, wait for completed state.
	subResp := callWS(map[string]any{"id": "sub-1", "method": "chat.subscribe", "thread": created.ID})
	if subResp["type"] != "result" {
		t.Fatalf("subscribe failed: %+v", subResp)
	}
	sendResp := callWS(map[string]any{
		"id":          "op-send-1",
		"method":      "chat.send",
		"thread":      created.ID,
		"text":        "Hi Antigravity",
		"attachments": []string{uploaded.ID},
	})
	if sendResp["type"] != "result" {
		t.Fatalf("send failed: %+v", sendResp)
	}

	var turnID, itemID, fileID string
	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev struct {
			Type string `json:"type"`
			Data struct {
				Provider string `json:"provider"`
				Snapshot struct {
					Turns []struct {
						TurnID string `json:"turnId"`
						Status string `json:"status"`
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
				} `json:"snapshot"`
			} `json:"data"`
		}
		if json.Unmarshal(msg, &ev) != nil || ev.Type != "chat.state" {
			continue
		}
		if len(ev.Data.Snapshot.Turns) == 1 && ev.Data.Snapshot.Turns[0].Status == "completed" {
			turnID = ev.Data.Snapshot.Turns[0].TurnID
			for _, it := range ev.Data.Snapshot.Turns[0].Items {
				if it.Type == "agentMessage" && len(it.Files) == 1 {
					itemID = it.ID
					fileID = it.Files[0].ID
				}
			}
			break
		}
	}
	if fileID == "" {
		t.Fatal("expected notes.txt file reference in Antigravity reply")
	}

	// 5. Download referenced file via POST /api/v1/chat/file.
	dlPayload, _ := json.Marshal(map[string]string{
		"thread": created.ID,
		"turn":   turnID,
		"item":   itemID,
		"file":   fileID,
	})
	dlReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/chat/file", bytes.NewReader(dlPayload))
	dlReq.Host = "cx.example"
	dlReq.Header.Set("Origin", "https://cx.example")
	dlReq.Header.Set("Authorization", "Bearer "+token)
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil || dlResp.StatusCode != 200 {
		t.Fatalf("file download failed: resp=%v err=%v", dlResp, err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if string(dlBytes) != "antigravity file payload" {
		t.Fatalf("unexpected file download payload: %q", string(dlBytes))
	}

	// 6. Verify sessions.browse merges Antigravity sessions even when Codex DB is absent.
	browseResp := callWS(map[string]any{"id": "browse-1", "method": "sessions.browse", "limit": 20})
	if browseResp["type"] != "result" {
		t.Fatalf("browse failed: %+v", browseResp)
	}
	browseRaw, _ := json.Marshal(browseResp["data"])
	if !strings.Contains(string(browseRaw), created.ID) {
		t.Fatalf("expected created Antigravity session in browse response: %s", string(browseRaw))
	}
}
