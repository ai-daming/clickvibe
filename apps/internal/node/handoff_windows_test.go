//go:build windows

package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// handoffChildEnv marks the helper process that plays the team child in
// TestWindowsSlotHandoff.
const handoffChildEnv = "CV_TEST_HANDOFF_CHILD"

// TestWindowsSlotHandoff drives the production Windows handoff: the parent
// starts a helper child through startTeamProcess, releases its own slot
// copy, and the child — holding only the inherited handle — keeps the slot
// exclusively until told to let go. To prove the child inherited only the
// slot lock and never runner.lock, the parent closes its runner.lock copy
// once the child is ready and immediately reopens it: that can only
// succeed if the live child holds no second handle on it.
func TestWindowsSlotHandoff(t *testing.T) {
	if os.Getenv(handoffChildEnv) != "" {
		handoffChild(t)
		return
	}
	dir := t.TempDir()
	slot := filepath.Join(dir, "work.team")
	lock, err := openSlotFile(slot, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	runnerPath := filepath.Join(dir, "runner.lock")
	runner, err := openSlotFile(runnerPath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsSlotHandoff$")
	cmd.Env = append(os.Environ(),
		handoffChildEnv+"=1",
		"CV_TEST_HANDOFF_SLOT="+slot,
		"CV_TEST_HANDOFF_READY="+filepath.Join(dir, "ready"),
		"CV_TEST_HANDOFF_DONE="+filepath.Join(dir, "done"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := startTeamProcess(cmd, lock); err != nil {
		t.Fatal(err)
	}
	lock.Close() // the child alone must own the slot from here on

	waitForSlotReady(t, filepath.Join(dir, "ready"), 15*time.Second)

	// Parent copy closed and child live: a second writer must be refused.
	if busy, err := openSlotFile(slot, os.O_RDWR, 0600); err == nil {
		busy.Close()
		t.Fatal("child did not keep the slot exclusively")
	} else if !slotOpenBusy(err) {
		t.Fatalf("expected sharing violation, got %v", err)
	}
	if err := os.Remove(slot); err == nil {
		t.Fatal("active slot was deletable while the child held it")
	}

	// The live child holds only the inherited slot lock. If it had also
	// inherited runner.lock, this reopen would fail while it runs.
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openSlotFile(runnerPath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("runner.lock still held by someone after parent close: %v", err)
	}
	reopened.Close()

	if err := os.WriteFile(filepath.Join(dir, "done"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child exit: %v", err)
	}
	free, err := openSlotFile(slot, os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("slot not reclaimed after child exit: %v", err)
	}
	free.Close()
}

// TestWindowsHandoffNonexistentCommandErrors hands a real, open slot lock
// to a command that cannot exist. startTeamProcess must report an error,
// and no leaked duplicate may survive: after the caller closes its own
// copy, the file must be immediately reopenable.
func TestWindowsHandoffNonexistentCommandErrors(t *testing.T) {
	dir := t.TempDir()
	slot := filepath.Join(dir, "work.team")
	lock, err := openSlotFile(slot, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(dir, "definitely-missing-child.exe"))
	if err := startTeamProcess(cmd, lock); err == nil {
		t.Fatal("startTeamProcess succeeded for a nonexistent command")
	}
	lock.Close()
	re, err := openSlotFile(slot, os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("slot lock leaked a handle on failure: %v", err)
	}
	re.Close()
}

// TestWindowsHandoffRejectsClosedLock passes an already-closed lock to
// startTeamProcess. Its handle value would be the current-process
// pseudo-handle, which DuplicateHandle accepts silently, so the guard must
// reject it with an explicit error before any duplication.
func TestWindowsHandoffRejectsClosedLock(t *testing.T) {
	dir := t.TempDir()
	lock, err := openSlotFile(filepath.Join(dir, "work.team"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	err = startTeamProcess(exec.Command(os.Args[0], "-test.run=^$"), lock)
	if err == nil {
		t.Fatal("startTeamProcess accepted an already-closed lock")
	}
	if !strings.Contains(err.Error(), "already closed") {
		t.Fatalf("unexpected error for closed lock: %v", err)
	}
}

// handoffChild runs inside the helper process: receive the lock the
// production way, verify it, hold the slot until the done marker, release.
func handoffChild(t *testing.T) {
	t.Helper()
	slot := os.Getenv("CV_TEST_HANDOFF_SLOT")
	lock, err := inheritedTeamLock()
	if err != nil {
		os.WriteFile(os.Getenv("CV_TEST_HANDOFF_READY"), []byte("receive: "+err.Error()), 0600)
		t.Fatal(err)
	}
	defer lock.Close()
	if os.Getenv("CV_TEAM_LOCK_HANDLE") != "" {
		t.Fatal("handle env var was not cleared after receive")
	}
	info, err := lock.Stat()
	if err != nil {
		t.Fatal(err)
	}
	actual, err := os.Lstat(slot)
	if err != nil || !os.SameFile(info, actual) {
		t.Fatalf("slot identity mismatch: %v", err)
	}
	if err := os.WriteFile(os.Getenv("CV_TEST_HANDOFF_READY"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	done := os.Getenv("CV_TEST_HANDOFF_DONE")
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(done); err == nil {
			return
		}
	}
	t.Fatal("parent never signalled done")
}

// waitForSlotReady waits until the ready file exists, is non-empty, and
// contains exactly "ok"; a brief zero-length window between creation and
// write must not be mistaken for content.
func waitForSlotReady(t *testing.T, file string, limit time.Duration) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		b, err := os.ReadFile(file)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatal(err)
		}
		if len(b) == 0 {
			continue
		}
		if string(b) != "ok" {
			t.Fatalf("child failed: %s", b)
		}
		return
	}
	t.Fatal("child never became ready")
}
