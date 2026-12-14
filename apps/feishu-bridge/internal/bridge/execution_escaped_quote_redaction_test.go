package bridge

import (
	"strings"
	"testing"
)

// Issue #486, Lead follow-up: shell-escaped quoted values in legacy rows
// (…KEY = \"secret\" spellings) used to end the plain value scan at the
// quote itself, leaving the secret behind the mask. The redaction must mask
// the complete synthetic value, keep the adjacent readable arguments, and
// stay idempotent under repeated rendering (legacy replay renders the same
// text through the Bridge pass and the app render pass).

func TestRedactCredentialsShellEscapedQuotedValues(t *testing.T) {
	cases := []string{
		`grep -rn "API_KEY = \"sk-live-synthetic-value-42\"" /abs/apps`,
		`grep -rn "API_KEY = \"sk-live-synthetic-value-42\"" apps/daemon`,
		`read password=\"hunter2 synthetic9\" apps/config.yaml then keepme`,
		`grep "token=\"ghp_liveabcdefghijklmnopqrstuvwxyz\"" internal/runner.go:42 keepme`,
		`echo password=\"short\" extra`,
	}
	for _, in := range cases {
		once := RedactCredentials(in)
		if strings.Contains(once, "sk-live-synthetic-value-42") ||
			strings.Contains(once, "hunter2") ||
			strings.Contains(once, "ghp_live") ||
			strings.Contains(once, "short\"") && in == cases[4] && strings.Contains(once, `"short"`) {
			t.Fatalf("RedactCredentials(%q) = %q keeps the secret", in, once)
		}
		if strings.Contains(once, "synthetic9") || strings.Contains(once, "abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("RedactCredentials(%q) = %q keeps part of the secret", in, once)
		}
		// Adjacent readable arguments survive the mask.
		for _, want := range adjacentFragments(in) {
			if !strings.Contains(once, want) {
				t.Fatalf("RedactCredentials(%q) = %q loses %q", in, once, want)
			}
		}
		// Repeated rendering (legacy replay) is a fixed point.
		if twice := RedactCredentials(once); twice != once {
			t.Fatalf("repeated RedactCredentials changed %q into %q", once, twice)
		}
	}
}

// adjacentFragments lists the readable non-secret arguments each fixture
// must retain next to the mask.
func adjacentFragments(in string) []string {
	switch {
	case strings.Contains(in, `/abs/apps`):
		return []string{"/abs/apps"}
	case strings.Contains(in, "apps/daemon"):
		return []string{"apps/daemon"}
	case strings.Contains(in, "apps/config.yaml"):
		return []string{"apps/config.yaml then keepme"}
	case strings.Contains(in, "internal/runner.go"):
		return []string{"internal/runner.go:42 keepme"}
	default:
		return []string{"extra"}
	}
}
