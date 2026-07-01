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
