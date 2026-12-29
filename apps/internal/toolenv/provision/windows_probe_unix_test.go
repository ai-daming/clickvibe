//go:build !windows

package provision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func writeProbeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestWindowsProbePathsAndVersions uses executable shell fixtures named like
// the Windows binaries (.exe) so the post-extraction probe logic for the
// Windows layout (bin/node.exe, cmd/git.exe, bin/gh.exe) runs on this host.
// It does not execute a real Windows binary.
func TestWindowsProbePathsAndVersions(t *testing.T) {
	ctx := context.Background()

	// Node Windows zip is normalized into bin/ by prepare; probe expects
	// bin/node.exe, v-prefixed version and win32:<arch>.
	stageNode := t.TempDir()
	writeProbeScript(t, filepath.Join(stageNode, "bin", "node.exe"),
		`if [ "$1" = "--version" ]; then echo v26.13.0; exit 0; fi
if [ "$1" = "-p" ]; then echo win32:x64; exit 0; fi
exit 1`)
	if err := probeRelease(ctx, stageNode, toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}, "windows", "amd64"); err != nil {
		t.Fatalf("windows node probe: %v", err)
	}
	stageNodeBad := t.TempDir()
	writeProbeScript(t, filepath.Join(stageNodeBad, "bin", "node.exe"),
		`if [ "$1" = "--version" ]; then echo v26.13.0; exit 0; fi
if [ "$1" = "-p" ]; then echo linux:x64; exit 0; fi
exit 1`)
	if err := probeRelease(ctx, stageNodeBad, toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}, "windows", "amd64"); err == nil || !strings.Contains(err.Error(), "reports platform") {
		t.Fatalf("wrong platform must refuse publication, got %v", err)
	}

	// MinGit official layout: cmd/git.exe must report the pinned version.
	stageGit := t.TempDir()
	writeProbeScript(t, filepath.Join(stageGit, "cmd", "git.exe"),
		`echo "git version `+GitPinnedVersion+`"`)
	if err := probeRelease(ctx, stageGit, toolenv.Spec{Tool: toolenv.Git, Version: GitPinnedVersion}, "windows", "amd64"); err != nil {
		t.Fatalf("windows git probe: %v", err)
	}
	stageGitWrong := t.TempDir()
	writeProbeScript(t, filepath.Join(stageGitWrong, "cmd", "git.exe"), `echo "git version 0.0.0"`)
	if err := probeRelease(ctx, stageGitWrong, toolenv.Spec{Tool: toolenv.Git, Version: GitPinnedVersion}, "windows", "amd64"); err == nil || !strings.Contains(err.Error(), "expected exactly") {
		t.Fatalf("wrong git version must refuse publication, got %v", err)
	}

	// gh Windows zip flat layout: bin/gh.exe must report the pinned version.
	stageGH := t.TempDir()
	writeProbeScript(t, filepath.Join(stageGH, "bin", "gh.exe"),
		`mkdir -p "$HOME/.local/state/gh" && touch "$HOME/.local/state/gh/device-id"
echo "gh version `+GHPinnedVersion+` (test)"`)
	if err := probeRelease(ctx, stageGH, toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion}, "windows", "amd64"); err != nil {
		t.Fatalf("windows gh probe: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stageGH, ".local")); !os.IsNotExist(err) {
		t.Fatalf("probe wrote launcher state into the staged release: %v", err)
	}
	stageGHBad := t.TempDir()
	writeProbeScript(t, filepath.Join(stageGHBad, "bin", "gh.exe"), `echo "not gh"`)
	if err := probeRelease(ctx, stageGHBad, toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion}, "windows", "amd64"); err == nil || !strings.Contains(err.Error(), "expected it to start with") {
		t.Fatalf("wrong gh output must refuse publication, got %v", err)
	}
}
