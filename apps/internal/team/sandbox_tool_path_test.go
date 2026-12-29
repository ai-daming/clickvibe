//go:build darwin || linux

package team

import (
	"path/filepath"
	"testing"
)

func TestSandboxToolPathReturnsCurrentPlatformTool(t *testing.T) {
	old := fsboxToolPath
	t.Cleanup(func() { fsboxToolPath = old })
	if got := SandboxToolPath(); got != fsboxToolPath {
		t.Fatalf("SandboxToolPath() = %q, want current fsboxToolPath %q", got, fsboxToolPath)
	}
	// The exported accessor reads the live path, not a copy cached at init:
	// a test stand-in therefore stays consistent with the boundary builder.
	fsboxToolPath = filepath.Join(t.TempDir(), "sandbox-standin")
	if got := SandboxToolPath(); got != fsboxToolPath {
		t.Fatalf("SandboxToolPath() after change = %q, want %q", got, fsboxToolPath)
	}
}
