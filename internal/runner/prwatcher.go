package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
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

// createPR executes the HTTP request using client.
// On 2xx it parses the response JSON for html_url and returns (url, false, nil).
// On 422 (PR already exists) it returns ("", true, nil).
// Any other status is returned as an error.
func createPR(ctx context.Context, client *http.Client, req *http.Request) (prURL string, alreadyExists bool, err error) {
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return "", false, fmt.Errorf("prwatcher: createPR request: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnprocessableEntity {
		return "", true, nil
	}

	if resp.StatusCode/100 == 2 {
		var result struct {
			HTMLURL string `json:"html_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return "", false, fmt.Errorf("prwatcher: createPR decode response: %w", err)
		}
		return result.HTMLURL, false, nil
	}

	snippet := make([]byte, 256)
	n, _ := resp.Body.Read(snippet)
	return "", false, fmt.Errorf("prwatcher: createPR unexpected status %d: %s", resp.StatusCode, snippet[:n])
}

// lookupExistingPR fetches the first open PR for the given head branch and returns its html_url.
// Returns ("", nil) if no open PR is found. The fallback URL is returned by the caller.
func lookupExistingPR(ctx context.Context, client *http.Client, owner, repo, head, token string) (string, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls?head=%s:%s&state=open", owner, repo, owner, head)
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return "", fmt.Errorf("prwatcher: build lookup request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("prwatcher: lookup PR request: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); resp.Body.Close() }()

	if resp.StatusCode/100 != 2 {
		snippet := make([]byte, 256)
		n, _ := resp.Body.Read(snippet)
		return "", fmt.Errorf("prwatcher: lookup PR unexpected status %d: %s", resp.StatusCode, snippet[:n])
	}

	var prs []struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&prs); err != nil {
		return "", fmt.Errorf("prwatcher: lookup PR decode response: %w", err)
	}
	if len(prs) == 0 {
		return "", nil
	}
	return prs[0].HTMLURL, nil
}

// OpenPR creates a GitHub pull request for head->base and returns its URL.
// If a PR already exists for head, it looks up and returns the existing PR's URL.
func OpenPR(ctx context.Context, client *http.Client, repoURL, head, base, token, title, body string) (string, error) {
	owner, repo, err := parseOwnerRepo(repoURL)
	if err != nil {
		return "", err
	}

	req, err := buildCreatePRRequest(repoURL, head, base, token, title, body)
	if err != nil {
		return "", err
	}

	prURL, alreadyExists, err := createPR(ctx, client, req)
	if err != nil {
		return "", err
	}

	if !alreadyExists {
		return prURL, nil
	}

	// PR already exists — look it up.
	existing, err := lookupExistingPR(ctx, client, owner, repo, head, token)
	if err != nil {
		return "", err
	}
	if existing == "" {
		// Lookup yielded nothing; return the list page as a non-fatal fallback.
		return fmt.Sprintf("https://github.com/%s/%s/pulls", owner, repo), nil
	}
	return existing, nil
}
