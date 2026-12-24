package team

// Targeted tests for the isolated-launch wiring of stage D (#905): the
// extracted duplex launch body, the inner-start confirmation contract and
// the sandbox drain attachment shared with the evidence entries. Only
// simulated commands and fixtures run here; no real credential is read.
// The simulated commands are test subprocesses of this suite's own binary —
// no Unix shell tool is assumed — and every helper mode leaves through
// os.Exit so no testing PASS line reaches the captured streams.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sandboxHelperArgv builds one portable stand-in command: the suite binary
// re-runs itself with only the helper test selected and the simulated mode
// after --, so sleep, stream echoes and stdin relay stay cross-platform.
func sandboxHelperArgv(t *testing.T, mode string, extra ...string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	return append([]string{exe, "-test.run=^TestSandboxLaunchHelper$", "--", mode}, extra...)
}

// TestSandboxLaunchHelper never runs as a real test: inside the ordinary
// suite run no mode follows -- and it returns immediately; as a spawned
// test subprocess the mode after -- selects the simulated behaviour, and
// every mode exits through os.Exit(0) so the harness never prints PASS.
func TestSandboxLaunchHelper(t *testing.T) {
	for i, arg := range os.Args {
		if arg != "--" || i+1 >= len(os.Args) {
			continue
		}
		switch os.Args[i+1] {
		case "sleep":
			// Sleep long enough that only the caller's cancellation tears
			// the process down; never block forever on an empty select.
			time.Sleep(30 * time.Second)
		case "streams":
			fmt.Println("out")
			fmt.Fprintln(os.Stderr, "err")
		case "startfail":
			// Simulate the restricted launcher's failed inner start: the real
			// reason reaches stderr first, then the signal file tells the
			// outer waitStarted stand-in that the reason is readable, and only
			// then does the process leave through the shared exit below.
			fmt.Fprintln(os.Stderr, startFailureReason)
			if len(os.Args) > i+2 {
				_ = os.WriteFile(os.Args[i+2], []byte("t"), 0o644)
			}
		case "echo":
			fmt.Println(strings.Join(os.Args[i+2:], " "))
		case "relay":
			_, _ = io.Copy(os.Stdout, os.Stdin)
		default:
			fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", os.Args[i+1])
			os.Exit(2)
		}
		os.Exit(0)
	}
}

// startFailureReason is the simulated launcher stderr: the detailed start
// cause a waitStarted confirmation cannot carry ("inner start not confirmed")
// but the restricted launcher writes to the stream the outer side keeps.
const startFailureReason = "team container: the inner interpreter is missing: sh.exe not found"

func TestAttachSandboxDrainStartFailureSkipsConfirmation(t *testing.T) {
	// The outer start itself must fail before any confirmation exists: a
	// working directory that cannot exist makes the exec's own start fail
	// on every platform, without leaning on how a private launcher reports
	// a missing inner tool.
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	cmd := exec.CommandContext(context.Background(), exe, "-test.run=^TestSandboxLaunchHelper$")
	cmd.Dir = filepath.Join(dir, "guaranteed-missing-workdir")
	confirmed := false
	watch, err := attachSandboxDrain(cmd, io.Discard, io.Discard, func() error {
		confirmed = true
		return nil
	})
	if err == nil || watch != nil {
		t.Fatalf("attachSandboxDrain = (%v, %v), want (nil, start error)", watch, err)
	}
	if confirmed {
		t.Fatal("waitStarted ran although the outer command never started")
	}
}

func TestAttachSandboxDrainConfirmFailureReclaimsProcess(t *testing.T) {
	dir := t.TempDir()
	cmd := newCommand(context.Background(), sandboxHelperArgv(t, "sleep"), dir, nil)
	var out, errOut bytes.Buffer
	cause := errors.New("sandbox: inner start not confirmed: container exited")
	watch, err := attachSandboxDrain(cmd, &out, &errOut, func() error { return cause })
	if watch != nil || !errors.Is(err, cause) {
		t.Fatalf("attachSandboxDrain = (%v, %v), want (nil, cause)", watch, err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("the started command was never reaped: cmd.Wait did not run")
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("streams = (%q, %q), want empty", out.String(), errOut.String())
	}
}

func TestAttachSandboxDrainConfirmSuccessStreams(t *testing.T) {
	dir := t.TempDir()
	cmd := newCommand(context.Background(), sandboxHelperArgv(t, "streams"), dir, nil)
	var out, errOut bytes.Buffer
	started := false
	watch, err := attachSandboxDrain(cmd, &out, &errOut, func() error {
		started = true
		return nil
	})
	if err != nil || watch == nil {
		t.Fatalf("attachSandboxDrain = (%v, %v), want (watch, nil)", watch, err)
	}
	if !started {
		t.Fatal("waitStarted never ran after a successful Start")
	}
	if waitErr, _ := watch.wait(); waitErr != nil {
		t.Fatalf("wait: %v", waitErr)
	}
	if out.String() != "out\n" || errOut.String() != "err\n" {
		t.Fatalf("streams = (%q, %q), want (\"out\\n\", \"err\\n\")", out.String(), errOut.String())
	}
}

func TestRunDuplexConfirmFailureOneShot(t *testing.T) {
	dir := t.TempDir()
	dctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	argv := sandboxHelperArgv(t, "sleep")
	cmd := newCommand(dctx, argv, dir, nil)
	notified := make(chan int, 1)
	_, err := runDuplexCmd(dctx, cancel, cmd, func() error {
		return errors.New("sandbox: inner start not confirmed: container exited")
	}, argv, nil, "", io.Discard, nil, func(pid int) { notified <- pid }, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "inner start not confirmed") {
		t.Fatalf("runDuplexCmd err = %v, want the inner-start confirmation cause", err)
	}
	if want := filepath.Base(argv[0]) + ": "; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("failure label = %q, want the diagnosis argv label %q", err.Error(), want)
	}
	select {
	case pid := <-notified:
		t.Fatalf("the session was notified with pid %d although the inner start failed", pid)
	default:
	}
	if cmd.ProcessState == nil {
		t.Fatal("the command was never reaped after the failed confirmation")
	}
}

// The receipt for an outer start whose inner command never came up: a
// start-stage failure, no session notification, no duplex input and no
// surviving process.
func TestRunDuplexConfirmFailureDuplexSendsNothing(t *testing.T) {
	dir := t.TempDir()
	dctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	argv := sandboxHelperArgv(t, "sleep")
	cmd := newCommand(dctx, argv, dir, nil)
	notified := make(chan int, 1)
	sent := make(chan struct{}, 1)
	send := func(ctx context.Context, w io.Writer) error {
		sent <- struct{}{}
		_, err := w.Write([]byte("hello\n"))
		return err
	}
	_, err := runDuplexCmd(dctx, cancel, cmd, func() error {
		return errors.New("sandbox: inner start not confirmed: container exited")
	}, argv, nil, "", io.Discard, nil, func(pid int) { notified <- pid }, nil, send)
	if err == nil || !strings.HasPrefix(err.Error(), "start: ") || !strings.Contains(err.Error(), "inner start not confirmed") {
		t.Fatalf("runDuplexCmd err = %v, want the start-stage confirmation cause", err)
	}
	select {
	case pid := <-notified:
		t.Fatalf("the session was notified with pid %d although the inner start failed", pid)
	default:
	}
	select {
	case <-sent:
		t.Fatal("duplex input was sent although the inner start failed")
	default:
	}
	if cmd.ProcessState == nil {
		t.Fatal("the command was never reaped after the failed confirmation")
	}
}

// A duplex confirmation failure must keep the launcher's own stderr reason:
// the helper writes the real cause to stderr and only then signals, the
// bounded shell-free waitStarted stand-in returns after the signal, and the
// kept error carries the start-stage cause and that reason — with no session
// notification and no duplex input.
func TestRunDuplexConfirmFailureKeepsStartStderrReason(t *testing.T) {
	dir := t.TempDir()
	signal := filepath.Join(dir, "reason-on-stderr")
	dctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	argv := sandboxHelperArgv(t, "startfail", signal)
	cmd := newCommand(dctx, argv, dir, nil)
	notified := make(chan int, 1)
	sent := make(chan struct{}, 1)
	send := func(ctx context.Context, w io.Writer) error {
		sent <- struct{}{}
		_, err := w.Write([]byte("hello\n"))
		return err
	}
	_, err := runDuplexCmd(dctx, cancel, cmd, func() error {
		// Bounded, shell-free wait: the helper touches the signal file only
		// after the reason is already on stderr, so the confirmation can
		// only fail once the reason is readable.
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, serr := os.Stat(signal); serr == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		return errors.New("sandbox: inner start not confirmed: container exited without the start confirmation")
	}, argv, nil, "", io.Discard, nil, func(pid int) { notified <- pid }, nil, send)
	if err == nil || !strings.HasPrefix(err.Error(), "start: ") || !strings.Contains(err.Error(), "inner start not confirmed") {
		t.Fatalf("runDuplexCmd err = %v, want the start-stage confirmation cause", err)
	}
	if !strings.Contains(err.Error(), startFailureReason) {
		t.Fatalf("runDuplexCmd err = %v, want the launcher's stderr reason %q kept", err, startFailureReason)
	}
	select {
	case pid := <-notified:
		t.Fatalf("the session was notified with pid %d although the inner start failed", pid)
	default:
	}
	select {
	case <-sent:
		t.Fatal("duplex input was sent although the inner start failed")
	default:
	}
	if cmd.ProcessState == nil {
		t.Fatal("the command was never reaped after the failed confirmation")
	}
}

func TestRunDuplexConfirmSuccessDuplexNotifiesThenStreams(t *testing.T) {
	dir := t.TempDir()
	dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	argv := sandboxHelperArgv(t, "relay")
	cmd := newCommand(dctx, argv, dir, nil)
	var out bytes.Buffer
	var pids []int
	send := func(ctx context.Context, w io.Writer) error {
		_, err := w.Write([]byte("hello\n"))
		return err
	}
	got, err := runDuplexCmd(dctx, cancel, cmd, func() error { return nil }, argv, nil, "", &out, nil, func(pid int) { pids = append(pids, pid) }, nil, send)
	if err != nil {
		t.Fatalf("runDuplexCmd: %v", err)
	}
	if out.String() != "hello\n" || got != "hello\n" {
		t.Fatalf("stdout = %q, tail = %q, want \"hello\\n\"", out.String(), got)
	}
	if len(pids) != 1 || cmd.Process == nil || pids[0] != cmd.Process.Pid {
		t.Fatalf("notifications = %v, want exactly the started pid", pids)
	}
}

func TestRunDuplexWithoutConfirmationKeepsTrustedShape(t *testing.T) {
	dir := t.TempDir()
	dctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	argv := sandboxHelperArgv(t, "echo", "hi")
	cmd := newCommand(dctx, argv, dir, nil)
	notified := make(chan int, 1)
	got, err := runDuplexCmd(dctx, cancel, cmd, nil, argv, nil, "", nil, nil, func(pid int) { notified <- pid }, nil, nil)
	if err != nil {
		t.Fatalf("runDuplexCmd: %v", err)
	}
	if got != "hi\n" {
		t.Fatalf("stdout = %q, want \"hi\\n\"", got)
	}
	select {
	case pid := <-notified:
		var want *exec.Cmd = cmd
		if pid != want.Process.Pid {
			t.Fatalf("notification pid = %d, want %d", pid, want.Process.Pid)
		}
	default:
		t.Fatal("the trusted-host launch never notified the session")
	}
}
