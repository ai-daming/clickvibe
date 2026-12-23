// Package fsbox provides sandbox fixtures for tests that run scripted models.
package fsbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// nestedDenied probes a permissive profile so that profile errors and command
// failures cannot be mistaken for the host denying nested macOS sandboxes.
var nestedDenied = sync.OnceValue(func() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", "(version 1) (allow default)", "/usr/bin/true").CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	return ok && exit.ExitCode() == 71 && strings.TrimSpace(string(out)) == "sandbox-exec: sandbox_apply: Operation not permitted"
})

// UseIfNestedDenied uses the stand-in only when macOS denies a nested sandbox.
// Call it from a serial test and join all fixture runs before test cleanup.
func UseIfNestedDenied(t *testing.T, toolPath *string) bool {
	t.Helper()
	if !nestedDenied() {
		return false
	}
	t.Log("using sandbox stand-in: macOS denied the nested sandbox probe")
	Use(t, toolPath)
	return true
}

// Use installs a stand-in that executes the command following the sandbox
// wrapper's -- separator. Call it from a serial test.
func Use(t *testing.T, toolPath *string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sandbox-stand-in")
	const script = `#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    exec "$@"
  fi
  shift
done
exit 2
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := *toolPath
	*toolPath = path
	t.Cleanup(func() { *toolPath = old })
}
