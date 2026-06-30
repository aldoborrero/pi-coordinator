# Cloud Repo Provisioning for the Kubernetes (AgentHarness) Runner

**Status:** Design / approved for planning
**Date:** 2026-06-30
**Scope:** pico (pi-coordinator) — Kubernetes runner only

## Problem

pico runs pi agent sessions through several runners. Today every runner treats a
"workspace" as a **local filesystem path** that already contains the repository:

- **local** runs pi with `cmd.Dir = req.Workspace`.
- **worktree** creates a git worktree from an already-present local repo.
- **docker** bind-mounts the host workspace (and the git dir) into the container.

The **Kubernetes / AgentHarness runner has no source story at all**: the sandbox
starts empty, `req.Workspace` is passed only as the exec `Workdir`, and nothing
mounts or clones a repository. There is also **no GitHub integration anywhere** in
the codebase — no remote clone, no token handling, no `git fetch`/`clone` from a
URL.

So running a cloud session against a real repository — clone it, let pi work, push
the result back — is entirely new capability for the cloud path. This document
specifies it.

## Goals

- A cloud (k8s) session can be started against a configured repository, which is
  cloned into the sandbox before pi launches.
- The agent works in the cloned repo on a per-session branch.
- The agent can push that branch and have a pull request opened — using **plain
  `git`**, with auth/policy/progress/PR wiring woven in transparently.
- Fail fast and cleanly on provisioning errors (bad token, missing repo/branch).

## Non-goals

- Minting GitHub credentials. A usable git token is **assumed available** to pico
  via config/secret (GitHub App installation token, PAT, or deploy key). Token
  acquisition/refresh is out of scope.
- Per-session repo/branch picker UX in Telegram (repos are declared in config and
  selected via the existing workspace-selection flow).
- Changes to the other runners (local/worktree/docker), which already have a repo.
- Changes to kagent. The existing Pi sandbox policy already grants GitHub and
  `api.github.com` egress and a writable `/sandbox`, which is all this needs.
- Hard, unbypassable in-sandbox enforcement against an adversarial agent (see
  "Security model"); the design targets cooperative agents with a server-side
  hard stop, and notes the network-layer option as future work.

## Key decisions and rationale

1. **Provisioning is exec-into-sandbox, driven by pico-Go.** The AgentHarness CRD
   exposes only Image/Env/Network/ModelConfigRef/Extensions — **no volumes or init
   containers** pico can attach. The canonical Kubernetes pattern (a git-sync/clone
   init container populating a shared volume) is therefore unreachable through this
   gateway. pico already holds an OpenShell exec channel to the sandbox (it is how
   the models.json bootstrap runs); provisioning reuses it. Doing it in pico-Go
   keeps it fail-fast and unit-testable.

2. **Workspace → repo mapping.** A cloud workspace has no local path to discover,
   so cloud workspaces are *declared* in config: each maps to a repo URL + default
   branch. This extends the existing "pick a workspace" UX rather than adding a new
   surface.

3. **Write-back (push + PR) is in scope**, so git auth must work for `push` from
   inside the sandbox, not just a throwaway clone.

4. **Transparent native-git integration instead of a custom tool.** Rather than
   exposing custom `push`/`open_pr` tools (which the agent can bypass by shelling
   out to native `git`), the agent uses **pure `git`** and pico weaves behavior
   into git's own extension points. This dissolves the "how do we stop the agent
   using native git" problem: native git *is* the integration surface.

5. **Cooperative-default enforcement (L1) + GitHub branch protection** as the
   server-side hard stop for `main`. Hard in-sandbox enforcement (L2, per-binary
   egress lockdown) is deferred.

## Security model (stated honestly)

The sandbox runs the agent's `bash` tool as the **same uid** as everything else.
Therefore **any credential usable in-sandbox is reachable by a determined agent**
(via a file, an env var, or another process's `/proc/<pid>/environ`). The design
does not pretend otherwise:

- **Transparency is fully achievable**: the token never appears in any command the
  agent issues or in its context, because git's credential helper supplies it.
- **Secrecy from a determined same-uid agent is not achievable** for the push
  token, which must be usable in-sandbox for `git push` to work. The blast radius
  is bounded by (a) the **egress lockdown** — the sandbox can only reach
  github/npm/model-provider/telegram hosts, so a leaked token cannot be exfiltrated
  to an arbitrary host — and (b) using a **short-lived, repo-scoped token**.
- The **PR-creation token stays outside the sandbox** entirely (PRs are opened by
  pico, see below).
- `git push --no-verify` bypasses the `pre-push` hook, so branch-policy enforcement
  via the hook is cooperative-default, not a hard stop. **GitHub branch protection
  on `main`** is the real hard stop and is recommended alongside this feature.

## Architecture

This is a pico-only feature on the Kubernetes runner (`agentharnessProvisioner`).
It inserts one new phase into the existing provisioning flow:

```
create AgentHarness CR → wait Ready → [NEW: provision workspace] → exec pi (workdir = clone dir)
```

By the time the harness is Ready, kagent's Pi backend has already written
`models.json`/`settings.json`. The new phase runs as `ExecSandbox` calls over the
OpenShell channel pico already holds.

### Transparent git integration (the spine)

The agent uses **pure `git`** (and `gh` if it chooses). Behavior is woven in via
git's native extension points:

- **Auth → custom `credential.helper`.** A small helper program is installed in the
  sandbox and configured as `credential.helper`. When the agent runs `git push`,
  git invokes the helper, which supplies the token. The agent's commands never
  contain the token.
- **Policy + progress → `pre-push` hook** (via `core.hooksPath`). On every push the
  hook rejects pushes to the base/`main` branch and force-pushes, and emits trace
  events to the session's Telegram stream.
- **PR creation → pico-side.** Git has **no `post-push` hook**, so PR creation
  cannot ride a git hook. Instead, pico observes a successful push of the session
  branch (from the session's event stream, which already carries the agent's tool
  output, and/or by polling the remote) and opens/updates the PR via the GitHub API
  **from outside the sandbox**. The PR token therefore never enters the sandbox. The
  watcher's lifecycle is tied to the session: it starts when provisioning completes
  and stops on session teardown. Its push-detection mechanism, and whether it must
  survive a pico restart (re-attach to live sessions on startup), are called out in
  Open questions.

### Clone target

The repo is cloned into `/sandbox/workspace` (configurable). It must be under
`/sandbox` because the Pi sandbox filesystem policy makes `/sandbox` and `/tmp`
writable but **not** `/workspace` or `/home/pi`. The transparent-git assets live
under `/sandbox/.pico/`. pi's session workdir is the clone dir.

## Config & data model

New config under the kubernetes runner:

```yaml
runners:
  kubernetes:
    # ... existing fields ...
    git:
      token_file: /var/run/secrets/pico/git-token   # resolved at provision time
      user_name:  "pico-bot"                          # commit/author identity
      user_email: "pico-bot@users.noreply.github.com"
      clone_dir:  /sandbox/workspace                  # writable per Pi sandbox policy
    workspaces:
      - name: pi-coordinator
        repo: https://github.com/aldoborrero/pi-coordinator.git
        default_branch: main
      - name: kagent
        repo: https://github.com/aldoborrero/kagent.git
        default_branch: main
```

- The token is read from `token_file` **at provision time** and passed into the
  sandbox via exec stdin only — never placed in the AgentHarness CR spec (which is
  stored in etcd and broadly readable).
- **Workspaces are store-backed, not config-backed, in this codebase.** A
  workspace is a row in the SQLite `workspaces` table, and the session-start flow
  selects a workspace by id (`GetSelectableWorkspace`). A cloud workspace has no
  local path to discover, so it must exist in the store to be selectable. The
  reconciliation: add `repo_url` and `default_branch` columns to the `workspaces`
  table (via the existing `ensureColumn` migration pattern), and a startup sync
  upserts each `runners.kubernetes.workspaces` config entry into the store with
  those fields (idempotent, keyed by name). Config is the *declaration source*;
  the store is the *runtime source*. The existing selection UX is unchanged.
- At `StartRequest` construction (k8s path) the app reads `repo_url`/`default_branch`
  from the **selected workspace row** and sets three fields on `StartRequest`:
  `RepoURL`, `BaseBranch`, `SessionBranch`. `SessionBranch` is `pico/<session-id>`
  — the session id sanitized to a valid git ref — and this exact spelling is used
  everywhere below. A workspace with an empty `repo_url` selected under the k8s
  runner is a clear error ("workspace not configured for cloud"). The runner stays
  config-light: it receives these on `StartRequest`, keeping `Provision` testable.
- `clone_dir` (config; default `/sandbox/workspace`) is **authoritative**: all
  references to `/sandbox/workspace` in the sequence below read from `clone_dir`,
  not a literal.
- The session store persists `RepoURL`, `BaseBranch`, `SessionBranch`, and the
  clone dir alongside the session row (analogous to the existing
  `WorktreeBranch`/`BaseCommit` fields), so resume/reconnect and PR-on-push know
  what to push without re-deriving.

## Provisioning sequence (pico-Go)

Run after the harness is Ready and before pi launches:

1. **Pre-flight.** pico-side `git ls-remote <repo> <base-branch>` using the token,
   to fail fast on a bad token, missing repo, or missing branch. On failure: report
   to Telegram and tear down the harness (no half-provisioned session).
2. **Install transparent-git assets** under `/sandbox/.pico/`: the credential-helper
   program, the `pre-push` hook, and the token file (`chmod 600`, written via exec
   stdin). The credential helper reads the token from this file.
3. **Clone** into `/sandbox/workspace`, authenticating via the helper. Full clone by
   default (pico's existing rebase/diff gitops want history). Shallow is a noted
   future toggle.
4. **Wire git config** (repo-local): `credential.helper` → the installed helper;
   `core.hooksPath` → `/sandbox/.pico/hooks`; `user.name`/`user.email` from config.
5. **Create session branch:** `git checkout -b pico/<session-id>`.
6. **Launch pi** with workdir `/sandbox/workspace`.

**Resume / idempotency.** Reconnecting to an existing session must not re-clone over
the agent's work-in-progress. The provisioner probes: if `<clone_dir>/.git` already
exists, it skips steps 2–5 and re-execs pi. We do **not** auto-`fetch` on resume (it
could clobber uncommitted state). One consequence to decide in the plan: skipping
step 2 means a resumed session keeps the token file written at first provision,
which may be stale if the token has since rotated/expired — see the token-rotation
open question. The plan must choose explicit resume-path token behavior (refresh the
token file on resume vs. accept staleness for the first cut).

## Artifacts & repos

| Artifact | Lang | Location | Role |
|---|---|---|---|
| k8s runner provisioning | Go | pico `internal/runner/` | config, `StartRequest` fields, provisioning sequence, PR-on-push watcher |
| transparent-git assets | shell | pico `extensions/pi-pico/` | credential-helper script + `pre-push` hook, installed into the sandbox by provisioning |
| Pi sandbox image | — | image build | unchanged for git; continues to bake `pi-trace` |

Note: with the transparent approach, `extensions/pi-pico/` holds **asset files**
(scripts installed into the sandbox), **not** a pi-extension that registers tools.
The custom `push`/`open_pr` tools considered earlier are replaced by native git +
transparent wiring.

## Error handling

- **Pre-flight / provisioning errors** (bad/expired token, repo not found, network,
  missing branch): reported to Telegram with a clear message; the harness is torn
  down; no session is left half-provisioned.
- **Duplicate/dirty session branch** is avoided by the unique `pico/<session-id>`
  name and the resume skip-clone path.
- **Push policy rejections** (push to base/`main`, force-push) surface to the agent
  as ordinary `git` errors from the `pre-push` hook.
- **PR creation failures** (API error) are reported by the pico-side watcher; an
  already-existing PR for the branch is returned/updated, not treated as an error.

## Testing

- **pico-Go:** table tests for command/asset construction (clone args, git config
  commands, branch derivation, token-file content) and for the provisioning
  sequence against a fake OpenShell exec — no network. Resume/skip-clone path
  covered. PR-on-push watcher tested against a mocked GitHub API and a synthetic
  push event.
- **Assets:** the credential-helper and `pre-push` hook scripts get their own unit
  tests and pass `shellcheck` (reject base-branch push, reject force-push, emit the
  expected credential output).
- **Smoke:** one manual end-to-end against a real test repo — clone → agent edits →
  `git push` → PR appears.

## Open questions / future work

- **Push-event notification channel.** The exact mechanism by which pico detects a
  successful session-branch push (parsing the agent's streamed tool output for a
  push marker vs. polling the remote for the branch) is an implementation detail to
  finalize in the plan. Polling is simplest and most robust; a hook-emitted marker
  on the existing stream is lower-latency. The plan should also decide whether the
  watcher re-attaches to live sessions after a pico restart, or only runs for
  sessions started in the current process.
- **L2 network-layer enforcement.** Restrict github/`api.github.com` egress to a
  single dedicated helper binary (with `git`/`curl`/`node` denied github egress) so
  native push is blocked at the network layer even for an adversarial agent. This
  requires a per-binary egress policy change in kagent and a compiled helper —
  deferred until untrusted agents or a compliance requirement make it necessary.
- **Shallow clone toggle** for large repos.
- **Token rotation:** if installation tokens are short-lived (~1h) and a session
  outlives the token, the credential helper may need a refresh path (e.g., a
  callback to pico for a fresh token). Out of scope for the first cut; note for the
  plan.
