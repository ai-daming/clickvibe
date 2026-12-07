//go:build linux || darwin

package runner

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// TestVerifyHandshakeCleanupAfterClose proves the issue #306 contract
// end to end against the real detached-driver fixture: after a real
// Launch and Close, verifyHandshakeCleanup confirms both the child and
// the shim identities are gone (live-identity probes, not exit.json)
// and the retired-handshake marker is published.
func TestVerifyHandshakeCleanupAfterClose(t *testing.T) {
	_, drv := newDetachedDriver(t, mockSessionConfig(t))
	meta, ok := drv.detachedMeta()
	if !ok {
		t.Fatal("missing fixture shim metadata")
	}
	if err := drv.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := drv.verifyHandshakeCleanup(context.Background()); err != nil {
		t.Fatalf("verify handshake cleanup: %v", err)
	}
	for _, target := range []struct {
		name   string
		pid    int
		marker string
	}{
		{"child", meta.ChildPID, meta.ChildStartTime},
		{"shim", meta.ShimPID, meta.ShimStartTime},
	} {
		live, err := sysproc.ProcessMatches(context.Background(), target.pid, target.marker)
		if err != nil || live {
			t.Errorf("%s identity %d after verify: live=%t err=%v", target.name, target.pid, live, err)
		}
	}
	if !shim.IsRetiredHandshake(meta) {
		t.Error("retired-handshake marker missing after successful verify")
	}
}

// TestVerifyHandshakeCleanupIncompleteIdentities proves a launch
// snapshot without full process identities fails closed: no marker is
// written and the error names the missing identities.
func TestVerifyHandshakeCleanupIncompleteIdentities(t *testing.T) {
	_, drv := newDetachedDriver(t, mockSessionConfig(t))
	meta, ok := drv.detachedMeta()
	if !ok {
		t.Fatal("missing fixture shim metadata")
	}
	_ = drv.Close()
	drv.transport.meta = shim.Meta{ShimID: meta.ShimID, Dir: meta.Dir}
	err := drv.verifyHandshakeCleanup(context.Background())
	if err == nil {
		t.Fatal("incomplete identities must fail closed")
	}
	if !strings.Contains(err.Error(), "incomplete process identities") {
		t.Fatalf("error = %v, want incomplete-identity cause", err)
	}
	if shim.IsRetiredHandshake(meta) {
		t.Error("incomplete identities must never publish a retired marker")
	}
}

// TestVerifyHandshakeCleanupHotCancelWhileWaiting proves a caller
// cancellation during the exit wait surfaces the parent cause
// (ErrHotDetach) instead of the poll budget's deadline, and publishes
// no marker. Both identities point at the live current process, so
// the proof can never observe an exit.
func TestVerifyHandshakeCleanupHotCancelWhileWaiting(t *testing.T) {
	_, drv := newDetachedDriver(t, mockSessionConfig(t))
	_ = drv.Close()
	pid := os.Getpid()
	marker := mustProcessMarker(t, pid)
	meta := shim.Meta{
		ShimID:         "shim-hot-cancel",
		TaskID:         "task-1",
		RunID:          "run-1",
		ActorID:        "actor-1",
		Role:           "reviewer",
		Dir:            t.TempDir(),
		ShimPID:        pid,
		ChildPID:       pid,
		ShimStartTime:  marker,
		ChildStartTime: marker,
	}
	drv.transport.meta = meta
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() { done <- drv.verifyHandshakeCleanup(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel(ErrHotDetach)
	err := <-done
	if !errors.Is(err, ErrHotDetach) {
		t.Fatalf("error = %v, want ErrHotDetach cause", err)
	}
	if strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("error = %v, poll budget deadline leaked", err)
	}
	if shim.IsRetiredHandshake(meta) {
		t.Error("hot-cancel must never publish a retired marker")
	}
}
