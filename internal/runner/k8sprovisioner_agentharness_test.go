package runner

import (
	"strings"
	"testing"
)

func TestBuildAgentHarnessSpecEgress(t *testing.T) {
	specDomains := func(cfg provisionerConfig, model string) ([]string, error) {
		a := &agentharnessProvisioner{cfg: cfg}
		ah, err := a.buildAgentHarnessSpec(StartRequest{SessionID: "s", Model: model}, "pi-s")
		if err != nil {
			return nil, err
		}
		if ah.Spec.Network == nil {
			return nil, nil
		}
		return ah.Spec.Network.AllowedDomains, nil
	}

	// known provider, no config: built-in host present
	if got, err := specDomains(provisionerConfig{}, "anthropic/claude"); err != nil || !contains(got, "api.anthropic.com") {
		t.Fatalf("known provider: got=%v err=%v", got, err)
	}
	// unknown provider, no config: hard error
	if _, err := specDomains(provisionerConfig{}, "groq/llama"); err == nil {
		t.Fatalf("unknown provider without allowed_domains should error")
	}
	// unknown provider WITH configured domains: allowed, no error
	got, err := specDomains(provisionerConfig{allowedDomains: []string{"api.groq.com"}}, "groq/llama")
	if err != nil || !contains(got, "api.groq.com") {
		t.Fatalf("unknown provider with allowed_domains: got=%v err=%v", got, err)
	}
	// known provider + extra configured domain: both present, deduped
	got, err = specDomains(provisionerConfig{allowedDomains: []string{"openrouter.ai", "api.openai.com"}}, "openai/gpt")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !contains(got, "api.openai.com") || !contains(got, "openrouter.ai") {
		t.Fatalf("expected both hosts, got %v", got)
	}
	if n := countOccurrences(got, "api.openai.com"); n != 1 {
		t.Fatalf("expected api.openai.com deduped once, got %d in %v", n, got)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func countOccurrences(ss []string, s string) int {
	n := 0
	for _, x := range ss {
		if strings.EqualFold(x, s) {
			n++
		}
	}
	return n
}
