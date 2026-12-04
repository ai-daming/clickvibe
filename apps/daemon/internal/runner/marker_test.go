//go:build linux || darwin

package runner

import (
	"context"
	"os/exec"
	"syscall"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// TestProcessAliveWrapperContract pins the preserved public behavior of
// the runner wrappers over the sysproc primitives: invalid input is
// never alive, absence is not alive, and a freshly recorded marker is.
func TestProcessAliveWrapperContract(t *testing.T) {
	ctx := context.Background()
	if ProcessAlive(ctx, -1, "linux/x/1") || ProcessAlive(ctx, 0, "linux/x/1") {
		t.Fatal("pid <= 0 must not be alive")
	}
	exe, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep unavailable")
	}
	cmd := exec.Command(exe, "30")
	sysproc.SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	marker, err := ProcessMarker(ctx, pid)
	if err != nil {
		t.Fatalf("ProcessMarker: %v", err)
	}
	if !ProcessAlive(ctx, pid, marker) {
		t.Fatal("live process with its own marker must be alive")
	}
	if ProcessAlive(ctx, pid, "") {
		t.Fatal("empty marker must not be alive")
	}
	if ProcessAlive(ctx, pid, marker+"-nope") {
		t.Fatal("wrong marker must not be alive")
	}
	_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
	if _, err := cmd.Process.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if ProcessAlive(ctx, pid, marker) {
		t.Fatal("reaped pid must not be alive")
	}
}
