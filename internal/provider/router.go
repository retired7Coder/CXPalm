package provider

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"cxpalm/internal/attachments"
	"cxpalm/internal/desktop"
)

// Router dispatches session operations strictly to the backend that owns each
// session identity and merges read-only session catalogues across providers.
type Router struct {
	mu       sync.RWMutex
	order    []string
	backends map[string]Backend
	primary  string

	changeMu sync.Mutex
	changes  chan struct{}
	closeCh  chan struct{}
	once     sync.Once
}

func NewRouter(primary Backend, extras ...Backend) *Router {
	r := &Router{
		backends: map[string]Backend{},
		changes:  make(chan struct{}),
		closeCh:  make(chan struct{}),
	}
	if primary != nil {
		r.primary = primary.ID()
		r.registerLocked(primary)
	}
	for _, b := range extras {
		if b != nil {
			r.registerLocked(b)
		}
	}
	return r
}

func (r *Router) registerLocked(b Backend) {
	id := b.ID()
	if _, exists := r.backends[id]; !exists {
		r.order = append(r.order, id)
	}
	r.backends[id] = b
	go r.watchChanges(b)
}

func (r *Router) watchChanges(b Backend) {
	for {
		ch := b.ReadChanges()
		if ch == nil {
			return
		}
		select {
		case <-r.closeCh:
			return
		case <-b.Done():
			return
		case <-ch:
			r.signalChange()
		}
	}
}

func (r *Router) signalChange() {
	r.changeMu.Lock()
	close(r.changes)
	r.changes = make(chan struct{})
	r.changeMu.Unlock()
}

func (r *Router) ReadChanges() <-chan struct{} {
	r.changeMu.Lock()
	defer r.changeMu.Unlock()
	return r.changes
}

func (r *Router) Done() <-chan struct{} {
	return r.closeCh
}

func (r *Router) Close() {
	r.once.Do(func() {
		close(r.closeCh)
		r.mu.RLock()
		list := make([]Backend, 0, len(r.order))
		for _, id := range r.order {
			list = append(list, r.backends[id])
		}
		r.mu.RUnlock()
		for _, b := range list {
			b.Close()
		}
	})
}

func (r *Router) Providers(ctx context.Context) []Info {
	r.mu.RLock()
	list := make([]Backend, 0, len(r.order))
	for _, id := range r.order {
		list = append(list, r.backends[id])
	}
	r.mu.RUnlock()
	out := make([]Info, 0, len(list))
	for _, b := range list {
		out = append(out, b.Info(ctx))
	}
	return out
}

func (r *Router) Backend(id string) (Backend, error) {
	if id == "" {
		id = r.primary
	}
	r.mu.RLock()
	b := r.backends[id]
	r.mu.RUnlock()
	if b == nil {
		return nil, ErrUnknownProvider
	}
	return b, nil
}

func (r *Router) ForSession(threadID string) (Backend, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, id := range r.order {
		b := r.backends[id]
		if b.OwnsSession(threadID) {
			return b, nil
		}
	}
	return nil, errors.New("unknown session owner")
}

func (r *Router) StartSessionSync() {
	r.mu.RLock()
	list := make([]Backend, 0, len(r.order))
	for _, id := range r.order {
		list = append(list, r.backends[id])
	}
	r.mu.RUnlock()
	for _, b := range list {
		b.StartSessionSync()
	}
}

func (r *Router) Browse(ctx context.Context, providerFilter, query string, archived bool, project string, limit, offset int) (desktop.SessionPage, error) {
	if limit < 1 || limit > 5000 || offset < 0 {
		return desktop.SessionPage{Items: []desktop.Session{}, Projects: []desktop.Project{}}, errors.New("limit must be 1-5000 and offset must be non-negative")
	}
	if providerFilter != "" {
		b, err := r.Backend(providerFilter)
		if err != nil {
			return desktop.SessionPage{Items: []desktop.Session{}, Projects: []desktop.Project{}}, err
		}
		return b.Browse(ctx, query, archived, project, limit, offset)
	}
	r.mu.RLock()
	list := make([]Backend, 0, len(r.order))
	for _, id := range r.order {
		list = append(list, r.backends[id])
	}
	r.mu.RUnlock()
	if len(list) == 1 {
		return list[0].Browse(ctx, query, archived, project, limit, offset)
	}

	need := offset + limit + 1
	if need > 5000 {
		need = 5000
	}
	allItems := []desktop.Session{}
	projectMap := map[string]desktop.Project{}
	var combinedSync desktop.SessionSync
	var firstErr error
	anyOK := false

	for _, b := range list {
		page, err := b.Browse(ctx, query, archived, project, need, 0)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		anyOK = true
		allItems = append(allItems, page.Items...)
		for _, p := range page.Projects {
			if existing, ok := projectMap[p.ID]; !ok || (existing.Name == "" && p.Name != "") {
				projectMap[p.ID] = p
			}
		}
		combinedSync.Total += page.Sync.Total
		combinedSync.Checked += page.Sync.Checked
		combinedSync.Live += page.Sync.Live
		if page.Sync.Scanning {
			combinedSync.Scanning = true
		}
	}
	if !anyOK && firstErr != nil {
		return desktop.SessionPage{Items: []desktop.Session{}, Projects: []desktop.Project{}}, firstErr
	}

	sort.Slice(allItems, func(i, j int) bool {
		if allItems[i].Updated != allItems[j].Updated {
			return allItems[i].Updated > allItems[j].Updated
		}
		return allItems[i].ID > allItems[j].ID
	})

	out := desktop.SessionPage{
		ObservedAtMS: time.Now().UnixMilli(),
		Items:        []desktop.Session{},
		Projects:     make([]desktop.Project, 0, len(projectMap)),
		Sync:         combinedSync,
	}
	if offset < len(allItems) {
		end := offset + limit
		if end < len(allItems) {
			out.HasMore = true
			out.Items = allItems[offset:end]
		} else {
			out.Items = allItems[offset:]
		}
	}
	for _, p := range projectMap {
		out.Projects = append(out.Projects, p)
	}
	sort.Slice(out.Projects, func(i, j int) bool {
		if out.Projects[i].Name == out.Projects[j].Name {
			return out.Projects[i].ID < out.Projects[j].ID
		}
		return out.Projects[i].Name < out.Projects[j].Name
	})
	return out, nil
}

func (r *Router) ListPage(ctx context.Context, query string, archived bool, limit, offset int) ([]desktop.Session, error) {
	if limit < 1 || limit > 500 || offset < 0 {
		return nil, errors.New("limit must be 1-500 and offset must be non-negative")
	}
	r.mu.RLock()
	list := make([]Backend, 0, len(r.order))
	for _, id := range r.order {
		list = append(list, r.backends[id])
	}
	r.mu.RUnlock()
	if len(list) == 1 {
		return list[0].ListPage(ctx, query, archived, limit, offset)
	}
	need := offset + limit
	if need > 500 {
		need = 500
	}
	all := []desktop.Session{}
	var firstErr error
	anyOK := false
	for _, b := range list {
		rows, err := b.ListPage(ctx, query, archived, need, 0)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		anyOK = true
		all = append(all, rows...)
	}
	if !anyOK && firstErr != nil {
		return nil, firstErr
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Updated != all[j].Updated {
			return all[i].Updated > all[j].Updated
		}
		return all[i].ID > all[j].ID
	})
	if offset >= len(all) {
		return []desktop.Session{}, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], nil
}

func (r *Router) GetSession(ctx context.Context, id string) (desktop.Session, error) {
	b, err := r.ForSession(id)
	if err != nil {
		return desktop.Session{}, err
	}
	return b.GetSession(ctx, id)
}

func (r *Router) Subscribe(ctx context.Context, id string) (<-chan desktop.State, func(), error) {
	b, err := r.ForSession(id)
	if err != nil {
		return nil, nil, err
	}
	return b.Subscribe(ctx, id)
}

func (r *Router) OpenSelectedChat(ctx context.Context, id string) {
	if b, err := r.ForSession(id); err == nil {
		b.OpenSelectedChat(ctx, id)
	}
}

func (r *Router) PhoneState(s desktop.State) desktop.State {
	if b, err := r.ForSession(s.ID); err == nil {
		return b.PhoneState(s)
	}
	return desktop.PhoneState(s)
}

func (r *Router) StreamState(s desktop.State) desktop.State {
	if b, err := r.ForSession(s.ID); err == nil {
		return b.StreamState(s)
	}
	return desktop.LazyPhoneState(s)
}

func (r *Router) NotificationScope() (string, error) {
	b, err := r.Backend(r.primary)
	if err != nil {
		return "", err
	}
	return b.NotificationScope()
}

func (r *Router) NotificationPreference(thread string) (desktop.NotificationPreferenceState, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return desktop.NotificationPreferenceState{}, err
	}
	return b.NotificationPreference(thread)
}

func (r *Router) NotifyChanged(thread string) {
	if b, err := r.ForSession(thread); err == nil {
		b.NotifyChanged(thread)
	}
}

func (r *Router) MarkRead(ctx context.Context, thread, token string) (bool, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return false, err
	}
	return b.MarkRead(ctx, thread, token)
}

func (r *Router) Item(ctx context.Context, thread, turn, item string) (any, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, err
	}
	return b.Item(ctx, thread, turn, item)
}

func (r *Router) HistoryIndex(ctx context.Context, thread string, limit int) (desktop.HistoryPage, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return desktop.HistoryPage{}, err
	}
	return b.HistoryIndex(ctx, thread, limit)
}

func (r *Router) HistoryPage(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return desktop.HistoryPage{}, err
	}
	return b.HistoryPage(ctx, thread, cursor, offset, limit)
}

func (r *Router) HistoryPageLean(ctx context.Context, thread, cursor string, offset, limit int) (desktop.HistoryPage, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return desktop.HistoryPage{}, err
	}
	return b.HistoryPageLean(ctx, thread, cursor, offset, limit)
}

func (r *Router) Catalog(ctx context.Context, providerID, thread, cwd string) (desktop.Catalog, error) {
	if thread != "" {
		b, err := r.ForSession(thread)
		if err != nil {
			return desktop.Catalog{}, err
		}
		if cwd == "" {
			if s, err := b.GetSession(ctx, thread); err == nil {
				cwd = s.CWD
			}
		}
		return b.Catalog(ctx, cwd)
	}
	b, err := r.Backend(providerID)
	if err != nil {
		return desktop.Catalog{}, err
	}
	return b.Catalog(ctx, cwd)
}

func (r *Router) CreateChat(ctx context.Context, providerID, project string, options desktop.Options) (map[string]any, error) {
	b, err := r.Backend(providerID)
	if err != nil {
		return nil, err
	}
	return b.CreateChat(ctx, project, options)
}

func (r *Router) Rename(ctx context.Context, thread, title string) (any, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, err
	}
	return b.Rename(ctx, thread, title)
}

func (r *Router) Lifecycle(ctx context.Context, method, thread, project string) (any, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, err
	}
	return b.Lifecycle(ctx, method, thread, project)
}

func (r *Router) QueueAttachments(ctx context.Context, device, thread, id, text string, skills, attachmentIDs []string) (any, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, err
	}
	return b.QueueAttachments(ctx, device, thread, id, text, skills, attachmentIDs)
}

func (r *Router) CancelQueue(ctx context.Context, thread, id string) (any, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, err
	}
	return b.CancelQueue(ctx, thread, id)
}

func (r *Router) ControlActionFiles(ctx context.Context, thread, requestID, method, text, approvalID string, decision json.RawMessage, options desktop.Options, skills []string, files []attachments.File) (any, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, err
	}
	return b.ControlActionFiles(ctx, thread, requestID, method, text, approvalID, decision, options, skills, files)
}

func (r *Router) File(ctx context.Context, thread, turn, item, fileID string) ([]byte, string, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, "", err
	}
	return b.File(ctx, thread, turn, item, fileID)
}

func (r *Router) Image(ctx context.Context, thread, turn, item, imageID string) ([]byte, string, error) {
	b, err := r.ForSession(thread)
	if err != nil {
		return nil, "", err
	}
	return b.Image(ctx, thread, turn, item, imageID)
}
