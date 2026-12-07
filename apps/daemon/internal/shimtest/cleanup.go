// Package shimtest owns the cleanup of real shims launched by test fixtures.
package shimtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// Launch registers cleanup for a single shim ID in a test-owned runtime.
func Launch(t testing.TB, ctx context.Context, binary, runtimeDir string, spec shim.LaunchSpec) (shim.Meta, error) {
	t.Helper()
	root := runtimeRoot(t, runtimeDir)
	var meta shim.Meta
	var err error
	id := spec.ShimID
	if id != "" && id != "." && id != ".." && filepath.Base(id) == id {
		t.Cleanup(func() {
			if meta.Dir == "" {
				cleanupRecord(t, root, id)
				return
			}
			reportStop(t, meta)
		})
	}
	meta, err = shim.Launch(ctx, binary, runtimeDir, spec)
	return meta, err
}

// RegisterRuntime registers cleanup before starting a producer in an exclusively
// test-owned runtime. Reading the records at teardown also finds shims whose
// driver failed to attach or complete initialization. Register the producer's
// own cleanup after this call so it cannot launch more shims during teardown.
func RegisterRuntime(t testing.TB, runtimeDir string) {
	t.Helper()
	root := runtimeRoot(t, runtimeDir)
	t.Cleanup(func() {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil {
			t.Errorf("read fixture shim runtime: %v", err)
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				cleanupRecord(t, root, entry.Name())
			}
		}
	})
}

func runtimeRoot(t testing.TB, runtimeDir string) string {
	t.Helper()
	if runtimeDir == "" {
		t.Fatal("fixture shim runtime is empty")
	}
	root, err := filepath.Abs(filepath.Join(runtimeDir, "shims"))
	if err != nil {
		t.Fatalf("resolve fixture shim runtime: %v", err)
	}
	return root
}

func cleanupRecord(t testing.TB, root, id string) {
	dir := filepath.Join(root, id)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var meta shim.Meta
	// A cancelled launch or a stopped daemon may have left the detached
	// shim starting up. Give it time to publish both process identities.
	err := poll(ctx, func() (bool, error) {
		var err error
		meta, err = shim.ReadMeta(dir)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if meta.Dir != dir || meta.ShimID != id {
			return false, fmt.Errorf("published shim %q does not match directory %s", meta.ShimID, dir)
		}
		if meta.ChildPID > 0 {
			return true, nil
		}
		live, err := (process{meta.ShimPID, meta.ShimStartTime}).live(ctx)
		return !live, err
	})
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) || meta.ShimPID != 0 {
			t.Errorf("discover fixture shim %q for cleanup: %v", id, err)
		}
		return
	}
	if meta.ChildPID > 0 {
		reportStop(t, meta)
	}
}

func reportStop(t testing.TB, meta shim.Meta) {
	if err := Stop(meta); err != nil {
		t.Errorf("tear down fixture shim %q: %v", meta.ShimID, err)
	}
}

type process struct {
	pid    int
	marker string
}

func (p process) live(ctx context.Context) (bool, error) {
	if p.pid <= 0 || p.pid == os.Getpid() {
		return false, fmt.Errorf("invalid fixture pid %d", p.pid)
	}
	if p.marker == "" {
		// A short-lived child can exit before the shim captures its marker.
		// Verify absence in that case, but never signal a PID without proof.
		if _, err := sysproc.ProcessMarker(ctx, p.pid); err != nil {
			if errors.Is(err, sysproc.ErrProcessAbsent) {
				return false, nil
			}
			return false, err
		}
		return false, fmt.Errorf("pid %d is live with no recorded start marker", p.pid)
	}
	return sysproc.ProcessMatches(ctx, p.pid, p.marker)
}

// attachError marks a failed shim.Attach handshake for Stop's disconnect
// reconciliation.
type attachError struct{ err error }

func (e *attachError) Error() string { return fmt.Sprintf("attach for cleanup: %v", e.err) }
func (e *attachError) Unwrap() error { return e.err }

// statusError marks a failed post-attach Status read for Stop's disconnect
// reconciliation.
type statusError struct{ err error }

func (e *statusError) Error() string { return e.err.Error() }
func (e *statusError) Unwrap() error { return e.err }

// isShutdownDisconnect reports whether a read-only stop stage — the Attach
// handshake or a Status read — hit an exiting shim's io.EOF or ECONNRESET.
// Only the matched stage wrapper's own chain is inspected, so a joined
// mutating-stage failure never qualifies.
func isShutdownDisconnect(err error) bool {
	var stage error
	var attachErr *attachError
	var statusErr *statusError
	switch {
	case errors.As(err, &attachErr):
		stage = attachErr
	case errors.As(err, &statusErr):
		stage = statusErr
	default:
		return false
	}
	return errors.Is(stage, io.EOF) || errors.Is(stage, syscall.ECONNRESET)
}

// Stop asks a test-owned shim to stop and verifies that both process identities
// disappeared. A failed protocol operation is reconciled against the recorded
// identities before falling back to OS signals. The protocol cause is returned
// when fallback is required, even if the fallback succeeds.
func Stop(meta shim.Meta) error {
	child := process{meta.ChildPID, meta.ChildStartTime}
	server := process{meta.ShimPID, meta.ShimStartTime}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := stopViaShim(ctx, meta, child, server)
	cancel()
	if err == nil {
		return nil
	}

	// AckExit can close and unlink the endpoint before the shim process exits.
	// If the child is already gone, allow for the race runtime's exit delay.
	// The shim can close an accepted connection during either the attach
	// handshake or a subsequent Status read, returning io.EOF or a wrapped
	// syscall.ECONNRESET.
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	var inspectErr error
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || isShutdownDisconnect(err) {
		if live, checkErr := child.live(ctx); checkErr == nil && !live {
			cancel()
			ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		} else if checkErr != nil {
			inspectErr = fmt.Errorf("inspect fixture child %d: %w", child.pid, checkErr)
		}
	}
	gone := waitForGone(ctx, child, server)
	cancel()
	if gone == nil {
		return nil
	}

	childErr := forceStop(child, true)
	serverErr := forceStop(server, false)
	return errors.Join(err, inspectErr, gone, childErr, serverErr)
}

func stopViaShim(ctx context.Context, meta shim.Meta, child, server process) error {
	shimLive, err := server.live(ctx)
	if err != nil {
		return err
	}
	childLive, err := child.live(ctx)
	if err != nil {
		return err
	}
	if !shimLive {
		if childLive {
			return fmt.Errorf("shim exited with fixture child %d still live", child.pid)
		}
		return nil
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		return &attachError{err}
	}
	defer client.Close()

	status, err := client.Status(ctx)
	if err != nil {
		return fmt.Errorf("read cleanup status: %w", &statusError{err})
	}
	var signalErr error
	if childLive && !status.Exited {
		if err := client.Signal(ctx, syscall.SIGKILL); err != nil {
			signalErr = fmt.Errorf("stop fixture child: %w", err)
			// A natural exit can win the race with Signal. Once the child
			// is verified gone, proceed to the terminal status instead.
			live, checkErr := child.live(ctx)
			if live || checkErr != nil {
				return errors.Join(signalErr, checkErr)
			}
		}
	}
	if !status.Exited {
		if err := poll(ctx, func() (bool, error) {
			status, err := client.Status(ctx)
			if err != nil {
				return false, &statusError{err}
			}
			return status.Exited, nil
		}); err != nil {
			return errors.Join(signalErr, fmt.Errorf("wait for terminal shim status: %w", err))
		}
	}
	if err := client.AckExit(ctx); err != nil {
		return errors.Join(signalErr, fmt.Errorf("acknowledge fixture exit: %w", err))
	}
	if err := waitForGone(ctx, child, server); err != nil {
		return errors.Join(signalErr, err)
	}
	return nil
}

func forceStop(target process, group bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := signalProcess(ctx, target, group)
	if err != nil {
		err = fmt.Errorf("force stop fixture process %d: %w", target.pid, err)
	}
	return errors.Join(err, waitForGone(ctx, target))
}

func signalProcess(ctx context.Context, target process, group bool) error {
	live, err := target.live(ctx)
	if err != nil || !live {
		return err
	}
	if group {
		pgid, err := sysproc.ProcessGroup(target.pid)
		if errors.Is(err, sysproc.ErrProcessAbsent) {
			return nil
		}
		if err != nil {
			return err
		}
		if pgid != target.pid {
			return fmt.Errorf("fixture child %d is not the leader of process group %d", target.pid, pgid)
		}
		live, err := target.live(ctx)
		if err != nil || !live {
			return err
		}
		err = sysproc.SignalGroup(pgid, syscall.SIGKILL)
		if errors.Is(err, sysproc.ErrProcessAbsent) {
			return nil
		}
		return err
	}
	err = sysproc.Signal(target.pid, syscall.SIGKILL)
	if errors.Is(err, sysproc.ErrProcessAbsent) {
		return nil
	}
	return err
}

func waitForGone(ctx context.Context, targets ...process) error {
	var pendingPID int
	err := poll(ctx, func() (bool, error) {
		for _, target := range targets {
			pendingPID = target.pid
			live, err := target.live(ctx)
			if err != nil {
				return false, err
			}
			if live {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("verify fixture process %d disappeared: %w", pendingPID, err)
	}
	return nil
}

func poll(ctx context.Context, check func() (bool, error)) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		done, err := check()
		if done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
