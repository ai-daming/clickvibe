package intake

import (
	"strings"
	"testing"
)

func TestSanitizeSecretsPreservesFormatting(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "github_live_token_value_x")
	in := "line1 /a/b.md\nline2 github_live_token_value_x bearer abc.def.ghi"
	got := SanitizeSecrets(in)
	if strings.Contains(got, "github_live_token_value_x") || strings.Contains(got, "bearer abc") {
		t.Fatalf("secrets must be redacted: %q", got)
	}
	if strings.Count(got, "\n") != strings.Count(in, "\n") {
		t.Fatalf("line structure must be preserved: %q", got)
	}
	if !strings.Contains(got, "line1 /a/b.md") {
		t.Fatalf("informative text must be preserved: %q", got)
	}
}
