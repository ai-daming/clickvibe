package shimtest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 5 && os.Args[1] == "shim" && os.Args[2] == "--dir" && os.Args[4] == "--report-startup" {
		id := filepath.Base(os.Args[3])
		if id == "late-launch-fixture" {
			time.Sleep(200 * time.Millisecond)
		}
		if err := shim.ServeWithReporter(os.Args[3], os.NewFile(3, "shim-launch"), os.NewFile(4, "shim-start-error")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if id == "ack-exit-fixture" {
			// Stay alive after the acknowledged socket close, mirroring the
			// race-instrumented post-close exit delay in ordinary runs.
			time.Sleep(750 * time.Millisecond)
		}
		if id == "attach-close-fixture" {
			// Hold the shim alive until the test listener closes the
			// handshake, then delay exit beyond the short cleanup wait.
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = poll(ctx, func() (bool, error) {
				_, err := os.Lstat(filepath.Join(os.Args[3], releaseMarkerName))
				if errors.Is(err, os.ErrNotExist) {
					return false, nil
				}
				return err == nil, err
			})
			cancel()
			time.Sleep(500 * time.Millisecond)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const releaseMarkerName = "stop-attach.release"

func fixture(t *testing.T) (string, string, shim.LaunchSpec) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	return binary, root, shim.LaunchSpec{
		ShimID: "cleanup-fixture", TaskID: "task-1", Role: "worker", Kind: shim.KindDuplex,
		Path: "/bin/sleep", Args: []string{"30"}, Dir: root,
	}
}

func requireFixtureGone(t *testing.T, meta shim.Meta) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, target := range []struct {
		pid    int
		marker string
	}{{meta.ChildPID, meta.ChildStartTime}, {meta.ShimPID, meta.ShimStartTime}} {
		live, err := sysproc.ProcessMatches(ctx, target.pid, target.marker)
		if err != nil || live {
			t.Errorf("fixture process %d after teardown: live=%t, err=%v", target.pid, live, err)
		}
	}
}

func TestRegisterRuntimeCleansBeforeTempDirOnEarlyExit(t *testing.T) {
	var verified bool
	if !t.Run("producer_exits_without_client", func(t *testing.T) {
		binary, root, spec := fixture(t)
		var meta shim.Meta
		t.Cleanup(func() {
			if meta.Dir == "" {
				return
			}
			if _, err := shim.ReadMeta(meta.Dir); err != nil {
				t.Errorf("fixture runtime removed before cleanup verification: %v", err)
			}
			requireFixtureGone(t, meta)
			verified = true
		})
		RegisterRuntime(t, root)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var err error
		// The producer launched a shim but never obtained a control client.
		meta, err = shim.Launch(ctx, binary, root, spec)
		if err != nil {
			t.Fatal(err)
		}
		t.Skip("exit early through runtime.Goexit, as Fatal does")
	}) {
		return
	}
	if !verified {
		t.Fatal("early exit did not run fixture cleanup verification")
	}
}

func TestLaunchCleansAfterStartupWaitIsCancelled(t *testing.T) {
	binary, root, spec := fixture(t)
	spec.ShimID = "late-launch-fixture"
	t.Cleanup(func() {
		meta, err := shim.ReadMeta(filepath.Join(root, "shims", spec.ShimID))
		if err != nil {
			t.Fatalf("read late fixture identity after teardown: %v", err)
		}
		requireFixtureGone(t, meta)
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Launch(t, ctx, binary, root, spec); err == nil || !strings.Contains(err.Error(), "startup wait cancelled") {
		t.Fatalf("launch error = %v, want cancelled startup wait", err)
	}
}

// launchAcknowledgedExit drives the shared acknowledged-exit setup: a
// fixture shim whose child is SIGKILLed, exit acknowledged, and whose
// control socket is unlinked while the shim process stays alive.
func launchAcknowledgedExit(t *testing.T, ctx context.Context, binary, root string, spec shim.LaunchSpec) shim.Meta {
	t.Helper()
	meta, err := Launch(t, ctx, binary, root, spec)
	if err != nil {
		t.Fatal(err)
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Signal(ctx, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := poll(ctx, func() (bool, error) {
		status, err := client.Status(ctx)
		return status.Exited, err
	}); err != nil {
		t.Fatalf("wait for terminal shim status: %v", err)
	}
	if err := client.AckExit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := poll(ctx, func() (bool, error) {
		_, err := os.Lstat(meta.SocketPath)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}); err != nil {
		t.Fatalf("wait for acknowledged control socket unlink: %v", err)
	}
	live, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
	if err != nil || !live {
		t.Fatalf("acknowledged shim %d exited before Stop: live=%t, err=%v", meta.ShimPID, live, err)
	}
	return meta
}

func TestStopWaitsForAcknowledgedShimExit(t *testing.T) {
	binary, root, spec := fixture(t)
	spec.ShimID = "ack-exit-fixture"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	meta := launchAcknowledgedExit(t, ctx, binary, root, spec)
	if err := Stop(meta); err != nil {
		t.Fatalf("stop acknowledged shim: %v", err)
	}
	requireFixtureGone(t, meta)
}

func TestStopReconcilesConnectedAttachEOFWhileShimAlive(t *testing.T) {
	testStopReconcilesConnectedAttachClose(t, func(conn net.Conn) error {
		// Drain the request so closing the socket delivers EOF.
		_, err := bufio.NewReader(conn).ReadBytes('\n')
		return err
	})
}

func TestStopReconcilesConnectedAttachResetWhileShimAlive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux Unix stream reset on close with unread data")
	}
	testStopReconcilesConnectedAttachClose(t, func(conn net.Conn) error {
		// Attach sends the entire request in one write. Read its first byte
		// so close happens after the write and with request data still unread.
		var firstByte [1]byte
		_, err := io.ReadFull(conn, firstByte[:])
		return err
	})
}

func testStopReconcilesConnectedAttachClose(t *testing.T, readRequest func(net.Conn) error) {
	t.Helper()
	binary, root, spec := fixture(t)
	spec.ShimID = "attach-close-fixture"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	meta := launchAcknowledgedExit(t, ctx, binary, root, spec)

	// Replace the unlinked endpoint to make Stop connect during the shim's
	// delayed exit.
	listener, err := net.Listen("unix", meta.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(meta.SocketPath, 0600); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		readErr := readRequest(conn)
		closeErr := conn.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			served <- err
			return
		}
		served <- os.WriteFile(filepath.Join(meta.Dir, releaseMarkerName), nil, 0600)
	}()

	stopErr := Stop(meta)
	_ = listener.Close()
	if err := <-served; err != nil {
		t.Errorf("serve attach without a response: %v", err)
	}
	if stopErr != nil {
		t.Fatalf("stop through the connected attach close: %v", stopErr)
	}
	requireFixtureGone(t, meta)
}

func TestStopFallsBackOnSocketPermissions(t *testing.T) {
	binary, root, spec := fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	meta, err := Launch(t, ctx, binary, root, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := signalProcess(ctx, process{meta.ChildPID, "different-start-marker"}, true); err != nil {
		t.Fatal(err)
	}
	if live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime); err != nil || !live {
		t.Fatalf("mismatched marker affected the fixture child: live=%t, err=%v", live, err)
	}
	// Keep the socket inode in place so ownership checks leave the shim
	// running while Attach rejects the permissions.
	if err := os.Chmod(meta.SocketPath, 0644); err != nil {
		t.Fatal(err)
	}
	if err := Stop(meta); err == nil || !strings.Contains(err.Error(), "has permissions 644; refusing to attach (want 0600)") {
		t.Errorf("cleanup error = %v, want the control socket permissions cause", err)
	}
	requireFixtureGone(t, meta)
	if err := os.Remove(meta.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("remove fixture socket after forced shutdown: %v", err)
	}
}
