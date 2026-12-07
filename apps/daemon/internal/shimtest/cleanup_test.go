package shimtest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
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
		if id == "attach-eof-fixture" {
			// Wait until the listener delivers EOF, then stay alive
			// past Stop's short reconciliation window.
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

const releaseMarkerName = "stop-attach-eof.release"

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

func TestStopReconcilesConnectedEOFWhileShimAlive(t *testing.T) {
	for _, tc := range []struct {
		name      string
		responses int
	}{
		{name: "attach_handshake"},
		{name: "initial_status", responses: 1},
		{name: "terminal_status", responses: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary, root, spec := fixture(t)
			spec.ShimID = "attach-eof-fixture"
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			meta := launchAcknowledgedExit(t, ctx, binary, root, spec)

			// Replace the endpoint while the real shim waits to exit.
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
				served <- serveCleanupEOF(listener, meta, tc.responses)
			}()

			stopErr := Stop(meta)
			_ = listener.Close()
			if err := <-served; err != nil {
				t.Errorf("serve cleanup EOF: %v", err)
			}
			if stopErr != nil {
				t.Fatalf("stop through cleanup EOF: %v", stopErr)
			}
			requireFixtureGone(t, meta)
		})
	}
}

func serveCleanupEOF(listener net.Listener, meta shim.Meta, responses int) error {
	const lease = "cleanup-lease"
	response := map[string]any{
		"ok":    true,
		"lease": lease,
		"status": map[string]any{
			"protocol_version": shim.ProtocolVersion,
			"shim_pid":         meta.ShimPID,
			"child_pid":        meta.ChildPID,
			"exited":           false,
		},
	}
	wantLease := ""
	for i := 0; i <= responses; i++ {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		var reply map[string]any
		if i < responses {
			reply = response
		}
		err = serveCleanupStatus(conn, wantLease, reply)
		if err != nil {
			return fmt.Errorf("serve status request %d: %w", i+1, err)
		}
		wantLease = lease
	}

	// Begin the shim's delayed exit after the EOF request is consumed.
	return os.WriteFile(filepath.Join(meta.Dir, releaseMarkerName), nil, 0600)
}

func serveCleanupStatus(conn net.Conn, wantLease string, reply map[string]any) error {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	// Consume the full request before closing so the client reads a clean EOF.
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return err
	}
	var request struct {
		Op    string `json:"op"`
		Lease string `json:"lease"`
	}
	if err := json.Unmarshal(line, &request); err != nil {
		return err
	}
	if request.Op != "status" || request.Lease != wantLease {
		return fmt.Errorf("got operation %q with lease %q, want status with lease %q", request.Op, request.Lease, wantLease)
	}
	if reply == nil {
		return nil
	}
	return json.NewEncoder(conn).Encode(reply)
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
	stopErr := Stop(meta)
	if stopErr == nil || !strings.Contains(stopErr.Error(), "has permissions 644; refusing to attach (want 0600)") {
		t.Errorf("cleanup error = %v, want the control socket permissions cause", stopErr)
	}
	// The live child keeps the short reconciliation wait busy until it
	// expires, so the fallback cause must be reported alongside it.
	if !errors.Is(stopErr, context.DeadlineExceeded) {
		t.Errorf("cleanup error = %v, want the expired reconciliation wait cause", stopErr)
	}
	requireFixtureGone(t, meta)
	if err := os.Remove(meta.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("remove fixture socket after forced shutdown: %v", err)
	}
}

// TestIsShutdownDisconnect classifies stop failures deterministically, so
// no test depends on real socket close timing or platform behavior.
func TestIsShutdownDisconnect(t *testing.T) {
	resetRead := &net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	brokenWrite := &net.OpError{Op: "write", Net: "unix", Err: os.NewSyscallError("write", syscall.EPIPE)}
	signalReset := fmt.Errorf("stop fixture child: %w", resetRead)
	unrelatedStatus := fmt.Errorf("wait for terminal shim status: %w", &statusError{fmt.Errorf("status: %w", shim.ErrLeaseSuperseded)})
	terminalStatusReset := fmt.Errorf("wait for terminal shim status: %w", &statusError{fmt.Errorf("response read: %w", resetRead)})

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"attach reset", &attachError{fmt.Errorf("response read: %w", resetRead)}, true},
		{"attach eof", &attachError{io.EOF}, true},
		{"initial status reset", fmt.Errorf("read cleanup status: %w", &statusError{fmt.Errorf("response read: %w", resetRead)}), true},
		{"terminal status reset", terminalStatusReset, true},
		{"status reset joined with signal failure", errors.Join(signalReset, terminalStatusReset), true},
		{"unrelated status protocol error", fmt.Errorf("read cleanup status: %w", &statusError{errors.New("shim: status returned no status payload")}), false},
		{"attach write epipe", &attachError{fmt.Errorf("request write: %w", brokenWrite)}, false},
		{"signal reset", signalReset, false},
		{"ack exit reset", fmt.Errorf("acknowledge fixture exit: %w", resetRead), false},
		{"signal reset joined with unrelated status failure", errors.Join(signalReset, unrelatedStatus), false},
		{"failed child inspection", fmt.Errorf("inspect fixture child 4242: %w", context.DeadlineExceeded), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isShutdownDisconnect(tt.err); got != tt.want {
				t.Fatalf("isShutdownDisconnect(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
