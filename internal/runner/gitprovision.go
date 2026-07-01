package runner

import (
	"regexp"
	"strings"
)

var refUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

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
}

// BuildProvisionSteps returns the ordered exec steps that provision the workspace.
func BuildProvisionSteps(in ProvisionInput) []ProvisionStep {
	const pico = "/sandbox/.pico"
	helper := pico + "/credential-helper"
	hooks := pico + "/hooks"
	tokenFile := pico + "/token"

	// writeFile: create parent dir, write stdin to $1, chmod. Body arrives on
	// stdin so secrets/script contents never appear in the argv.
	writeFile := func(name, path, mode string, body []byte) ProvisionStep {
		return ProvisionStep{
			Name:  name,
			Stdin: body,
			Argv:  []string{"sh", "-c", `umask 077; mkdir -p "$(dirname "$1")" && cat > "$1" && chmod "$2" "$1"`, "sh", path, mode},
		}
	}
	gitCfg := func(name string, args ...string) ProvisionStep {
		return ProvisionStep{Name: name, Argv: append([]string{"git", "-C", in.CloneDir, "config"}, args...)}
	}

	return []ProvisionStep{
		writeFile("write-helper", helper, "0700", []byte(in.CredentialHelper)),
		writeFile("write-hook", hooks+"/pre-push", "0700", []byte(in.PrePushHook)),
		writeFile("write-token", tokenFile, "0600", []byte(in.Token)),
		{Name: "clone", Argv: []string{"sh", "-c",
			`PICO_GIT_TOKEN_FILE="$1" git -c credential.helper="$2" clone --branch "$3" -- "$4" "$5"`,
			"sh", tokenFile, helper, in.BaseBranch, in.RepoURL, in.CloneDir}},
		gitCfg("config-helper", "credential.helper", helper),
		gitCfg("config-hooks", "core.hooksPath", hooks),
		gitCfg("config-name", "user.name", in.UserName),
		gitCfg("config-email", "user.email", in.UserEmail),
		{Name: "checkout", Argv: []string{"git", "-C", in.CloneDir, "checkout", "-b", in.SessionBranch}},
	}
}
