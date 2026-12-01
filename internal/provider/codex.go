package provider

import (
	"context"
	"encoding/json"
	"errors"

	"cxpalm/internal/attachments"
	"cxpalm/internal/desktop"
)

// CodexBackend adapts the official Codex desktop bridge to the Backend interface
// without altering Codex main-chat ownership or IPC semantics.
type CodexBackend struct {
	Bridge *desktop.Bridge
}

func NewCodexBackend(bridge *desktop.Bridge) *CodexBackend {
	return &CodexBackend{Bridge: bridge}
}

func (c *CodexBackend) ID() string { return CodexID }

func (c *CodexBackend) Info(context.Context) Info {
	return Info{
		ID:           CodexID,
		Name:         "Codex",
		Available:    c.Bridge != nil,
		Ownership:    "desktop-owner",
		Capabilities: CodexCapabilities(),
	}
}

func (c *CodexBackend) OwnsSession(threadID string) bool {
	return threadID != "" && !IsAntigravitySessionID(threadID)
}

func (c *CodexBackend) Done() <-chan struct{} { return c.Bridge.Done() }
func (c *CodexBackend) Close()                { c.Bridge.Close() }
func (c *CodexBackend) StartSessionSync()     { c.Bridge.StartSessionSync() }
func (c *CodexBackend) ReadChanges() <-chan struct{} {
	return c.Bridge.ReadChanges()
}

func (c *CodexBackend) Browse(ctx context.Context, query string, archived bool, project string, limit, offset int) (desktop.SessionPage, error) {
	page, err := c.Bridge.Browse(ctx, query, archived, project, limit, offset)
	if err != nil {
		return page, err
	}
	caps := CodexCapabilities().Map()
	for i := range page.Items {
		page.Items[i].Provider = CodexID
		page.Items[i].Capabilities = caps
	}
	return page, nil
}

func (c *CodexBackend) ListPage(ctx context.Context, query string, archived bool, limit, offset int) ([]desktop.Session, error) {
	rows, err := c.Bridge.History.ListPage(ctx, query, archived, limit, offset)
	if err != nil {
		return nil, err
	}
	caps := CodexCapabilities().Map()
	for i := range rows {
		rows[i].Provider = CodexID
		rows[i].Capabilities = caps
	}
	return rows, nil
}

func (c *CodexBackend) GetSession(ctx context.Context, id string) (desktop.Session, error) {
	if !c.OwnsSession(id) {
		return desktop.Session{}, errors.New("session does not belong to Codex provider")
	}
	s, err := c.Bridge.History.Get(ctx, id)
	if err != nil {
		return s, err
	}
	s.Provider = CodexID
	s.Capabilities = CodexCapabilities().Map()
	return s, nil
}

func (c *CodexBackend) Subscribe(ctx context.Context, id string) (<-chan desktop.State, func(), error) {
	if !c.OwnsSession(id) {
		return nil, nil, errors.New("session does not belong to Codex provider")
	}
	return c.Bridge.Subscribe(ctx, id)
}

func (c *CodexBackend) OpenSelectedChat(ctx context.Context, id string) {
	if c.OwnsSession(id) {
		c.Bridge.OpenSelectedChat(ctx, id)
	}
}

func (c *CodexBackend) PhoneState(s desktop.State) desktop.State {
	out := c.Bridge.PhoneState(s)
	out.Provider = CodexID
	out.Capabilities = CodexCapabilities().Map()
	return out
}

func (c *CodexBackend) StreamState(s desktop.State) desktop.State {
	out := c.Bridge.StreamState(s)
	out.Provider = CodexID
	out.Capabilities = CodexCapabilities().Map()
	return out
}

func (c *CodexBackend) NotificationScope() (string, error) {
	return c.Bridge.NotificationScope()
}

func (c *CodexBackend) NotificationPreference(thread string) (desktop.NotificationPreferenceState, error) {
	return c.Bridge.NotificationPreference(thread)
}

func (c *CodexBackend) NotifyChanged(thread string) {
	c.Bridge.NotifyChanged(thread)
}

func (c *CodexBackend) MarkRead(ctx context.Context, thread, token string) (bool, error) {
	return c.Bridge.MarkRead(ctx, thread, token)
}

func (c *CodexBackend) Item(ctx context.Context, thread, turn, item string) (any, error) {
	return c.Bridge.Item(ctx, thread, turn, item)
}

func (c *CodexBackend) HistoryIndex(ctx context.Context, thread string, limit int) (desktop.HistoryPage, error) {
	return c.Bridge.HistoryIndex(ctx, thread, limit)
}

func (c *CodexBackend) HistoryPage(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error) {
	return c.Bridge.HistoryPage(ctx, thread, cursor, offset, limit)
}

func (c *CodexBackend) HistoryPageLean(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error) {
	return c.Bridge.HistoryPageLean(ctx, thread, cursor, offset, limit)
}

func (c *CodexBackend) Catalog(ctx context.Context, cwd string) (desktop.Catalog, error) {
	return c.Bridge.Catalog(cwd)
}

func (c *CodexBackend) CreateChat(ctx context.Context, project string, options desktop.Options) (map[string]any, error) {
	res, err := c.Bridge.CreateChat(ctx, project, options)
	if err == nil && res != nil {
		res["provider"] = CodexID
	}
	return res, err
}

func (c *CodexBackend) Rename(ctx context.Context, thread, title string) (any, error) {
	return c.Bridge.Rename(ctx, thread, title)
}

func (c *CodexBackend) Lifecycle(ctx context.Context, method, thread, project string) (any, error) {
	return c.Bridge.Lifecycle(ctx, method, thread, project)
}

func (c *CodexBackend) QueueAttachments(ctx context.Context, device, thread, id, text string, skills, attachmentIDs []string) (any, error) {
	return c.Bridge.QueueAttachments(ctx, device, thread, id, text, skills, attachmentIDs)
}

func (c *CodexBackend) CancelQueue(ctx context.Context, thread, id string) (any, error) {
	return c.Bridge.CancelQueue(ctx, thread, id)
}

func (c *CodexBackend) ControlActionFiles(ctx context.Context, thread, requestID, method, text, approvalID string, decision json.RawMessage, options desktop.Options, skills []string, files []attachments.File) (any, error) {
	return c.Bridge.ControlActionFiles(ctx, thread, requestID, method, text, approvalID, decision, options, skills, files)
}

func (c *CodexBackend) File(ctx context.Context, thread, turn, item, fileID string) ([]byte, string, error) {
	return c.Bridge.File(ctx, thread, turn, item, fileID)
}

func (c *CodexBackend) Image(ctx context.Context, thread, turn, item, imageID string) ([]byte, string, error) {
	return c.Bridge.Image(ctx, thread, turn, item, imageID)
}
