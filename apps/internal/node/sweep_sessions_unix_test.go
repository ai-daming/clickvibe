//go:build !windows

package node

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const storagePrivateFileMode = 0600

func storageTestSessionID() int                               { return syscall.Getpgrp() }
func storageTestSpecial(path string, mode uint32) error       { return syscall.Mkfifo(path, mode) }
func storageTestLink(_ *testing.T, target, name string) error { return os.Symlink(target, name) }

func storageStrayCommand(*testing.T) *exec.Cmd {
	cmd := exec.Command("sh", "-c", "sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func storageJournalCommand(_ *testing.T, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

func stopStorageProcess(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func storageProcessKilled(err error) bool {
	ws, ok := err.(*exec.ExitError)
	if !ok {
		return false
	}
	st, _ := ws.Sys().(syscall.WaitStatus)
	return st.Signaled() && st.Signal() == syscall.SIGKILL
}

func waitKilled(t *testing.T, cmd *exec.Cmd, waiting <-chan error) {
	t.Helper()
	select {
	case err := <-waiting:
		if err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("the stray session must die by SIGKILL, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stray session was not reaped")
	}
}

// TestSweepReapsStraySessionAndDir: after a team crash, the recorded
// process group of a still-running member session is terminated with its
// whole group, and the claim directory is reclaimed afterwards.
func TestSweepReapsStraySessionAndDir(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("cd", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "")
	ageDir(t, dir, 2*time.Hour)
	waiting := make(chan error, 1)
	go func() { waiting <- cmd.Wait() }()
	time.Sleep(200 * time.Millisecond) // let the group settle
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	waitKilled(t, cmd, waiting)
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("clean reaping must stay silent: %v", got)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "terminated stray session group") {
		t.Fatalf("the termination must be queryable: %v", notes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the crashed claim must be reclaimed: %v", err)
	}
}

// TestSweepReapsStrayDespitePendingEvents: the recorded stray sessions are
// reclaimed independently of the drain's pending events — a claim kept for
// its unarchived events must not keep a member process running inside it.
func TestSweepReapsStrayDespitePendingEvents(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("5a", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "")
	waiting := make(chan error, 1)
	go func() { waiting <- cmd.Wait() }()
	pending := filepath.Join(dir, "pending-00000000000000000001.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n1","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	// The stray group is gone within a bound; nothing reaps it silently.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := syscall.Kill(-cmd.Process.Pid, 0); err != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-waiting:
		if err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("the stray session must die by SIGKILL, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a claim kept for pending events must not keep a stray session running")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the unarchived events must still keep the directory: %v", err)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("reaping a stray is not a failure: %v", got)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_, _ = cmd.Process.Wait()
}

// TestSweepKeepsDirWhenGroupUnverifiable: a recorded group that is alive
// but whose start marker cannot be read — the recorded leader exited while
// group members still run — must never pass for an exited one: the
// directory is kept and the fact reported.
func TestSweepKeepsDirWhenGroupUnverifiable(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	claim := strings.Repeat("5c", 24)
	dir := oldClaim(t, runtime, claim, 2*time.Hour)
	// A group whose leader exits while a member keeps running: the wrapper
	// is reaped, so its recorded pid is gone while the group still holds
	// the orphaned sleep.
	cmd := exec.Command("sh", "-c", "sleep 30 &")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	_, _ = cmd.Process.Wait() // reap the leader wrapper; the group member stays
	defer func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		leaderGone := syscall.Kill(pgid, 0) != nil
		groupAlive := syscall.Kill(-pgid, 0) == nil
		if leaderGone && groupAlive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fixture never reached leader-gone, group-alive")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(dir, p.SessionsFile), []byte(p.FormatSessionRecord(pgid, "Mon Jan  1 00:00:00 1990")), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a live group whose marker cannot be checked must keep the directory: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 || !strings.Contains(got[0], "unverifiable") {
		t.Fatalf("the unverifiable group must be reported once: %v", got)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "claim#") || strings.Contains(joined, claim) {
		t.Fatalf("notes must use the redacted claim label: %v", notes)
	}
	if alive := syscall.Kill(-pgid, 0) == nil; !alive {
		t.Fatal("the live group member must survive the kept directory")
	}
}

func storageUnstatableCache(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "cache")
	must(t, os.MkdirAll(base, 0000))
	t.Cleanup(func() { _ = os.Chmod(base, 0700) })
	return filepath.Join(base, "go-build")
}
