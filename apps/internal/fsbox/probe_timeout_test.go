//go:build linux

package fsbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAvailableProbeHangIsBounded covers the hung-probe failure path: a
// host that accepts the sandbox launch but then hangs must fail Available
// within the 10s bound — never block the caller. The fake payload's
// `sleep` child survives the context kill and holds the stdout/stderr
// pipes open, exactly the pipe-drain hang that would defeat a plain
// CommandContext wait (found live, Issue #1017).
func TestAvailableProbeHangIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("hang bound test needs the full schedule")
	}
	fake := filepath.Join(t.TempDir(), "bwrap-hang")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nsleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := toolPath
	toolPath = fake
	defer func() { toolPath = old }()
	start := time.Now()
	err := Available()
	if err == nil || !strings.Contains(err.Error(), "did not finish within 10s") {
		t.Fatalf("want the hung-probe diagnostic, got: %v", err)
	}
	if errors.Is(err, ErrNotEnforced) {
		t.Fatalf("a hang is not an enforcement verdict: %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("probe not bounded: %v", d)
	}
	if !strings.Contains(err.Error(), "Do not start the command without isolation") {
		t.Fatalf("hung-probe diagnostic missing the closed-fallback directive: %v", err)
	}
}
