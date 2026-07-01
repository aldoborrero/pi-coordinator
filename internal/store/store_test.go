package store

import (
	"context"
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSetSessionRepo(t *testing.T) {
	s := newTestStore(t)
	ws, err := s.UpsertWorkspaceByPath(context.Background(), Workspace{
		Name: "demo", Path: "cloud://demo",
		RepoURL: "https://github.com/acme/demo.git", DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("upsert workspace: %v", err)
	}
	sess, err := s.CreatePlaceholderSession(context.Background(), ws.ID, "test session")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessID := sess.ID
	if err := s.SetSessionRepo(context.Background(), sessID,
		"https://github.com/acme/demo.git", "main", "pico/"+sessID, "/sandbox/workspace"); err != nil {
		t.Fatalf("set: %v", err)
	}
	got, err := s.GetSession(context.Background(), sessID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.SessionBranch != "pico/"+sessID || got.CloneDir != "/sandbox/workspace" ||
		got.RepoURL != "https://github.com/acme/demo.git" || got.BaseBranch != "main" {
		t.Fatalf("repo not persisted: %+v", got)
	}
}

func TestWorkspaceRepoFieldsRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ws, err := s.UpsertWorkspaceByPath(context.Background(), Workspace{
		Name: "demo", Path: "cloud://demo",
		RepoURL: "https://github.com/acme/demo.git", DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	got, err := s.GetWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.RepoURL != "https://github.com/acme/demo.git" || got.DefaultBranch != "main" {
		t.Fatalf("repo fields not persisted: %+v", got)
	}
}
