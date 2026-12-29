//go:build darwin || linux

package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSandboxLaunchEntryRefusalAndRecovery proves the isolated-launch entry
// refuses to start when the platform boundary cannot be established — no
// command, a cause naming the missing component — and that after the
// component is restored the same entry through the same argv builds again
// (#1016).
func TestSandboxLaunchEntryRefusalAndRecovery(t *testing.T) {
	work := t.TempDir()
	old := fsboxToolPath
	defer func() { fsboxToolPath = old }()

	fsboxToolPath = filepath.Join(work, "missing-sandbox-tool")
	cmd, waitStarted, err := sandboxCommandReadOnly(t.Context(), []string{"/bin/sh", "-c", "true"}, work, []string{work}, nil, false, false, false)
	if err == nil || cmd != nil || waitStarted != nil {
		t.Fatalf("missing sandbox tool: cmd=%v err=%v, want refusal before start", cmd, err)
	}
	if !strings.Contains(err.Error(), "filesystem isolation") {
		t.Fatalf("refusal cause does not name the boundary: %v", err)
	}

	// Recovery: with the boundary component present and executable, the
	// same entry builds the same launch again.
	fake := filepath.Join(work, "fake-sandbox-tool")
	writeExecutableFile(t, fake)
	fsboxToolPath = fake
	cmd, waitStarted, err = sandboxCommandReadOnly(t.Context(), []string{"/bin/sh", "-c", "true"}, work, []string{work}, nil, false, false, false)
	if err != nil || cmd == nil {
		t.Fatalf("recovery with the sandbox tool present: cmd=%v err=%v", cmd, err)
	}
	if len(cmd.Args) == 0 || !strings.HasSuffix(cmd.Args[0], "fake-sandbox-tool") {
		t.Fatalf("recovered command does not run inside the boundary: %v", cmd.Args)
	}
	if waitStarted == nil {
		t.Fatalf("recovered command lost its started hook")
	}
}

func writeExecutableFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}
