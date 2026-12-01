package antigravityacp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"cxpalm/internal/attachments"
	"cxpalm/internal/config"
	"cxpalm/internal/desktop"
	"cxpalm/internal/provider"
	"cxpalm/internal/store"
)

type projectSource func() map[string]desktop.Project

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type pendingPermission struct {
	RequestID  string
	RPCID      json.RawMessage
	SessionID  string
	ToolCallID string
	Title      string
	Kind       string
	Command    string
	Reason     string
	Options    []permissionOption
	Decisions  map[string]string // cxpalm decision ("accept"|"decline"|"cancel") -> ACP optionId
}

type acpConfigOption struct {
	ID           string
	Name         string
	Category     string
	CurrentValue string
	Values       []acpConfigValue
}

type acpConfigValue struct {
	Value string
	Name  string
}

type liveSession struct {
	mu          sync.Mutex
	record      store.AntigravitySession
	client      *ACPClient
	connected   bool
	sequence    uint64
	lastSyncMS  int64
	lastErr     string
	turns       []map[string]any
	activeTurn  string
	requests    map[string]*pendingPermission
	requestList []string
	configOpts  []acpConfigOption
	turnSeq     int
	itemSeq     int
	turnRunning bool
}

type Backend struct {
	cfg           config.Config
	store         *store.Store
	uploads       *attachments.Manager
	knownProjects projectSource
	scopeFn       func() (string, error)
	launcher      Launcher

	mu       sync.Mutex
	sessions map[string]*liveSession
	watchers map[string]map[chan desktop.State]bool
	actions  map[string]*sync.Mutex

	changeMu sync.Mutex
	changes  chan struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

func NewBackend(cfg config.Config, db *store.Store, uploads *attachments.Manager, knownProjects projectSource) *Backend {
	ctx, cancel := context.WithCancel(context.Background())
	return &Backend{
		cfg:           cfg,
		store:         db,
		uploads:       uploads,
		knownProjects: knownProjects,
		launcher:      defaultLauncher,
		sessions:      map[string]*liveSession{},
		watchers:      map[string]map[chan desktop.State]bool{},
		actions:       map[string]*sync.Mutex{},
		changes:       make(chan struct{}),
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
	}
}

// SetLauncher overrides the ACP process launcher for deterministic tests.
func (b *Backend) SetLauncher(l Launcher) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l != nil {
		b.launcher = l
	}
}

// SetNotificationScopeFn aligns Antigravity notification scope with the gateway notification journal.
func (b *Backend) SetNotificationScopeFn(fn func() (string, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scopeFn = fn
}

func (b *Backend) ID() string { return provider.AntigravityID }

func (b *Backend) OwnsSession(threadID string) bool {
	return provider.IsAntigravitySessionID(threadID)
}

func (b *Backend) Done() <-chan struct{} { return b.done }

func (b *Backend) Close() {
	b.closeOnce.Do(func() {
		b.cancel()
		b.mu.Lock()
		list := make([]*liveSession, 0, len(b.sessions))
		for _, ls := range b.sessions {
			list = append(list, ls)
		}
		b.mu.Unlock()
		for _, ls := range list {
			ls.mu.Lock()
			client := ls.client
			ls.client = nil
			ls.connected = false
			ls.mu.Unlock()
			if client != nil {
				_ = client.Close()
			}
		}
		close(b.done)
	})
}

func (b *Backend) StartSessionSync() {}

func (b *Backend) ReadChanges() <-chan struct{} {
	b.changeMu.Lock()
	defer b.changeMu.Unlock()
	return b.changes
}

func (b *Backend) signalChange() {
	b.changeMu.Lock()
	close(b.changes)
	b.changes = make(chan struct{})
	b.changeMu.Unlock()
}

func (b *Backend) resolveBinary() (string, error) {
	if b.cfg.AntigravityEnabled != nil && !*b.cfg.AntigravityEnabled {
		return "", errors.New("Antigravity 已在配置中禁用")
	}
	if b.cfg.AntigravityBin != "" {
		if _, err := os.Stat(b.cfg.AntigravityBin); err != nil {
			return "", fmt.Errorf("配置的 antigravityBin 不可用: %w", err)
		}
		return b.cfg.AntigravityBin, nil
	}
	path, err := exec.LookPath("agy")
	if err == nil {
		return path, nil
	}
	for _, candidate := range defaultBinaryCandidates() {
		if candidate == "" {
			continue
		}
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("未在本机 PATH 或默认目录找到 `agy` CLI；请先安装 Antigravity CLI 或在配置中指定 antigravityBin")
}

func defaultBinaryCandidates() []string {
	if runtime.GOOS == "windows" {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData != "" {
			return []string{filepath.Join(localAppData, "agy", "bin", "agy.exe")}
		}
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{filepath.Join(home, ".local", "bin", "agy")}
}

func (b *Backend) Info(context.Context) provider.Info {
	info := provider.Info{
		ID:           provider.AntigravityID,
		Name:         "Antigravity",
		Ownership:    "gateway-managed-acp",
		Capabilities: provider.AntigravityCapabilities(),
	}
	if b.cfg.AntigravityEnabled != nil && !*b.cfg.AntigravityEnabled {
		info.Available = false
		info.Reason = "Antigravity 已在配置中禁用"
		return info
	}
	if _, err := b.resolveBinary(); err != nil {
		// Allow tests with custom launcher to report available when explicitly enabled or bin configured.
		b.mu.Lock()
		customLauncher := b.launcher != nil && fmt.Sprintf("%p", b.launcher) != fmt.Sprintf("%p", defaultLauncher)
		b.mu.Unlock()
		if customLauncher {
			info.Available = true
			return info
		}
		info.Available = false
		info.Reason = err.Error()
		return info
	}
	info.Available = true
	return info
}

func (b *Backend) sessionActionMutex(id string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.actions[id]
	if m == nil {
		m = &sync.Mutex{}
		b.actions[id] = m
	}
	return m
}

func newSessionID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return provider.AntigravityPrefix + hex.EncodeToString(raw[:])
}

func (b *Backend) allowedProjects() map[string]desktop.Project {
	projects := map[string]desktop.Project{}
	if b.knownProjects != nil {
		for id, p := range b.knownProjects() {
			projects[id] = p
		}
	}
	for _, root := range b.cfg.AntigravityWorkspaces {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		clean := filepath.Clean(root)
		id := "agv-ws:" + store.Hash(strings.ToLower(filepath.ToSlash(clean)))[:12]
		name := filepath.Base(clean)
		if name == "" || name == "." || name == string(filepath.Separator) {
			name = clean
		}
		projects[id] = desktop.Project{ID: id, Name: name, Roots: []string{clean}}
	}
	return projects
}

func (b *Backend) resolveWorkspace(project string) (cwd, projectID, projectName string, err error) {
	if project == "" || project == "none" {
		base := filepath.Join(b.cfg.DataDir, "antigravity-workspaces")
		if err := os.MkdirAll(base, 0700); err != nil {
			return "", "", "", fmt.Errorf("无法创建 Antigravity 工作区目录: %w", err)
		}
		dir, err := os.MkdirTemp(base, "chat-")
		if err != nil {
			return "", "", "", err
		}
		return dir, "none", "", nil
	}
	projects := b.allowedProjects()
	if p, ok := projects[project]; ok && len(p.Roots) > 0 && filepath.IsAbs(p.Roots[0]) {
		info, statErr := os.Stat(p.Roots[0])
		if statErr != nil || !info.IsDir() {
			return "", "", "", errors.New("所选项目根目录在电脑上不存在或不可访问")
		}
		return filepath.Clean(p.Roots[0]), p.ID, p.Name, nil
	}
	return "", "", "", errors.New("项目不在允许的工作区白名单中；拒绝任意路径")
}

func (b *Backend) getOrLoadLive(id string) (*liveSession, error) {
	b.mu.Lock()
	if ls := b.sessions[id]; ls != nil {
		b.mu.Unlock()
		return ls, nil
	}
	b.mu.Unlock()

	rec, err := b.store.GetAntigravitySession(id)
	if err != nil {
		return nil, err
	}
	ls := &liveSession{
		record:   rec,
		requests: map[string]*pendingPermission{},
	}
	ls.restoreFromSnapshot(rec.Snapshot)

	b.mu.Lock()
	if existing := b.sessions[id]; existing != nil {
		b.mu.Unlock()
		return existing, nil
	}
	b.sessions[id] = ls
	b.mu.Unlock()
	return ls, nil
}

func (ls *liveSession) restoreFromSnapshot(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return
	}
	if turns, ok := doc["turns"].([]any); ok {
		for _, entry := range turns {
			if m, ok := entry.(map[string]any); ok {
				// Never carry an inProgress turn across a gateway restart as active.
				if m["status"] == "inProgress" {
					m["status"] = "interrupted"
				}
				ls.turns = append(ls.turns, m)
			}
		}
		ls.turnSeq = len(ls.turns)
	}
	if controls, ok := doc["controls"].(map[string]any); ok {
		if v, ok := controls["model"].(string); ok && v != "" && ls.record.Model == "" {
			ls.record.Model = v
		}
		if v, ok := controls["effort"].(string); ok && v != "" && ls.record.Effort == "" {
			ls.record.Effort = v
		}
		if v, ok := controls["mode"].(string); ok && v != "" && ls.record.Mode == "" {
			ls.record.Mode = v
		}
	}
}

func (ls *liveSession) buildSnapshotMapLocked() map[string]any {
	turns := make([]any, 0, len(ls.turns))
	for _, t := range ls.turns {
		turns = append(turns, cloneMap(t))
	}
	runtimeType := "idle"
	if ls.turnRunning {
		runtimeType = "active"
	}
	reqs := make([]any, 0, len(ls.requestList))
	for _, rid := range ls.requestList {
		p := ls.requests[rid]
		if p == nil {
			continue
		}
		avail := make([]string, 0, len(p.Decisions))
		for _, key := range []string{"accept", "decline", "cancel"} {
			if _, ok := p.Decisions[key]; ok {
				avail = append(avail, key)
			}
		}
		reqs = append(reqs, map[string]any{
			"id":     p.RequestID,
			"method": "acp/session/request_permission",
			"params": map[string]any{
				"sessionId":          p.SessionID,
				"toolCallId":         p.ToolCallID,
				"title":              p.Title,
				"kind":               p.Kind,
				"command":            p.Command,
				"reason":             p.Reason,
				"availableDecisions": avail,
			},
		})
	}
	controls := map[string]any{
		"model":      ls.record.Model,
		"effort":     ls.record.Effort,
		"mode":       ls.record.Mode,
		"permission": "acp",
	}
	controls["revision"] = controlsRevision(controls)

	doc := map[string]any{
		"id":                  ls.record.ID,
		"provider":            provider.AntigravityID,
		"title":               ls.record.Title,
		"cwd":                 ls.record.CWD,
		"turns":               turns,
		"threadRuntimeStatus": map[string]any{"type": runtimeType},
		"requests":            reqs,
		"controls":            controls,
		"capabilities":        provider.AntigravityCapabilities().Map(),
	}
	if len(ls.configOpts) > 0 {
		opts := make([]any, 0, len(ls.configOpts))
		for _, opt := range ls.configOpts {
			vals := make([]any, 0, len(opt.Values))
			for _, v := range opt.Values {
				vals = append(vals, map[string]any{"value": v.Value, "name": v.Name})
			}
			opts = append(opts, map[string]any{
				"id":           opt.ID,
				"name":         opt.Name,
				"category":     opt.Category,
				"currentValue": opt.CurrentValue,
				"options":      vals,
			})
		}
		doc["acpConfigOptions"] = opts
	}
	return doc
}

func controlsRevision(c map[string]any) string {
	return store.Hash(fmt.Sprintf("%v|%v|%v|%v", c["model"], c["effort"], c["mode"], c["permission"]))[:16]
}

func cloneMap(in map[string]any) map[string]any {
	raw, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func (ls *liveSession) buildStateLocked() desktop.State {
	doc := ls.buildSnapshotMapLocked()
	raw, _ := json.Marshal(doc)
	return desktop.State{
		Provider:         provider.AntigravityID,
		Capabilities:     provider.AntigravityCapabilities().Map(),
		ReadToken:        desktop.ReadTokenFromSnapshot(doc),
		NativeSyncedAtMS: ls.lastSyncMS,
		Archived:         ls.record.Archived,
		ID:               ls.record.ID,
		Owner:            "antigravity-acp",
		Connected:        ls.connected,
		Sequence:         ls.sequence,
		Snapshot:         raw,
		Error:            ls.lastErr,
	}
}

func (b *Backend) persistAndEmit(ls *liveSession, persist bool) {
	ls.mu.Lock()
	ls.sequence++
	if ls.connected {
		ls.lastSyncMS = time.Now().UnixMilli()
	}
	state := ls.buildStateLocked()
	rec := ls.record
	rec.Snapshot = state.Snapshot
	ls.mu.Unlock()

	if persist && b.store != nil {
		_ = b.store.SaveAntigravitySession(rec)
	}

	b.mu.Lock()
	watchers := b.watchers[rec.ID]
	list := make([]chan desktop.State, 0, len(watchers))
	for ch := range watchers {
		list = append(list, ch)
	}
	b.mu.Unlock()

	for _, ch := range list {
		select {
		case ch <- state:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- state:
			default:
			}
		}
	}
	b.signalChange()
}

func (b *Backend) ensureConnected(ctx context.Context, ls *liveSession) (*ACPClient, string, error) {
	ls.mu.Lock()
	if ls.client != nil && ls.connected && ls.record.ACPSessionID != "" {
		client := ls.client
		acpID := ls.record.ACPSessionID
		ls.mu.Unlock()
		select {
		case <-client.Done():
		default:
			return client, acpID, nil
		}
	}
	cwd := ls.record.CWD
	existingACPID := ls.record.ACPSessionID
	ls.mu.Unlock()

	b.mu.Lock()
	launcher := b.launcher
	b.mu.Unlock()

	bin := b.cfg.AntigravityBin
	if fmt.Sprintf("%p", launcher) == fmt.Sprintf("%p", defaultLauncher) {
		resolved, err := b.resolveBinary()
		if err != nil {
			return nil, "", err
		}
		bin = resolved
	} else if bin == "" {
		bin = "agy"
	}

	args := []string{"acp"}
	if b.cfg.AntigravitySandbox {
		args = append(args, "--sandbox")
	}
	transport, err := launcher(b.ctx, bin, args, cwd)
	if err != nil {
		return nil, "", fmt.Errorf("无法启动 Antigravity ACP 进程: %w", err)
	}

	var client *ACPClient
	client = newACPClient(
		transport,
		func(params json.RawMessage) { b.handleUpdate(ls, params) },
		func(id json.RawMessage, params json.RawMessage) { b.handlePermission(ls, client, id, params) },
		func(closeErr error) { b.handleClosed(ls, client, closeErr) },
	)

	initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = client.Initialize(initCtx, config.Version)
	cancel()
	if err != nil {
		_ = client.Close()
		return nil, "", err
	}

	var acpSessionID string
	var cfgOpts []acpConfigOption
	if existingACPID != "" {
		loadCtx, cancelLoad := context.WithTimeout(ctx, 15*time.Second)
		res, loadErr := client.Call(loadCtx, "session/resume", map[string]any{
			"sessionId":  existingACPID,
			"cwd":        cwd,
			"mcpServers": []any{},
		})
		cancelLoad()
		if loadErr == nil {
			acpSessionID = existingACPID
			cfgOpts = parseConfigOptions(res)
		}
	}
	if acpSessionID == "" {
		newCtx, cancelNew := context.WithTimeout(ctx, 15*time.Second)
		res, newErr := client.Call(newCtx, "session/new", map[string]any{
			"cwd":        cwd,
			"mcpServers": []any{},
		})
		cancelNew()
		if newErr != nil {
			_ = client.Close()
			return nil, "", newErr
		}
		var created struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(res, &created) != nil || created.SessionID == "" {
			_ = client.Close()
			return nil, "", errors.New("Antigravity ACP 未返回有效 sessionId")
		}
		acpSessionID = created.SessionID
		cfgOpts = parseConfigOptions(res)
	}

	ls.mu.Lock()
	ls.client = client
	ls.connected = true
	ls.lastErr = ""
	ls.record.ACPSessionID = acpSessionID
	if len(cfgOpts) > 0 {
		ls.configOpts = cfgOpts
		ls.syncControlsFromConfigLocked()
	}
	ls.mu.Unlock()

	b.persistAndEmit(ls, true)
	return client, acpSessionID, nil
}

func parseConfigOptions(raw json.RawMessage) []acpConfigOption {
	var envelope struct {
		ConfigOptions []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Category     string `json:"category"`
			CurrentValue string `json:"currentValue"`
			Options      []struct {
				Value string `json:"value"`
				Name  string `json:"name"`
			} `json:"options"`
		} `json:"configOptions"`
		Models *struct {
			CurrentModelID  string `json:"currentModelId"`
			AvailableModels []struct {
				ModelID string `json:"modelId"`
				Name    string `json:"name"`
			} `json:"availableModels"`
		} `json:"models"`
		Modes *struct {
			CurrentModeID  string `json:"currentModeId"`
			AvailableModes []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"availableModes"`
		} `json:"modes"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return nil
	}
	out := []acpConfigOption{}
	seen := map[string]bool{}
	for _, opt := range envelope.ConfigOptions {
		if opt.ID == "" {
			continue
		}
		seen[opt.ID] = true
		item := acpConfigOption{
			ID:           opt.ID,
			Name:         opt.Name,
			Category:     opt.Category,
			CurrentValue: opt.CurrentValue,
		}
		for _, v := range opt.Options {
			if v.Value != "" {
				name := v.Name
				if name == "" {
					name = v.Value
				}
				item.Values = append(item.Values, acpConfigValue{Value: v.Value, Name: name})
			}
		}
		out = append(out, item)
	}
	if envelope.Models != nil && !seen["model"] {
		item := acpConfigOption{ID: "model", Name: "Model", Category: "model", CurrentValue: envelope.Models.CurrentModelID}
		for _, m := range envelope.Models.AvailableModels {
			if m.ModelID != "" {
				name := m.Name
				if name == "" {
					name = m.ModelID
				}
				item.Values = append(item.Values, acpConfigValue{Value: m.ModelID, Name: name})
			}
		}
		out = append(out, item)
	}
	if envelope.Modes != nil && !seen["mode"] {
		item := acpConfigOption{ID: "mode", Name: "Mode", Category: "mode", CurrentValue: envelope.Modes.CurrentModeID}
		for _, m := range envelope.Modes.AvailableModes {
			if m.ID != "" {
				name := m.Name
				if name == "" {
					name = m.ID
				}
				item.Values = append(item.Values, acpConfigValue{Value: m.ID, Name: name})
			}
		}
		out = append(out, item)
	}
	return out
}

func (ls *liveSession) syncControlsFromConfigLocked() {
	for _, opt := range ls.configOpts {
		cat := strings.ToLower(opt.Category)
		id := strings.ToLower(opt.ID)
		switch {
		case cat == "model" || id == "model":
			if opt.CurrentValue != "" {
				ls.record.Model = opt.CurrentValue
			}
		case cat == "thought_level" || strings.Contains(id, "thought") || strings.Contains(id, "effort") || strings.Contains(id, "thinking"):
			if opt.CurrentValue != "" {
				ls.record.Effort = opt.CurrentValue
			}
		case cat == "mode" || id == "mode":
			if opt.CurrentValue != "" {
				ls.record.Mode = opt.CurrentValue
			}
		}
	}
}

func (b *Backend) handleClosed(ls *liveSession, client *ACPClient, closeErr error) {
	ls.mu.Lock()
	if ls.client != client {
		ls.mu.Unlock()
		return
	}
	ls.client = nil
	ls.connected = false
	if closeErr != nil {
		ls.lastErr = closeErr.Error()
	}
	if ls.turnRunning {
		ls.turnRunning = false
		if turn := ls.currentTurnLocked(); turn != nil && turn["status"] == "inProgress" {
			turn["status"] = "interrupted"
			nowMS := time.Now().UnixMilli()
			turn["completedAtMs"] = nowMS
			if start, ok := turn["startedAtMs"].(int64); ok && start > 0 && nowMS >= start {
				turn["durationMs"] = nowMS - start
			}
		}
		ls.activeTurn = ""
	}
	// Clear stale permission requests; never auto-approve on disconnect.
	ls.requests = map[string]*pendingPermission{}
	ls.requestList = nil
	ls.mu.Unlock()
	b.persistAndEmit(ls, true)
}

func (ls *liveSession) currentTurnLocked() map[string]any {
	if ls.activeTurn != "" {
		for i := len(ls.turns) - 1; i >= 0; i-- {
			if ls.turns[i]["turnId"] == ls.activeTurn {
				return ls.turns[i]
			}
		}
	}
	if len(ls.turns) > 0 {
		return ls.turns[len(ls.turns)-1]
	}
	return nil
}

func (ls *liveSession) ensureTurnLocked() map[string]any {
	if t := ls.currentTurnLocked(); t != nil {
		return t
	}
	ls.turnSeq++
	id := fmt.Sprintf("agv-turn-%d", ls.turnSeq)
	ls.activeTurn = id
	turn := map[string]any{
		"turnId":      id,
		"status":      "inProgress",
		"startedAtMs": time.Now().UnixMilli(),
		"items":       []any{},
	}
	ls.turns = append(ls.turns, turn)
	return turn
}

func extractContentText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case map[string]any:
		if t, ok := v["text"].(string); ok {
			return t
		}
		if inner, ok := v["content"]; ok {
			return extractContentText(inner)
		}
		if typ, _ := v["type"].(string); typ == "diff" {
			path, _ := v["path"].(string)
			newText, _ := v["newText"].(string)
			oldText, _ := v["oldText"].(string)
			if path != "" {
				return fmt.Sprintf("文件变更: %s\n--- 旧内容 (%d 字节)\n+++ 新内容 (%d 字节)\n%s", path, len(oldText), len(newText), newText)
			}
		}
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if s := extractContentText(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func mapACPToolKind(kind string) string {
	switch strings.ToLower(kind) {
	case "execute", "command", "terminal", "shell":
		return "commandExecution"
	case "edit", "write", "delete", "move", "file":
		return "fileChange"
	case "search", "fetch", "web":
		return "webSearch"
	default:
		return "mcpToolCall"
	}
}

func (b *Backend) handleUpdate(ls *liveSession, params json.RawMessage) {
	var envelope struct {
		SessionID string         `json:"sessionId"`
		Update    map[string]any `json:"update"`
	}
	if json.Unmarshal(params, &envelope) != nil || envelope.Update == nil {
		return
	}
	u := envelope.Update
	kind, _ := u["sessionUpdate"].(string)
	if kind == "" {
		kind, _ = u["type"].(string)
	}

	ls.mu.Lock()
	changed := false
	persist := false
	switch kind {
	case "agent_message_chunk":
		chunk := extractContentText(u["content"])
		if chunk == "" {
			chunk, _ = u["text"].(string)
		}
		if chunk != "" {
			turn := ls.ensureTurnLocked()
			items, _ := turn["items"].([]any)
			var msg map[string]any
			if len(items) > 0 {
				if last, ok := items[len(items)-1].(map[string]any); ok && last["type"] == "agentMessage" {
					msg = last
				}
			}
			if msg == nil {
				ls.itemSeq++
				msg = map[string]any{
					"id":     fmt.Sprintf("msg-%d", ls.itemSeq),
					"type":   "agentMessage",
					"text":   "",
					"status": "inProgress",
				}
				items = append(items, msg)
				turn["items"] = items
			}
			prev, _ := msg["text"].(string)
			msg["text"] = prev + chunk
			ls.record.UpdatedAt = time.Now().Unix()
			ls.record.LastReplyAt = ls.record.UpdatedAt
			changed = true
		}
	case "agent_thought_chunk":
		// Only store official public thought chunks streamed by ACP.
		chunk := extractContentText(u["content"])
		if chunk == "" {
			chunk, _ = u["text"].(string)
		}
		if chunk != "" {
			turn := ls.ensureTurnLocked()
			items, _ := turn["items"].([]any)
			var thought map[string]any
			if len(items) > 0 {
				if last, ok := items[len(items)-1].(map[string]any); ok && last["type"] == "reasoning" {
					thought = last
				}
			}
			if thought == nil {
				ls.itemSeq++
				thought = map[string]any{
					"id":      fmt.Sprintf("reason-%d", ls.itemSeq),
					"type":    "reasoning",
					"summary": "",
					"status":  "inProgress",
				}
				items = append(items, thought)
				turn["items"] = items
			}
			prev, _ := thought["summary"].(string)
			thought["summary"] = prev + chunk
			changed = true
		}
	case "tool_call", "tool_call_update":
		callID, _ := u["toolCallId"].(string)
		if callID == "" {
			ls.itemSeq++
			callID = fmt.Sprintf("tool-%d", ls.itemSeq)
		}
		turn := ls.ensureTurnLocked()
		items, _ := turn["items"].([]any)
		var existing map[string]any
		for _, entry := range items {
			if m, ok := entry.(map[string]any); ok && m["id"] == callID {
				existing = m
				break
			}
		}
		if existing == nil {
			itemType := mapACPToolKind(fmt.Sprint(u["kind"]))
			existing = map[string]any{
				"id":     callID,
				"type":   itemType,
				"status": "inProgress",
			}
			items = append(items, existing)
			turn["items"] = items
		}
		if title, ok := u["title"].(string); ok && title != "" {
			existing["command"] = title
		}
		if status, ok := u["status"].(string); ok && status != "" {
			switch status {
			case "completed", "done", "succeeded":
				existing["status"] = "completed"
			case "failed", "error", "denied":
				existing["status"] = "failed"
			default:
				existing["status"] = "inProgress"
			}
		}
		if rawContent, ok := u["content"]; ok {
			text := extractContentText(rawContent)
			if text != "" {
				existing["text"] = text
			}
		} else if rawOut, ok := u["rawOutput"]; ok {
			if s := extractContentText(rawOut); s != "" {
				existing["text"] = s
			} else if encoded, err := json.Marshal(rawOut); err == nil && len(encoded) > 0 && string(encoded) != "null" {
				existing["text"] = string(encoded)
			}
		}
		if existing["text"] == nil || existing["text"] == "" {
			if cmd, ok := existing["command"].(string); ok && cmd != "" {
				existing["text"] = cmd
			}
		}
		changed = true
	case "session_info_update":
		if title, ok := u["title"].(string); ok && strings.TrimSpace(title) != "" {
			ls.record.Title = strings.TrimSpace(title)
			ls.record.UpdatedAt = time.Now().Unix()
			changed = true
			persist = true
		}
	case "config_option_update":
		if opts := parseConfigOptions(params); len(opts) > 0 {
			ls.configOpts = opts
			ls.syncControlsFromConfigLocked()
			changed = true
			persist = true
		}
	case "current_mode_update":
		if modeID, ok := u["currentModeId"].(string); ok && modeID != "" {
			ls.record.Mode = modeID
			changed = true
			persist = true
		}
	}
	ls.mu.Unlock()

	if changed {
		b.persistAndEmit(ls, persist)
	}
}

func (b *Backend) handlePermission(ls *liveSession, client *ACPClient, id json.RawMessage, params json.RawMessage) {
	var req struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string `json:"toolCallId"`
			Title      string `json:"title"`
			Kind       string `json:"kind"`
			RawInput   any    `json:"rawInput"`
		} `json:"toolCall"`
		Options []permissionOption `json:"options"`
	}
	if json.Unmarshal(params, &req) != nil {
		_ = client.RespondResult(id, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		return
	}
	// Compliance: expose only scoped per-request choices (allow_once / reject_once / cancel).
	// Never expose permanent `allow_always` grants through the remote gateway.
	decisions := map[string]string{}
	for _, opt := range req.Options {
		switch opt.Kind {
		case "allow_once":
			if _, exists := decisions["accept"]; !exists {
				decisions["accept"] = opt.OptionID
			}
		case "reject_once":
			if _, exists := decisions["decline"]; !exists {
				decisions["decline"] = opt.OptionID
			}
		}
	}
	decisions["cancel"] = ""

	reqID := "acp-perm:" + canonicalID(id)
	cmd := req.ToolCall.Title
	reason := ""
	if req.ToolCall.RawInput != nil {
		if encoded, err := json.Marshal(req.ToolCall.RawInput); err == nil && len(encoded) > 0 && string(encoded) != "null" {
			reason = string(encoded)
			if len(reason) > 1024 {
				reason = reason[:1024]
			}
		}
	}
	entry := &pendingPermission{
		RequestID:  reqID,
		RPCID:      append(json.RawMessage(nil), id...),
		SessionID:  req.SessionID,
		ToolCallID: req.ToolCall.ToolCallID,
		Title:      req.ToolCall.Title,
		Kind:       req.ToolCall.Kind,
		Command:    cmd,
		Reason:     reason,
		Options:    req.Options,
		Decisions:  decisions,
	}

	ls.mu.Lock()
	if ls.requests == nil {
		ls.requests = map[string]*pendingPermission{}
	}
	if _, exists := ls.requests[reqID]; !exists {
		ls.requestList = append(ls.requestList, reqID)
	}
	ls.requests[reqID] = entry
	ls.mu.Unlock()

	b.persistAndEmit(ls, false)
}

func (b *Backend) Browse(ctx context.Context, query string, archived bool, project string, limit, offset int) (desktop.SessionPage, error) {
	out := desktop.SessionPage{
		ObservedAtMS: time.Now().UnixMilli(),
		Items:        []desktop.Session{},
		Projects:     []desktop.Project{},
	}
	if limit < 1 || limit > 5000 || offset < 0 {
		return out, errors.New("limit must be 1-5000 and offset must be non-negative")
	}
	rows, err := b.store.ListAntigravitySessions(query, archived, project, limit+1, offset)
	if err != nil {
		return out, err
	}
	out.HasMore = len(rows) > limit
	if out.HasMore {
		rows = rows[:limit]
	}
	projects := b.allowedProjects()
	for _, row := range rows {
		s := b.toDesktopSession(row)
		out.Items = append(out.Items, s)
		if s.ProjectID != "" && s.ProjectID != "none" {
			if _, ok := projects[s.ProjectID]; !ok {
				projects[s.ProjectID] = desktop.Project{ID: s.ProjectID, Name: s.ProjectName}
			}
		}
	}
	for _, p := range projects {
		out.Projects = append(out.Projects, p)
	}
	sort.Slice(out.Projects, func(i, j int) bool {
		if out.Projects[i].Name == out.Projects[j].Name {
			return out.Projects[i].ID < out.Projects[j].ID
		}
		return out.Projects[i].Name < out.Projects[j].Name
	})
	out.Sync = desktop.SessionSync{Total: len(out.Items), Checked: len(out.Items), Scanning: false}
	for _, item := range out.Items {
		if item.Live {
			out.Sync.Live++
		}
	}
	return out, nil
}

func (b *Backend) ListPage(ctx context.Context, query string, archived bool, limit, offset int) ([]desktop.Session, error) {
	rows, err := b.store.ListAntigravitySessions(query, archived, "", limit, offset)
	if err != nil {
		return nil, err
	}
	out := make([]desktop.Session, 0, len(rows))
	for _, row := range rows {
		out = append(out, b.toDesktopSession(row))
	}
	return out, nil
}

func (b *Backend) GetSession(ctx context.Context, id string) (desktop.Session, error) {
	if !b.OwnsSession(id) {
		return desktop.Session{}, errors.New("session does not belong to Antigravity provider")
	}
	row, err := b.store.GetAntigravitySession(id)
	if err != nil {
		return desktop.Session{}, err
	}
	return b.toDesktopSession(row), nil
}

func (b *Backend) toDesktopSession(row store.AntigravitySession) desktop.Session {
	s := desktop.Session{
		Provider:     provider.AntigravityID,
		Capabilities: provider.AntigravityCapabilities().Map(),
		ID:           row.ID,
		Title:        row.Title,
		CWD:          row.CWD,
		Updated:      row.UpdatedAt,
		Archived:     row.Archived,
		ProjectID:    row.ProjectID,
		ProjectName:  row.ProjectName,
		Status:       "idle",
		LastReplyAt:  row.LastReplyAt,
		StatusSource: "antigravity-acp",
	}
	if s.Title == "" {
		s.Title = "Antigravity 会话"
	}
	if s.ProjectID == "" {
		s.ProjectID = "none"
	}

	b.mu.Lock()
	ls := b.sessions[row.ID]
	b.mu.Unlock()
	if ls != nil {
		ls.mu.Lock()
		s.Live = ls.connected
		s.Sequence = ls.sequence
		if len(ls.requestList) > 0 {
			s.Status = "waiting"
		} else if ls.turnRunning {
			s.Status = "running"
		} else if last := ls.currentTurnLocked(); last != nil {
			if st, ok := last["status"].(string); ok && st != "" {
				s.Status = st
			}
		}
		if last := ls.currentTurnLocked(); last != nil {
			lt := map[string]any{
				"status": last["status"],
				"turnId": last["turnId"],
			}
			if v, ok := last["startedAtMs"]; ok {
				lt["startedAtMs"] = v
			}
			if v, ok := last["completedAtMs"]; ok {
				lt["completedAtMs"] = v
			}
			if v, ok := last["durationMs"]; ok {
				lt["durationMs"] = v
			}
			s.LatestTurn = lt
		}
		ls.mu.Unlock()
	}
	return s
}

func (b *Backend) Subscribe(ctx context.Context, id string) (<-chan desktop.State, func(), error) {
	ls, err := b.getOrLoadLive(id)
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan desktop.State, 4)
	b.mu.Lock()
	if b.watchers[id] == nil {
		b.watchers[id] = map[chan desktop.State]bool{}
	}
	b.watchers[id][ch] = true
	b.mu.Unlock()

	ls.mu.Lock()
	initial := ls.buildStateLocked()
	ls.mu.Unlock()
	ch <- initial

	cancel := func() {
		b.mu.Lock()
		delete(b.watchers[id], ch)
		if len(b.watchers[id]) == 0 {
			delete(b.watchers, id)
		}
		b.mu.Unlock()
	}
	return ch, cancel, nil
}

func (b *Backend) OpenSelectedChat(ctx context.Context, id string) {
	ls, err := b.getOrLoadLive(id)
	if err != nil {
		return
	}
	ls.mu.Lock()
	archived := ls.record.Archived
	connected := ls.connected
	ls.mu.Unlock()
	if archived || connected {
		return
	}
	if _, _, err := b.ensureConnected(ctx, ls); err != nil {
		ls.mu.Lock()
		ls.lastErr = err.Error()
		ls.mu.Unlock()
		b.persistAndEmit(ls, false)
	}
}

func (b *Backend) enrichWithNotification(s desktop.State) desktop.State {
	if len(s.Snapshot) == 0 {
		return s
	}
	pref, err := b.NotificationPreference(s.ID)
	if err != nil {
		return s
	}
	var doc map[string]any
	if json.Unmarshal(s.Snapshot, &doc) != nil || doc == nil {
		return s
	}
	doc["notificationPreference"] = pref
	doc["provider"] = provider.AntigravityID
	doc["capabilities"] = provider.AntigravityCapabilities().Map()
	if raw, err := json.Marshal(doc); err == nil {
		s.Snapshot = raw
	}
	return s
}

func (b *Backend) PhoneState(s desktop.State) desktop.State {
	out := desktop.PhoneState(s)
	out.Provider = provider.AntigravityID
	out.Capabilities = provider.AntigravityCapabilities().Map()
	return b.enrichWithNotification(out)
}

func (b *Backend) StreamState(s desktop.State) desktop.State {
	out := desktop.LazyPhoneState(s)
	out.Provider = provider.AntigravityID
	out.Capabilities = provider.AntigravityCapabilities().Map()
	return b.enrichWithNotification(out)
}

func (b *Backend) NotificationScope() (string, error) {
	b.mu.Lock()
	fn := b.scopeFn
	b.mu.Unlock()
	if fn != nil {
		if scope, err := fn(); err == nil && scope != "" {
			return scope, nil
		}
	}
	return "antigravity:" + store.Hash(b.cfg.DataDir)[:16], nil
}

func (b *Backend) NotificationPreference(thread string) (desktop.NotificationPreferenceState, error) {
	if b.store == nil {
		return desktop.NotificationPreferenceState{Available: true}, nil
	}
	scope, err := b.NotificationScope()
	if err != nil {
		return desktop.NotificationPreferenceState{Available: false, Reason: err.Error()}, err
	}
	pref, err := b.store.NotificationPreference(scope, thread)
	if err != nil {
		return desktop.NotificationPreferenceState{Available: false, Reason: err.Error()}, err
	}
	return desktop.NotificationPreferenceState{NotificationPreference: pref, Available: true}, nil
}

func (b *Backend) NotifyChanged(thread string) {
	if ls, err := b.getOrLoadLive(thread); err == nil {
		b.persistAndEmit(ls, false)
	}
}

func (b *Backend) MarkRead(context.Context, string, string) (bool, error) {
	return false, desktop.ErrReadSyncUnavailable
}

func (b *Backend) snapshotMapForRead(id string) (store.AntigravitySession, map[string]any, error) {
	ls, err := b.getOrLoadLive(id)
	if err != nil {
		return store.AntigravitySession{}, nil, err
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.record, ls.buildSnapshotMapLocked(), nil
}

func (b *Backend) Item(ctx context.Context, thread, turn, item string) (any, error) {
	_, raw, err := b.snapshotMapForRead(thread)
	if err != nil {
		return nil, err
	}
	return desktop.ProjectItemFromSnapshot(raw, thread, turn, item)
}

func (b *Backend) HistoryIndex(ctx context.Context, thread string, limit int) (desktop.HistoryPage, error) {
	_, raw, err := b.snapshotMapForRead(thread)
	if err != nil {
		return desktop.HistoryPage{}, err
	}
	return desktop.ProjectHistoryPage(raw, "latest", 0, limit, "antigravity-acp", true, false)
}

func (b *Backend) HistoryPage(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error) {
	_, raw, err := b.snapshotMapForRead(thread)
	if err != nil {
		return desktop.HistoryPage{}, err
	}
	return desktop.ProjectHistoryPage(raw, cursor, offset, limit, "antigravity-acp", false, false)
}

func (b *Backend) HistoryPageLean(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error) {
	_, raw, err := b.snapshotMapForRead(thread)
	if err != nil {
		return desktop.HistoryPage{}, err
	}
	return desktop.ProjectHistoryPage(raw, cursor, offset, limit, "antigravity-acp", false, true)
}

func (b *Backend) Catalog(ctx context.Context, cwd string) (desktop.Catalog, error) {
	cat := desktop.Catalog{
		Models: []desktop.Model{},
		Skills: []desktop.Skill{},
		Source: "Antigravity ACP 会话模型配置与本地 Skill 元数据",
	}
	// Gather observed models/efforts from any active ACP session first.
	b.mu.Lock()
	var modelOpt, effortOpt *acpConfigOption
	for _, ls := range b.sessions {
		ls.mu.Lock()
		for i := range ls.configOpts {
			opt := &ls.configOpts[i]
			catLower := strings.ToLower(opt.Category)
			idLower := strings.ToLower(opt.ID)
			if (catLower == "model" || idLower == "model") && len(opt.Values) > 0 && modelOpt == nil {
				cp := *opt
				modelOpt = &cp
			}
			if (catLower == "thought_level" || strings.Contains(idLower, "thought") || strings.Contains(idLower, "effort")) && len(opt.Values) > 0 && effortOpt == nil {
				cp := *opt
				effortOpt = &cp
			}
		}
		ls.mu.Unlock()
		if modelOpt != nil {
			break
		}
	}
	b.mu.Unlock()

	efforts := []string{"low", "medium", "high", "xhigh", "max"}
	if effortOpt != nil && len(effortOpt.Values) > 0 {
		efforts = make([]string, 0, len(effortOpt.Values))
		for _, v := range effortOpt.Values {
			efforts = append(efforts, v.Value)
		}
	}
	if modelOpt != nil {
		for _, v := range modelOpt.Values {
			cat.Models = append(cat.Models, desktop.Model{
				ID:      v.Value,
				Name:    v.Name,
				Efforts: efforts,
			})
		}
	}

	// Scan read-only workspace Antigravity skill metadata (never credentials or SKILL.md bodies).
	if cwd != "" && filepath.IsAbs(cwd) {
		for _, root := range []string{
			filepath.Join(cwd, ".agent", "skills"),
			filepath.Join(cwd, ".agents", "skills"),
		} {
			cat.Skills = append(cat.Skills, scanSkillMetadata(root)...)
		}
	}
	return cat, nil
}

func scanSkillMetadata(root string) []desktop.Skill {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	out := []desktop.Skill{}
	seen := map[string]bool{}
	_ = filepath.WalkDir(real, func(path string, d os.DirEntry, err error) error {
		if err != nil || len(out) >= 100 {
			return nil
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(real, path)
			if strings.Count(rel, string(filepath.Separator)) > 4 {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "SKILL.md" || d.Type()&os.ModeSymlink != 0 || seen[path] {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > 128<<10 {
			return nil
		}
		lines := strings.Split(string(raw), "\n")
		if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
			return nil
		}
		skill := desktop.Skill{Path: path}
		for _, line := range lines[1:] {
			line = strings.TrimSpace(line)
			if line == "---" {
				break
			}
			if strings.HasPrefix(line, "name:") {
				skill.Name = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "name:")), `"'`)
			} else if strings.HasPrefix(line, "description:") {
				skill.Description = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "description:")), `"'`)
			}
		}
		if skill.Name != "" {
			seen[path] = true
			skill.ID = store.Hash(path)[:16]
			out = append(out, skill)
		}
		return nil
	})
	return out
}

func (b *Backend) CreateChat(ctx context.Context, project string, options desktop.Options) (map[string]any, error) {
	if options.Expected != "" || options.ExpectedGoal != "" || options.GoalAction != "" {
		return nil, &desktop.Rejected{Code: "invalid_new_chat_settings", Message: "新建 Antigravity 会话仅支持模型、思考强度和模式设置"}
	}
	cwd, projectID, projectName, err := b.resolveWorkspace(project)
	if err != nil {
		return nil, &desktop.Rejected{Code: "invalid_new_chat_project", Message: err.Error()}
	}
	now := time.Now().Unix()
	id := newSessionID()
	rec := store.AntigravitySession{
		ID:          id,
		Title:       "Antigravity 新会话",
		CWD:         cwd,
		ProjectID:   projectID,
		ProjectName: projectName,
		Model:       options.Model,
		Effort:      options.Effort,
		Mode:        options.Mode,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	ls := &liveSession{
		record:   rec,
		requests: map[string]*pendingPermission{},
	}

	b.mu.Lock()
	b.sessions[id] = ls
	b.mu.Unlock()

	if err := b.store.SaveAntigravitySession(rec); err != nil {
		return nil, err
	}

	client, acpID, err := b.ensureConnected(ctx, ls)
	if err != nil {
		return map[string]any{
			"id":           id,
			"provider":     provider.AntigravityID,
			"desktopReady": false,
			"opening":      false,
			"message":      "Antigravity 会话已创建，但 ACP 进程尚未连接：" + err.Error(),
		}, nil
	}

	settingsApplied := true
	if options.Model != "" || options.Effort != "" || options.Mode != "" {
		if err := b.applyACPSettings(ctx, ls, client, acpID, options); err != nil {
			settingsApplied = false
		}
	}
	b.persistAndEmit(ls, true)

	return map[string]any{
		"id":              id,
		"provider":        provider.AntigravityID,
		"desktopReady":    true,
		"opening":         false,
		"settingsApplied": settingsApplied,
	}, nil
}

func (b *Backend) Rename(ctx context.Context, thread, title string) (any, error) {
	title = strings.TrimSpace(title)
	if title == "" || len([]rune(title)) > 200 {
		return nil, &desktop.Rejected{Code: "invalid_title", Message: "标题不能为空且不能超过 200 字"}
	}
	ls, err := b.getOrLoadLive(thread)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	if err := b.store.RenameAntigravitySession(thread, title, now); err != nil {
		return nil, err
	}
	ls.mu.Lock()
	ls.record.Title = title
	ls.record.UpdatedAt = now
	ls.mu.Unlock()
	b.persistAndEmit(ls, true)
	return map[string]any{"id": thread, "title": title, "provider": provider.AntigravityID}, nil
}

func (b *Backend) Lifecycle(ctx context.Context, method, thread, project string) (any, error) {
	switch method {
	case "sessions.archive", "sessions.unarchive":
		archived := method == "sessions.archive"
		ls, err := b.getOrLoadLive(thread)
		if err != nil {
			return nil, err
		}
		ls.mu.Lock()
		if archived && ls.turnRunning {
			ls.mu.Unlock()
			return nil, &desktop.Rejected{Code: "active_writer", Message: "Antigravity 会话仍在运行，请先停止后再归档"}
		}
		client := ls.client
		ls.record.Archived = archived
		ls.record.UpdatedAt = time.Now().Unix()
		if archived {
			ls.client = nil
			ls.connected = false
		}
		ls.mu.Unlock()
		if archived && client != nil {
			_ = client.Close()
		}
		if err := b.store.SetAntigravityArchived(thread, archived, time.Now().Unix()); err != nil {
			return nil, err
		}
		b.persistAndEmit(ls, true)
		return map[string]any{"id": thread, "archived": archived, "provider": provider.AntigravityID}, nil
	default:
		return nil, provider.ErrNotSupported
	}
}

func (b *Backend) QueueAttachments(context.Context, string, string, string, string, []string, []string) (any, error) {
	return nil, &desktop.Rejected{Code: "unsupported_provider_capability", Message: "Antigravity ACP 会话暂不支持消息排队，请直接发送或在运行中引导"}
}

func (b *Backend) CancelQueue(context.Context, string, string) (any, error) {
	return nil, &desktop.Rejected{Code: "unsupported_provider_capability", Message: "Antigravity ACP 会话暂不支持消息排队"}
}

func (b *Backend) ControlActionFiles(ctx context.Context, thread, requestID, method, text, approvalID string, decision json.RawMessage, options desktop.Options, skills []string, files []attachments.File) (any, error) {
	lock := b.sessionActionMutex(thread)
	lock.Lock()
	defer lock.Unlock()

	ls, err := b.getOrLoadLive(thread)
	if err != nil {
		return nil, err
	}
	ls.mu.Lock()
	archived := ls.record.Archived
	ls.mu.Unlock()
	if archived {
		return nil, &desktop.Rejected{Code: "archived_session", Message: "已归档会话为只读，无法执行操作"}
	}

	switch method {
	case "chat.send":
		return b.handleSend(ctx, ls, requestID, text, files, false, "")
	case "chat.steer":
		if options.ExpectedTurn == "" {
			return nil, &desktop.Rejected{Code: "steer_turn_changed", Message: "引导消息缺少当前轮次标识，请刷新后重试"}
		}
		return b.handleSend(ctx, ls, requestID, text, files, true, options.ExpectedTurn)
	case "chat.stop":
		return b.handleStop(ls)
	case "chat.approve":
		return b.handleApprove(ls, approvalID, decision)
	case "chat.settings":
		return b.handleSettings(ctx, ls, options)
	case "chat.goal", "chat.compact":
		return nil, &desktop.Rejected{Code: "unsupported_provider_capability", Message: "当前 Antigravity ACP 通道不支持该操作"}
	default:
		return nil, provider.ErrNotSupported
	}
}

func (b *Backend) buildPromptBlocks(text string, files []attachments.File) ([]any, []any, error) {
	if len(text) > 100000 {
		return nil, nil, &desktop.Rejected{Code: "message_too_large", Message: "消息超过 100,000 字节上限"}
	}
	if strings.TrimSpace(text) == "" && len(files) == 0 {
		return nil, nil, &desktop.Rejected{Code: "empty_message", Message: "消息内容不能为空"}
	}
	blocks := []any{}
	contentItems := []any{}
	if text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
		contentItems = append(contentItems, map[string]any{"type": "text", "text": text})
	}
	for _, f := range files {
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("无法读取已上传附件 %s: %w", f.Name, err)
		}
		if len(raw) > attachments.MaxSize {
			return nil, nil, &desktop.Rejected{Code: "attachment_too_large", Message: "附件超过 20 MiB 上限"}
		}
		mime := http.DetectContentType(raw)
		if strings.HasPrefix(mime, "image/") {
			encoded := base64.StdEncoding.EncodeToString(raw)
			blocks = append(blocks, map[string]any{
				"type":     "image",
				"data":     encoded,
				"mimeType": mime,
			})
			contentItems = append(contentItems, map[string]any{
				"type": "localImage",
				"path": f.Path,
			})
		} else {
			// Pass non-image files as explicit bounded resource blocks.
			blocks = append(blocks, map[string]any{
				"type": "resource",
				"resource": map[string]any{
					"uri":      "file://" + filepath.ToSlash(f.Path),
					"mimeType": mime,
					"text":     fmt.Sprintf("[附件 %s (%d 字节)]", f.Name, len(raw)),
				},
			})
			contentItems = append(contentItems, map[string]any{
				"type": "text",
				"text": fmt.Sprintf("[附件: %s]", f.Name),
			})
		}
	}
	return blocks, contentItems, nil
}

func (b *Backend) handleSend(ctx context.Context, ls *liveSession, requestID, text string, files []attachments.File, steer bool, expectedTurn string) (map[string]any, error) {
	if steer {
		ls.mu.Lock()
		valid := ls.turnRunning && ls.activeTurn != "" && ls.activeTurn == expectedTurn
		ls.mu.Unlock()
		if !valid {
			return nil, &desktop.Rejected{Code: "steer_turn_changed", Message: "当前任务轮次已切换或结束，未发送引导消息"}
		}
	}
	blocks, contentItems, err := b.buildPromptBlocks(text, files)
	if err != nil {
		return nil, err
	}
	client, acpID, err := b.ensureConnected(ctx, ls)
	if err != nil {
		return nil, err
	}

	nowMS := time.Now().UnixMilli()
	ls.mu.Lock()
	if steer {
		if !ls.turnRunning || ls.activeTurn == "" || ls.activeTurn != expectedTurn {
			ls.mu.Unlock()
			return nil, &desktop.Rejected{Code: "steer_turn_changed", Message: "当前任务轮次已切换或结束，未发送引导消息"}
		}
		turn := ls.currentTurnLocked()
		ls.itemSeq++
		items, _ := turn["items"].([]any)
		items = append(items, map[string]any{
			"id":      fmt.Sprintf("user-%d", ls.itemSeq),
			"type":    "userMessage",
			"text":    text,
			"content": contentItems,
		})
		turn["items"] = items
		ls.record.UpdatedAt = nowMS / 1000
		turnID := ls.activeTurn
		ls.mu.Unlock()

		b.persistAndEmit(ls, true)

		// Per Antigravity ACP docs, sending session/prompt while a turn runs steers the active turn.
		go func() {
			_, steerErr := client.Call(b.ctx, "session/prompt", map[string]any{
				"sessionId": acpID,
				"prompt":    blocks,
			})
			if steerErr != nil {
				b.appendTurnError(ls, turnID, steerErr.Error())
			}
		}()
		return map[string]any{"steered": true, "turnId": turnID, "provider": provider.AntigravityID}, nil
	}

	if ls.turnRunning {
		ls.mu.Unlock()
		return nil, &desktop.Rejected{Code: "turn_in_progress", Message: "Antigravity 当前轮次仍在运行，请使用引导消息或先停止当前任务"}
	}
	ls.turnSeq++
	turnID := fmt.Sprintf("agv-turn-%d", ls.turnSeq)
	ls.itemSeq++
	userItem := map[string]any{
		"id":      fmt.Sprintf("user-%d", ls.itemSeq),
		"type":    "userMessage",
		"text":    text,
		"content": contentItems,
	}
	turn := map[string]any{
		"turnId":      turnID,
		"status":      "inProgress",
		"startedAtMs": nowMS,
		"items":       []any{userItem},
	}
	ls.turns = append(ls.turns, turn)
	ls.activeTurn = turnID
	ls.turnRunning = true
	ls.lastErr = ""
	if ls.record.Title == "" || ls.record.Title == "Antigravity 新会话" {
		runes := []rune(strings.TrimSpace(text))
		if len(runes) > 48 {
			runes = runes[:48]
		}
		if len(runes) > 0 {
			ls.record.Title = string(runes)
		}
	}
	ls.record.UpdatedAt = nowMS / 1000
	ls.mu.Unlock()

	b.persistAndEmit(ls, true)

	// Run ACP session/prompt asynchronously so chat.send confirms dispatch promptly
	// while session/update and session/request_permission stream in real time.
	go func() {
		res, callErr := client.Call(b.ctx, "session/prompt", map[string]any{
			"sessionId": acpID,
			"prompt":    blocks,
		})
		endMS := time.Now().UnixMilli()
		ls.mu.Lock()
		if ls.activeTurn == turnID {
			ls.turnRunning = false
			ls.activeTurn = ""
		}
		var targetTurn map[string]any
		for i := len(ls.turns) - 1; i >= 0; i-- {
			if ls.turns[i]["turnId"] == turnID {
				targetTurn = ls.turns[i]
				break
			}
		}
		if targetTurn != nil {
			targetTurn["completedAtMs"] = endMS
			if start, ok := targetTurn["startedAtMs"].(int64); ok && start > 0 && endMS >= start {
				targetTurn["durationMs"] = endMS - start
			}
			completedAt := map[string]any{}
			if items, ok := targetTurn["items"].([]any); ok {
				for _, entry := range items {
					if m, ok := entry.(map[string]any); ok {
						if m["status"] == "inProgress" {
							m["status"] = "completed"
						}
						if m["type"] == "agentMessage" {
							if id, ok := m["id"].(string); ok && id != "" {
								completedAt[id] = endMS
							}
						}
					}
				}
			}
			if len(completedAt) > 0 {
				targetTurn["agentMessageCompletedAtMsById"] = completedAt
			}
			if callErr != nil {
				if targetTurn["status"] == "inProgress" {
					targetTurn["status"] = "failed"
				}
				items, _ := targetTurn["items"].([]any)
				ls.itemSeq++
				items = append(items, map[string]any{
					"id":     fmt.Sprintf("err-%d", ls.itemSeq),
					"type":   "sessionError",
					"text":   callErr.Error(),
					"status": "failed",
				})
				targetTurn["items"] = items
				ls.lastErr = callErr.Error()
			} else {
				var promptRes struct {
					StopReason string `json:"stopReason"`
				}
				_ = json.Unmarshal(res, &promptRes)
				switch promptRes.StopReason {
				case "cancelled":
					targetTurn["status"] = "interrupted"
				case "error":
					targetTurn["status"] = "failed"
				default:
					if targetTurn["status"] == "inProgress" {
						targetTurn["status"] = "completed"
					}
				}
			}
		}
		// Any dangling permission requests belonging to this turn are abandoned on turn end.
		ls.requests = map[string]*pendingPermission{}
		ls.requestList = nil
		ls.record.UpdatedAt = endMS / 1000
		ls.record.LastReplyAt = endMS / 1000
		ls.mu.Unlock()
		b.persistAndEmit(ls, true)
	}()

	return map[string]any{"accepted": true, "turnId": turnID, "provider": provider.AntigravityID}, nil
}

func (b *Backend) appendTurnError(ls *liveSession, turnID, msg string) {
	ls.mu.Lock()
	for i := len(ls.turns) - 1; i >= 0; i-- {
		if ls.turns[i]["turnId"] == turnID {
			items, _ := ls.turns[i]["items"].([]any)
			ls.itemSeq++
			items = append(items, map[string]any{
				"id":     fmt.Sprintf("err-%d", ls.itemSeq),
				"type":   "sessionError",
				"text":   msg,
				"status": "failed",
			})
			ls.turns[i]["items"] = items
			break
		}
	}
	ls.lastErr = msg
	ls.mu.Unlock()
	b.persistAndEmit(ls, true)
}

func (b *Backend) handleStop(ls *liveSession) (map[string]any, error) {
	ls.mu.Lock()
	client := ls.client
	acpID := ls.record.ACPSessionID
	pending := make([]*pendingPermission, 0, len(ls.requestList))
	for _, rid := range ls.requestList {
		if p := ls.requests[rid]; p != nil {
			pending = append(pending, p)
		}
	}
	ls.requests = map[string]*pendingPermission{}
	ls.requestList = nil
	if turn := ls.currentTurnLocked(); turn != nil && turn["status"] == "inProgress" {
		turn["status"] = "interrupted"
	}
	ls.mu.Unlock()

	if client == nil || acpID == "" {
		return nil, &desktop.Rejected{Code: "session_not_connected", Message: "Antigravity 会话当前未连接"}
	}
	for _, p := range pending {
		_ = client.RespondResult(p.RPCID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	}
	if err := client.Notify("session/cancel", map[string]any{"sessionId": acpID}); err != nil {
		return nil, err
	}
	b.persistAndEmit(ls, true)
	return map[string]any{"stopped": true, "provider": provider.AntigravityID}, nil
}

func (b *Backend) handleApprove(ls *liveSession, approvalID string, rawDecision json.RawMessage) (map[string]any, error) {
	var decision string
	if json.Unmarshal(rawDecision, &decision) != nil || decision == "" {
		return nil, &desktop.Rejected{Code: "invalid_decision", Message: "无效的审批决定"}
	}
	ls.mu.Lock()
	client := ls.client
	entry := ls.requests[approvalID]
	if entry == nil {
		ls.mu.Unlock()
		return nil, &desktop.Rejected{Code: "approval_not_found", Message: "审批请求不存在或已结束"}
	}
	optionID, allowed := entry.Decisions[decision]
	if !allowed {
		ls.mu.Unlock()
		return nil, &desktop.Rejected{Code: "decision_not_allowed", Message: "该审批不支持所选决定"}
	}
	delete(ls.requests, approvalID)
	nextList := ls.requestList[:0]
	for _, rid := range ls.requestList {
		if rid != approvalID {
			nextList = append(nextList, rid)
		}
	}
	ls.requestList = nextList
	ls.mu.Unlock()

	if client == nil {
		return nil, errors.New("Antigravity ACP 连接已断开，无法回传审批结果")
	}
	var outcome map[string]any
	if decision == "cancel" || optionID == "" {
		outcome = map[string]any{"outcome": "cancelled"}
	} else {
		outcome = map[string]any{"outcome": "selected", "optionId": optionID}
	}
	if err := client.RespondResult(entry.RPCID, map[string]any{"outcome": outcome}); err != nil {
		return nil, err
	}
	b.persistAndEmit(ls, false)
	return map[string]any{"approved": true, "requestId": approvalID, "decision": decision, "provider": provider.AntigravityID}, nil
}

func (b *Backend) handleSettings(ctx context.Context, ls *liveSession, options desktop.Options) (map[string]any, error) {
	ls.mu.Lock()
	currentControls := map[string]any{
		"model":      ls.record.Model,
		"effort":     ls.record.Effort,
		"mode":       ls.record.Mode,
		"permission": "acp",
	}
	expectedRev := controlsRevision(currentControls)
	ls.mu.Unlock()

	if options.Expected != "" && options.Expected != expectedRev {
		return nil, &desktop.Rejected{Code: "stale_settings_revision", Message: "会话设置已更新，请刷新后重试"}
	}
	client, acpID, err := b.ensureConnected(ctx, ls)
	if err != nil {
		return nil, err
	}
	if err := b.applyACPSettings(ctx, ls, client, acpID, options); err != nil {
		return nil, err
	}
	b.persistAndEmit(ls, true)
	return map[string]any{"applied": true, "provider": provider.AntigravityID}, nil
}

func (b *Backend) applyACPSettings(ctx context.Context, ls *liveSession, client *ACPClient, acpID string, options desktop.Options) error {
	findConfigID := func(targets ...string) string {
		ls.mu.Lock()
		defer ls.mu.Unlock()
		for _, opt := range ls.configOpts {
			cat := strings.ToLower(opt.Category)
			id := strings.ToLower(opt.ID)
			for _, t := range targets {
				if cat == t || id == t || strings.Contains(id, t) {
					return opt.ID
				}
			}
		}
		return ""
	}
	setOption := func(configID, value string) error {
		res, err := client.Call(ctx, "session/set_config_option", map[string]any{
			"sessionId": acpID,
			"configId":  configID,
			"value":     value,
		})
		if err != nil {
			return err
		}
		if opts := parseConfigOptions(res); len(opts) > 0 {
			ls.mu.Lock()
			ls.configOpts = opts
			ls.syncControlsFromConfigLocked()
			ls.mu.Unlock()
		}
		return nil
	}

	if options.Model != "" {
		cfgID := findConfigID("model")
		if cfgID == "" {
			cfgID = "model"
		}
		if err := setOption(cfgID, options.Model); err != nil {
			return err
		}
		ls.mu.Lock()
		ls.record.Model = options.Model
		ls.mu.Unlock()
	}
	if options.Effort != "" {
		cfgID := findConfigID("thought_level", "thinking", "effort")
		if cfgID == "" {
			cfgID = "thought_level"
		}
		if err := setOption(cfgID, options.Effort); err != nil {
			return err
		}
		ls.mu.Lock()
		ls.record.Effort = options.Effort
		ls.mu.Unlock()
	}
	if options.Mode != "" {
		cfgID := findConfigID("mode")
		if cfgID == "" {
			cfgID = "mode"
		}
		if err := setOption(cfgID, options.Mode); err != nil {
			return err
		}
		ls.mu.Lock()
		ls.record.Mode = options.Mode
		ls.mu.Unlock()
	}
	return nil
}

func (b *Backend) File(ctx context.Context, thread, turn, item, fileID string) ([]byte, string, error) {
	rec, raw, err := b.snapshotMapForRead(thread)
	if err != nil {
		return nil, "", err
	}
	return desktop.ReadFileFromSnapshot(ctx, raw, rec.CWD, nil, turn, item, fileID)
}

func (b *Backend) Image(ctx context.Context, thread, turn, item, imageID string) ([]byte, string, error) {
	rec, raw, err := b.snapshotMapForRead(thread)
	if err != nil {
		return nil, "", err
	}
	var extras []string
	if b.uploads != nil && b.uploads.Root != "" {
		extras = append(extras, b.uploads.Root)
	}
	return desktop.ReadImageFromSnapshot(raw, rec.CWD, extras, turn, item, imageID)
}
