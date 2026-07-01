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
