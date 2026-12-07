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
