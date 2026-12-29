//go:build windows

package bootstrap

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWindowsManagedLauncherContract runs on Windows hosts (and is
// cross-compiled by the Windows build check). It verifies the Windows
// managed path/launcher contract: npm puts .cmd launchers directly in the
// model-cli prefix root, while the tool-cache releases keep bin/ (gh/node)
// and cmd/ (MinGit).
func TestWindowsManagedLauncherContract(t *testing.T) {
	root := t.TempDir()
	if got := managedModelCLIBinDir(root, "codex", "windows"); got != filepath.Join(root, "managed", "model-cli", "codex") {
		t.Fatalf("Windows model-cli bin dir = %q, want prefix root", got)
	}
	if got := modelCLIPrefixBinDir(filepath.Join(root, "p"), "windows"); got != filepath.Join(root, "p") {
		t.Fatalf("Windows prefix bin dir = %q", got)
	}
	if got := managedGitBinDir(filepath.Join(root, "gitrel")); got != filepath.Join(root, "gitrel", "cmd") {
		t.Fatalf("MinGit bin dir = %q", got)
	}
	if got := managedGHBinDir(filepath.Join(root, "ghrel")); got != filepath.Join(root, "ghrel", "bin") {
		t.Fatalf("gh bin dir = %q", got)
	}
	prefix := filepath.Join(root, "prefix")
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(prefix, "codex.cmd")
	if err := os.WriteFile(launcher, []byte("@echo off\r\necho codex 0.180.0\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	found, ok := lookupLauncher("codex", prefix, "windows")
	if !ok || filepath.Base(found) != "codex.cmd" {
		t.Fatalf("lookupLauncher must recognize Windows codex.cmd: %q %v", found, ok)
	}
}
