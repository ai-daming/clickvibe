package intake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

func TestPiGitReadFailureRetainsBoundedRedactedCause(t *testing.T) {
	dir := t.TempDir()
	git := filepath.Join(dir, "git")
	if err := os.WriteFile(git, []byte("#!/bin/sh\nprintf '%s\\n' 'HTTP 503 git transport unavailable' 'Authorization: Bearer secret-fixture' >&2\nexit 17\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	p := NewPiAgent(PiOptions{})
	err := p.git(t.Context(), "", "fetch")
	if err == nil || !strings.Contains(err.Error(), "HTTP 503 git transport unavailable") ||
		strings.Contains(err.Error(), "secret-fixture") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("git read failure cause = %v", err)
	}
}
