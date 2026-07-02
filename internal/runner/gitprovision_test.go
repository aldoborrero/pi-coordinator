package runner

import (
	"strings"
	"testing"
)

func TestSessionBranchName(t *testing.T) {
	cases := map[string]string{
		"abc123":        "pico/abc123",
		"Feature/Foo 1": "pico/feature-foo-1",
	}
	for in, want := range cases {
		if got := SessionBranchName(in); got != want {
			t.Fatalf("SessionBranchName(%q) = %q, want %q", in, got, want)
		}
	}
}

func stepsToString(steps []ProvisionStep) string {
	lines := make([]string, len(steps))
	for i, s := range steps {
		lines[i] = strings.Join(s.Argv, " ")
	}
	return strings.Join(lines, "\n")
}

func mustContain(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("expected steps to contain %q\ngot:\n%s", needle, haystack)
	}
}

func mustNotContain(t *testing.T, haystack, needle string) {
	t.Helper()
	if strings.Contains(haystack, needle) {
		t.Fatalf("steps must NOT contain %q\ngot:\n%s", needle, haystack)
	}
}

func TestNeedsClone(t *testing.T) {
	if needsClone("present") {
		t.Fatal("existing .git should skip clone")
	}
	if !needsClone("") {
		t.Fatal("missing .git should clone")
	}
	if !needsClone("  \n") {
		t.Fatal("whitespace probe should clone")
	}
}

func TestBuildProvisionSteps(t *testing.T) {
	in := ProvisionInput{
		RepoURL: "https://github.com/acme/demo.git", BaseBranch: "main",
		SessionBranch: "pico/abc", CloneDir: "/sandbox/workspace",
		UserName: "pico-bot", UserEmail: "bot@x", Token: "ghs_x",
		CredentialHelper: "HELPER", PrePushHook: "HOOK",
	}
	steps := BuildProvisionSteps(in)
	joined := stepsToString(steps)
	mustContain(t, joined, "/sandbox/.pico/credential-helper")
	mustContain(t, joined, "/sandbox/.pico/token")
	mustContain(t, joined, `clone --branch "$3" -- "$4" "$5"`)
	mustContain(t, joined, in.RepoURL)
	mustContain(t, joined, in.BaseBranch)
	mustContain(t, joined, in.CloneDir)
	mustNotContain(t, joined, in.Token) // token must never appear in any argv, in any form
	mustContain(t, joined, "credential.helper /sandbox/.pico/credential-helper")
	mustContain(t, joined, "core.hooksPath /sandbox/.pico/hooks")
	mustContain(t, joined, "checkout -b pico/abc")

	var tokenStep *ProvisionStep
	for i := range steps {
		if steps[i].Name == "write-token" {
			tokenStep = &steps[i]
		}
	}
	if tokenStep == nil || string(tokenStep.Stdin) != in.Token {
		t.Fatalf("token must be delivered via write-token Stdin, got step=%v", tokenStep)
	}
}

func TestPreflightArgs(t *testing.T) {
	joined := strings.Join(preflightArgs("https://github.com/acme/demo.git", "main"), " ")
	if !strings.Contains(joined, "ls-remote --heads https://github.com/acme/demo.git refs/heads/main") {
		t.Fatalf("args: %q", joined)
	}
	// token is supplied via env, referenced by the inline helper — never a literal in argv.
	if !strings.Contains(joined, "PICO_PREFLIGHT_TOKEN") {
		t.Fatalf("expected credential helper to reference the token env var: %q", joined)
	}
	// empty base branch => reachability check only, no refs/heads filter.
	if strings.Contains(strings.Join(preflightArgs("https://github.com/acme/demo.git", ""), " "), "refs/heads/") {
		t.Fatalf("empty base branch should not add a refs/heads filter")
	}
}

func TestTokenRefreshStep(t *testing.T) {
	s := tokenRefreshStep("ghs_new")
	// token delivered via stdin, never in argv
	if string(s.Stdin) != "ghs_new" {
		t.Fatalf("token must be in Stdin, got %q", s.Stdin)
	}
	joined := strings.Join(s.Argv, " ")
	if strings.Contains(joined, "ghs_new") {
		t.Fatalf("token must not appear in argv: %q", joined)
	}
	if !strings.Contains(joined, "/sandbox/.pico/token") {
		t.Fatalf("expected token file path in argv: %q", joined)
	}
}

func TestBuildProvisionStepsShallow(t *testing.T) {
	cloneCmd := func(shallow bool) string {
		for _, s := range BuildProvisionSteps(ProvisionInput{
			RepoURL: "https://github.com/acme/demo.git", BaseBranch: "main",
			SessionBranch: "pico/abc", CloneDir: "/sandbox/workspace", Shallow: shallow,
		}) {
			if s.Name == "clone" {
				return strings.Join(s.Argv, " ")
			}
		}
		return ""
	}
	if strings.Contains(cloneCmd(false), "--depth 1") {
		t.Fatalf("non-shallow clone should not include --depth 1")
	}
	if !strings.Contains(cloneCmd(true), "--depth 1") {
		t.Fatalf("shallow clone should include --depth 1")
	}
}
