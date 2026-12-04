//go:build linux || darwin

package recovery

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// TestKillOrphanHelper is only run as a spawned child process.
func TestKillOrphanHelper(t *testing.T) {
	if os.Getenv("RECOVERY_CHILD") == "hold" {
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	t.Skip("helper only runs as a spawned child")
}

func spawnHoldChild(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillOrphanHelper$")
	cmd.Env = append(os.Environ(), "RECOVERY_CHILD=hold")
	sysproc.SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return cmd
}

// TestKillOrphanSparesMismatchedIdentity pins the fail-closed contract:
// a recorded marker that does not match the live child must never be
// signalled, while the correct marker kills and reaps the group.
func TestKillOrphanSparesMismatchedIdentity(t *testing.T) {
	ctx := context.Background()
	cmd := spawnHoldChild(t)
	pid := cmd.Process.Pid
	marker, err := sysproc.ProcessMarker(ctx, pid)
	if err != nil {
		t.Fatalf("ProcessMarker: %v", err)
	}

	// Wrong marker: child must stay alive and killOrphan must succeed.
	wrong := strings.Replace(marker, marker[len(marker)/2:], "wrong", 1)
	if wrong == marker {
		t.Fatalf("mutated marker %q equals original", wrong)
	}
	if err := killOrphan(ctx, store.Actor{ID: "a1", TaskID: "t1", PID: pid, ProcessStartTime: wrong}); err != nil {
		t.Fatalf("killOrphan with wrong marker: %v", err)
	}
	if err := sysproc.Signal(pid, 0); err != nil {
		t.Fatalf("child must survive a mismatched marker: %v", err)
	}

	// Correct marker: child group is killed and reaped.
	if err := killOrphan(ctx, store.Actor{ID: "a1", TaskID: "t1", PID: pid, ProcessStartTime: marker}); err != nil {
		t.Fatalf("killOrphan with correct marker: %v", err)
	}
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child should have been reaped after SIGKILL, got %v", err)
	}
	if err := sysproc.Signal(pid, 0); !errors.Is(err, sysproc.ErrProcessAbsent) {
		t.Fatalf("child must be gone after reap, got %v", err)
	}
}
