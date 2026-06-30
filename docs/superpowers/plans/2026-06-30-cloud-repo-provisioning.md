# Cloud Repo Provisioning Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let a pico Kubernetes (AgentHarness) session clone a configured GitHub repo into the sandbox, run pi in it on a per-session branch, and push the branch + open a PR — all through transparent native-git wiring (credential helper + pre-push hook + pico-side PR-on-push).

**Architecture:** pico-only feature on the k8s runner. Provisioning is exec-into-sandbox (the AgentHarness gateway exposes no volumes/init-containers). Git behavior is woven into git's own extension points so the agent uses plain `git`. Most logic is split into **pure builder functions** (unit-tested with table tests) and a thin exec/transport layer (mirrors how `docker_test.go` tests `containerArgs`, not the docker run).

**Tech Stack:** Go (pico), POSIX shell (the `pi-pico` assets), SQLite (store), kagent OpenShell gRPC (`ExecSandbox` server-streaming, one-shot), GitHub REST API.

**Spec:** `docs/superpowers/specs/2026-06-30-cloud-repo-provisioning-design.md`

---

## File Structure

**Create:**
- `internal/runner/gitprovision.go` — pure builders: provisioning command/asset sequence, session-branch derivation. No transport.
- `internal/runner/gitprovision_test.go` — table tests for the builders.
- `internal/runner/k8sexec.go` — `execOnce` thin wrapper over `osClient.ExecSandbox` (one-shot server-streaming).
- `internal/runner/prwatcher.go` — pure PR-request builder + thin poll/notify loop.
- `internal/runner/prwatcher_test.go` — tests for the PR-request builder/parse via `httptest`.
- `extensions/pi-pico/credential-helper` — POSIX shell git credential helper.
- `extensions/pi-pico/hooks/pre-push` — POSIX shell pre-push policy hook.
- `extensions/pi-pico/assets.go` — `//go:embed` of the two scripts + accessors.
- `extensions/pi-pico/assets_test.go` — asserts embeds are non-empty and `shellcheck`-clean (skipped if no shellcheck).

**Modify:**
- `internal/config/config.go` — `KubernetesConfig` gains `Git` + `Workspaces`.
- `internal/config/default_config.yaml` — kubernetes `git:` + `workspaces:` block.
- `internal/store/store.go` — `Workspace` gains `RepoURL`/`DefaultBranch`; schema + `ensureColumn`; upsert by name; `SetSessionRepo`; `Session` gains repo fields + columns.
- `internal/runner/runner.go` — `StartRequest` gains `RepoURL`/`BaseBranch`/`SessionBranch`.
- `internal/runner/k8s.go` — `KubernetesOptions` gains git settings; pass to `provisionerConfig`.
- `internal/runner/k8sprovisioner_agentharness.go` — `provisionerConfig` git fields; call provisioning between Ready and pi exec; set Workdir to clone dir.
- `internal/app/app.go` — map config git settings → `KubernetesOptions`; startup workspace seeding; resolve repo fields into `StartRequest`.

---

## Phase 1 — Config & store data model

### Task 1: Kubernetes git + workspaces config

**Files:**
- Modify: `internal/config/config.go` (`KubernetesConfig`)
- Modify: `internal/config/default_config.yaml`
- Test: `internal/config/config_test.go`

- [ ] **Step 1: Write the failing test** — parse a config with the new fields.

```go
func TestKubernetesGitConfigParses(t *testing.T) {
	raw := []byte(`
runner:
  kubernetes:
    git:
      token_file: /run/secrets/git-token
      user_name: pico-bot
      user_email: pico-bot@users.noreply.github.com
      clone_dir: /sandbox/workspace
    workspaces:
      - name: demo
        repo: https://github.com/acme/demo.git
        default_branch: main
`)
	// Follow the existing config_test.go style: the parse entrypoint is
	// decodeConfig(data []byte) (Config, error). (Some tests yaml.Unmarshal into a
	// Config directly — match whatever config_test.go already does.)
	cfg, err := decodeConfig(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	g := cfg.Runner.Kubernetes.Git
	if g.TokenFile != "/run/secrets/git-token" || g.CloneDir != "/sandbox/workspace" {
		t.Fatalf("git config not parsed: %+v", g)
	}
	if len(cfg.Runner.Kubernetes.Workspaces) != 1 || cfg.Runner.Kubernetes.Workspaces[0].Repo != "https://github.com/acme/demo.git" {
		t.Fatalf("workspaces not parsed: %+v", cfg.Runner.Kubernetes.Workspaces)
	}
}
```
(Adjust `ParseConfig` to the real parse function name in `config.go`.)

- [ ] **Step 2: Run test, verify it fails** — `go test ./internal/config/ -run TestKubernetesGitConfig` → FAIL (unknown fields).

- [ ] **Step 3: Implement** — add to `config.go`:

```go
type KubernetesGitConfig struct {
	TokenFile string `yaml:"token_file"`
	UserName  string `yaml:"user_name"`
	UserEmail string `yaml:"user_email"`
	CloneDir  string `yaml:"clone_dir"`
}

type WorkspaceMapping struct {
	Name          string `yaml:"name"`
	Repo          string `yaml:"repo"`
	DefaultBranch string `yaml:"default_branch"`
}
```
Add to `KubernetesConfig`:
```go
	Git        KubernetesGitConfig `yaml:"git"`
	Workspaces []WorkspaceMapping  `yaml:"workspaces"`
```
And to `default_config.yaml` under `kubernetes:`:
```yaml
    git:
      token_file: ""
      user_name: "pico-bot"
      user_email: "pico-bot@users.noreply.github.com"
      clone_dir: "/sandbox/workspace"
    workspaces: []
```

- [ ] **Step 4: Run test, verify it passes** — `go test ./internal/config/ -run TestKubernetesGitConfig` → PASS.

- [ ] **Step 5: Commit** — `git add internal/config && git commit -m "feat(config): add kubernetes git + workspaces config"`

---

### Task 2: Workspace repo columns in the store

**Files:**
- Modify: `internal/store/store.go` (`Workspace` struct, schema, `ensureColumn`, upsert)
- Test: `internal/store/store_test.go`

- [ ] **Step 1: Write the failing test** — upsert a workspace with repo fields, read it back.

```go
func TestWorkspaceRepoFieldsRoundTrip(t *testing.T) {
	s := newTestStore(t) // use the existing test-store helper
	// NOTE: workspaces.path is UNIQUE; name is NOT. Key the upsert on path.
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
```
(Use the real test-store constructor and `Workspace` field names already present, e.g. `Name`/`Path`.)

- [ ] **Step 2: Run test, verify it fails** — `go test ./internal/store/ -run TestWorkspaceRepoFieldsRoundTrip` → FAIL.

- [ ] **Step 3: Implement**
  - Add `RepoURL string` and `DefaultBranch string` to the `Workspace` struct.
  - Add `repo_url TEXT` and `default_branch TEXT` to the `workspaces` CREATE TABLE.
  - Add `ensureColumn(... "workspaces", "repo_url", "TEXT")` and the same for `default_branch` in `migrate()` (follow the existing `ensureColumn` calls).
  - Add `UpsertWorkspaceByPath(ctx, Workspace) (Workspace, error)`: `INSERT ... ON CONFLICT(path) DO UPDATE SET name=excluded.name, repo_url=excluded.repo_url, default_branch=excluded.default_branch`, then return the row (with its `ID`). The `workspaces` table has `path TEXT NOT NULL UNIQUE` and **`name` is not unique** — so the upsert keys on `path` (the seeding step uses the deterministic `cloud://<name>` path). The existing `UpsertWorkspace` uses `INSERT OR IGNORE (path, name)`; follow that style but use `DO UPDATE` so repo fields refresh.
  - Ensure `GetWorkspace`/`ListWorkspaces` SELECT the two new columns and scan them.

- [ ] **Step 4: Run test, verify it passes** — `go test ./internal/store/ -run TestWorkspaceRepoFieldsRoundTrip` → PASS. Also run `go test ./internal/store/` to confirm existing store tests still pass (migration didn't break them).

- [ ] **Step 5: Commit** — `git add internal/store && git commit -m "feat(store): add repo_url/default_branch to workspaces"`

---

### Task 3: Seed config workspaces into the store at startup

**Files:**
- Modify: `internal/app/app.go` (startup path that constructs the App/store)
- Test: `internal/app/app_test.go` (or a focused test near the seeding function)

- [ ] **Step 1: Write the failing test** — seeding upserts each config workspace.

```go
func TestSeedKubernetesWorkspaces(t *testing.T) {
	s := newTestStore(t)
	ws := []config.WorkspaceMapping{{Name: "demo", Repo: "https://github.com/acme/demo.git", DefaultBranch: "main"}}
	if err := SeedKubernetesWorkspaces(context.Background(), s, ws); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// name is not unique; look up by the deterministic seed path.
	got, err := s.GetWorkspaceByPath(context.Background(), "cloud://demo")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.RepoURL != "https://github.com/acme/demo.git" || got.DefaultBranch != "main" {
		t.Fatalf("not seeded: %+v", got)
	}
}
```
(`GetWorkspaceByPath` likely already exists for discovery; if not, add it alongside the getters in Task 2.)

- [ ] **Step 2: Run test, verify it fails** — `go test ./internal/app/ -run TestSeedKubernetesWorkspaces` → FAIL.

- [ ] **Step 3: Implement** — add `SeedKubernetesWorkspaces(ctx, store, []config.WorkspaceMapping) error` that, for each mapping, derives the stable path `"cloud://"+m.Name` and calls `UpsertWorkspaceByPath(ctx, Workspace{Name: m.Name, Path: "cloud://"+m.Name, RepoURL: m.Repo, DefaultBranch: m.DefaultBranch})`. Call it once during `App.New` (after the store is opened, before serving), guarded by `len(cfg.Runner.Kubernetes.Workspaces) > 0`.

- [ ] **Step 4: Run test, verify it passes** — `go test ./internal/app/ -run TestSeedKubernetesWorkspaces` → PASS.

- [ ] **Step 5: Commit** — `git add internal/app internal/store && git commit -m "feat(app): seed kubernetes workspaces from config"`

---

## Phase 2 — StartRequest plumbing & session persistence

### Task 4: StartRequest fields + session-branch derivation

**Files:**
- Modify: `internal/runner/runner.go` (`StartRequest`)
- Create: `internal/runner/gitprovision.go` (just `SessionBranchName` for now)
- Test: `internal/runner/gitprovision_test.go`

- [ ] **Step 1: Write the failing test**

```go
func TestSessionBranchName(t *testing.T) {
	cases := map[string]string{
		"abc123":        "pico/abc123",
		"Feature/Foo 1": "pico/feature-foo-1", // sanitized to a valid ref
	}
	for in, want := range cases {
		if got := SessionBranchName(in); got != want {
			t.Fatalf("SessionBranchName(%q) = %q, want %q", in, got, want)
		}
	}
}
```

- [ ] **Step 2: Run test, verify it fails** — `go test ./internal/runner/ -run TestSessionBranchName` → FAIL.

- [ ] **Step 3: Implement** — add to `runner.go` the three `StartRequest` fields:
```go
	RepoURL       string
	BaseBranch    string
	SessionBranch string
```
And in `gitprovision.go`:
```go
package runner

import (
	"regexp"
	"strings"
)

var refUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// SessionBranchName derives a valid git ref "pico/<sanitized-id>".
func SessionBranchName(sessionID string) string {
	s := strings.ToLower(strings.TrimSpace(sessionID))
	s = refUnsafe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	if s == "" {
		s = "session"
	}
	return "pico/" + s
}
```

- [ ] **Step 4: Run test, verify it passes** — `go test ./internal/runner/ -run TestSessionBranchName` → PASS.

- [ ] **Step 5: Commit** — `git add internal/runner && git commit -m "feat(runner): add repo fields to StartRequest + branch derivation"`

---

### Task 5: Resolve repo fields into StartRequest (k8s path)

**Files:**
- Modify: `internal/app/app.go` (the function that prepares a StartRequest / `PromptSession` path) and/or `internal/source/telegram/handlers.go` construction sites
- Test: `internal/app/app_test.go`

- [ ] **Step 1: Write the failing test** — for a k8s session with a repo-backed workspace, the request gets repo fields; a workspace with no repo under k8s errors.

```go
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
```

- [ ] **Step 2: Run test, verify it fails** → FAIL.

- [ ] **Step 3: Implement** `applyCloudRepo(req *runner.StartRequest, ws store.Workspace, runnerType string) error`: when `runnerType == "kubernetes"`, require `ws.RepoURL != ""` (else error `"workspace %q is not configured for cloud (no repo_url)"`), then set `req.RepoURL = ws.RepoURL`, `req.BaseBranch` (default `"main"` if empty), `req.SessionBranch = runner.SessionBranchName(req.SessionID)`. For other runners, return nil.

  **Placement is load-bearing:** `App.PromptSession` receives `req runner.StartRequest` **by value** and reassigns `req.Workspace` locally before calling `r.Prompt(ctx, req, ...)`. Call `applyCloudRepo(&req, ws, runnerType)` **inside `PromptSession`, immediately after the `req.Workspace` assignment** — not at the three Telegram construction sites, where mutating the pre-copy `req` would have no effect on the value `PromptSession` actually uses. Return its error so the existing `"Failed to start pi: "+err.Error()` handler surfaces a misconfigured-workspace clearly.

- [ ] **Step 4: Run test, verify it passes** → PASS.

- [ ] **Step 5: Commit** — `git commit -am "feat(app): resolve cloud repo fields into StartRequest"`

---

### Task 6: Persist repo fields on the session

**Files:**
- Modify: `internal/store/store.go` (`Session` struct + columns + `SetSessionRepo`)
- Test: `internal/store/store_test.go`

- [ ] **Step 1: Write the failing test**

```go
func TestSetSessionRepo(t *testing.T) {
	s := newTestStore(t)
	// create a session first via the existing helper/UpsertSession, then:
	if err := s.SetSessionRepo(context.Background(), "sess-1",
		"https://github.com/acme/demo.git", "main", "pico/sess-1", "/sandbox/workspace"); err != nil {
		t.Fatalf("set: %v", err)
	}
	got, _ := s.GetSession(context.Background(), "sess-1")
	if got.SessionBranch != "pico/sess-1" || got.CloneDir != "/sandbox/workspace" {
		t.Fatalf("repo not persisted: %+v", got)
	}
}
```

- [ ] **Step 2: Run, verify fail** → FAIL.

- [ ] **Step 3: Implement** — add `RepoURL`, `BaseBranch`, `SessionBranch`, `CloneDir` to `Session`; add columns `repo_url`/`base_branch`/`session_branch`/`clone_dir` to the sessions CREATE TABLE + `ensureColumn` migrations; add `SetSessionRepo(ctx, id, repoURL, baseBranch, sessionBranch, cloneDir) error` modeled on `SetSessionWorktree`; SELECT/scan the new columns in `GetSession`.

- [ ] **Step 4: Run, verify pass** → PASS (+ run `go test ./internal/store/`).

- [ ] **Step 5: Commit** — `git commit -am "feat(store): persist repo/branch/clone-dir on sessions"`

---

## Phase 3 — pi-pico transparent-git assets

### Task 7: Credential helper script + embed

**Files:**
- Create: `extensions/pi-pico/credential-helper`
- Create: `extensions/pi-pico/assets.go`
- Test: `extensions/pi-pico/assets_test.go`

- [ ] **Step 1: Write the failing test**

```go
package pipico

import (
	"os/exec"
	"strings"
	"testing"
)

func TestCredentialHelperEmitsToken(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	tokenFile := dir + "/token"
	if err := writeFile(tokenFile, "ghs_secret"); err != nil { t.Fatal(err) }
	cmd := exec.Command("sh", "-c", CredentialHelperScript())
	cmd.Args = []string{"sh", "-s", "get"} // pass "get" as $1
	cmd.Env = append(cmd.Environ(), "PICO_GIT_TOKEN_FILE="+tokenFile)
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n")
	out, err := cmd.Output()
	if err != nil { t.Fatalf("run: %v", err) }
	if !strings.Contains(string(out), "username=x-access-token") || !strings.Contains(string(out), "password=ghs_secret") {
		t.Fatalf("helper output: %q", out)
	}
}
```
(Provide a tiny `writeFile` test helper. `CredentialHelperScript()` returns the embedded script body so it can run via `sh -s`.)

- [ ] **Step 2: Run, verify fail** → FAIL (package/func missing).

- [ ] **Step 3: Implement** — `extensions/pi-pico/credential-helper`:

```sh
#!/bin/sh
# pico git credential helper: supplies the clone/push token to native git so the
# agent uses plain `git` with no token in its commands. git calls us as:
#   credential-helper <get|store|erase>   (key=val pairs on stdin)
set -eu
op="${1:-}"
[ "$op" = "get" ] || exit 0
token_file="${PICO_GIT_TOKEN_FILE:-/sandbox/.pico/token}"
[ -r "$token_file" ] || exit 0
token="$(cat "$token_file")"
printf 'username=x-access-token\n'
printf 'password=%s\n' "$token"
```
`extensions/pi-pico/assets.go`:
```go
package pipico

import _ "embed"

//go:embed credential-helper
var credentialHelper string

//go:embed hooks/pre-push
var prePushHook string

// CredentialHelperScript returns the git credential helper body.
func CredentialHelperScript() string { return credentialHelper }

// PrePushHookScript returns the pre-push hook body.
func PrePushHookScript() string { return prePushHook }
```
Create an empty `extensions/pi-pico/hooks/pre-push` placeholder so the embed compiles (filled in Task 8).

- [ ] **Step 4: Run, verify pass** → `go test ./extensions/pi-pico/ -run TestCredentialHelperEmitsToken` → PASS.

- [ ] **Step 5: Commit** — `git add extensions/pi-pico && git commit -m "feat(pi-pico): add git credential helper asset"`

---

### Task 8: pre-push policy hook

**Files:**
- Modify: `extensions/pi-pico/hooks/pre-push`
- Test: `extensions/pi-pico/assets_test.go`

- [ ] **Step 1: Write the failing test** — base-branch push rejected, feature-branch allowed.

```go
func TestPrePushRejectsBaseBranch(t *testing.T) {
	runHook := func(remoteRef, base string) error {
		cmd := exec.Command("sh", "-s")
		cmd.Args = []string{"sh", "-s", "origin", "https://github.com/acme/demo.git"}
		cmd.Env = append(cmd.Environ(), "PICO_BASE_BRANCH="+base)
		// stdin: <local_ref> <local_sha> <remote_ref> <remote_sha>
		zero := "0000000000000000000000000000000000000000"
		cmd.Stdin = strings.NewReader("refs/heads/x deadbeef " + remoteRef + " " + zero + "\n")
		// feed the hook body via a wrapper that execs it:
		cmd.Stdin = strings.NewReader("refs/heads/x deadbeef " + remoteRef + " " + zero + "\n")
		full := PrePushHookScript()
		c := exec.Command("sh", "-c", full+"\n", "pre-push", "origin", "https://github.com/acme/demo.git")
		c.Env = cmd.Env
		c.Stdin = strings.NewReader("refs/heads/x deadbeef " + remoteRef + " " + zero + "\n")
		return c.Run()
	}
	if err := runHook("refs/heads/main", "main"); err == nil {
		t.Fatalf("expected rejection pushing to base branch")
	}
	if err := runHook("refs/heads/pico/abc", "main"); err != nil {
		t.Fatalf("feature branch push should pass: %v", err)
	}
}
```
(Simplify the exec wiring to whatever runs the script body with `$1=pre-push`, args = remote name/url, and the refspec on stdin. The key assertions: base→error, feature→ok.)

- [ ] **Step 2: Run, verify fail** → FAIL.

- [ ] **Step 3: Implement** — `extensions/pi-pico/hooks/pre-push`:

```sh
#!/bin/sh
# pico pre-push policy hook: refuse pushes to the protected base branch and
# non-fast-forward (force) pushes. GitHub branch protection is the hard stop;
# this is the cooperative-default guardrail. git passes <remote> <url> as args
# and one line per ref on stdin: <local_ref> <local_sha> <remote_ref> <remote_sha>
set -u
base="${PICO_BASE_BRANCH:-main}"
zero="0000000000000000000000000000000000000000"
status=0
while read -r local_ref local_sha remote_ref remote_sha; do
	[ -n "$remote_ref" ] || continue
	if [ "$remote_ref" = "refs/heads/$base" ]; then
		echo "pico: refusing to push to protected base branch '$base'" >&2
		status=1
		continue
	fi
	if [ "$remote_sha" != "$zero" ]; then
		if ! git merge-base --is-ancestor "$remote_sha" "$local_sha" 2>/dev/null; then
			echo "pico: refusing non-fast-forward (force) push to '$remote_ref'" >&2
			status=1
		fi
	fi
done
exit $status
```

- [ ] **Step 4: Run, verify pass** → PASS.

- [ ] **Step 5: Commit** — `git commit -am "feat(pi-pico): add pre-push policy hook"`

---

### Task 9: shellcheck gate for assets

**Files:**
- Modify: `extensions/pi-pico/assets_test.go`

- [ ] **Step 1: Write the test** — skips if `shellcheck` absent, else runs it on both scripts.

```go
func TestAssetsPassShellcheck(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck not installed")
	}
	for _, f := range []string{"credential-helper", "hooks/pre-push"} {
		out, err := exec.Command("shellcheck", "-s", "sh", f).CombinedOutput()
		if err != nil {
			t.Fatalf("shellcheck %s: %v\n%s", f, err, out)
		}
	}
}
```

- [ ] **Step 2: Run** — `go test ./extensions/pi-pico/` → PASS (or SKIP).
- [ ] **Step 3: Commit** — `git commit -am "test(pi-pico): shellcheck the git assets"`

---

## Phase 4 — Provisioning sequence

### Task 10: Pure provisioning-step builder

**Files:**
- Modify: `internal/runner/gitprovision.go`
- Test: `internal/runner/gitprovision_test.go`

- [ ] **Step 1: Write the failing test** — given config + request, the builder returns the expected ordered steps (asset writes, clone, config, checkout) parameterized by `clone_dir`.

```go
func TestBuildProvisionSteps(t *testing.T) {
	in := ProvisionInput{
		RepoURL: "https://github.com/acme/demo.git", BaseBranch: "main",
		SessionBranch: "pico/abc", CloneDir: "/sandbox/workspace",
		UserName: "pico-bot", UserEmail: "bot@x", Token: "ghs_x",
		CredentialHelper: "HELPER", PrePushHook: "HOOK",
	}
	steps := BuildProvisionSteps(in)
	joined := stepsToString(steps) // test helper: join argv per step
	// asset + token written under /sandbox/.pico
	mustContain(t, joined, "/sandbox/.pico/credential-helper")
	mustContain(t, joined, "/sandbox/.pico/token")
	// clone targets the configured dir and base branch, clean URL (no token in URL)
	mustContain(t, joined, "clone --branch main https://github.com/acme/demo.git /sandbox/workspace")
	mustNotContain(t, joined, "ghs_x@github.com") // token never in a command argv
	// git config wires the helper + hooks path + identity, repo-local
	mustContain(t, joined, "credential.helper /sandbox/.pico/credential-helper")
	mustContain(t, joined, "core.hooksPath /sandbox/.pico/hooks")
	mustContain(t, joined, "checkout -b pico/abc")
}
```

- [ ] **Step 2: Run, verify fail** → FAIL.

- [ ] **Step 3: Implement** — in `gitprovision.go`:

```go
// ProvisionStep is one sandbox exec: argv + optional stdin (used for secret/file content).
type ProvisionStep struct {
	Name  string
	Argv  []string
	Stdin []byte // written to the command's stdin (e.g. token, script bodies)
}

type ProvisionInput struct {
	RepoURL, BaseBranch, SessionBranch, CloneDir string
	UserName, UserEmail, Token                   string
	CredentialHelper, PrePushHook                string
}

func BuildProvisionSteps(in ProvisionInput) []ProvisionStep {
	pico := "/sandbox/.pico"
	helper := pico + "/credential-helper"
	hooks := pico + "/hooks"
	tokenFile := pico + "/token"
	write := func(name, path string, mode string, body []byte) ProvisionStep {
		// umask keeps secrets private; body arrives on stdin to keep it out of argv.
		return ProvisionStep{Name: name, Stdin: body,
			Argv: []string{"sh", "-c", "umask 077; mkdir -p \"$(dirname \"$1\")\" && cat > \"$1\" && chmod " + mode + " \"$1\"", "sh", path}}
	}
	gitC := func(name string, args ...string) ProvisionStep {
		return ProvisionStep{Name: name, Argv: append([]string{"git", "-C", in.CloneDir, "config"}, args...)}
	}
	return []ProvisionStep{
		write("write-helper", helper, "700", []byte(in.CredentialHelper)),
		write("write-hook", hooks+"/pre-push", "700", []byte(in.PrePushHook)),
		write("write-token", tokenFile, "600", []byte(in.Token)),
		{Name: "clone", Argv: []string{"sh", "-c",
			"PICO_GIT_TOKEN_FILE=" + tokenFile + " git -c credential.helper=" + helper +
				" clone --branch " + in.BaseBranch + " " + in.RepoURL + " " + in.CloneDir}},
		gitC("config-helper", "credential.helper", helper),
		gitC("config-hooks", "core.hooksPath", hooks),
		gitC("config-name", "user.name", in.UserName),
		gitC("config-email", "user.email", in.UserEmail),
		{Name: "checkout", Argv: []string{"git", "-C", in.CloneDir, "checkout", "-b", in.SessionBranch}},
	}
}
```
(Token is supplied to the clone via the helper + `PICO_GIT_TOKEN_FILE`, so it never appears in an argv; the test asserts that.)

- [ ] **Step 4: Run, verify pass** → PASS.

- [ ] **Step 5: Commit** — `git commit -am "feat(runner): pure provisioning-step builder"`

---

### Task 11: One-shot sandbox exec (`execOnce`)

**Files:**
- Create: `internal/runner/k8sexec.go`
- Test: covered indirectly (transport); no unit test (mirrors untested docker transport). Add a compile-time interface assertion only.

- [ ] **Step 1: Implement** `execOnce` over the one-shot server-streaming RPC:

```go
package runner

import (
	"context"
	"fmt"
	"strings"

	openshellv1 "github.com/kagent-dev/kagent/go/api/openshell/gen/openshellv1"
)

type execResult struct {
	exitCode int32
	stdout   string
	stderr   string
}

func (a *agentharnessProvisioner) execOnce(ctx context.Context, sbID, workdir string, argv []string, stdin []byte) (execResult, error) {
	cli, err := a.dialOpenShell(ctx)
	if err != nil {
		return execResult{}, err
	}
	stream, err := cli.ExecSandbox(ctx, &openshellv1.ExecSandboxRequest{
		SandboxId: sbID, Command: argv, Stdin: stdin, Workdir: workdir,
	})
	if err != nil {
		return execResult{}, err
	}
	var out, errb strings.Builder
	code := int32(-1)
	for {
		ev, recvErr := stream.Recv()
		if recvErr != nil {
			break
		}
		switch p := ev.GetPayload().(type) {
		case *openshellv1.ExecSandboxEvent_Stdout:
			out.Write(p.Stdout.GetData())
		case *openshellv1.ExecSandboxEvent_Stderr:
			errb.Write(p.Stderr.GetData())
		case *openshellv1.ExecSandboxEvent_Exit:
			code = p.Exit.GetExitCode()
		}
	}
	if code != 0 {
		return execResult{code, out.String(), errb.String()},
			fmt.Errorf("exec %q exit %d: %s", argv, code, strings.TrimSpace(errb.String()))
	}
	return execResult{code, out.String(), errb.String()}, nil
}
```
(Verify the exact `ExecSandbox` client signature and the `ExecSandboxRequest` fields — `Stdin`, `Workdir` — against the vendored kagent `openshellv1`; adjust names if they differ.)

- [ ] **Step 2: Build** — `go build ./internal/runner/` → succeeds.
- [ ] **Step 3: Commit** — `git add internal/runner/k8sexec.go && git commit -m "feat(runner): one-shot sandbox exec helper"`

---

### Task 12: Wire git config through options → provisioner

**Files:**
- Modify: `internal/runner/k8s.go` (`KubernetesOptions`, `provisionerConfig{}` literal)
- Modify: `internal/runner/k8sprovisioner_agentharness.go` (`provisionerConfig` fields)
- Modify: `internal/app/app.go` (config → options, resolving `token_file`)
- Test: `internal/app/app_test.go` (token-file resolution)

- [ ] **Step 1: Write the failing test** — token is read from `token_file` at wiring time.

```go
func TestResolveGitToken(t *testing.T) {
	f := t.TempDir() + "/tok"
	_ = os.WriteFile(f, []byte("  ghs_abc\n"), 0o600)
	got, err := resolveGitToken(f)
	if err != nil || got != "ghs_abc" {
		t.Fatalf("resolveGitToken = %q, %v", got, err)
	}
	if _, err := resolveGitToken(""); err != nil {
		t.Fatalf("empty token_file should be a no-op (no cloud), got %v", err)
	}
}
```

- [ ] **Step 2: Run, verify fail** → FAIL.

- [ ] **Step 3: Implement**
  - `resolveGitToken(path string) (string, error)`: `""` → `""`,nil; else read + `strings.TrimSpace`.
  - Add to `KubernetesOptions`: `GitTokenFile, GitUserName, GitUserEmail, GitCloneDir string`.
  - In `app.go` mapping, set them from `cfg.Runner.Kubernetes.Git`.
  - Add to `provisionerConfig`: `gitToken, gitUserName, gitUserEmail, gitCloneDir string`; populate in the `provisionerConfig{}` literal in `k8s.go` (resolve token via `resolveGitToken(opts.GitTokenFile)`; default `gitCloneDir` to `/sandbox/workspace` if empty).

- [ ] **Step 4: Run, verify pass** → PASS; `go build ./...`.
- [ ] **Step 5: Commit** — `git commit -am "feat(runner): plumb git provisioning config to provisioner"`

---

### Task 13: Run provisioning in `Provision` + set Workdir

**Files:**
- Modify: `internal/runner/k8sprovisioner_agentharness.go`
- Modify: `extensions/pi-pico` import in the runner
- Test: extend `internal/runner/gitprovision_test.go` for the resume-probe helper

- [ ] **Step 1: Write the failing test** — a pure helper `needsClone(stdoutOfGitDirProbe string) bool` (so the decision is testable without a fake gateway).

```go
func TestNeedsClone(t *testing.T) {
	if needsClone("present") { t.Fatal("existing .git should skip clone") }
	if !needsClone("") { t.Fatal("missing .git should clone") }
}
```

- [ ] **Step 2: Run, verify fail** → FAIL.

- [ ] **Step 3: Implement**
  - `needsClone(probe string) bool { return strings.TrimSpace(probe) != "present" }`.
  - Add `provisionWorkspace(ctx, sbID string, req StartRequest) error` to the provisioner:
    1. If `a.cfg.gitToken == "" || req.RepoURL == ""` → return nil (non-cloud session).
    2. Probe resume: `execOnce(ctx, sbID, "", []string{"sh","-c","[ -d "+cloneDir+"/.git ] && echo present || true"}, nil)`; if `!needsClone(res.stdout)` → return nil.
    3. Build steps: `BuildProvisionSteps(ProvisionInput{... from a.cfg + req ..., CredentialHelper: pipico.CredentialHelperScript(), PrePushHook: pipico.PrePushHookScript()})`.
    4. For each step run `execOnce(ctx, sbID, "", step.Argv, step.Stdin)`; on error wrap as `fmt.Errorf("provision %s: %w", step.Name, err)` and return (Provision's existing `defer` cleanup tears down the harness).
  - Pre-flight (host-side, before creating/using the sandbox — put near the top of `Provision`, guarded by cloud session): run `git ls-remote <repo> <baseBranch>` on the pico host using the token via `GIT_ASKPASS`/`-c credential.helper`, returning a clear error if it fails. (Extract as `preflightRemote(ctx, repoURL, baseBranch, token) error` in `gitprovision.go`; keep the exec thin, no unit test — or test the arg builder only.)
  - Call order in `Provision`: pre-flight (host) → create/ready (existing) → after the endpoint read (line ~164) and **before** building `piCmd`/exec: `if err := a.provisionWorkspace(ctx, sbID, req); err != nil { return nil, fmt.Errorf("kubernetes: provision workspace: %w", err) }`.
  - Set the pi exec `Workdir`: when `req.RepoURL != ""`, use `a.cfg.gitCloneDir` instead of `req.Workspace`/`fallbackWorkdir`.

- [ ] **Step 4: Run, verify pass** — `go test ./internal/runner/` → PASS; `go build ./...`.
- [ ] **Step 5: Commit** — `git commit -am "feat(runner): clone+configure workspace before launching pi"`

---

## Phase 5 — PR-on-push watcher

### Task 14: PR request builder + watcher

**Files:**
- Create: `internal/runner/prwatcher.go`
- Test: `internal/runner/prwatcher_test.go`

- [ ] **Step 1: Write the failing test** — the PR create payload + endpoint are built correctly; an existing PR (422/empty) is treated as "already exists".

```go
func TestBuildCreatePRRequest(t *testing.T) {
	r, err := buildCreatePRRequest("https://github.com/acme/demo.git", "pico/abc", "main", "ghs_x", "title", "body")
	if err != nil { t.Fatal(err) }
	if r.URL.String() != "https://api.github.com/repos/acme/demo/pulls" {
		t.Fatalf("url: %s", r.URL)
	}
	if r.Header.Get("Authorization") != "Bearer ghs_x" {
		t.Fatalf("auth header missing")
	}
	// body has head/base
	b, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(b), `"head":"pico/abc"`) || !strings.Contains(string(b), `"base":"main"`) {
		t.Fatalf("body: %s", b)
	}
}
```

- [ ] **Step 2: Run, verify fail** → FAIL.

- [ ] **Step 3: Implement** — `prwatcher.go`:
  - `parseOwnerRepo(url string) (owner, repo string, err error)` — handles `https://github.com/<o>/<r>.git`.
  - `buildCreatePRRequest(repoURL, head, base, token, title, body string) (*http.Request, error)` — POST `https://api.github.com/repos/{o}/{r}/pulls`, `Authorization: Bearer`, `Accept: application/vnd.github+json`, JSON `{title, head, base, body}`.
  - `WatchAndOpenPR(ctx, gitClient, repoURL, sessionBranch, baseBranch, token string)` — **poll** the remote for the session branch (host-side `git ls-remote --heads <repo> <sessionBranch>` using the token); once present, POST the PR; on `422` ("A pull request already exists") treat as success and stop. Lifecycle: started by `Provision` for a cloud session in a goroutine bound to the session context; stops on ctx cancel/teardown. **Log** what it does (open question in spec: polling is chosen for robustness; restart re-attach is out of scope for this cut — log that on startup).

- [ ] **Step 4: Run, verify pass** — `go test ./internal/runner/ -run TestBuildCreatePRRequest` → PASS. Add an `httptest` test for the 422→already-exists path.
- [ ] **Step 5: Commit** — `git commit -am "feat(runner): PR-on-push watcher for cloud sessions"`

---

## Phase 6 — Integration & smoke

### Task 15: Full build, vet, and test sweep

- [ ] **Step 1:** `go build ./...` → succeeds.
- [ ] **Step 2:** `go vet ./...` → clean.
- [ ] **Step 3:** `go test ./...` → all pass (k8s transport paths remain untested by design; builders/store/config covered).
- [ ] **Step 4:** `gofmt -l internal extensions` → empty.
- [ ] **Step 5: Commit** any fmt/vet fixes — `git commit -am "chore: build/vet/test sweep for cloud repo provisioning"`

### Task 16: Manual smoke test (documented, not automated)

- [ ] Point `runners.kubernetes.git.token_file` at a real short-lived token and add a `workspaces:` entry for a throwaway repo.
- [ ] Start a cloud session; confirm: the repo clones into `clone_dir`, pi runs in it, the agent's `git push` authenticates with no token in its commands, pushing to `main` is refused by the pre-push hook, and a PR opens for the session branch.
- [ ] Confirm resume: re-attach to the session does not re-clone.
- [ ] Record results in the PR description.

---

## Notes for the implementer

- **Verify vendored kagent API names** in Task 11 (`ExecSandbox` client method, `ExecSandboxRequest.Stdin`/`.Workdir`, event payload types) against `.scratch/kagent` / the module in `go.mod` before writing `execOnce`. The interactive path in `k8sprovisioner_agentharness.go` is the reference for the streaming API shape.
- **Keep secrets out of argv**: the token reaches the sandbox only via stdin (`write-token`) and via the credential helper at clone time. Tests assert no token appears in any command string.
- **Resume-path token staleness** (spec open question): this cut does NOT refresh the token file on resume. If you adopt short-lived tokens that can expire mid-session, add a refresh step; leave a `// TODO(token-rotation)` where the resume probe short-circuits.
- **DRY/YAGNI**: the builders (`BuildProvisionSteps`, `buildCreatePRRequest`, `SessionBranchName`, `needsClone`, `resolveGitToken`) are the testable core; keep the gRPC/HTTP transport thin and free of business logic.
