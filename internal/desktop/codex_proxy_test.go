package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

const proxyThreadID = "019abcde-0000-0000-0000-000000000000"

func TestProxyPreservesOtherCLIEntryPoints(t *testing.T) {
	for _, row := range []struct {
		args  []string
		adapt bool
	}{
		{[]string{"-c", "features.code_mode_host=true", "app-server", "--analytics-default-enabled"}, true},
		{[]string{"app-server", "--listen", "stdio://"}, true},
		{[]string{"exec", "app-server"}, false},
		{[]string{"app-server", "generate-json-schema", "--out", "schemas"}, false},
		{[]string{"app-server", "--listen", "ws://127.0.0.1:4500"}, false},
		{[]string{"app-server", "--print-startup-config"}, false},
		{[]string{"exec-server", "--concurrent-requests", "32"}, false},
	} {
		if proxyAppServerArguments(row.args) != row.adapt {
			t.Fatalf("wrong CLI routing for %v", row.args)
		}
	}
}

func TestCodexVersionCompatibility(t *testing.T) {
	for _, row := range []struct {
		desktop, cli, transport string
		rejected                bool
	}{
		{"26.1111.2228.0", "codex-cli 0.165.0", "legacy-ipc", false},
		{"26.1117.3838.0", "codex-cli 0.171.0-alpha.13.2", "app-server-proxy", false},
		{"26.1120.6357.0", "codex-cli 0.171.0-alpha.13.2", "app-server-proxy", false},
		{"26.1120.6357.0", "codex-cli 0.172.0", "app-server-proxy", true},
		{"26.1120.6357.0", "unknown", "app-server-proxy", true},
	} {
		result, err := codexCompatibility(row.desktop, row.cli)
		if (err != nil) != row.rejected || result.Transport != row.transport {
			t.Fatalf("%s / %s: %+v, %v", row.desktop, row.cli, result, err)
		}
	}
}

func testCodexProxy(t *testing.T) (*codexProxy, net.Conn) {
	t.Helper()
	native, proxy := net.Pipe()
	p := newCodexProxy(context.Background(), proxy, io.Discard, CodexCompatibility{Transport: "app-server-proxy"})
	p.ready = true
	t.Cleanup(func() { p.cancel(); native.Close(); proxy.Close() })
	go p.relayNative(proxy)
	return p, native
}

func TestProxyUsesOriginalBackendAndHidesOnlyOwnResponses(t *testing.T) {
	p, native := testCodexProxy(t)
	go func() {
		var request nativeRPC
		json.NewDecoder(native).Decode(&request)
		if request.Method != "thread/read" {
			return
		}
		json.NewEncoder(native).Encode(nativeRPC{ID: request.ID, Result: mustJSON(map[string]any{"thread": map[string]any{"id": proxyThreadID, "status": map[string]any{"type": "idle"}, "turns": []any{}}})})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.call(ctx, "thread/read", map[string]any{"threadId": proxyThreadID}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	loaded := p.threads[proxyThreadID]["_proxyLoaded"]
	p.mu.Unlock()
	if loaded != true {
		t.Fatal("original backend state was not observed")
	}

	var passthrough bytes.Buffer
	p.output = &passthrough
	line := `{"id":42,"result":{"desktop":"unchanged"}}`
	if err := p.writeDesktop([]byte(line)); err != nil {
		t.Fatal(err)
	}
	if passthrough.String() != line+"\n" {
		t.Fatal("desktop response changed")
	}
}

func TestProxyRefreshUnderstandsPaginatedItemEnvelopes(t *testing.T) {
	p, _ := testCodexProxy(t)
	p.mu.Lock()
	state := p.stateLocked(proxyThreadID)
	state["_proxyLoaded"] = true
	p.observeResponseLocked(nativeRPC{Method: "thread/items/list", Params: map[string]any{"threadId": proxyThreadID, "turnId": "turn", "sortDirection": "desc"}}, nativeRPC{Result: mustJSON(map[string]any{"data": []any{
		map[string]any{"turnId": "turn", "item": map[string]any{"id": "answer", "type": "agentMessage", "text": "done"}},
		map[string]any{"turnId": "turn", "item": map[string]any{"id": "question", "type": "userMessage", "content": []any{map[string]any{"type": "text", "text": "hello"}}}},
	}})})
	items := orderedItems(proxyTurn(state, "turn")["items"])
	p.mu.Unlock()
	if len(items) != 2 || object(items[0])["id"] != "question" || object(items[1])["text"] != "done" {
		t.Fatalf("wrong native history: %v", items)
	}
}

func TestProxyKeepsLiveItemsWhenCompletedTurnItemsAreNotLoaded(t *testing.T) {
	for _, view := range []string{"summary", "notLoaded"} {
		t.Run(view, func(t *testing.T) {
			p, _ := testCodexProxy(t)
			p.mu.Lock()
			defer p.mu.Unlock()
			p.observeEventLocked(nativeRPC{Method: "item/completed", Params: map[string]any{
				"threadId": proxyThreadID, "turnId": "turn",
				"item": map[string]any{"id": "answer", "type": "agentMessage", "text": "received live reply"},
			}})
			p.observeEventLocked(nativeRPC{Method: "turn/completed", Params: map[string]any{
				"threadId": proxyThreadID,
				"turn":     map[string]any{"id": "turn", "status": "completed", "items": []any{}, "itemsView": view},
			}})
			turn := proxyTurn(p.threads[proxyThreadID], "turn")
			items := orderedItems(turn["items"])
			if turn["status"] != "completed" || len(items) != 1 || object(items[0])["text"] != "received live reply" {
				t.Fatalf("completion discarded live reply: %v", turn)
			}
			mergeProxyTurn(p.threads[proxyThreadID], map[string]any{"id": "turn", "items": []any{}, "itemsView": "full"})
			if len(orderedItems(turn["items"])) != 0 {
				t.Fatal("complete item list was not applied")
			}
		})
	}
}

func TestProxyDoesNotPublishPrivateReasoningAndCoalescesPerThread(t *testing.T) {
	p, _ := testCodexProxy(t)
	peer := &proxyPeer{following: map[string]bool{proxyThreadID: true, "second": true}, latest: map[string]Frame{}, events: make(chan struct{}, 1)}
	p.mu.Lock()
	p.peers[peer] = true
	p.stateLocked(proxyThreadID)["_proxyLoaded"] = true
	p.observeEventLocked(nativeRPC{Method: "item/reasoning/textDelta", Params: map[string]any{"threadId": proxyThreadID, "turnId": "t", "itemId": "reason", "delta": "private"}})
	p.observeEventLocked(nativeRPC{Method: "item/reasoning/summaryTextDelta", Params: map[string]any{"threadId": proxyThreadID, "turnId": "t", "itemId": "reason", "summaryIndex": float64(0), "delta": "public summary"}})
	p.stateLocked("second")["_proxyLoaded"] = true
	p.publishLocked("second")
	p.mu.Unlock()
	peer.eventMu.Lock()
	defer peer.eventMu.Unlock()
	if len(peer.latest) != 2 {
		t.Fatal("one chat overwrote another chat's snapshot")
	}
	text := string(peer.latest[proxyThreadID].Params)
	if strings.Contains(text, "private") || !strings.Contains(text, "public summary") {
		t.Fatal("reasoning visibility changed")
	}
}

func TestProxyApprovalAcknowledgementAndDuplicateDesktopDecision(t *testing.T) {
	p, native := testCodexProxy(t)
	request := nativeRPC{ID: json.RawMessage(`17`), Method: "item/commandExecution/requestApproval", Params: map[string]any{"threadId": proxyThreadID, "turnId": "turn", "availableDecisions": []any{"accept", "decline"}}}
	p.mu.Lock()
	p.stateLocked(proxyThreadID)["_proxyLoaded"] = true
	p.observeEventLocked(request)
	p.mu.Unlock()
	go func() {
		var response nativeRPC
		json.NewDecoder(native).Decode(&response)
		if string(response.ID) != "17" || string(response.Result) != `{"decision":"accept"}` {
			return
		}
		json.NewEncoder(native).Encode(nativeRPC{Method: "serverRequest/resolved", Params: map[string]any{"threadId": proxyThreadID, "requestId": 17}})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.controlApproval(ctx, "thread-follower-command-approval-decision", proxyThreadID, map[string]any{"requestId": 17, "decision": "accept"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.controlApproval(ctx, "thread-follower-command-approval-decision", proxyThreadID, map[string]any{"requestId": 17, "decision": "accept"}); err == nil {
		t.Fatal("duplicate phone approval succeeded")
	}
	if err := p.relayDesktop(strings.NewReader("{\"id\":17,\"result\":{\"decision\":\"decline\"}}\n")); err != nil {
		t.Fatal(err)
	}
}

func TestProxyRejectsExpandedPermissionGrant(t *testing.T) {
	p, _ := testCodexProxy(t)
	p.mu.Lock()
	p.observeEventLocked(nativeRPC{ID: json.RawMessage(`"permission"`), Method: "item/permissions/requestApproval", Params: map[string]any{"threadId": proxyThreadID, "permissions": map[string]any{"network": map[string]any{"enabled": true}}}})
	p.mu.Unlock()
	_, err := p.controlApproval(context.Background(), "thread-follower-permissions-request-approval-response", proxyThreadID, map[string]any{
		"requestId": "permission", "response": map[string]any{"scope": "session", "permissions": map[string]any{"network": map[string]any{"enabled": true}}},
	})
	if err == nil {
		t.Fatal("phone widened a turn-only permission request")
	}
}

func TestProxyRequiresVerifiedLoadedStatus(t *testing.T) {
	p, _ := testCodexProxy(t)
	p.mu.Lock()
	p.observeResponseLocked(nativeRPC{Method: "thread/read", Params: map[string]any{"threadId": proxyThreadID}}, nativeRPC{Result: mustJSON(map[string]any{"thread": map[string]any{"id": proxyThreadID, "turns": []any{}}})})
	loaded := p.threads[proxyThreadID]["_proxyLoaded"]
	p.mu.Unlock()
	if loaded != false {
		t.Fatal("a missing runtime status established control authority")
	}
}

func TestProxyDoesNotTurnAQueuedSendIntoGuidance(t *testing.T) {
	p, _ := testCodexProxy(t)
	p.inputMu.Lock()
	result := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		_, err := p.call(ctx, "turn/start", map[string]any{"threadId": proxyThreadID, "input": []any{}})
		result <- err
	}()
	p.mu.Lock()
	p.starting[proxyThreadID] = true // The desktop queued its own start first.
	p.mu.Unlock()
	p.inputMu.Unlock()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "already being started") {
			t.Fatalf("a queued send was dispatched into another turn: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("stale send reached the original backend")
	}
}

func TestProxyReadReceiptsUseNativeRevisions(t *testing.T) {
	p, _ := testCodexProxy(t)
	p.mu.Lock()
	state := p.stateLocked(proxyThreadID)
	state["_proxyLoaded"] = true
	p.observeResponseLocked(nativeRPC{Method: "thread/read", Params: map[string]any{"threadId": proxyThreadID}}, nativeRPC{Result: mustJSON(map[string]any{"readState": map[string]any{"revision": "before", "firstUnread": map[string]any{"turnId": "turn"}}})})
	if state["hasUnreadTurn"] != true || state["_proxyReadRevision"] != "before" {
		t.Fatal("native unread state was lost")
	}
	p.observeResponseLocked(nativeRPC{Method: "thread/readState/update", Params: map[string]any{"threadId": proxyThreadID}}, nativeRPC{Result: mustJSON(map[string]any{"readState": map[string]any{"revision": "after", "firstUnread": nil}})})
	if state["hasUnreadTurn"] != false || state["_proxyReadRevision"] != "after" {
		t.Fatal("native read acknowledgement was not applied")
	}
	p.mu.Unlock()
}
