package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

var refUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// preflightArgs builds the `git ls-remote` argv used to validate repo access on
// the pico host before provisioning a sandbox. The token is deliberately NOT in
// the argv: an inline credential helper reads it from the PICO_PREFLIGHT_TOKEN env
// var (set by preflightRemote), keeping it off the host process command line.
func preflightArgs(repoURL, baseBranch string) []string {
	args := []string{
		"-c", "credential.helper=",
		"-c", `credential.helper=!f() { echo "username=x-access-token"; echo "password=$PICO_PREFLIGHT_TOKEN"; }; f`,
		"ls-remote", "--heads", repoURL,
	}
	if strings.TrimSpace(baseBranch) != "" {
		args = append(args, "refs/heads/"+baseBranch)
	}
	return args
}

// preflightRemote checks, on the pico host, that repoURL is reachable with the
// given token and that baseBranch exists — failing fast (before any sandbox is
// created) with a clear error. The token is passed via env, not argv.
func preflightRemote(ctx context.Context, repoURL, baseBranch, token string) error {
	cmd := exec.CommandContext(ctx, "git", preflightArgs(repoURL, baseBranch)...)
	cmd.Env = append(os.Environ(), "PICO_PREFLIGHT_TOKEN="+token, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("preflight: cannot access %s (check git token and repo): %w", repoURL, err)
	}
	if strings.TrimSpace(baseBranch) != "" && strings.TrimSpace(string(out)) == "" {
		return fmt.Errorf("preflight: base branch %q not found in %s", baseBranch, repoURL)
	}
	return nil
}

// dedupeStrings returns in with duplicates and empty entries removed, preserving
// first-seen order.
func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := in[:0:0]
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// needsClone reports whether a sandbox workspace needs to be cloned.
// probe is the trimmed stdout of a .git presence check: "present" means skip,
// anything else (empty, whitespace, error output) means clone is required.
func needsClone(probe string) bool { return strings.TrimSpace(probe) != "present" }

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

// ProvisionStep is one sandbox exec: argv plus optional stdin (used to deliver
// file/secret content out of the argv, e.g. the token or a script body).
type ProvisionStep struct {
	Name  string
	Argv  []string
	Stdin []byte
}

// ProvisionInput carries everything BuildProvisionSteps needs. Token is delivered
// via stdin + the credential helper, never embedded in an argv or the remote URL.
type ProvisionInput struct {
	RepoURL, BaseBranch, SessionBranch, CloneDir string
	UserName, UserEmail, Token                   string
	CredentialHelper, PrePushHook                string
	// Shallow requests a depth-1 clone (faster for large repos, at the cost of
	// history — the agent can't rebase against or inspect older commits).
	Shallow bool
}

const (
	picoDir            = "/sandbox/.pico"
	picoTokenFile      = picoDir + "/token"
	picoCredHelperFile = picoDir + "/credential-helper"
	picoHooksDir       = picoDir + "/hooks"
)

// writeSandboxFileStep writes body (delivered via stdin) to path with the given
// mode. Content arrives on stdin so secrets/script bodies never appear in the argv.
func writeSandboxFileStep(name, path, mode string, body []byte) ProvisionStep {
	return ProvisionStep{
		Name:  name,
		Stdin: body,
		Argv:  []string{"sh", "-c", `umask 077; mkdir -p "$(dirname "$1")" && cat > "$1" && chmod "$2" "$1"`, "sh", path, mode},
	}
}

// tokenRefreshStep rewrites just the sandbox token file. Used on resume to refresh
// a possibly-rotated token without re-cloning.
func tokenRefreshStep(token string) ProvisionStep {
	return writeSandboxFileStep("refresh-token", picoTokenFile, "0600", []byte(token))
}

// BuildProvisionSteps returns the ordered exec steps that provision the workspace.
func BuildProvisionSteps(in ProvisionInput) []ProvisionStep {
	gitCfg := func(name string, args ...string) ProvisionStep {
		return ProvisionStep{Name: name, Argv: append([]string{"git", "-C", in.CloneDir, "config"}, args...)}
	}

	cloneCmd := `PICO_GIT_TOKEN_FILE="$1" git -c credential.helper="$2" clone`
	if in.Shallow {
		cloneCmd += ` --depth 1`
	}
	cloneCmd += ` --branch "$3" -- "$4" "$5"`

	return []ProvisionStep{
		writeSandboxFileStep("write-helper", picoCredHelperFile, "0700", []byte(in.CredentialHelper)),
		writeSandboxFileStep("write-hook", picoHooksDir+"/pre-push", "0700", []byte(in.PrePushHook)),
		writeSandboxFileStep("write-token", picoTokenFile, "0600", []byte(in.Token)),
		{Name: "clone", Argv: []string{"sh", "-c", cloneCmd,
			"sh", picoTokenFile, picoCredHelperFile, in.BaseBranch, in.RepoURL, in.CloneDir}},
		gitCfg("config-helper", "credential.helper", picoCredHelperFile),
		gitCfg("config-hooks", "core.hooksPath", picoHooksDir),
		gitCfg("config-name", "user.name", in.UserName),
		gitCfg("config-email", "user.email", in.UserEmail),
		{Name: "checkout", Argv: []string{"git", "-C", in.CloneDir, "checkout", "-b", in.SessionBranch}},
	}
}
