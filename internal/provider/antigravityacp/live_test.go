package antigravityacp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cxpalm/internal/attachments"
	"cxpalm/internal/config"
	"cxpalm/internal/desktop"
	"cxpalm/internal/store"
)

// Opt-in live verification against the real local `agy acp` binary.
// Run with: CXPALM_LIVE_ANTIGRAVITY=1 go test -v -run TestLiveRealAntigravityACP ./internal/provider/antigravityacp
func TestLiveRealAntigravityACP(t *testing.T) {
	if os.Getenv("CXPALM_LIVE_ANTIGRAVITY") != "1" {
		t.Skip("set CXPALM_LIVE_ANTIGRAVITY=1 to run real agy acp verification")
	}
	root := t.TempDir()
	ws := filepath.Join(root, "live-ws")
	if err := os.MkdirAll(ws, 0700); err != nil {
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
		AntigravityBin:        os.Getenv("CXPALM_LIVE_AGY_BIN"),
		AntigravityWorkspaces: []string{ws},
	}
	uploads := &attachments.Manager{Root: filepath.Join(cfg.DataDir, "uploads")}
	b := NewBackend(cfg, db, uploads, nil)
	defer b.Close()

	info := b.Info(context.Background())
	if !info.Available {
		t.Fatalf("real agy CLI unavailable: %s", info.Reason)
	}

	page, err := b.Browse(context.Background(), "", false, "", 20, 0)
	if err != nil || len(page.Projects) == 0 {
		t.Fatalf("expected allowlisted project, got %+v err=%v", page, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	created, err := b.CreateChat(ctx, page.Projects[0].ID, desktop.Options{})
	if err != nil {
		t.Fatalf("CreateChat failed: %v", err)
	}
	t.Logf("CreateChat result: %+v", created)
	if ready, _ := created["desktopReady"].(bool); !ready {
		t.Fatalf("real agy acp did not become ready: %+v", created)
	}
	sessionID := created["id"].(string)

	cat, err := b.Catalog(ctx, ws)
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	t.Logf("Observed real ACP catalog models=%d skills=%d", len(cat.Models), len(cat.Skills))
	for _, m := range cat.Models {
		t.Logf("  model=%s name=%q efforts=%v", m.ID, m.Name, m.Efforts)
	}

	states, stopSub, err := b.Subscribe(ctx, sessionID)
	if err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	defer stopSub()

	if _, err := b.ControlActionFiles(ctx, sessionID, "live-send-1", "chat.send", "Reply with exactly CXPALM_ACP_OK and do not call any tools.", "", nil, desktop.Options{}, nil, nil); err != nil {
		t.Fatalf("chat.send failed: %v", err)
	}

	deadline := time.After(55 * time.Second)
	var finalState desktop.State
	done := false
	for !done {
		select {
		case st := <-states:
			var doc struct {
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
			}
			if json.Unmarshal(st.Snapshot, &doc) == nil && doc.Runtime.Type == "idle" && len(doc.Turns) > 0 && doc.Turns[0].Status != "inProgress" {
				finalState = st
				done = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for real agy acp turn completion")
		}
	}

	projected := b.PhoneState(finalState)
	if !strings.Contains(string(projected.Snapshot), "CXPALM_ACP_OK") {
		t.Fatalf("expected CXPALM_ACP_OK in real ACP reply, got snapshot: %s", string(projected.Snapshot))
	}
	t.Logf("Real agy acp turn completed and persisted cleanly (readToken=%s)", projected.ReadToken)

	// Verify persisted history survives backend reload.
	b2 := NewBackend(cfg, db, uploads, nil)
	defer b2.Close()
	hist, err := b2.HistoryPageLean(ctx, sessionID, "latest", 0, 10)
	if err != nil || hist.Total != 1 {
		t.Fatalf("persisted history check failed: %+v err=%v", hist, err)
	}
}
