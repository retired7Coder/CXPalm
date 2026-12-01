package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"cxpalm/internal/attachments"
	"cxpalm/internal/desktop"
)

const (
	CodexID       = "codex"
	AntigravityID = "antigravity"

	AntigravityPrefix = "agv:"
)

var (
	ErrUnknownProvider = errors.New("unsupported chat provider")
	ErrNotSupported    = errors.New("operation is not supported by this provider")
)

type Capabilities struct {
	Send                 bool `json:"send"`
	Steer                bool `json:"steer"`
	Queue                bool `json:"queue"`
	Stop                 bool `json:"stop"`
	Approve              bool `json:"approve"`
	ApprovalSessionScope bool `json:"approvalSessionScope"`
	Settings             bool `json:"settings"`
	Goal                 bool `json:"goal"`
	Compact              bool `json:"compact"`
	NativeReadSync       bool `json:"nativeReadSync"`
	Archive              bool `json:"archive"`
	Attachments          bool `json:"attachments"`
	Files                bool `json:"files"`
	Images               bool `json:"images"`
}

func (c Capabilities) Map() map[string]bool {
	return map[string]bool{
		"send":                 c.Send,
		"steer":                c.Steer,
		"queue":                c.Queue,
		"stop":                 c.Stop,
		"approve":              c.Approve,
		"approvalSessionScope": c.ApprovalSessionScope,
		"settings":             c.Settings,
		"goal":                 c.Goal,
		"compact":              c.Compact,
		"nativeReadSync":       c.NativeReadSync,
		"archive":              c.Archive,
		"attachments":          c.Attachments,
		"files":                c.Files,
		"images":               c.Images,
	}
}

type Info struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	Available    bool         `json:"available"`
	Reason       string       `json:"reason,omitempty"`
	Ownership    string       `json:"ownership"`
	Capabilities Capabilities `json:"capabilities"`
}

func IsAntigravitySessionID(id string) bool {
	return strings.HasPrefix(id, AntigravityPrefix)
}

func CodexCapabilities() Capabilities {
	return Capabilities{
		Send:                 true,
		Steer:                true,
		Queue:                true,
		Stop:                 true,
		Approve:              true,
		ApprovalSessionScope: true,
		Settings:             true,
		Goal:                 true,
		Compact:              true,
		NativeReadSync:       true,
		Archive:              false,
		Attachments:          true,
		Files:                true,
		Images:               true,
	}
}

func AntigravityCapabilities() Capabilities {
	return Capabilities{
		Send:                 true,
		Steer:                true,
		Queue:                false,
		Stop:                 true,
		Approve:              true,
		ApprovalSessionScope: false,
		Settings:             true,
		Goal:                 false,
		Compact:              false,
		NativeReadSync:       false,
		Archive:              true,
		Attachments:          true,
		Files:                true,
		Images:               true,
	}
}

// Backend abstracts a chat provider (Codex Desktop or Antigravity ACP).
type Backend interface {
	ID() string
	Info(ctx context.Context) Info
	OwnsSession(threadID string) bool
	Done() <-chan struct{}
	Close()
	StartSessionSync()
	ReadChanges() <-chan struct{}

	Browse(ctx context.Context, query string, archived bool, project string, limit, offset int) (desktop.SessionPage, error)
	ListPage(ctx context.Context, query string, archived bool, limit, offset int) ([]desktop.Session, error)
	GetSession(ctx context.Context, id string) (desktop.Session, error)

	Subscribe(ctx context.Context, id string) (<-chan desktop.State, func(), error)
	OpenSelectedChat(ctx context.Context, id string)
	PhoneState(s desktop.State) desktop.State
	StreamState(s desktop.State) desktop.State

	NotificationScope() (string, error)
	NotificationPreference(thread string) (desktop.NotificationPreferenceState, error)
	NotifyChanged(thread string)

	MarkRead(ctx context.Context, thread, token string) (bool, error)
	Item(ctx context.Context, thread, turn, item string) (any, error)
	HistoryIndex(ctx context.Context, thread string, limit int) (desktop.HistoryPage, error)
	HistoryPage(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error)
	HistoryPageLean(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error)
	Catalog(ctx context.Context, cwd string) (desktop.Catalog, error)

	CreateChat(ctx context.Context, project string, options desktop.Options) (map[string]any, error)
	Rename(ctx context.Context, thread, title string) (any, error)
	Lifecycle(ctx context.Context, method, thread, project string) (any, error)
	QueueAttachments(ctx context.Context, device, thread, id, text string, skills, attachmentIDs []string) (any, error)
	CancelQueue(ctx context.Context, thread, id string) (any, error)
	ControlActionFiles(ctx context.Context, thread, requestID, method, text, approvalID string, decision json.RawMessage, options desktop.Options, skills []string, files []attachments.File) (any, error)

	File(ctx context.Context, thread, turn, item, fileID string) ([]byte, string, error)
	Image(ctx context.Context, thread, turn, item, imageID string) ([]byte, string, error)
}
