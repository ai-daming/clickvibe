//go:build unix

package intake

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A file-typed manifest entry grants nothing unless the trusted source
// entry is a regular file: a FIFO (or any other non-regular file) in the
// controlled source never becomes a read grant. Unix-only because the
// fixture needs syscall.Mkfifo to create the non-regular entry; the
// Linux and macOS assertion is preserved unchanged.
func TestModelSandboxFileEntryRequiresRegularFile1016(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "host-codex")
	t.Setenv("CODEX_HOME", host)
	if err := os.MkdirAll(host, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(host, "auth.json"), 0o600); err != nil {
		t.Skip("FIFOs unavailable: ", err)
	}
	state := filepath.Join(dir, "cli-state", "codex")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(host, "auth.json"), filepath.Join(state, "auth.json")); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if got := cliStateLinkGrants(intakeNativeCodex, state); len(got) != 0 {
		t.Fatalf("non-regular file manifest entry granted %v, want nothing", got)
	}
}
