//go:build !windows

package execprep

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

func makeFIFO(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
}

func lockedNPMTimed(t *testing.T, worktree string) ([]string, string, error) {
	t.Helper()
	type result struct {
		argv []string
		dir  string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		argv, dir, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
		ch <- result{argv, dir, err}
	}()
	select {
	case r := <-ch:
		return r.argv, r.dir, r.err
	case <-time.After(3 * time.Second):
		t.Fatal("LockedNPMInstall blocked on a FIFO metadata path")
		return nil, "", nil
	}
}

// A FIFO lockfile must be refused by the bounded regular-file reader
// without blocking or following it; the entry is returned unchanged.
func TestLockedNPMInstallLockFIFO(t *testing.T) {
	worktree := t.TempDir()
	dir := filepath.Join(worktree)
	writeJSONFile(t, filepath.Join(dir, "package.json"), map[string]any{"name": "fixture", "version": "1.0.0"})
	makeFIFO(t, filepath.Join(dir, "package-lock.json"))
	argv, _, err := lockedNPMTimed(t, worktree)
	if err != nil {
		t.Fatalf("FIFO lock: unexpected error: %v", err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("FIFO lock: argv = %v, want entry unchanged", argv)
	}
}

// A FIFO hidden install record must not block or prove installed; the
// planner safely plans a restore from real checkout state.
func TestLockedNPMInstallHiddenRecordFIFO(t *testing.T) {
	worktree := t.TempDir()
	valid := map[string]map[string]any{"node_modules/ms": registryMeta("ms", "2.1.3")}
	dir := writeFixture(t, worktree, ".", valid, "")
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ms"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeFIFO(t, filepath.Join(dir, "node_modules", ".package-lock.json"))
	argv, _, err := lockedNPMTimed(t, worktree)
	if err != nil {
		t.Fatalf("FIFO hidden record: unexpected error: %v", err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("FIFO hidden record: argv = %v, want restore (FIFO never proves installed)", argv)
	}
}

// A FIFO .npmrc is refused by the bounded reader and declines automatic
// install rather than blocking.
func TestLockedNPMInstallNPMRCFIFO(t *testing.T) {
	worktree := t.TempDir()
	valid := map[string]map[string]any{"node_modules/ms": registryMeta("ms", "2.1.3")}
	dir := writeFixture(t, worktree, ".", valid, "")
	makeFIFO(t, filepath.Join(dir, ".npmrc"))
	argv, _, err := lockedNPMTimed(t, worktree)
	if err != nil {
		t.Fatalf("FIFO .npmrc: unexpected error: %v", err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("FIFO .npmrc: argv = %v, want entry unchanged", argv)
	}
}
