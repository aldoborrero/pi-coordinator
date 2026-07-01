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
