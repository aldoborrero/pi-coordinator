# Cloud Repo Provisioning — Git-Proxy & L2 Hardening Notes

**Status:** Notes / future work (not scheduled)
**Date:** 2026-07-02
**Relates to:** `docs/superpowers/specs/2026-06-30-cloud-repo-provisioning-design.md`
**Prior art:** [Claude Code on the web](https://code.claude.com/docs/en/claude-code-on-the-web) — Anthropic's managed cloud sandbox solves the same problem (clone a repo, run an agent, push a branch, open a PR) and its design points at the robust endgame for two limitations we knowingly accepted.

This doc captures why the current security model is "good enough for trusted agents but not airtight," and exactly what the strong version (a GitHub proxy) looks like, so we don't have to re-derive it when/if we tackle L2.

---

## What we shipped (the current model)

Transparent native-git provisioning for the Kubernetes runner (all in `internal/runner/` + `extensions/pi-pico/`):

- **Clone + credential** — `provisionWorkspace` execs, in the sandbox: writes a credential-helper script + the token to `/sandbox/.pico/`, clones the repo with a clean remote URL, and sets repo-local `credential.helper` + `core.hooksPath`.
- **Auth** — the agent uses plain `git`; the credential helper supplies the token so it never appears in the agent's commands.
- **Branch guardrail** — a `pre-push` hook restricts pushes to the session branch `pico/<id>` (with `PICO_BASE_BRANCH`/`PICO_SESSION_BRANCH` injected via the AgentHarness env).
- **Write-back** — PR creation is **pico-side** (`App.OpenSessionPR` → `runner.OpenPR`), so the **PR-creation token never enters the sandbox**.

## The two honest limitations

1. **The push/clone token IS usable inside the sandbox.** The agent runs `bash` as the same uid as everything else, so a determined agent can read the token from the credential file, env, or another process's `/proc/<pid>/environ`. We bound the blast radius with:
   - the **egress lockdown** (the Pi sandbox can only reach github/npm/model-provider/telegram hosts, so a leaked token can't be POSTed to an arbitrary host), and
   - a **short-lived, repo-scoped token**.
   This is acceptable for a *trusted* agent (our own coding agent), not for an adversarial one.

2. **The `pre-push` branch restriction is cooperative-default.** It's a client-side git hook, bypassable with `git push --no-verify`. The server-side hard stop is **GitHub branch protection** on the base branch; the hook is defense-in-depth, not enforcement.

Neither is a bug — they're the deliberate "L1" posture from the spec's security model. This doc is about the "L2" posture for when trusted-agent assumptions no longer hold.

---

## The strong model: a GitHub proxy + scoped credentials

Claude Code on the web resolves *both* limitations at once with a git proxy. From its docs:

> "Sensitive credentials such as git credentials … are **never inside the sandbox**. Authentication is handled through a secure proxy using scoped credentials. Inside the sandbox, the git client authenticates using a custom-built **scoped credential**, which the proxy verifies and translates to your actual GitHub token."

> "Restricts git push operations to the **current working branch** for safety. Enables cloning, fetching, and PR operations while maintaining security boundaries."

The mechanism:
- The sandbox's git points at a **proxy**, not GitHub directly, and authenticates with an **opaque, session-scoped credential** (not the real token).
- The **proxy** holds the real (installation) token, verifies the scoped credential maps to this session, **enforces the branch restriction at the proxy** (unbypassable — `--no-verify` can't skip it), and forwards to GitHub.
- The real token **never enters the sandbox**, so a same-uid agent has nothing to extract.

This is the unbypassable form of what our credential-helper + `pre-push` hook approximate. Note the egress separation too: their **GitHub proxy is independent of the general egress allowlist** — GitHub traffic has its own controlled path.

---

## What building L2 for pico would take

Sketch, in rough dependency order:

1. **A GitHub proxy component.** A small HTTP(S) proxy that terminates the sandbox's git/API traffic to GitHub. Runs pico-side (or is provided by kagent/OpenShell — that's the more natural home since kagent owns the sandbox and its egress policy). Holds the real per-session installation token.
2. **Scoped in-sandbox credential.** Instead of writing the real token to `/sandbox/.pico/token`, provision an opaque session credential (e.g. a random per-session bearer the proxy recognizes). The credential helper hands *that* to git; the proxy swaps it for the real token.
3. **Route sandbox git through the proxy.** Configure `http.proxy`/`https.proxy` (or rewrite `origin` to the proxy host) in the repo-local git config during `provisionWorkspace`, instead of the direct `https://github.com/...` remote.
4. **Enforce branch restriction at the proxy.** The proxy inspects push refs and rejects anything but `pico/<id>` — replacing the client-side `pre-push` hook's role with an unbypassable check. (Keep the hook as defense-in-depth.)
5. **Lock egress to the proxy only** (ties into the deferred L2 network item in the spec): grant the sandbox github/api.github.com egress **only via the proxy path**, so native `git`/`curl`/`node` can't reach GitHub directly even with a stolen credential. This is the kagent per-binary/network policy change noted in the spec's open questions.
6. **PR creation stays pico-side** — already the case; no change.

**Tradeoffs / when it's worth it.** This is a real service to build, deploy, and operate (availability, token lifecycle, per-session credential minting/verification). It's justified when running **untrusted/adversarial agents** (prompt-injection is a live concern) or under a **compliance requirement** that the token must never be extractable. For a solo/trusted-agent setup, L1 (current) is the right cost/benefit.

Crucially, adopting L2 does **not** require redesigning L1's data model — it swaps the credential *delivery* (real token → scoped credential + proxy) and moves branch enforcement from hook to proxy. Everything upstream (config, workspace seeding, `StartRequest`, provisioning sequence shape) is unchanged.

---

## Other borrowable ideas from the same prior art

Lower-priority, but recorded so they aren't lost:

- **Environment / filesystem caching.** Claude Code snapshots the sandbox filesystem after first setup and reuses it, skipping re-clone/re-install on later sessions. pico could cache the cloned repo + installed deps per workspace to cut cold-start latency. (Their cache TTL ≈ 7 days; invalidated when setup/allowlist changes.)
- **Egress "levels" UX.** Their `None / Trusted / Full / Custom` network model is a clean way to expose our kagent egress policy per workspace/session, and maps directly onto the deferred **provider-egress** work (Azure/Ollama/OpenRouter/Groq = "Custom allowed domains").
- **Teleport-style handoff.** `--teleport` pulls a cloud session's branch into a local checkout to continue locally. Conceptually similar to a "continue this pico session locally" affordance.
- **Setup scripts vs. SessionStart hooks.** Their split — environment-level setup (cached) vs. repo-level `SessionStart` hooks (run every session) — is a useful framing for where pico's extension/bootstrap logic should live.

---

## References
- Claude Code on the web: https://code.claude.com/docs/en/claude-code-on-the-web (see "GitHub proxy", "Security proxy", "Security and isolation").
- Spec: `docs/superpowers/specs/2026-06-30-cloud-repo-provisioning-design.md` (security model; L2 open question).
- Implementation: `internal/runner/gitprovision.go`, `internal/runner/k8sprovisioner_agentharness.go` (`provisionWorkspace`), `internal/runner/prwatcher.go` (`OpenPR`), `extensions/pi-pico/` (credential-helper, pre-push hook).
