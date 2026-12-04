//go:build linux || darwin

package sysproc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSysprocChildHelper is never run directly; the tests below spawn
// the test binary with -test.run=^TestSysprocChildHelper$ and steer the
// helper through SYSPROC_CHILD.
func TestSysprocChildHelper(t *testing.T) {
	switch os.Getenv("SYSPROC_CHILD") {
	case "hold":
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case "exit":
		os.Exit(0)
	default:
		t.Skip("helper only runs as a spawned child")
	}
}

// startChild spawns the test binary as a child process in its own
// process group (or its own session when detached) and registers
// cleanup that kills the whole group and reaps it.
func startChild(t *testing.T, mode string, detached bool) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSysprocChildHelper$")
	cmd.Env = append(os.Environ(), "SYSPROC_CHILD="+mode)
	if detached {
		SetDetached(cmd)
	} else {
		SetProcessGroup(cmd)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = SignalGroup(pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return cmd
}

// waitZombie polls until the child has exited but not been reaped.
func waitZombie(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		_, err := ProcessMarker(t.Context(), pid)
		if err == nil {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if strings.Contains(err.Error(), "zombie") {
			return
		}
		if errors.Is(err, ErrProcessAbsent) {
			t.Fatalf("pid %d disappeared instead of becoming a zombie: %v", pid, err)
		}
		t.Fatalf("inspect pid %d while waiting for zombie: %v", pid, err)
	}
	t.Fatalf("pid %d never became a zombie", pid)
}

func reapedPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSysprocChildHelper$")
	cmd.Env = append(os.Environ(), "SYSPROC_CHILD=exit")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait() // fully reaped: pid no longer exists
	return pid
}

func TestProcessMarkerLive(t *testing.T) {
	cmd := startChild(t, "hold", false)
	pid := cmd.Process.Pid
	marker, err := ProcessMarker(t.Context(), pid)
	if err != nil {
		t.Fatalf("ProcessMarker: %v", err)
	}
	if marker == "" {
		t.Fatal("empty marker")
	}
	ok, err := ProcessMatches(t.Context(), pid, marker)
	if err != nil || !ok {
		t.Fatalf("ProcessMatches live = (%v, %v), want (true, nil)", ok, err)
	}
	// Identity is stable across repeated inspection.
	again, err := ProcessMarker(t.Context(), pid)
	if err != nil || again != marker {
		t.Fatalf("marker changed: %q vs %q (%v)", marker, again, err)
	}
}

func TestProcessMatchesMismatchAndInvalidMarkers(t *testing.T) {
	cmd := startChild(t, "hold", false)
	pid := cmd.Process.Pid
	marker, err := ProcessMarker(t.Context(), pid)
	if err != nil {
		t.Fatalf("ProcessMarker: %v", err)
	}
	for _, tc := range []struct {
		name, marker string
	}{
		{"wrong identity", marker + "-other"},
		{"empty", ""},
		{"garbage", "garbage"},
		{"legacy no match", "darwin/Wed Dec  3 00:00:00 2003"},
		{"linux legacy shape", "linux/"},
	} {
		ok, err := ProcessMatches(t.Context(), pid, tc.marker)
		if ok || err != nil {
			t.Fatalf("%s: ProcessMatches = (%v, %v), want (false, nil)", tc.name, ok, err)
		}
	}
}

func TestProcessAbsent(t *testing.T) {
	pid := reapedPid(t)
	if _, err := ProcessMarker(t.Context(), pid); !errors.Is(err, ErrProcessAbsent) {
		t.Fatalf("ProcessMarker(reaped) = %v, want ErrProcessAbsent", err)
	}
	if ok, err := ProcessMatches(t.Context(), pid, "anything"); ok || err != nil {
		t.Fatalf("ProcessMatches(reaped) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := ProcessMarker(t.Context(), 0); err == nil {
		t.Fatal("ProcessMarker(0) must fail")
	}
	if _, err := ProcessMarker(t.Context(), -1); err == nil {
		t.Fatal("ProcessMarker(-1) must fail")
	}
}

func TestProcessZombie(t *testing.T) {
	cmd := startChild(t, "exit", false)
	pid := cmd.Process.Pid
	waitZombie(t, pid)
	if _, err := ProcessMarker(t.Context(), pid); err == nil || !strings.Contains(err.Error(), "zombie") {
		t.Fatalf("ProcessMarker(zombie) = %v, want zombie error", err)
	}
	if ok, err := ProcessMatches(t.Context(), pid, "anything"); ok || err != nil {
		t.Fatalf("ProcessMatches(zombie) = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestSetProcessGroup(t *testing.T) {
	cmd := startChild(t, "hold", false)
	pid := cmd.Process.Pid
	group, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatalf("Getpgid: %v", err)
	}
	if group != pid {
		t.Fatalf("child pgid = %d, want own pid %d", group, pid)
	}
}

func TestSetDetached(t *testing.T) {
	cmd := startChild(t, "hold", true)
	pid := cmd.Process.Pid
	group, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatalf("Getpgid: %v", err)
	}
	if group != pid {
		t.Fatalf("detached child pgid = %d, want own pid %d", group, pid)
	}
	assertNewSession(t, pid)
}

func TestSignalGroupValidation(t *testing.T) {
	if err := SignalGroup(0, syscall.SIGTERM); err == nil {
		t.Fatal("SignalGroup(0) must fail")
	}
	if err := SignalGroup(-5, syscall.SIGTERM); err == nil {
		t.Fatal("SignalGroup(-5) must fail")
	}
}

func TestSignalGroupKillsGroup(t *testing.T) {
	cmd := startChild(t, "hold", false)
	pid := cmd.Process.Pid
	if err := SignalGroup(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SignalGroup: %v", err)
	}
	if _, err := cmd.Process.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func TestSignalGroupAbsent(t *testing.T) {
	pid := reapedPid(t)
	if err := SignalGroup(pid, syscall.SIGTERM); !errors.Is(err, ErrProcessAbsent) {
		t.Fatalf("SignalGroup(absent) = %v, want ErrProcessAbsent", err)
	}
}

func TestTryLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repo.lock")
	first, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	defer first.Close()
	if err := TryLock(first); err != nil {
		t.Fatalf("TryLock first: %v", err)
	}
	second, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open second: %v", err)
	}
	defer second.Close()
	err = TryLock(second)
	if !errors.Is(err, ErrLockBusy) {
		t.Fatalf("TryLock contended = %v, want ErrLockBusy", err)
	}
	// The original caller owns the file and closes it to unlock.
	if err := first.Close(); err != nil {
		t.Fatalf("close first: %v", err)
	}
	if err := TryLock(second); err != nil {
		t.Fatalf("TryLock after unlock: %v", err)
	}
}

func TestTryLockNilFile(t *testing.T) {
	if err := TryLock(nil); err == nil || errors.Is(err, ErrLockBusy) {
		t.Fatalf("TryLock(nil) = %v, want non-busy error", err)
	}
}

// TestSetDetachedAndProcessGroupTogether pins the mutual exclusion:
// setsid already creates the new group, so calling both helpers must
// start successfully with the detached configuration winning.
func TestSetDetachedAndProcessGroupTogether(t *testing.T) {
	for _, detachedFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "detached_first", false: "group_first"}[detachedFirst], func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSysprocChildHelper$")
			cmd.Env = append(os.Environ(), "SYSPROC_CHILD=hold")
			if detachedFirst {
				SetDetached(cmd)
				SetProcessGroup(cmd)
			} else {
				SetProcessGroup(cmd)
				SetDetached(cmd)
			}
			if err := cmd.Start(); err != nil {
				t.Fatalf("start child: %v", err)
			}
			pid := cmd.Process.Pid
			t.Cleanup(func() {
				_ = SignalGroup(pid, syscall.SIGKILL)
				_ = cmd.Wait()
			})
			group, err := syscall.Getpgid(pid)
			if err != nil {
				t.Fatalf("Getpgid: %v", err)
			}
			if group != pid {
				t.Fatalf("child pgid = %d, want own pid %d", group, pid)
			}
			assertNewSession(t, pid)
		})
	}
}
