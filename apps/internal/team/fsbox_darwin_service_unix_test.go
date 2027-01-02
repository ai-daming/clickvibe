//go:build darwin

package team

// The service-project Unix-socket boundary (#1221) on the Darwin fsbox: a
// macOS file-read deny never stops a daemon-socket connect — the connect is
// a network-outbound operation, so a socket whose subpath is read-denied
// still accepts connections. Service project launches (managed member checks
// and model sessions) therefore deny outbound Unix-domain socket connects in
// the selected profile itself; ordinary projects deny the daemon's socket
// paths and continue to support project-local sockets. These tests pin
// both the pure profile shape
// and the actual sandbox enforcement against a controlled short-path socket
// hosted by the test itself — never against a real host daemon.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// selectedSandboxProfile extracts the SBPL profile text a wrapped argv
// carries (the element after -p), as the sandbox will actually enforce it.
func selectedSandboxProfile(boxed []string) (string, bool) {
	for i, a := range boxed {
		if a == "-p" && i+1 < len(boxed) {
			return boxed[i+1], true
		}
	}
	return "", false
}

func TestFSBoxServiceStateAccessors(t *testing.T) {
	if got := serviceStatePath(context.Background()); got != "" {
		t.Fatalf("ordinary context carries service state %q", got)
	}
	ctx := WithServiceState(context.Background(), "/tmp/service-state")
	if got := serviceStatePath(ctx); got != "/tmp/service-state" {
		t.Fatalf("serviceStatePath = %q, want /tmp/service-state", got)
	}
	if got := serviceStatePath(context.Background()); got != "" {
		t.Fatalf("WithServiceState leaked into a fresh context: %q", got)
	}
	if got := serviceStatePath(WithServiceState(context.Background(), "")); got != "" {
		t.Fatalf("empty service state must read as ordinary, got %q", got)
	}
}

// TestFSBoxDarwinServiceProfileDeniesUnixOutbound pins the pure profile
// contract: the service-mode launch adds exactly the outbound Unix-socket
// deny to the otherwise identical ordinary profile.
func TestFSBoxDarwinServiceProfileDeniesUnixOutbound(t *testing.T) {
	requireFSBoxTool(t)
	// The leading space makes the equality strip exact: the deny rides on
	// the otherwise byte-identical ordinary profile.
	const rule = ` (deny network-outbound (remote unix-socket))`
	argv := []string{"/usr/bin/true"}
	launch := func(ctx context.Context) string {
		t.Helper()
		boxed, _, _, err := sandboxArgvCommandReadGrantReadOnly(ctx, argv, t.TempDir(), nil, nil, nil, false)
		if err != nil {
			t.Fatalf("sandboxArgvCommandReadGrantReadOnly: %v", err)
		}
		profile, ok := selectedSandboxProfile(boxed)
		if !ok {
			t.Fatalf("wrapped argv carries no profile: %v", boxed)
		}
		return profile
	}
	ordinary := launch(context.Background())
	service := launch(WithServiceState(context.Background(), t.TempDir()))
	if strings.Contains(ordinary, rule) || !strings.Contains(ordinary, `(deny network-outbound (remote unix-socket (literal (param "DS0"))))`) {
		t.Fatalf("ordinary profile must only deny the Docker sockets: %q", ordinary)
	}
	if !strings.Contains(service, rule) {
		t.Fatalf("service profile missing the Unix-socket outbound deny: %q", service)
	}
	if trimmed := strings.Replace(service, rule, "", 1); trimmed != ordinary {
		t.Fatalf("service profile differs beyond the Unix-socket deny:\nordinary: %q\nservice:  %q", ordinary, service)
	}
}

// TestFSBoxDarwinServiceSandboxDeniesUnixSocketConnect proves the boundary
// through the real sandbox-exec launch: in service mode the selected profile
// denies a controlled short-path Unix socket connect hosted inside the
// granted work directory (so file access cannot be the cause), and in
// ordinary mode the same connect succeeds end to end.
func TestFSBoxDarwinServiceSandboxDeniesUnixSocketConnect(t *testing.T) {
	requireFSBoxTool(t)
	// A short isolated root, never t.TempDir(): a Unix socket path must stay
	// short enough for a sockaddr_un and independent of the harness TMPDIR.
	root, err := os.MkdirTemp("/tmp", "cv-svc-unix-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	work, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(work, "svc.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		listener.Close()
		os.Remove(sock)
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := fsboxEnv()
	run := func(ctx context.Context, addr string) (string, error) {
		t.Helper()
		helperArgv := []string{exe, "-test.run=^TestFSBoxServiceUnixDialHelper$", "--", addr}
		// The helper binary is the launch's explicit read grant, exactly like
		// the #1016 selected-executable grant for a managed launch.
		boxed, _, boxedEnv, err := sandboxArgvCommandReadGrantReadOnly(ctx, helperArgv, work, []string{work}, []string{exe}, env, false)
		if err != nil {
			t.Fatalf("sandboxArgvCommandReadGrantReadOnly: %v", err)
		}
		cmd := exec.Command(boxed[0], boxed[1:]...)
		cmd.Dir = work
		cmd.Env = boxedEnv
		var out, errb bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errb
		runErr := cmd.Run()
		return out.String() + errb.String(), runErr
	}

	// Service mode: the helper itself execs and dials — only the connect is
	// denied, with the socket sitting inside the granted work directory.
	diag, err := run(WithServiceState(context.Background(), work), sock)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != fsboxUnixDialDeniedExit {
		t.Fatalf("service-mode Unix socket connect was not denied: err=%v diag=%q", err, diag)
	}
	if !strings.Contains(diag, "connect denied") {
		t.Fatalf("denial came from something other than the socket connect: %q", diag)
	}

	// Ordinary mode: the identical launch connects and completes the
	// round-trip against the listener owned by this test process.
	accepted := make(chan error, 1)
	go func() {
		listener.(*net.UnixListener).SetDeadline(time.Now().Add(30 * time.Second))
		conn, err := listener.Accept()
		if err != nil {
			accepted <- err
			return
		}
		_, err = conn.Write([]byte("pong"))
		conn.Close()
		accepted <- err
	}()
	diag, err = run(context.Background(), sock)
	if err != nil {
		t.Fatalf("ordinary Unix socket connect blocked: err=%v diag=%q", err, diag)
	}
	if err := <-accepted; err != nil {
		t.Fatalf("ordinary connect never reached the listener: %v", err)
	}
	if !strings.Contains(diag, "reply=pong") {
		t.Fatalf("ordinary connect did not complete the round-trip: %q", diag)
	}

	// An ordinary task on the same Runner can use its project-local socket
	// but cannot connect to an engine endpoint even if it can read its path.
	t.Setenv("HOME", work)
	engineSocket := filepath.Join(work, ".docker", "run", "docker.sock")
	if err := os.MkdirAll(filepath.Dir(engineSocket), 0700); err != nil {
		t.Fatal(err)
	}
	engine, err := net.Listen("unix", engineSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	diag, err = run(context.Background(), engineSocket)
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != fsboxUnixDialDeniedExit || !strings.Contains(diag, "connect denied") {
		t.Fatalf("ordinary sandbox reached the engine socket: err=%v diag=%q", err, diag)
	}
}

// fsboxUnixDialDeniedExit is the helper's exit code for a connect the
// sandbox refused, so the denial is distinguishable from a helper that
// never ran.
const fsboxUnixDialDeniedExit = 7

// TestFSBoxServiceUnixDialHelper never runs as a real test: inside the
// ordinary suite run no socket path follows -- and it returns immediately;
// as a sandboxed subprocess the path after -- selects the dial, and every
// outcome leaves through os.Exit so the harness never prints PASS.
func TestFSBoxServiceUnixDialHelper(t *testing.T) {
	for i, arg := range os.Args {
		if arg != "--" || i+1 >= len(os.Args) {
			continue
		}
		sock := os.Args[i+1]
		conn, err := net.DialTimeout("unix", sock, 30*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "connect denied: %v\n", err)
			os.Exit(fsboxUnixDialDeniedExit)
		}
		buf := make([]byte, 16)
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		n, readErr := conn.Read(buf)
		conn.Close()
		if readErr != nil || string(buf[:n]) != "pong" {
			fmt.Fprintf(os.Stderr, "dial helper: read reply: %v\n", readErr)
			os.Exit(8)
		}
		fmt.Fprintf(os.Stderr, "reply=pong\n")
		os.Exit(0)
	}
}
