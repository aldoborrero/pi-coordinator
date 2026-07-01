package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/xiaot/pi-coordinator/internal/config"
	"github.com/xiaot/pi-coordinator/internal/runner"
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

func TestApplyCloudRepoToRequest(t *testing.T) {
	ws := store.Workspace{RepoURL: "https://github.com/acme/demo.git", DefaultBranch: "main"}
	req := &runner.StartRequest{SessionID: "abc"}
	if err := applyCloudRepo(req, ws, "kubernetes"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if req.RepoURL == "" || req.BaseBranch != "main" || req.SessionBranch != "pico/abc" {
		t.Fatalf("repo not applied: %+v", req)
	}
	// non-cloud workspace under kubernetes is an error
	if err := applyCloudRepo(&runner.StartRequest{SessionID: "x"}, store.Workspace{}, "kubernetes"); err == nil {
		t.Fatalf("expected error for workspace without repo_url under kubernetes")
	}
	// non-kubernetes runner: no-op, no error
	if err := applyCloudRepo(&runner.StartRequest{SessionID: "x"}, store.Workspace{}, "local"); err != nil {
		t.Fatalf("local runner should be a no-op: %v", err)
	}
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
