package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cxpalm/internal/store"
	"github.com/coder/websocket"
)

// Opt-in full-stack live verification: real CXPalm WebSocket gateway -> real local `agy acp`.
// Run with: CXPALM_LIVE_ANTIGRAVITY=1 go test -v -run TestLiveGatewayRealAntigravityACP ./internal/server
func TestLiveGatewayRealAntigravityACP(t *testing.T) {
	if os.Getenv("CXPALM_LIVE_ANTIGRAVITY") != "1" {
		t.Skip("set CXPALM_LIVE_ANTIGRAVITY=1 to run live gateway + real agy acp test")
	}
	s, ts, token := fixture(t)
	defer s.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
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

	// 1. Verify hello reports real local Antigravity provider available.
	_, rawHello, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hello struct {
		Type string `json:"type"`
		Data struct {
			Providers []struct {
				ID        string `json:"id"`
				Available bool   `json:"available"`
				Reason    string `json:"reason"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawHello, &hello); err != nil || hello.Type != "hello" {
		t.Fatalf("unexpected hello: %s err=%v", string(rawHello), err)
	}
	agvReady := false
	for _, p := range hello.Data.Providers {
		if p.ID == "antigravity" {
			t.Logf("hello provider antigravity: available=%v reason=%q", p.Available, p.Reason)
			agvReady = p.Available
		}
	}
	if !agvReady {
		t.Fatal("real local antigravity provider is not available in hello")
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

	// 2. Create real Antigravity session through WebSocket mutation.
	createResp := callWS(map[string]any{
		"id":       "live-create-1",
		"method":   "sessions.create",
		"provider": "antigravity",
		"project":  "none",
	})
	if createResp["type"] != "result" {
		t.Fatalf("sessions.create failed: %+v", createResp)
	}
	receiptBytes, _ := json.Marshal(createResp["data"])
	var receipt store.Receipt
	_ = json.Unmarshal(receiptBytes, &receipt)
	if receipt.Status != "confirmed" {
		t.Fatalf("expected confirmed receipt, got %+v", receipt)
	}
	var created struct {
		ID           string `json:"id"`
		Provider     string `json:"provider"`
		DesktopReady bool   `json:"desktopReady"`
	}
	_ = json.Unmarshal(receipt.Result, &created)
	if !created.DesktopReady || !strings.HasPrefix(created.ID, "agv:") {
		t.Fatalf("unexpected created result: %+v", created)
	}
	t.Logf("Created real Antigravity session via WS: %s", created.ID)

	// 3. Subscribe (streaming mode), send prompt, verify real streamed completion.
	subResp := callWS(map[string]any{"id": "live-sub-1", "method": "chat.subscribe", "thread": created.ID, "stream": false})
	if subResp["type"] != "result" {
		t.Fatalf("chat.subscribe failed: %+v", subResp)
	}
	sendResp := callWS(map[string]any{
		"id":     "live-send-1",
		"method": "chat.send",
		"thread": created.ID,
		"text":   "Reply with exactly CXPALM_GW_LIVE_OK and do not call any tools.",
	})
	if sendResp["type"] != "result" {
		t.Fatalf("chat.send failed: %+v", sendResp)
	}

	gotReply := false
	for !gotReply {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev struct {
			Type string `json:"type"`
			Data struct {
				Snapshot struct {
					Runtime struct {
						Type string `json:"type"`
					} `json:"threadRuntimeStatus"`
					Turns []struct {
						Status string `json:"status"`
						Items  []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"items"`
					} `json:"turns"`
				} `json:"snapshot"`
			} `json:"data"`
		}
		if json.Unmarshal(msg, &ev) != nil || ev.Type != "chat.state" {
			continue
		}
		if ev.Data.Snapshot.Runtime.Type == "idle" && len(ev.Data.Snapshot.Turns) == 1 && ev.Data.Snapshot.Turns[0].Status == "completed" {
			for _, it := range ev.Data.Snapshot.Turns[0].Items {
				if it.Type == "agentMessage" && strings.Contains(it.Text, "CXPALM_GW_LIVE_OK") {
					gotReply = true
					t.Logf("Received real Antigravity reply via WS: %q", strings.TrimSpace(it.Text))
				}
			}
		}
	}

	// 4. Verify rename & archive work cleanly on the real session.
	renameResp := callWS(map[string]any{"id": "live-ren-1", "method": "sessions.rename", "thread": created.ID, "text": "实机验证 Antigravity"})
	if renameResp["type"] != "result" {
		t.Fatalf("rename failed: %+v", renameResp)
	}
	archResp := callWS(map[string]any{"id": "live-arch-1", "method": "sessions.archive", "thread": created.ID})
	if archResp["type"] != "result" {
		t.Fatalf("archive failed: %+v", archResp)
	}
}
