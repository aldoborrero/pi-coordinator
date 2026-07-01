package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// parseOwnerRepo extracts the owner and repository name from a GitHub HTTPS URL.
// Accepts https://github.com/<owner>/<repo> and https://github.com/<owner>/<repo>.git.
// Returns an error for any URL that does not yield exactly owner and repo segments.
func parseOwnerRepo(repoURL string) (owner, repo string, err error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", fmt.Errorf("prwatcher: invalid repo URL %q", repoURL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("prwatcher: URL %q does not have exactly owner/repo path segments", repoURL)
	}
	owner = parts[0]
	repo = strings.TrimSuffix(parts[1], ".git")
	if repo == "" {
		return "", "", fmt.Errorf("prwatcher: empty repo name in URL %q", repoURL)
	}
	return owner, repo, nil
}

// buildCreatePRRequest constructs an *http.Request for the GitHub "create pull request" API.
// The request is not yet sent; callers attach a context before sending.
func buildCreatePRRequest(repoURL, head, base, token, title, body string) (*http.Request, error) {
	owner, repo, err := parseOwnerRepo(repoURL)
	if err != nil {
		return nil, err
	}
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls", owner, repo)

	payload := struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
	}{
		Title: title,
		Head:  head,
		Base:  base,
		Body:  body,
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("prwatcher: marshal PR body: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("prwatcher: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// createPR executes the HTTP request using client, treating 2xx and 422 (PR already
// exists) as success. Any other status code is returned as an error.
func createPR(ctx context.Context, client *http.Client, req *http.Request) error {
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("prwatcher: createPR request: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); resp.Body.Close() }()

	if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusUnprocessableEntity {
		return nil
	}

	snippet := make([]byte, 256)
	n, _ := resp.Body.Read(snippet)
	return fmt.Errorf("prwatcher: createPR unexpected status %d: %s", resp.StatusCode, snippet[:n])
}

// WatchAndOpenPR polls the remote for sessionBranch and opens a GitHub PR once the branch appears.
// It should be started as a goroutine and respects ctx cancellation.
// Push detection is by polling (simplest and robust; see plan open question).
func WatchAndOpenPR(ctx context.Context, repoURL, sessionBranch, baseBranch, token, title, body string, logger *slog.Logger) {
	logger.Info("prwatcher started; polling remote for session branch (push detection is by polling)",
		"branch", sessionBranch,
		"repo", repoURL,
	)

	owner, repo, err := parseOwnerRepo(repoURL)
	if err != nil {
		logger.Error("prwatcher: invalid repo URL", "err", err)
		return
	}

	// Build authenticated remote URL for ls-remote. The token is only used in
	// the local git command; it is NOT logged and does not enter the sandbox.
	authURL := fmt.Sprintf("https://x-access-token:%s@github.com/%s/%s.git", token, owner, repo)

	const pollInterval = 10 * time.Second
	const maxWait = 30 * time.Minute

	deadline := time.Now().Add(maxWait)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("prwatcher: context cancelled, stopping", "branch", sessionBranch)
			return
		case t := <-ticker.C:
			if t.After(deadline) {
				logger.Error("prwatcher: timed out waiting for session branch to appear", "branch", sessionBranch)
				return
			}

			out, err := exec.CommandContext(ctx, "git", "ls-remote", "--heads", authURL, sessionBranch).Output()
			if err != nil {
				// ls-remote failures are transient; keep polling.
				logger.Warn("prwatcher: ls-remote error (will retry)", "err", err)
				continue
			}
			if strings.TrimSpace(string(out)) == "" {
				// Branch not yet visible on remote.
				continue
			}

			logger.Info("prwatcher: session branch detected, opening PR", "branch", sessionBranch)
			req, err := buildCreatePRRequest(repoURL, sessionBranch, baseBranch, token, title, body)
			if err != nil {
				logger.Error("prwatcher: failed to build PR request", "err", err)
				return
			}
			if err := createPR(ctx, http.DefaultClient, req); err != nil {
				logger.Error("prwatcher: failed to create PR", "err", err)
			} else {
				logger.Info("prwatcher: PR opened (or already existed)", "branch", sessionBranch)
			}
			return
		}
	}
}
