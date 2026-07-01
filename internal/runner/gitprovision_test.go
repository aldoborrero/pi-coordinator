package runner

import "testing"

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
