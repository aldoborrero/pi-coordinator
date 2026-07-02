package pipico

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// runHelper writes script to a temp executable file, then runs it as
// `<scriptPath> get` with gitQuery on stdin and PICO_GIT_TOKEN_FILE set.
func runHelper(script, tokenFile, gitQuery string) (string, error) {
	dir, err := os.MkdirTemp("", "cred-helper-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	scriptPath := dir + "/credential-helper"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		return "", err
	}

	cmd := exec.Command(scriptPath, "get")
	cmd.Stdin = strings.NewReader(gitQuery)
	cmd.Env = append(os.Environ(), "PICO_GIT_TOKEN_FILE="+tokenFile)
	out, err := cmd.Output()
	return string(out), err
}

func TestPrePushRejectsBaseBranch(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	zero := "0000000000000000000000000000000000000000"
	run := func(remoteRef, base string) error {
		dir := t.TempDir()
		hookPath := dir + "/pre-push"
		writeFile(t, hookPath, PrePushHookScript())
		if err := os.Chmod(hookPath, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(hookPath, "origin", "https://github.com/acme/demo.git")
		// pushing an existing local sha to remoteRef; remote_sha = zero (new branch, fast-forward ok)
		cmd.Stdin = strings.NewReader("refs/heads/x deadbeef " + remoteRef + " " + zero + "\n")
		cmd.Env = append(os.Environ(), "PICO_BASE_BRANCH="+base)
		return cmd.Run()
	}
	if err := run("refs/heads/main", "main"); err == nil {
		t.Fatalf("expected rejection pushing to base branch 'main'")
	}
	if err := run("refs/heads/pico/abc", "main"); err != nil {
		t.Fatalf("feature-branch push should be allowed: %v", err)
	}
}

func TestPrePushRestrictsToSessionBranch(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	zero := "0000000000000000000000000000000000000000"
	run := func(remoteRef string) error {
		dir := t.TempDir()
		hookPath := dir + "/pre-push"
		writeFile(t, hookPath, PrePushHookScript())
		if err := os.Chmod(hookPath, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(hookPath, "origin", "https://github.com/acme/demo.git")
		cmd.Stdin = strings.NewReader("refs/heads/x deadbeef " + remoteRef + " " + zero + "\n")
		cmd.Env = append(os.Environ(), "PICO_BASE_BRANCH=main", "PICO_SESSION_BRANCH=pico/abc")
		return cmd.Run()
	}
	if err := run("refs/heads/pico/abc"); err != nil {
		t.Fatalf("session branch push should be allowed: %v", err)
	}
	if err := run("refs/heads/other-feature"); err == nil {
		t.Fatalf("expected rejection pushing to a non-session branch")
	}
	if err := run("refs/heads/main"); err == nil {
		t.Fatalf("expected rejection pushing to base branch")
	}
}

func TestCredentialHelperEmitsToken(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	tokenFile := dir + "/token"
	writeFile(t, tokenFile, "ghs_secret")

	out, err := runHelper(CredentialHelperScript(), tokenFile, "protocol=https\nhost=github.com\n")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "username=x-access-token") || !strings.Contains(out, "password=ghs_secret") {
		t.Fatalf("helper output: %q", out)
	}
}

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
