package app

import (
	"context"
	"os"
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

func TestResolveGitToken(t *testing.T) {
	f := t.TempDir() + "/tok"
	if err := os.WriteFile(f, []byte("  ghs_abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveGitToken(f)
	if err != nil || got != "ghs_abc" {
		t.Fatalf("resolveGitToken = %q, %v", got, err)
	}
	// empty token_file => no cloud configured => no-op, no error
	if v, err := resolveGitToken(""); err != nil || v != "" {
		t.Fatalf("empty token_file should be a no-op, got %q %v", v, err)
	}
}

func TestIsCloudWorkspace(t *testing.T) {
	a := &App{}
	cloud := store.Workspace{RepoURL: "https://github.com/acme/demo.git"}
	local := store.Workspace{Path: "/home/user/project"}
	if !a.IsCloudWorkspace(cloud) {
		t.Fatalf("workspace with RepoURL should be a cloud workspace")
	}
	if a.IsCloudWorkspace(local) {
		t.Fatalf("workspace without RepoURL should not be a cloud workspace")
	}
}

func TestSetSessionRepoCalledForCloudKubernetes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	ws, _, err := s.UpsertWorkspace(ctx, "cloud://demo", "demo")
	if err != nil {
		t.Fatalf("upsert workspace: %v", err)
	}
	if _, err := s.UpsertWorkspaceByPath(ctx, store.Workspace{
		ID: ws.ID, Path: "cloud://demo", Name: "demo",
		RepoURL: "https://github.com/acme/demo.git", DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("set repo_url: %v", err)
	}
	ws, err = s.GetWorkspaceByPath(ctx, "cloud://demo")
	if err != nil {
		t.Fatalf("get workspace: %v", err)
	}

	sess, err := s.CreatePlaceholderSession(ctx, ws.ID, "test task")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	req := &runner.StartRequest{SessionID: sess.ID}
	if err := applyCloudRepo(req, ws, "kubernetes"); err != nil {
		t.Fatalf("applyCloudRepo: %v", err)
	}
	cloneDir := "/sandbox/workspace"
	if err := s.SetSessionRepo(ctx, sess.ID, req.RepoURL, req.BaseBranch, req.SessionBranch, cloneDir); err != nil {
		t.Fatalf("SetSessionRepo: %v", err)
	}

	got, err := s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.RepoURL != "https://github.com/acme/demo.git" {
		t.Fatalf("RepoURL not persisted: %q", got.RepoURL)
	}
	if got.BaseBranch != "main" {
		t.Fatalf("BaseBranch not persisted: %q", got.BaseBranch)
	}
	if got.SessionBranch == "" {
		t.Fatalf("SessionBranch not persisted")
	}
	if got.CloneDir != "/sandbox/workspace" {
		t.Fatalf("CloneDir not persisted: %q", got.CloneDir)
	}
}

func TestOpenSessionPRRejectsNonCloud(t *testing.T) {
	a := &App{cfg: &config.Config{}}
	sess := store.Session{ID: "test-session-id", RepoURL: ""}
	_, err := a.OpenSessionPR(context.Background(), sess)
	if err == nil {
		t.Fatalf("expected error for non-cloud session, got nil")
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

func TestPicoSessionLink(t *testing.T) {
	// -1001234567890 is a typical supergroup id: strip leading '-' then '100'.
	if got := picoSessionLink(-1001234567890, 42); got != "https://t.me/c/1234567890/42" {
		t.Fatalf("picoSessionLink = %q", got)
	}
	if got := picoSessionLink(0, 42); got != "" {
		t.Fatalf("no group => empty, got %q", got)
	}
	if got := picoSessionLink(-1001234567890, 0); got != "" {
		t.Fatalf("no topic => empty, got %q", got)
	}
}
