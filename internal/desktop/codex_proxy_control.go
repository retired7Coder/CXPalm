package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

func (p *codexProxy) controlRequest(ctx context.Context, peer *proxyPeer, frame Frame) (json.RawMessage, error) {
	version, known := methods[frame.Method]
	if !known || version != frame.Version || frame.Method == "initialize" || frame.Method == "thread-stream-following-changed" {
		return nil, errors.New("unsupported desktop control method or version")
	}
	var params map[string]any
	if json.Unmarshal(frame.Params, &params) != nil || params["hostId"] != "local" {
		return nil, errors.New("invalid local desktop request")
	}
	id := fmtID(params["conversationId"])
	if !threadID.MatchString(id) || frame.Target != p.owner {
		return nil, errors.New("desktop owner or conversation changed")
	}
	value, _ := p.actions.LoadOrStore(id, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	// Reading the original backend cannot start or resume an execution. Its
	// loaded state is rechecked immediately before every control operation.
	if _, err := p.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false}); err != nil {
		return nil, err
	}
	p.mu.Lock()
	state := p.threads[id]
	if state == nil || state["_proxyLoaded"] != true || !peer.following[id] || state["canAcceptDirectInput"] == false {
		p.mu.Unlock()
		return nil, errors.New("open the conversation in the official desktop before controlling it")
	}
	var snapshot map[string]any
	json.Unmarshal(mustJSON(state), &snapshot)
	starting := p.starting[id]
	p.mu.Unlock()
	if proxyApprovalMethod(frame.Method) {
		return p.controlApproval(ctx, frame.Method, id, params)
	}
	request := map[string]any{"threadId": id}
	method := ""
	switch frame.Method {
	case "thread-owner-discovery":
		return mustJSON(map[string]any{"ownerClientId": p.owner}), nil
	case "thread-follower-start-turn":
		if starting || object(snapshot["threadRuntimeStatus"])["type"] == "active" {
			return nil, errors.New("thread is already active; refresh before sending")
		}
		incoming := object(object(params["turnStart"])["request"])
		if incoming["threadId"] != id {
			return nil, errors.New("turn belongs to another conversation")
		}
		for _, key := range []string{"input", "clientUserMessageId", "collaborationMode"} {
			if value, exists := incoming[key]; exists {
				request[key] = value
			}
		}
		if input, ok := request["input"].([]any); !ok || len(input) == 0 {
			return nil, errors.New("turn input is required")
		}
		method = "turn/start"
	case "thread-follower-steer-turn", "thread-follower-interrupt-turn":
		turn := activeTurn(snapshot)
		if turn == "" || params["expectedTurnId"] != turn {
			return nil, errors.New("the active turn changed; refresh before retrying")
		}
		if frame.Method == "thread-follower-steer-turn" {
			method = "turn/steer"
			request["expectedTurnId"], request["input"] = turn, params["input"]
			request["clientUserMessageId"] = params["clientUserMessageId"]
		} else {
			method, request["turnId"] = "turn/interrupt", turn
		}
	case "thread-follower-update-thread-settings":
		condition := object(params["condition"])
		if !equalJSON(condition["ifModelEquals"], snapshot["latestModel"]) || !equalJSON(condition["ifEffortEquals"], snapshot["latestReasoningEffort"]) {
			return nil, errors.New("thread settings changed; refresh before retrying")
		}
		for key, value := range object(params["threadSettings"]) {
			switch key {
			case "model", "effort", "collaborationMode", "permissions", "approvalPolicy", "approvalsReviewer", "sandboxPolicy", "serviceTier":
				request[key] = value
			default:
				return nil, errors.New("unsupported thread setting")
			}
		}
		method = "thread/settings/update"
	case "thread-follower-compact-thread":
		if starting || object(snapshot["threadRuntimeStatus"])["type"] == "active" {
			return nil, errors.New("wait for the active turn before compacting")
		}
		method = "thread/compact/start"
	case "thread-follower-load-complete-history":
		return nil, errors.New("use the gateway's paginated history reader for older turns")
	case "thread-follower-mark-read":
		revision, ok := params["expectedRevision"].(string)
		if !ok || revision == "" || snapshot["_proxyReadRevision"] != revision {
			return nil, errors.New("read state changed; refresh before marking read")
		}
		method = "thread/readState/update"
		request["expectedRevision"] = revision
		request["operation"] = map[string]any{"type": "read"}
	default:
		return nil, errors.New("this operation requires the official desktop")
	}
	return p.callChecked(ctx, method, request, func() error {
		latest := p.threads[id]
		if latest == nil || latest["_proxyLoaded"] != true || !peer.following[id] {
			return errors.New("desktop ownership changed before dispatch")
		}
		switch method {
		case "turn/start", "thread/compact/start":
			if object(latest["threadRuntimeStatus"])["type"] == "active" || p.starting[id] {
				return errors.New("the desktop started a turn before dispatch")
			}
		case "turn/steer", "turn/interrupt":
			if activeTurn(latest) != params["expectedTurnId"] {
				return errors.New("the active turn changed before dispatch")
			}
		case "thread/settings/update":
			condition := object(params["condition"])
			if !equalJSON(condition["ifModelEquals"], latest["latestModel"]) || !equalJSON(condition["ifEffortEquals"], latest["latestReasoningEffort"]) {
				return errors.New("desktop settings changed before dispatch")
			}
		case "thread/readState/update":
			if latest["_proxyReadRevision"] != params["expectedRevision"] {
				return errors.New("read state changed before dispatch")
			}
		}
		return nil
	})
}

func equalJSON(left, right any) bool { return string(mustJSON(left)) == string(mustJSON(right)) }

func (p *codexProxy) controlApproval(ctx context.Context, method, id string, params map[string]any) (json.RawMessage, error) {
	key := string(mustJSON(params["requestId"]))
	p.mu.Lock()
	request, exists := p.requests[key]
	if !exists || request.Params["threadId"] != id {
		p.mu.Unlock()
		return nil, errors.New("approval expired or belongs to another conversation")
	}
	choice, _ := params["decision"].(string)
	response := object(params["response"])
	switch request.Method {
	case "item/permissions/requestApproval":
		choice = "decline"
		if len(object(response["permissions"])) > 0 {
			choice = "accept"
		}
	case "mcpServer/elicitation/request":
		choice, _ = response["action"].(string)
		if choice == "accept" && object(response["_meta"])["persist"] == "session" {
			choice = "acceptForSession"
		}
	}
	var actualID any
	json.Unmarshal(request.ID, &actualID)
	raw := map[string]any{"requests": []any{map[string]any{"id": actualID, "method": request.Method, "params": request.Params}}}
	expectedMethod, expected, err := approvalAction(raw, id, fmtID(actualID), mustJSON(choice))
	if err != nil || expectedMethod != method {
		p.mu.Unlock()
		return nil, errors.New("approval decision is no longer offered")
	}
	if expectedResponse, exists := expected["response"]; exists {
		if !equalJSON(expectedResponse, params["response"]) {
			p.mu.Unlock()
			return nil, errors.New("approval scope differs from the original request")
		}
		response = object(expectedResponse)
	} else {
		response = map[string]any{"decision": expected["decision"]}
	}
	resolved := make(chan struct{})
	p.resolved[key] = resolved
	delete(p.requests, key)
	p.settled[key] = time.Now()
	p.publishLocked(id)
	p.mu.Unlock()
	if err := p.writeNative(nativeRPC{ID: request.ID, Result: mustJSON(response)}); err != nil {
		return nil, err
	}
	select {
	case <-resolved:
		return mustJSON(map[string]any{"accepted": true}), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, errors.New("desktop disconnected before confirming approval")
	}
}
