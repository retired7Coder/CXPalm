package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

var ErrAntigravitySessionNotFound = errors.New("antigravity session not found")

type AntigravitySession struct {
	ID           string          `json:"id"`
	ACPSessionID string          `json:"acpSessionId,omitempty"`
	Title        string          `json:"title"`
	CWD          string          `json:"cwd"`
	ProjectID    string          `json:"projectId"`
	ProjectName  string          `json:"projectName"`
	Model        string          `json:"model,omitempty"`
	Effort       string          `json:"effort,omitempty"`
	Mode         string          `json:"mode,omitempty"`
	Archived     bool            `json:"archived"`
	CreatedAt    int64           `json:"createdAt"`
	UpdatedAt    int64           `json:"updatedAt"`
	LastReplyAt  int64           `json:"lastReplyAt"`
	Snapshot     json.RawMessage `json:"snapshot,omitempty"`
}

func (s *Store) SaveAntigravitySession(row AntigravitySession) error {
	if s == nil || s.db == nil {
		return errors.New("store unavailable")
	}
	if row.ID == "" || row.CWD == "" {
		return errors.New("antigravity session requires id and cwd")
	}
	if row.ProjectID == "" {
		row.ProjectID = "none"
	}
	snapshot := row.Snapshot
	if len(snapshot) == 0 {
		snapshot = json.RawMessage(`{}`)
	}
	archived := 0
	if row.Archived {
		archived = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO antigravity_sessions(id,acp_session_id,title,cwd,project_id,project_name,model,effort,mode,archived,created_at,updated_at,last_reply_at,snapshot)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		   acp_session_id=excluded.acp_session_id,
		   title=excluded.title,
		   cwd=excluded.cwd,
		   project_id=excluded.project_id,
		   project_name=excluded.project_name,
		   model=excluded.model,
		   effort=excluded.effort,
		   mode=excluded.mode,
		   archived=excluded.archived,
		   updated_at=excluded.updated_at,
		   last_reply_at=excluded.last_reply_at,
		   snapshot=excluded.snapshot`,
		row.ID, row.ACPSessionID, row.Title, row.CWD, row.ProjectID, row.ProjectName,
		row.Model, row.Effort, row.Mode, archived, row.CreatedAt, row.UpdatedAt, row.LastReplyAt, []byte(snapshot),
	)
	return err
}

func (s *Store) GetAntigravitySession(id string) (AntigravitySession, error) {
	if s == nil || s.db == nil {
		return AntigravitySession{}, errors.New("store unavailable")
	}
	var row AntigravitySession
	var archived int
	var snap []byte
	err := s.db.QueryRow(
		`SELECT id,acp_session_id,title,cwd,project_id,project_name,model,effort,mode,archived,created_at,updated_at,last_reply_at,snapshot
		 FROM antigravity_sessions WHERE id=?`,
		id,
	).Scan(
		&row.ID, &row.ACPSessionID, &row.Title, &row.CWD, &row.ProjectID, &row.ProjectName,
		&row.Model, &row.Effort, &row.Mode, &archived, &row.CreatedAt, &row.UpdatedAt, &row.LastReplyAt, &snap,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AntigravitySession{}, ErrAntigravitySessionNotFound
	}
	if err != nil {
		return AntigravitySession{}, err
	}
	row.Archived = archived != 0
	row.Snapshot = json.RawMessage(snap)
	return row, nil
}

func (s *Store) ListAntigravitySessions(query string, archived bool, project string, limit, offset int) ([]AntigravitySession, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store unavailable")
	}
	if limit < 1 || limit > 5000 || offset < 0 {
		return nil, errors.New("limit must be 1-5000 and offset must be non-negative")
	}
	archVal := 0
	if archived {
		archVal = 1
	}
	where := []string{"archived=?"}
	args := []any{archVal}
	if project != "" {
		where = append(where, "project_id=?")
		args = append(args, project)
	}
	if query != "" {
		where = append(where, "(title LIKE ? OR cwd LIKE ? OR project_name LIKE ?)")
		like := "%" + query + "%"
		args = append(args, like, like, like)
	}
	args = append(args, limit, offset)
	rows, err := s.db.Query(
		`SELECT id,acp_session_id,title,cwd,project_id,project_name,model,effort,mode,archived,created_at,updated_at,last_reply_at,snapshot
		 FROM antigravity_sessions WHERE `+strings.Join(where, " AND ")+`
		 ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AntigravitySession{}
	for rows.Next() {
		var row AntigravitySession
		var arch int
		var snap []byte
		if err = rows.Scan(
			&row.ID, &row.ACPSessionID, &row.Title, &row.CWD, &row.ProjectID, &row.ProjectName,
			&row.Model, &row.Effort, &row.Mode, &arch, &row.CreatedAt, &row.UpdatedAt, &row.LastReplyAt, &snap,
		); err != nil {
			return nil, err
		}
		row.Archived = arch != 0
		row.Snapshot = json.RawMessage(snap)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) RenameAntigravitySession(id, title string, updatedAt int64) error {
	if s == nil || s.db == nil {
		return errors.New("store unavailable")
	}
	res, err := s.db.Exec(`UPDATE antigravity_sessions SET title=?, updated_at=? WHERE id=?`, title, updatedAt, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAntigravitySessionNotFound
	}
	return nil
}

func (s *Store) SetAntigravityArchived(id string, archived bool, updatedAt int64) error {
	if s == nil || s.db == nil {
		return errors.New("store unavailable")
	}
	archVal := 0
	if archived {
		archVal = 1
	}
	res, err := s.db.Exec(`UPDATE antigravity_sessions SET archived=?, updated_at=? WHERE id=?`, archVal, updatedAt, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAntigravitySessionNotFound
	}
	return nil
}
