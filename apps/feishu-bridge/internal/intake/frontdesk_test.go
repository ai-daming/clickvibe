package intake

import (
	"os"
	"path/filepath"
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

func TestIntakePiFailureKeepsStderrPrivate(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakepi")
	script := "#!/bin/sh\nprintf 'provider stderr contains a private value' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{})
	p.bin = bin
	_, err := p.runPi(t.Context(), t.TempDir(), piDedupeArgs(p.model), "p", nil, nil, nil)
	if err == nil || !strings.HasSuffix(err.Error(), "(exit 1)") || strings.Contains(err.Error(), "provider stderr") {
		t.Fatalf("intake/dedupe must keep the generic stderr-free reason, got %v", err)
	}
}
