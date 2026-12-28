package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSandboxArgvReadShape proves the exported read-grant form produces the
// same wrapped argv shape as SandboxArgv off macOS (the readable list is
// accepted and ignored there), so callers can compose read grants
// unconditionally (#1016).
func TestSandboxArgvReadShape(t *testing.T) {
	dir := t.TempDir()
	writable := []string{filepath.Join(dir, "tmp")}
	readable := []string{filepath.Join(dir, "cache")}
	base, err := SandboxArgv([]string{"/bin/sh", "-c", "true"}, dir, writable)
	if err != nil {
		t.Skipf("filesystem isolation unavailable on this host: %v", err)
	}
	got, err := SandboxArgvRead([]string{"/bin/sh", "-c", "true"}, dir, writable, readable)
	if err != nil {
		t.Fatalf("SandboxArgvRead: %v", err)
	}
	if len(got) != len(base) {
		t.Fatalf("argv length changed with read grants: %d vs %d", len(got), len(base))
	}
	for i := range base {
		if got[i] != base[i] {
			t.Fatalf("argv[%d] changed: %q vs %q", i, got[i], base[i])
		}
	}
}

// TestSandboxCommandMissingToolRefusesAndRecovers is the failure-path pair
// (#1016): with the isolation facility missing, the same normal entry
// refuses to start the command and names the missing component, and after
// the facility is back the identical entry constructs the isolated launch
// again — there is no silent unwrapped fallback in either direction.
func TestSandboxCommandMissingToolRefusesAndRecovers(t *testing.T) {
	orig := fsboxToolPath
	missing := filepath.Join(t.TempDir(), "no-such-sandbox")
	t.Cleanup(func() { fsboxToolPath = orig })

	fsboxToolPath = missing
	cmd, _, err := sandboxCommandReadOnly(t.Context(), []string{"/bin/sh", "-c", "true"}, t.TempDir(), nil, nil, false, false)
	if err == nil {
		t.Fatalf("missing sandbox tool: launch constructed anyway: %v", cmd)
	}
	if cmd != nil {
		t.Fatalf("missing sandbox tool: command returned alongside error")
	}
	if !strings.Contains(err.Error(), "filesystem isolation") {
		t.Fatalf("error does not name the boundary: %v", err)
	}
	if !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Fatalf("error does not name the missing component: %v", err)
	}

	// Recovery: a present, executable facility lets the same entry build
	// the isolated argv again.
	fake := filepath.Join(t.TempDir(), "sandbox-tool")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fsboxToolPath = fake
	cmd, _, err = sandboxCommandReadOnly(t.Context(), []string{"/bin/sh", "-c", "true"}, t.TempDir(), nil, nil, false, false)
	if err != nil {
		t.Fatalf("recovery through the same entry: %v", err)
	}
	if cmd == nil || len(cmd.Args) == 0 {
		t.Fatalf("recovery: no isolated command built")
	}
	if !strings.Contains(strings.Join(cmd.Args, " "), "/bin/sh") {
		t.Fatalf("recovery: inner argv missing: %v", cmd.Args)
	}
}
