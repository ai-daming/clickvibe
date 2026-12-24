//go:build !windows

package team

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTeamCLINamesUnixForm pins the unchanged Unix recognition: exact
// basenames only, case preserved, no suffix stripping. The Windows forms
// are covered by cliname_windows_test.go.
func TestTeamCLINamesUnixForm(t *testing.T) {
	t.Parallel()
	if !isCodexCLI([]string{"/opt/bin/codex", "exec"}) || isCodexCLI([]string{"codex-wrapper"}) || isCodexCLI(nil) {
		t.Fatal("isCodexCLI Unix form changed")
	}
	if !isClaudeCLI([]string{"claude", "-p"}) || isClaudeCLI([]string{"CLAUDE.EXE"}) || isClaudeCLI([]string{"claude.cmd"}) {
		t.Fatal("isClaudeCLI Unix form changed")
	}
	if got := nativeCLIFor([]string{"/x/pi"}); got != "pi" {
		t.Fatalf("nativeCLIFor(/x/pi) = %q", got)
	}
	if got := nativeCLIFor([]string{"/x/Pi"}); got != "" {
		t.Fatalf("nativeCLIFor(/x/Pi) = %q, want empty", got)
	}
	if got := nativeCLIFor([]string{"/x/pi.cmd"}); got != "" {
		t.Fatalf("nativeCLIFor(/x/pi.cmd) = %q, want empty", got)
	}
}

// TestInstallCLIStateUnixForm pins the Unix installer: symlinked entries
// and Pi's credential copy by content.
func TestInstallCLIStateUnixForm(t *testing.T) {
	t.Parallel()
	src := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(src, []byte("model = \"gpt-5\""), 0600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "config.toml")
	if err := installCLIState("codex", "config.toml", src, dest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected a symlink entry on Unix")
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != "model = \"gpt-5\"" {
		t.Fatalf("link content: %q %v", data, err)
	}
	piAuth := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(piAuth, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	piDest := filepath.Join(t.TempDir(), "auth.json")
	if err := installCLIState("pi", "auth.json", piAuth, piDest); err != nil {
		t.Fatal(err)
	}
	info, err = os.Lstat(piDest)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatal("expected pi auth.json copied by content on Unix")
	}
}
