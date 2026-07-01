package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/xiaot/pi-coordinator/internal/config"
	"github.com/xiaot/pi-coordinator/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSeedKubernetesWorkspaces(t *testing.T) {
	s := newTestStore(t)
	ws := []config.WorkspaceMapping{{Name: "demo", Repo: "https://github.com/acme/demo.git", DefaultBranch: "main"}}
	if err := SeedKubernetesWorkspaces(context.Background(), s, ws); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, err := s.GetWorkspaceByPath(context.Background(), "cloud://demo")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.RepoURL != "https://github.com/acme/demo.git" || got.DefaultBranch != "main" {
		t.Fatalf("not seeded: %+v", got)
	}
}
