// Package sandboxtest contains fixtures for tests that exercise Team launches.
package sandboxtest

import (
	"os"
	"path/filepath"
	"testing"
)

// SetStandin replaces the sandbox executable for a serial test and restores
// it at cleanup. Team still validates and builds its normal sandbox argv.
func SetStandin(t *testing.T, toolPath *string) {
	t.Helper()
	standin := filepath.Join(t.TempDir(), "sandbox-standin")
	const script = `#!/bin/sh
while [ "$1" != "--" ]; do shift || exit 2; done
shift
exec "$@"
`
	if err := os.WriteFile(standin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := *toolPath
	*toolPath = standin
	t.Cleanup(func() { *toolPath = old })
}

// UseIfNestedDenied installs the stand-in only when the host explicitly
// denies applying a nested macOS sandbox. A caller using t.Parallel must
// first check that this function returned false.
func UseIfNestedDenied(t *testing.T, toolPath *string) bool {
	t.Helper()
	if !nestedSandboxDenied() {
		return false
	}
	t.Log("using sandbox stand-in: macOS denied the nested sandbox probe")
	SetStandin(t, toolPath)
	ProvideProvableGit(t)
	return true
}
