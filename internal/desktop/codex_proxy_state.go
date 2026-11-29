package desktop

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

func object(value any) map[string]any {
	result, _ := value.(map[string]any)
	return result
}

func (p *codexProxy) stateLocked(id string) map[string]any {
	state := p.threads[id]
	if state == nil {
		state = map[string]any{"id": id, "turns": []any{}, "requests": []any{}}
		p.threads[id] = state
	}
	return state
}

func proxyTurn(state map[string]any, id string) map[string]any {
	turns, _ := state["turns"].([]any)
	for _, row := range turns {
		if turn := object(row); fmtID(turn["id"]) == id || fmtID(turn["turnId"]) == id {
			return turn
		}
	}
	turn := map[string]any{"id": id, "turnId": id, "items": []any{}}
	state["turns"] = append(turns, turn)
	return turn
}

func proxyItem(turn map[string]any, id string) map[string]any {
	items, _ := turn["items"].([]any)
	for _, row := range items {
		if item := object(row); fmtID(item["id"]) == id {
			return item
		}
	}
	item := map[string]any{"id": id}
	turn["items"] = append(items, item)
	return item
}

func mergeProxyTurn(state map[string]any, incoming map[string]any) {
	id := fmtID(incoming["id"])
	if id == "" {
		return
	}
	turn := proxyTurn(state, id)
	itemsView, _ := incoming["itemsView"].(string)
	for key, value := range incoming {
		// Paginated turn metadata can omit items already received live.
		if key == "items" && (itemsView == "summary" || itemsView == "notLoaded") {
			continue
		}
		turn[key] = value
	}
	turn["turnId"] = id
	for source, target := range map[string]string{"startedAt": "turnStartedAtMs", "completedAt": "turnCompletedAtMs"} {
		if seconds, ok := incoming[source].(float64); ok {
			turn[target] = seconds * 1000
		}
	}
	turns, _ := state["turns"].([]any)
	sort.SliceStable(turns, func(i, j int) bool {
		left, right := object(turns[i]), object(turns[j])
		// App-server 0.171 turn identifiers are chronologically ordered UUIDv7s.
		return fmtID(left["id"]) < fmtID(right["id"])
	})
	if len(turns) > 20 {
		state["turns"] = turns[len(turns)-20:]
		state["historyMore"] = true
	}
}

func mergeProxySettings(state, settings map[string]any) {
	current := object(state["latestThreadSettings"])
	if current == nil {
		current = map[string]any{}
		state["latestThreadSettings"] = current
	}
	for _, key := range []string{"model", "effort", "approvalPolicy", "approvalsReviewer", "sandboxPolicy", "permissions", "activePermissionProfile", "serviceTier", "collaborationMode"} {
		if value, exists := settings[key]; exists {
			current[key] = value
		}
	}
	if value, exists := settings["model"]; exists {
		state["latestModel"] = value
	}
	if value, exists := settings["effort"]; exists {
		state["latestReasoningEffort"] = value
	}
	if value, exists := settings["reasoningEffort"]; exists {
		state["latestReasoningEffort"] = value
		current["effort"] = value
	}
	if value, exists := settings["sandbox"]; exists {
		current["sandboxPolicy"] = value
	}
	if value, exists := settings["collaborationMode"]; exists {
		state["latestCollaborationMode"] = value
	}
}

func mergeProxyReadState(state, readState map[string]any) {
	if revision, ok := readState["revision"].(string); ok && revision != "" {
		state["_proxyReadRevision"] = revision
		state["hasUnreadTurn"] = readState["firstUnread"] != nil
	}
}

func (p *codexProxy) observeResponseLocked(request, response nativeRPC) {
	id := fmtID(request.Params["threadId"])
	if request.Method == "turn/start" {
		delete(p.starting, id)
	}
	if len(response.Error) > 0 && string(response.Error) != "null" {
		return
	}
	var result map[string]any
	if json.Unmarshal(response.Result, &result) != nil {
		return
	}
	if request.Method == "initialize" {
		codexHome, homeOK := result["codexHome"].(string)
		platform, platformOK := result["platformOs"].(string)
		p.ready = homeOK && codexHome != "" && platformOK && (platform == "windows" || platform == "linux" || platform == "macos")
		return
	}
	if thread := object(result["thread"]); thread != nil {
		id = fmtID(thread["id"])
		if !threadID.MatchString(id) {
			return
		}
		state := p.stateLocked(id)
		for _, key := range []string{"cwd", "name", "historyMode", "canAcceptDirectInput"} {
			state[key] = thread[key]
		}
		state["threadRuntimeStatus"] = thread["status"]
		status := object(thread["status"])["type"]
		state["_proxyLoaded"] = status == "idle" || status == "active"
		mergeProxySettings(state, thread)
		mergeProxySettings(state, result)
		for _, row := range orderedTurns(thread) {
			mergeProxyTurn(state, object(row))
		}
	}
	if id == "" {
		return
	}
	state := p.stateLocked(id)
	mergeProxyReadState(state, object(result["readState"]))
	switch request.Method {
	case "turn/start":
		if turn := object(result["turn"]); turn != nil {
			mergeProxyTurn(state, turn)
			state["threadRuntimeStatus"] = map[string]any{"type": "active", "activeFlags": []any{}}
		}
		mergeProxySettings(state, request.Params)
	case "thread/settings/update":
		mergeProxySettings(state, request.Params)
	case "thread/turns/list":
		rows, _ := result["data"].([]any)
		for index := len(rows) - 1; index >= 0; index-- {
			mergeProxyTurn(state, object(rows[index]))
		}
		if result["nextCursor"] != nil {
			state["historyMore"] = true
		}
	case "thread/items/list":
		rows, _ := result["data"].([]any)
		if request.Params["sortDirection"] == "desc" {
			for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
		items := make([]any, 0, len(rows))
		for _, row := range rows {
			entry := object(row)
			if item := object(entry["item"]); item != nil {
				items = append(items, item)
			}
		}
		proxyTurn(state, fmtID(request.Params["turnId"]))["items"] = items
		if result["nextCursor"] != nil {
			state["historyMore"] = true
		}
	}
	p.publishLocked(id)
}

func (p *codexProxy) observeEventLocked(message nativeRPC) {
	params := message.Params
	if message.Method == "account/updated" {
		for id, state := range p.threads {
			state["_proxyLoaded"] = false
			p.publishLocked(id)
		}
		p.requests = map[string]nativeRPC{}
		return
	}
	id := fmtID(params["threadId"])
	if thread := object(params["thread"]); thread != nil {
		p.observeResponseLocked(nativeRPC{Method: "thread/read"}, nativeRPC{Result: mustJSON(map[string]any{"thread": thread})})
		return
	}
	if id == "" {
		return
	}
	state := p.stateLocked(id)
	if len(message.ID) > 0 {
		switch message.Method {
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "mcpServer/elicitation/request", "item/tool/requestUserInput":
			delete(p.settled, string(message.ID))
			p.requests[string(message.ID)] = message
			p.publishLocked(id)
		}
		return
	}
	switch message.Method {
	case "thread/status/changed":
		state["threadRuntimeStatus"] = params["status"]
		status := object(params["status"])["type"]
		state["_proxyLoaded"] = status == "idle" || status == "active"
	case "thread/settings/updated":
		mergeProxySettings(state, object(params["threadSettings"]))
	case "turn/started", "turn/completed":
		mergeProxyTurn(state, object(params["turn"]))
		if message.Method == "turn/started" {
			state["threadRuntimeStatus"] = map[string]any{"type": "active", "activeFlags": []any{}}
		}
	case "item/started", "item/completed":
		item := object(params["item"])
		if item != nil {
			target := proxyItem(proxyTurn(state, fmtID(params["turnId"])), fmtID(item["id"]))
			for key, value := range item {
				target[key] = value
			}
		}
	case "item/agentMessage/delta", "item/commandExecution/outputDelta", "item/reasoning/summaryTextDelta":
		item := proxyItem(proxyTurn(state, fmtID(params["turnId"])), fmtID(params["itemId"]))
		delta, _ := params["delta"].(string)
		switch message.Method {
		case "item/agentMessage/delta":
			text, _ := item["text"].(string)
			item["type"], item["text"] = "agentMessage", text+delta
		case "item/commandExecution/outputDelta":
			text, _ := item["aggregatedOutput"].(string)
			item["type"], item["aggregatedOutput"] = "commandExecution", text+delta
		case "item/reasoning/summaryTextDelta":
			index, _ := params["summaryIndex"].(float64)
			if index < 0 || index > 256 {
				return
			}
			parts, _ := item["summary"].([]any)
			for len(parts) <= int(index) {
				parts = append(parts, "")
			}
			text, _ := parts[int(index)].(string)
			parts[int(index)] = text + delta
			item["type"], item["summary"] = "reasoning", parts
		}
	case "thread/tokenUsage/updated":
		state["latestTokenUsageInfo"] = params["tokenUsage"]
	case "thread/readState/changed":
		mergeProxyReadState(state, object(params["readState"]))
	case "serverRequest/resolved":
		key := string(mustJSON(params["requestId"]))
		delete(p.requests, key)
		p.settled[key] = time.Now()
		if resolved := p.resolved[key]; resolved != nil {
			close(resolved)
			delete(p.resolved, key)
		}
	default:
		// Raw reasoning deltas are deliberately never added to phone state.
		return
	}
	p.publishLocked(id)
}

func (p *codexProxy) publishLocked(id string) {
	state := p.threads[id]
	if state == nil {
		return
	}
	if state["_proxyLoaded"] != true {
		frame := Frame{Type: "broadcast", Source: p.owner, Method: "thread-owner-unavailable", Version: 1, Params: mustJSON(map[string]any{"hostId": "local", "conversationId": id})}
		for peer := range p.peers {
			if peer.following[id] {
				peer.queue(id, frame)
			}
		}
		return
	}
	requests := []any{}
	for _, request := range p.requests {
		if fmtID(request.Params["threadId"]) != id {
			continue
		}
		var requestID any
		json.Unmarshal(request.ID, &requestID)
		requests = append(requests, map[string]any{"id": requestID, "method": request.Method, "params": request.Params})
	}
	state["requests"] = requests
	followers := []*proxyPeer{}
	for peer := range p.peers {
		if peer.following[id] {
			followers = append(followers, peer)
		}
	}
	if len(followers) == 0 {
		return
	}
	frame := Frame{Type: "broadcast", Source: p.owner, Method: "thread-stream-state-changed", Version: 13,
		Params: mustJSON(map[string]any{"hostId": "local", "conversationId": id, "change": map[string]any{"type": "snapshot", "revision": p.serial.Add(1), "conversationState": state}})}
	for _, peer := range followers {
		peer.queue(id, frame)
	}
	for key, settledAt := range p.settled {
		if time.Since(settledAt) > 10*time.Minute {
			delete(p.settled, key)
		}
	}
}

func (p *codexProxy) refresh(id string) {
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	if _, err := p.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false}); err != nil {
		return
	}
	p.mu.Lock()
	state := p.threads[id]
	loaded := state != nil && state["_proxyLoaded"] == true
	limit := 2
	if len(orderedTurns(state)) == 0 {
		limit = 20
	}
	p.mu.Unlock()
	if !loaded {
		return
	}
	response, err := p.call(ctx, "thread/turns/list", map[string]any{"threadId": id, "limit": limit, "itemsView": "summary", "sortDirection": "desc"})
	if err != nil {
		return
	}
	var result struct {
		Data []map[string]any `json:"data"`
	}
	if json.Unmarshal(response, &result) != nil {
		return
	}
	for _, turn := range result.Data {
		if _, err := p.call(ctx, "thread/items/list", map[string]any{"threadId": id, "turnId": turn["id"], "limit": 100, "sortDirection": "desc"}); err != nil {
			return
		}
	}
}

func proxyApprovalMethod(method string) bool {
	return strings.Contains(method, "approval") || method == "thread-follower-submit-mcp-server-elicitation-response"
}
