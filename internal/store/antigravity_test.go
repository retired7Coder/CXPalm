package store

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestAntigravitySessionStoreLifecycle(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	row := AntigravitySession{
		ID:           "agv:sess-1",
		ACPSessionID: "acp-100",
		Title:        "Antigravity Refactor",
		CWD:          t.TempDir(),
		ProjectID:    "proj-a",
		ProjectName:  "Alpha",
		Model:        "gemini-pro",
		Effort:       "high",
		CreatedAt:    1000,
		UpdatedAt:    1001,
		LastReplyAt:  1001,
		Snapshot:     json.RawMessage(`{"id":"agv:sess-1","turns":[]}`),
	}
	if err := s.SaveAntigravitySession(row); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAntigravitySession(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ACPSessionID != "acp-100" || got.ProjectName != "Alpha" || got.Model != "gemini-pro" {
		t.Fatalf("unexpected row: %#v", got)
	}

	if err := s.RenameAntigravitySession(row.ID, "Renamed Title", 1005); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListAntigravitySessions("Renamed", false, "proj-a", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Title != "Renamed Title" {
		t.Fatalf("unexpected list: %#v", list)
	}

	if err := s.SetAntigravityArchived(row.ID, true, 1006); err != nil {
		t.Fatal(err)
	}
	active, err := s.ListAntigravitySessions("", false, "", 10, 0)
	if err != nil || len(active) != 0 {
		t.Fatalf("expected 0 active sessions, got %d err=%v", len(active), err)
	}
	archived, err := s.ListAntigravitySessions("", true, "", 10, 0)
	if err != nil || len(archived) != 1 {
		t.Fatalf("expected 1 archived session, got %d err=%v", len(archived), err)
	}

	if _, err := s.GetAntigravitySession("agv:missing"); !errors.Is(err, ErrAntigravitySessionNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
}
