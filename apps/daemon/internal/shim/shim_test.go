//go:build linux || darwin

package shim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// TestMain dispatches the shim subcommand when the test binary is
// re-executed as a detached shim by Launch (config arrives on fd 3,
// exactly like production). The subcommand is detected directly from
// argv: Launch starts the shim with an empty environment, so no env
// var can (or may) gate the helper.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "shim" {
		dir := ""
		for i, arg := range os.Args {
			if arg == "--dir" && i+1 < len(os.Args) {
				dir = os.Args[i+1]
			}
		}
		opts := defaultServeOptions
		if ttl := os.Getenv("SHIM_TEST_EXIT_TTL"); ttl != "" {
			if d, err := time.ParseDuration(ttl); err == nil {
				opts.exitTTL = d
			}
		}
		reportStartup := false
		for i, arg := range os.Args {
			if arg == "--report-startup" {
				reportStartup = true
			}
			if arg == "--dir" && i+1 < len(os.Args) {
				dir = os.Args[i+1]
			}
		}
		input := os.NewFile(launchPipeFD, "shim-launch")
		var err error
		if reportStartup {
			// Mirror the root cmd glue: an explicit reporter is inherited
			// only when --report-startup is passed.
			reporter := os.NewFile(startErrPipeFD, "shim-start-error")
			err = serveWithOptions(dir, input, reporter, opts)
		} else {
			err = serveWithOptions(dir, input, nil, opts)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "helper shim: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testTimeout(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// waitExitJSON polls for exit.json.
func waitExitJSON(t *testing.T, dir string) Exit {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		exit, err := ReadExit(dir)
		if err == nil {
			return exit
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("exit.json never appeared in %s", dir)
	return Exit{}
}

func waitShimGone(t *testing.T, ctx context.Context, meta Meta) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := waitTestProcessGone(ctx, meta.ShimPID, meta.ShimStartTime); err != nil {
		t.Fatal(err)
	}
}

func waitTestProcessGone(ctx context.Context, pid int, marker string) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var probeErr error
	for {
		if marker == "" {
			_, err := sysproc.ProcessMarker(ctx, pid)
			if errors.Is(err, sysproc.ErrProcessAbsent) {
				return nil
			}
			if err == nil {
				return fmt.Errorf("pid %d is live without a recorded identity", pid)
			}
			probeErr = err
		} else {
			matches, err := sysproc.ProcessMatches(ctx, pid, marker)
			if err == nil && !matches {
				return nil
			}
			if err != nil {
				probeErr = err
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("could not verify shutdown of pid %d: %w", pid, errors.Join(ctx.Err(), probeErr))
		case <-ticker.C:
		}
	}
}

// Keep a TTL backstop for fixtures whose control connection breaks during
// cleanup. Dedicated lifecycle tests can choose their own TTL.
const fixtureExitTTL = 15 * time.Second

func launchTestShim(t *testing.T, ctx context.Context, binary, runtime string, spec LaunchSpec, ttl time.Duration) (Meta, error) {
	t.Helper()
	meta, err := launchForTest(ctx, binary, runtime, spec, ttl)
	if err == nil {
		t.Cleanup(func() { teardownShim(t, meta) })
	}
	return meta, err
}

func launchFixture(t *testing.T, ctx context.Context, runtime string, spec LaunchSpec) Meta {
	t.Helper()
	meta, err := launchTestShim(t, ctx, os.Args[0], runtime, spec, fixtureExitTTL)
	if err != nil {
		t.Fatalf("Launch %s: %v", spec.ShimID, err)
	}
	return meta
}

func launchFixtureExpectingFailure(t *testing.T, ctx context.Context, binary, runtime string, spec LaunchSpec) error {
	t.Helper()
	meta, err := launchTestShim(t, ctx, binary, runtime, spec, fixtureExitTTL)
	if err == nil {
		t.Fatalf("Launch %s unexpectedly succeeded (shim pid %d, child pid %d)", spec.ShimID, meta.ShimPID, meta.ChildPID)
	}
	return err
}

func teardownShim(t *testing.T, meta Meta) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExitTTL+10*time.Second)
	defer cancel()
	matches, inspectErr := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
	var controlErr error
	if matches {
		controlCtx, cancelControl := context.WithTimeout(ctx, 3*time.Second)
		controlErr = stopFixtureThroughShim(controlCtx, meta)
		cancelControl()
	}
	shimErr := waitTestProcessGone(ctx, meta.ShimPID, meta.ShimStartTime)
	childErr := waitTestProcessGone(ctx, meta.ChildPID, meta.ChildStartTime)
	if err := errors.Join(shimErr, childErr); err != nil {
		t.Errorf("teardown %s (shim %d, child %d): %v", meta.ShimID, meta.ShimPID, meta.ChildPID, errors.Join(inspectErr, controlErr, err))
	} else if err := errors.Join(inspectErr, controlErr); err != nil {
		t.Logf("teardown %s converged after control error: %v", meta.ShimID, err)
	}
}

func stopFixtureThroughShim(ctx context.Context, meta Meta) error {
	client, err := Attach(ctx, meta)
	if err != nil {
		return fmt.Errorf("attach for cleanup: %w", err)
	}
	defer client.Close()
	st, err := client.Status(ctx)
	if err != nil {
		return fmt.Errorf("read status for cleanup: %w", err)
	}
	var signalErr error
	if st.Alive {
		signalErr = client.Signal(ctx, syscall.SIGKILL)
	}
	if !st.Exited {
		if _, err := client.Subscribe(ctx, st.LastSeq, func(Frame) error { return nil }); err != nil {
			return errors.Join(signalErr, fmt.Errorf("wait for child exit: %w", err))
		}
	}
	return errors.Join(signalErr, client.AckExit(ctx))
}

func collect(t *testing.T, frames []Frame, stream string) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, f := range frames {
		if f.Stream == stream {
			out.Write(f.Data)
		}
	}
	return out.Bytes()
}

func frameStream(t *testing.T, frames []Frame, stream string) []Frame {
	t.Helper()
	var out []Frame
	for _, f := range frames {
		if f.Stream == stream {
			out = append(out, f)
		}
	}
	return out
}

func TestOneshotLifecycleDetachLargeOutputAckAndOfflineReplay(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	const big = 3 << 20
	spec := LaunchSpec{
		ShimID: "oneshot-life", TaskID: "t1", RunID: "r1", ActorID: "a1", Role: "reviewer",
		Kind: KindOneshot,
		Path: "/bin/sh",
		Args: []string{"-c", fmt.Sprintf("echo small; head -c %d /dev/zero | tr '\\0' 'x'; echo oops >&2; exit 7", big)},
		Env:  []string{"PATH=/usr/bin:/bin"},
	}
	meta := launchFixture(t, ctx, runtime, spec)

	// Detach continuity: the shim sits in its own session/process group.
	pgid, err := syscall.Getpgid(meta.ShimPID)
	if err != nil {
		t.Fatalf("getpgid(shim): %v", err)
	}
	if pgid == syscall.Getpgrp() {
		t.Fatalf("shim pid %d is still in the launcher's process group", meta.ShimPID)
	}

	// Permissions and compact layout.
	if info, err := os.Stat(meta.Dir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("shim dir mode = %v, err = %v", info.Mode(), err)
	}
	for _, name := range []string{"meta.json", "raw.ndjson"} {
		info, err := os.Stat(filepath.Join(meta.Dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode = %v", name, info.Mode())
		}
	}

	client, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var frames []Frame
	exit, err := client.Subscribe(ctx, 0, func(f Frame) error {
		frames = append(frames, f)
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if exit.ExitCode != 7 || exit.Signal != "" {
		t.Fatalf("exit = %+v", exit)
	}
	if got := collect(t, frames, streamStdout); len(got) != len("small\n")+big || !bytes.HasPrefix(got, []byte("small\n")) {
		t.Fatalf("stdout mismatch: len=%d prefix=%q", len(got), got[:min(20, len(got))])
	}
	if !bytes.Contains(collect(t, frames, streamStderr), []byte("oops")) {
		t.Fatal("stderr frames lost oops")
	}
	// Every output frame is covered by the published watermark.
	for _, f := range frames {
		if f.Seq > exit.LastSeq {
			t.Fatalf("frame seq %d beyond exit LastSeq %d", f.Seq, exit.LastSeq)
		}
	}

	// Replay from disk matches the live stream, gap-free.
	var replayed bytes.Buffer
	lastSeq := uint64(0)
	if err := Replay(ctx, meta.Dir, 0, func(f Frame) error {
		if f.Seq <= lastSeq && lastSeq != 0 {
			t.Fatalf("replay out of order at seq %d", f.Seq)
		}
		lastSeq = f.Seq
		if f.Stream == streamStdout {
			replayed.Write(f.Data)
		}
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if !bytes.Equal(replayed.Bytes(), collect(t, frames, streamStdout)) {
		t.Fatal("replay output differs from live stream")
	}

	// Ack: shim shuts down, socket disappears, files stay for offline use.
	if err := client.AckExit(ctx); err != nil {
		t.Fatalf("AckExit: %v", err)
	}
	waitShimGone(t, ctx, meta)
	if _, err := os.Lstat(meta.SocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still present after ack: %v", err)
	}
	if _, err := ReadExit(meta.Dir); err != nil {
		t.Fatalf("offline ReadExit after ack: %v", err)
	}
	if _, err := ReadMeta(meta.Dir); err != nil {
		t.Fatalf("offline ReadMeta after ack: %v", err)
	}
}

func TestOneshotEnvSecretsNotInMeta(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "oneshot-secret", Kind: KindOneshot,
		Path: "/bin/sh", Args: []string{"-c", `printf %s "$SHIM_PROBE"`},
		Env: []string{"SHIM_PROBE=probe-secret-value"},
	})
	client, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var frames []Frame
	if _, err := client.Subscribe(ctx, 0, func(f Frame) error {
		frames = append(frames, f)
		return nil
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if got := collect(t, frames, streamStdout); string(got) != "probe-secret-value" {
		t.Fatalf("stdout = %q", got)
	}
	metaBytes, err := os.ReadFile(filepath.Join(meta.Dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(metaBytes), "probe-secret-value") || strings.Contains(string(metaBytes), "SHIM_PROBE") {
		t.Fatal("meta.json leaked child env")
	}
}

func TestLaunchStartupFailureDiagnostic(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	// Child executable does not exist: the shim records the redacted OS
	// cause on its startup-error pipe and Launch surfaces it.
	err := launchFixtureExpectingFailure(t, ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "bad-child", Kind: KindOneshot, Path: "/nonexistent/child-binary-xyz",
	})
	if !strings.Contains(err.Error(), "start child") || strings.Contains(err.Error(), "exit status") {
		t.Fatalf("startup error lacks the real cause: %v", err)
	}
	// Shim binary that is not the shim: it exits without publishing meta.
	err = launchFixtureExpectingFailure(t, ctx, "/usr/bin/true", runtime, LaunchSpec{
		ShimID: "bad-shim", Kind: KindOneshot, Path: "/usr/bin/true",
	})
	if !strings.Contains(err.Error(), "before publishing meta") {
		t.Fatalf("Launch with non-shim binary: %v", err)
	}
	// Unsafe shim ids are rejected outright; an unexpected success is
	// registered for teardown by the helper before failing the test.
	launchFixtureExpectingFailure(t, ctx, os.Args[0], runtime, LaunchSpec{ShimID: "../escape", Kind: KindOneshot, Path: "/usr/bin/true"})
}

func TestAttachRejectsTamperedMeta(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "tampered", Kind: KindOneshot, Path: "/usr/bin/true",
	})
	bad := meta
	bad.ProtocolVersion = ProtocolVersion + 1
	if _, err := Attach(ctx, bad); err == nil || !strings.Contains(err.Error(), "protocol version") {
		t.Fatalf("Attach with wrong version: %v", err)
	}
}

func TestLaunchRejectsEmptyEnvLeakAndPATHResolution(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	// Bare name resolved via the launcher's PATH.
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "path-resolve", Kind: KindOneshot,
		Path: "sh", Args: []string{"-c", `printf %s "$DAEMON_ONLY_VAR"`},
		Env: []string{"PATH=/usr/bin:/bin"},
	})
	client, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var frames []Frame
	if _, err := client.Subscribe(ctx, 0, func(f Frame) error {
		frames = append(frames, f)
		return nil
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	// The launcher's own env must NOT leak into the child.
	if got := collect(t, frames, streamStdout); string(got) != "" {
		t.Fatalf("child inherited daemon env: %q", got)
	}
}

func TestDuplexStdinAnchorsCloseAndExactFrames(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "duplex-cat", TaskID: "t2", Kind: KindDuplex,
		Path: "/bin/cat", Env: []string{"PATH=/usr/bin:/bin"},
	})
	client, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var frames []Frame
	done := make(chan error, 1)
	var exit Exit
	go func() {
		e, err := client.Subscribe(ctx, 0, func(f Frame) error {
			frames = append(frames, f)
			return nil
		})
		exit = e
		done <- err
	}()
	// Ack before exit must fail cleanly.
	if err := client.AckExit(ctx); err == nil || !strings.Contains(err.Error(), "exit not complete") {
		t.Fatalf("AckExit pre-exit: %v", err)
	}
	const payload = "hello duplex turn\n"
	if err := client.WriteStdin(ctx, []byte(payload), true, "turn-1"); err != nil {
		t.Fatalf("WriteStdin: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Subscribe never returned")
	}
	if exit.ExitCode != 0 {
		t.Fatalf("cat exit = %+v", exit)
	}
	if exit.Error != "" {
		t.Fatalf("clean cat exit recorded errors: %q", exit.Error)
	}
	if got := collect(t, frames, streamStdout); string(got) != payload {
		t.Fatalf("echo = %q", got)
	}
	attempts := frameStream(t, frames, streamStdinAttempt)
	results := frameStream(t, frames, streamStdin)
	closes := frameStream(t, frames, streamStdinClosed)
	if len(attempts) != 1 || len(results) != 1 || len(closes) != 1 {
		t.Fatalf("stdin frames: attempts=%d results=%d closes=%d", len(attempts), len(results), len(closes))
	}
	if attempts[0].WriteID == "" || attempts[0].WriteID != results[0].WriteID || closes[0].WriteID != attempts[0].WriteID {
		t.Fatal("stdin frames do not share a WriteID")
	}
	if string(results[0].Data) != payload {
		t.Fatalf("accepted bytes = %q", results[0].Data)
	}
	// The anchor points at the attempt frame's seq and the byte offset
	// recorded just before that frame.
	updated, err := ReadMeta(meta.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.TurnAnchors) != 1 {
		t.Fatalf("anchors = %+v", updated.TurnAnchors)
	}
	anchor := updated.TurnAnchors[0]
	if anchor.ID != "turn-1" || anchor.Seq != attempts[0].Seq {
		t.Fatalf("anchor %+v does not match attempt frame seq %d", anchor, attempts[0].Seq)
	}
	// The anchor offset must point exactly at the attempt frame, so a
	// re-attach replaying from this offset re-derives the turn from its
	// opening stdin_attempt. For the very first turn of an empty
	// journal that offset is legitimately 0.
	fr, err := openFrameReader(filepath.Join(meta.Dir, "raw.ndjson"), anchor.Offset)
	if err != nil {
		t.Fatal(err)
	}
	frame0, ok, err := fr.next()
	_ = fr.close()
	if err != nil || !ok {
		t.Fatalf("replay from anchor offset %d: ok=%v err=%v", anchor.Offset, ok, err)
	}
	if frame0.Seq != anchor.Seq || frame0.Stream != streamStdinAttempt || frame0.WriteID != attempts[0].WriteID {
		t.Fatalf("anchor does not point at the attempt frame: %+v", frame0)
	}
}

func TestSimultaneousStatusDuringLiveSubscribe(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "duplex-sleep", Kind: KindDuplex,
		Path: "/bin/sleep", Args: []string{"30"},
	})
	client, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	subErr := make(chan error, 1)
	go func() {
		_, err := client.Subscribe(ctx, 0, func(Frame) error { return nil })
		subErr <- err
	}()
	for i := 0; i < 10; i++ {
		st, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status during live subscribe: %v", err)
		}
		if !st.Alive || st.ChildPID != meta.ChildPID {
			t.Fatalf("status = %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := client.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatalf("Signal: %v", err)
	}
	select {
	case err := <-subErr:
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Subscribe never returned after SIGTERM")
	}
	exit, err := ReadExit(meta.Dir)
	if err != nil {
		t.Fatalf("ReadExit: %v", err)
	}
	if exit.Signal != "TERM" {
		t.Fatalf("exit signal = %q", exit.Signal)
	}
	client2, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("Attach after exit: %v", err)
	}
	if err := client2.AckExit(ctx); err != nil {
		t.Fatalf("AckExit: %v", err)
	}
	waitShimGone(t, ctx, meta)
}

func TestAttachReplacementRejectsStaleMutations(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "duplex-replace", Kind: KindDuplex,
		Path: "/bin/sleep", Args: []string{"30"},
	})
	c1, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("first Attach: %v", err)
	}
	c2, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("second Attach: %v", err)
	}
	// Stale lease mutations fail with the typed superseded error...
	if _, err := c1.roundTrip(ctx, request{Op: opSignal, Lease: c1.lease, Signal: "KILL"}); !errors.Is(err, ErrLeaseSuperseded) {
		t.Fatalf("stale signal = %v", err)
	}
	if err := c1.WriteStdin(ctx, []byte("x"), false, ""); err == nil {
		t.Fatal("stale write_stdin succeeded")
	}
	// ...and never touched the child.
	st, err := c2.Status(ctx)
	if err != nil || !st.Alive {
		t.Fatalf("status after stale attempts: %+v err=%v", st, err)
	}
	// The new lease keeps working.
	if err := c2.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatalf("c2 Signal: %v", err)
	}
	waitExitJSON(t, meta.Dir)
	if err := c2.AckExit(ctx); err != nil {
		t.Fatalf("c2 AckExit: %v", err)
	}
	waitShimGone(t, ctx, meta)
}

func TestFastExitTTLOfflineReplay(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	// The exit TTL reaches the spawned test-binary shim through the
	// private launch pipe via launchForTest, never the environment:
	// Launch deliberately empties the shim's env.
	// The child is a fast-exiting process that still emits a small,
	// deterministic stdout payload (sh builtin printf, no sleeps, no
	// external binaries): the pipe bytes outlive the writer and the
	// shim drains the output pumps before recording exit, so offline
	// replay always contains the payload. The asynchronous oneshot
	// stdin frames, by contrast, race with setExit on a child this
	// fast and may be refused entirely — they are tolerated but never
	// relied upon.
	const payload = "fast-exit-ok"
	meta, err := launchTestShim(t, ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "fast-exit", Kind: KindOneshot,
		Path: "/bin/sh", Args: []string{"-c", "printf " + payload}, Env: []string{"PATH=/usr/bin:/bin"},
	}, 700*time.Millisecond)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	// Fast exit: the child may already be a zombie when meta is
	// published; meta must still carry it.
	if meta.ChildPID <= 0 {
		t.Fatalf("child pid missing from meta: %+v", meta)
	}
	exit := waitExitJSON(t, meta.Dir)
	if exit.ExitCode != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	// No ack: the shim must self-exit after the TTL, leaving the disk
	// state for offline replay.
	waitShimGone(t, ctx, meta)
	if _, err := os.Lstat(meta.SocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still present after TTL: %v", err)
	}
	// Offline replay includes the exact stdout payload; stdout may be
	// split across read chunks, and stdin frames may or may not have
	// won the race against the exit record.
	var stdout bytes.Buffer
	frames := 0
	if err := Replay(ctx, meta.Dir, 0, func(f Frame) error {
		frames++
		if f.Stream == streamStdout {
			stdout.Write(f.Data)
		}
		return nil
	}); err != nil {
		t.Fatalf("offline Replay: %v", err)
	}
	if frames == 0 {
		t.Fatal("no frames replayed")
	}
	if got := stdout.String(); got != payload {
		t.Fatalf("replayed stdout = %q, want %q", got, payload)
	}
}

func TestOwnershipLossStopsDetachedShim(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
		loss string
	}{
		{"live-directory-removed", true, "directory"},
		{"live-socket-removed", true, "socket"},
		{"exited-directory-removed-without-ack", false, "directory"},
		{"exited-socket-replaced-without-ack", false, "replacement socket"},
		{"live-lock-replaced", true, "replacement lock"},
		{"live-directory-replaced", true, "replacement directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testTimeout(t)
			spec := LaunchSpec{ShimID: "ownership-loss", Kind: KindDuplex, Path: "/usr/bin/true"}
			if tc.live {
				spec.Path = "/bin/sleep"
				spec.Args = []string{"9"} // self-terminates even when testing a broken shim
			}
			meta := launchFixture(t, ctx, shortTempDir(t), spec)
			var err error
			if !tc.live {
				waitExitJSON(t, meta.Dir)
			}
			for _, p := range []struct {
				pid    int
				marker string
				want   bool
			}{{meta.ShimPID, meta.ShimStartTime, true}, {meta.ChildPID, meta.ChildStartTime, tc.live}} {
				if matches, err := sysproc.ProcessMatches(ctx, p.pid, p.marker); err != nil || matches != p.want {
					t.Fatalf("precondition pid %d: alive=%t, want %t, error=%v", p.pid, matches, p.want, err)
				}
			}

			var replacement *net.UnixListener
			switch tc.loss {
			case "directory":
				err = os.RemoveAll(meta.Dir)
			case "socket":
				err = os.Remove(meta.SocketPath)
			case "replacement socket":
				if err = os.Remove(meta.SocketPath); err == nil {
					replacement, err = sysproc.ListenUnix(meta.SocketPath)
					if err == nil {
						t.Cleanup(func() { _ = replacement.Close() })
					}
				}
			case "replacement lock":
				lock := filepath.Join(meta.Dir, "shim.lock")
				if err = os.Remove(lock); err == nil {
					err = os.WriteFile(lock, []byte("successor"), 0600)
				}
			case "replacement directory":
				if err = os.Rename(meta.Dir, meta.Dir+".old"); err == nil {
					err = os.Mkdir(meta.Dir, 0700)
				}
			}
			if err != nil {
				t.Fatalf("induce %s loss: %v", tc.loss, err)
			}

			shutdown, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if err := waitTestProcessGone(shutdown, meta.ShimPID, meta.ShimStartTime); err != nil {
				t.Fatalf("shim did not converge after %s loss: %v", tc.loss, err)
			}
			if tc.live {
				if err := waitTestProcessGone(shutdown, meta.ChildPID, meta.ChildStartTime); err != nil {
					t.Fatalf("child did not converge after %s loss: %v", tc.loss, err)
				}
			}
			switch tc.loss {
			case "socket":
				exit, err := ReadExit(meta.Dir)
				if err != nil || exit.Signal != "KILL" || !strings.Contains(exit.Error, "inspect control socket: no such file") {
					t.Fatalf("offline exit after socket removal: %+v, error=%v", exit, err)
				}
			case "replacement socket":
				conn, err := net.DialTimeout("unix", meta.SocketPath, time.Second)
				if err != nil {
					t.Fatalf("replacement socket became unreachable: %v", err)
				}
				_ = conn.Close()
				if _, err := ReadExit(meta.Dir); err != nil {
					t.Fatalf("offline exit after socket replacement: %v", err)
				}
			case "replacement lock", "replacement directory":
				if _, err := os.Lstat(exitJSONPath(meta.Dir)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("old shim published an exit in replacement state: %v", err)
				}
			}
		})
	}
}

func TestFixtureTeardownAfterLaunchContextCanceled(t *testing.T) {
	var meta Meta
	t.Run("live", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		meta = launchFixture(t, ctx, shortTempDir(t), LaunchSpec{
			ShimID: "cleanup-canceled", Kind: KindDuplex, Path: "/bin/sleep", Args: []string{"6"},
		})
		cancel()
	})
	if meta.ShimPID == 0 {
		t.Fatal("fixture did not launch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitTestProcessGone(ctx, meta.ShimPID, meta.ShimStartTime); err != nil {
		t.Fatal(err)
	}
	if err := waitTestProcessGone(ctx, meta.ChildPID, meta.ChildStartTime); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointLossReportsJournalFailure(t *testing.T) {
	ctx := testTimeout(t)
	dir := shortTempDir(t)
	if err := os.Mkdir(exitJSONPath(dir)+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "control.sock")
	cfg := launchConfig{
		ProtocolVersion: ProtocolVersion, Kind: KindDuplex, SocketPath: sock,
		Path: "/bin/sleep", Args: []string{"6"}, TestExitTTL: time.Second,
	}
	served := make(chan error, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		served <- serveWithOptions(dir, bytes.NewReader(configLine(cfg)), nil, defaultServeOptions)
	}()
	t.Cleanup(func() {
		select {
		case <-joined:
		case <-time.After(10 * time.Second):
			t.Error("in-process shim did not finish after journal failure")
		}
	})
	ready, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if _, err := awaitReady(ready, dir, sock, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err == nil || !strings.Contains(err.Error(), "inspect control socket: no such file") ||
			!strings.Contains(err.Error(), "record exit state:") || !strings.Contains(err.Error(), "is a directory") ||
			strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "\n") {
			t.Fatalf("shutdown error lost its redacted causes: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("shim did not return after socket loss")
	}
}

func TestShutdownDiagnosticToLocalSyslog(t *testing.T) {
	dir := shortTempDir(t)
	socket := filepath.Join(dir, "syslog.sock")
	listener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	s := &server{dir: dir, meta: &Meta{SocketPath: socket}}
	cause := s.shutdownError(fmt.Errorf("inspect %s: %w\r\n%s", dir, os.ErrNotExist, strings.Repeat("x", 400)))
	if err := writeRuntimeSyslog(socket, cause); err != nil {
		t.Fatal(err)
	}
	var buf [512]byte
	n, _, err := listener.ReadFromUnix(buf[:])
	if err != nil {
		t.Fatal(err)
	}
	tag := fmt.Sprintf(" clickvibe-shim[%d]: ", os.Getpid())
	header, line, ok := strings.Cut(string(buf[:n]), tag)
	if !ok || !strings.HasPrefix(header, "<27>") ||
		!strings.HasPrefix(line, "shim: shutdown: inspect <state>: "+os.ErrNotExist.Error()) ||
		len(line) > 300 || strings.Contains(line, dir) || strings.ContainsAny(line, "\r\n") {
		t.Fatalf("unexpected syslog diagnostic %q", buf[:n])
	}
	if err := writeRuntimeSyslog(filepath.Join(dir, "missing.sock"), cause); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing syslog socket: %v", err)
	}
	t.Run("closed before delivery", func(t *testing.T) {
		closed := filepath.Join(dir, "closed.sock")
		closedListener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: closed, Net: "unixgram"})
		if err != nil {
			t.Fatal(err)
		}
		if err := closedListener.Close(); err != nil {
			t.Fatal(err)
		}
		if err := writeRuntimeSyslog(closed, cause); err == nil {
			t.Fatal("delivery to a bound socket closed before delivery unexpectedly succeeded")
		}
	})
}

func endpointTestServer(t *testing.T) (*server, *net.UnixListener, ownedPath) {
	t.Helper()
	dir := shortTempDir(t)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := acquireShimLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	lockInfo, err := lock.Stat()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "control.sock")
	listener, err := sysproc.ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = listener.Close() })
	socketInfo, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{
		opts: serveOptions{exitTTL: time.Minute}, dir: dir, meta: &Meta{SocketPath: path},
		ownership: stateOwnership{
			dir:  ownedPath{"state directory", dir, dirInfo},
			lock: ownedPath{"state lock", lock.Name(), lockInfo},
		},
		exitDone: make(chan struct{}), ackCh: make(chan struct{}),
	}
	return s, listener, ownedPath{"control socket", path, socketInfo}
}

func TestServeEndpointReturnsAcceptError(t *testing.T) {
	s, listener, socket := endpointTestServer(t)
	s.reaping = true
	close(s.exitDone)
	if err := listener.SetDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	err := s.serveEndpoint(listener, socket, nil)
	if err == nil || !strings.Contains(err.Error(), "accept control connection:") ||
		!strings.Contains(err.Error(), os.ErrDeadlineExceeded.Error()) || strings.Contains(err.Error(), socket.path) {
		t.Fatalf("serve after accept deadline: %v", err)
	}
}

type scriptedAcceptListener struct {
	net.Listener
	accept func() (net.Conn, error)
}

func (l scriptedAcceptListener) Accept() (net.Conn, error) { return l.accept() }

func TestServeEndpointRecoversAcceptWithoutStoppingLiveChild(t *testing.T) {
	s, listener, socket := endpointTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	j, err := openJournal(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.close() })
	s.j = j
	s.conns = make(map[net.Conn]int)
	s.meta.ProtocolVersion = ProtocolVersion
	s.meta.ShimPID = os.Getpid()
	s.meta.ShimStartTime, err = sysproc.ProcessMarker(ctx, s.meta.ShimPID)
	if err != nil {
		t.Fatal(err)
	}
	child, stdin, stdout, stderr, err := spawnChild(launchConfig{Path: "/bin/sleep", Args: []string{"6"}})
	if err != nil {
		t.Fatal(err)
	}
	s.stdin, s.stdout, s.stderr = stdin, stdout, stderr
	s.childPID, s.childGroup, s.meta.ChildPID = child.Process.Pid, child.Process.Pid, child.Process.Pid
	s.childMarker, err = sysproc.ProcessMarker(ctx, s.childPID)
	s.meta.ChildStartTime = s.childMarker
	outDone, errDone := make(chan error, 1), make(chan error, 1)
	go pump(stdout, streamStdout, j, outDone)
	go pump(stderr, streamStderr, j, errDone)
	go s.awaitChild(child, outDone, errDone)

	failures := []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ECONNABORTED}
	injected := scriptedAcceptListener{listener, func() (net.Conn, error) {
		if len(failures) == 0 {
			return listener.Accept()
		}
		err := failures[0]
		failures = failures[1:]
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept", err)}
	}}
	served := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		served <- s.serveEndpoint(injected, socket, child)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Error("shim did not finish after closing test listener")
		}
	})
	if err != nil {
		t.Fatalf("inspect test child: %v", err)
	}

	client, err := Attach(ctx, *s.meta)
	if err != nil {
		t.Fatalf("attach after injected accept failures: %v", err)
	}
	defer client.Close()
	status, err := client.Status(ctx)
	if err != nil || !status.Alive {
		t.Fatalf("status after accept recovery: %+v, error=%v", status, err)
	}
	if matches, err := sysproc.ProcessMatches(ctx, s.childPID, s.childMarker); err != nil || !matches {
		t.Fatalf("original child after accept recovery: alive=%t, error=%v", matches, err)
	}
	if err := client.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	exit, err := client.Subscribe(ctx, 0, func(Frame) error { return nil })
	if err != nil || exit.Signal != "TERM" {
		t.Fatalf("exit after explicit signal: %+v, error=%v", exit, err)
	}
	if err := client.AckExit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve after recovery and ack: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestServeEndpointShutsDownDuringAcceptBackoff(t *testing.T) {
	for _, ack := range []bool{true, false} {
		name := "TTL"
		if ack {
			name = "ack"
		}
		t.Run(name, func(t *testing.T) {
			s, listener, socket := endpointTestServer(t)
			s.reaping = true
			if !ack {
				s.opts.exitTTL = 20 * time.Millisecond
			}
			first := true
			stopInjection := make(chan struct{})
			injected := scriptedAcceptListener{listener, func() (net.Conn, error) {
				if first {
					first = false
					close(s.exitDone)
					if ack {
						close(s.ackCh)
					}
				}
				select {
				case <-stopInjection:
					return nil, syscall.EBADF
				default:
					return nil, syscall.EMFILE
				}
			}}
			served := make(chan error, 1)
			go func() { served <- s.serveEndpoint(injected, socket, nil) }()
			select {
			case err := <-served:
				if err != nil {
					t.Fatalf("shutdown during recoverable accept failures: %v", err)
				}
			case <-time.After(2 * time.Second):
				close(stopInjection)
				select {
				case err := <-served:
					t.Fatalf("shutdown waited for a terminal accept error: %v", err)
				case <-time.After(time.Second):
					t.Fatal("serve did not return after a terminal accept error")
				}
			}
		})
	}
}

func TestReplayDetectsCorruptAndIncompleteJournals(t *testing.T) {
	ctx := testTimeout(t)
	dir := t.TempDir()
	raw := filepath.Join(dir, "raw.ndjson")
	write := func(content string) {
		if err := os.WriteFile(raw, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	frame := func(seq uint64) string {
		return fmt.Sprintf(`{"seq":%d,"ts":"2026-01-01T00:00:00Z","stream":"stdout","data":"aGk="}`+"\n", seq)
	}
	// Incomplete trailing frame.
	write(frame(1) + frame(2)[:len(frame(2))-1])
	err := Replay(ctx, dir, 0, func(Frame) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "incomplete trailing frame") {
		t.Fatalf("incomplete replay err = %v", err)
	}
	// Sequence gap.
	write(frame(1) + frame(3))
	err = Replay(ctx, dir, 0, func(Frame) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "sequence gap") {
		t.Fatalf("gap replay err = %v", err)
	}
	// Healthy journal replays both frames.
	write(frame(1) + frame(2))
	var seen []uint64
	if err := Replay(ctx, dir, 0, func(f Frame) error { seen = append(seen, f.Seq); return nil }); err != nil {
		t.Fatalf("healthy replay: %v", err)
	}
	if len(seen) != 2 || seen[0] != 1 || seen[1] != 2 {
		t.Fatalf("seen = %v", seen)
	}
}

func TestClientRejectsUnsupportedSignals(t *testing.T) {
	ctx := testTimeout(t)
	var c Client
	if err := c.Signal(ctx, syscall.SIGHUP); err == nil || !strings.Contains(err.Error(), "unsupported signal") {
		t.Fatalf("SIGHUP = %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- subscribe cursor/gap/EOF edge cases (white-box) ---

// runSubscribe drives s.subscribe against one net.Pipe end and returns
// a decoder of the responses the shim writes back.
func runSubscribe(t *testing.T, s *server, req *request) (*bufio.Reader, net.Conn, <-chan struct{}) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.subscribe(serverConn, req)
	}()
	t.Cleanup(func() { _ = clientConn.Close() })
	return bufio.NewReader(clientConn), clientConn, done
}

func readSubResponse(t *testing.T, br *bufio.Reader) response {
	t.Helper()
	line, err := readLineLimited(br, 1<<20)
	if err != nil {
		t.Fatalf("read subscribe response: %v", err)
	}
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("decode subscribe response: %v", err)
	}
	return resp
}

func newTestJournalServer(t *testing.T) (*server, *journal) {
	t.Helper()
	dir := t.TempDir()
	j, err := openJournal(dir)
	if err != nil {
		t.Fatalf("openJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.close() })
	return &server{dir: dir, j: j, opts: defaultServeOptions}, j
}

// FromSeq must filter on every loop iteration, including frames that
// arrive after the subscribe's first snapshot (the future cursor), and
// the stream must stay exact.
func TestSubscribeFiltersFromSeqOnFutureCursor(t *testing.T) {
	s, j := newTestJournalServer(t)
	if _, _, err := j.append(streamStdout, []byte("one"), ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := j.append(streamStdout, []byte("two"), ""); err != nil {
		t.Fatal(err)
	}
	br, clientConn, done := runSubscribe(t, s, &request{Op: opSubscribe, FromSeq: 3})
	// Frames 1,2 are below FromSeq even though the first snapshot
	// already covered them; nothing may be delivered yet.
	if _, _, err := j.append(streamStdout, []byte("three"), ""); err != nil {
		t.Fatal(err)
	}
	// Future cursor: a frame appended after the subscribe's first loop
	// must be delivered by the same filter rule.
	resp := readSubResponse(t, br)
	if resp.Frame == nil || resp.Frame.Seq != 3 || string(resp.Frame.Data) != "three" {
		t.Fatalf("future frame = %+v", resp)
	}
	_ = clientConn.Close()
	<-done
}

// An EOF (or torn record) inside the declared snapshot boundary must
// fail the subscription, never silently truncate.
func TestSubscribeFailsOnEOWithinSnapshot(t *testing.T) {
	s, j := newTestJournalServer(t)
	if _, _, err := j.append(streamStdout, []byte("keep"), ""); err != nil {
		t.Fatal(err)
	}
	torn := []byte(`{"seq":2,"ts":"2026-01-01T00:00:00Z","stream":"stdout"`)
	if _, err := j.w.Write(torn); err != nil {
		t.Fatal(err)
	}
	// Pretend the torn record was counted into the synced boundary, as
	// a crash between the pipe write and the cursor update would.
	j.mu.Lock()
	j.offset += int64(len(torn))
	j.mu.Unlock()
	br, clientConn, done := runSubscribe(t, s, &request{Op: opSubscribe})
	resp := readSubResponse(t, br)
	if !resp.OK || resp.Frame == nil {
		t.Fatalf("expected frame 1 before the torn record, got %+v", resp)
	}
	resp = readSubResponse(t, br)
	if resp.OK || !strings.Contains(resp.Error, "incomplete trailing frame") {
		t.Fatalf("expected incomplete-frame failure, got %+v", resp)
	}
	_ = clientConn.Close()
	<-done
}

// A sequence gap inside the snapshot must fail the subscription.
func TestSubscribeFailsOnSequenceGap(t *testing.T) {
	s, j := newTestJournalServer(t)
	if _, _, err := j.append(streamStdout, []byte("first"), ""); err != nil {
		t.Fatal(err)
	}
	// Simulate a cursor that jumped: the next appended frame skips seqs.
	j.mu.Lock()
	j.seq = 4
	j.mu.Unlock()
	if _, _, err := j.append(streamStdout, []byte("after-gap"), ""); err != nil {
		t.Fatal(err)
	}
	br, clientConn, done := runSubscribe(t, s, &request{Op: opSubscribe})
	resp := readSubResponse(t, br)
	if !resp.OK || resp.Frame == nil {
		t.Fatalf("expected frame 1 before the gap, got %+v", resp)
	}
	resp = readSubResponse(t, br)
	if resp.OK || !strings.Contains(resp.Error, "sequence gap") {
		t.Fatalf("expected sequence gap failure, got %+v", resp)
	}
	_ = clientConn.Close()
	<-done
}

// --- killChildGroup direct-child fallback ---

// pollZombieAndAlive waits until the unreaped child has exited (the
// process marker reports definite absence: zombie or gone) and returns
// when that happens or fails the test at the deadline.
func pollAbsent(t *testing.T, pid int, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := sysproc.ProcessMarker(ctx, pid); errors.Is(err, sysproc.ErrProcessAbsent) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s (pid %d) never exited: %v", what, pid, ctx.Err())
		case <-ticker.C:
		}
	}
}

// startGroupLeader spawns /bin/sh in its own process group exactly like
// spawnChild does; the shell forks a sleeping descendant into the same
// group, records its pid, and exits, leaving an unreaped zombie leader
// that still reserves the group id. It returns the cmd and the live
// member's pid.
func startExitedLeaderWithMember(t *testing.T) (*exec.Cmd, int) {
	t.Helper()
	dir := t.TempDir()
	memberPath := filepath.Join(dir, "member.pid")
	script := `/bin/sleep 30 & printf '%s\n' "$!" > "$1"; exit 0`
	cmd := exec.Command("/bin/sh", "-c", script, "fixture", memberPath)
	sysproc.SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start group leader: %v", err)
	}
	leader := cmd.Process.Pid
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = sysproc.SignalGroup(leader, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
	})
	pollAbsent(t, leader, "group leader")
	data, err := os.ReadFile(memberPath)
	if err != nil {
		t.Fatalf("read member pid: %v", err)
	}
	member, cerr := strconv.Atoi(strings.TrimSpace(string(data)))
	if cerr != nil || member <= 1 {
		t.Fatalf("invalid member pid %q: %v", data, cerr)
	}
	if _, err := sysproc.ProcessMarker(t.Context(), member); err != nil {
		t.Fatalf("member %d is not live: %v", member, err)
	}
	if pgid, err := sysproc.ProcessGroup(member); err != nil || pgid != leader {
		t.Fatalf("member %d pgid = %d (err %v), want leader %d", member, pgid, err, leader)
	}
	return cmd, member
}

// killChildGroup on the exited-leader path must terminate a descendant
// that is still live in the group: the unreaped zombie leader keeps the
// group id reserved, and leaking the member is exactly what this path
// exists to prevent.
func TestKillChildGroupExitedLeaderKillsSurvivingMember(t *testing.T) {
	cmd, member := startExitedLeaderWithMember(t)
	if err := killChildGroup(cmd, true); err != nil {
		t.Fatalf("killChildGroup with surviving member: %v", err)
	}
	pollAbsent(t, member, "surviving group member")
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Fatalf("reap stopped leader: %v", waitErr)
	}
}

// An exited child whose group holds nothing live must stop cleanly:
// the unreaped zombie leader keeps the group registered, Darwin answers
// the group SIGKILL with EPERM for it (any live member would have been
// signalled), and Linux answers success. Either way killChildGroup
// must report nil so a clean exit never records a group-cleanup error.
func TestKillChildGroupExitedZombieOnlyGroupIsClean(t *testing.T) {
	cmd := exec.Command("/bin/cat")
	sysproc.SetProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start /bin/cat: %v", err)
	}
	pid := cmd.Process.Pid
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	if err := stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	pollAbsent(t, pid, "/bin/cat")
	if err := killChildGroup(cmd, true); err != nil {
		t.Fatalf("killChildGroup on exited zombie-only group = %v, want nil", err)
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Fatalf("reap stopped cat: %v", waitErr)
	}
	reaped = true
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("cat exit code = %d, want 0", code)
	}
}

// killChildGroup must never signal a foreign group: a child that is
// not its own group leader (here: /bin/sleep started directly without
// SetProcessGroup, so it inherits the test process group) makes the
// helper report the group mismatch, fall back to killing only the
// direct child, and leave every other process group untouched.
func TestKillChildGroupFallsBackToDirectChild(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start /bin/sleep: %v", err)
	}
	reaped := false
	// If an assertion below fails before the verified stop, the cleanup
	// still kills and reaps the direct child so no sleeper is stranded.
	t.Cleanup(func() {
		if !reaped {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("stop test child: %v", err)
			}
			if err := cmd.Wait(); err != nil && cmd.ProcessState == nil {
				t.Errorf("reap test child: %v", err)
			}
		}
	})

	pid := cmd.Process.Pid
	testPgrp := syscall.Getpgrp()
	err := killChildGroup(cmd, false)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("child group changed from %d to %d", pid, testPgrp)) {
		t.Fatalf("killChildGroup = %v, want group mismatch %d -> %d", err, pid, testPgrp)
	}
	waitErr := cmd.Wait()
	reaped = cmd.ProcessState != nil
	if !reaped || waitErr == nil {
		t.Fatalf("wait for killed child: state=%v, error=%v", cmd.ProcessState, waitErr)
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("direct child state = %v, want SIGKILL", cmd.ProcessState)
	}
}

// --- journal fatal-after-failure guard ---

// After a raw-log write/fsync failure, later appends must be refused so
// the other pump can never append a duplicate seq after a partially
// written record.
func TestAwaitPumpsAlreadyCompletedChannelsReturnFast(t *testing.T) {
	s := &server{opts: serveOptions{drainGrace: 5 * time.Second, killGrace: 2 * time.Second}}
	// One pump already completed with a clean EOF before the drain
	// begins; the other must still be consumed from its nil-masked
	// successor call. No truncation, fast true.
	outDone := make(chan error, 1)
	outDone <- nil // completed pump: value already buffered
	errs := make(chan error, 1)
	go func() {
		time.Sleep(10 * time.Millisecond)
		errs <- nil // clean EOF shortly after
	}()
	var pumpErrs []error
	if !s.awaitPumps(&outDone, &errs, s.opts.drainGrace, &pumpErrs) {
		t.Fatal("awaitPumps truncated despite both pumps completing")
	}
	if outDone != nil || errs != nil || len(pumpErrs) != 0 {
		t.Fatalf("bookkeeping: out=%v errs=%v pumpErrs=%v", outDone, errs, pumpErrs)
	}
	// Both channels nil-masked: further calls return immediately.
	if !s.awaitPumps(&outDone, &errs, 0, &pumpErrs) {
		t.Fatal("awaitPumps on nil-masked channels did not return immediately")
	}
}

func TestJournalFatalRefusesAppendsWithDuplicateSeq(t *testing.T) {
	dir := t.TempDir()
	j, err := openJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	if _, _, err := j.append(streamStdout, []byte("ok"), ""); err != nil {
		t.Fatal(err)
	}
	if err := j.w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := j.append(streamStdout, []byte("boom"), ""); err == nil {
		t.Fatal("append after closed file succeeded")
	}
	st := j.state()
	if st.Seq != 1 {
		t.Fatalf("cursor advanced on failed append: seq=%d", st.Seq)
	}
	if _, _, err := j.append(streamStdout, []byte("again"), ""); err == nil || !strings.Contains(err.Error(), "refused after earlier journal failure") {
		t.Fatalf("second append after fatal = %v", err)
	}
}

// --- lease/tracking edge cases ---

// A newly attached connection itself must stay tracked; only the
// previously tracked connections are closed on lease replacement.
func TestAttachReplacementKeepsNewConnTracked(t *testing.T) {
	ctx := testTimeout(t)
	dir := t.TempDir()
	j, err := openJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	marker, err := sysproc.ProcessMarker(ctx, os.Getpid())
	if err != nil {
		t.Fatalf("ProcessMarker: %v", err)
	}
	s := &server{
		dir: dir, j: j,
		meta:  &Meta{ShimPID: os.Getpid(), ShimStartTime: marker},
		conns: map[net.Conn]int{},
	}
	oldConn, _ := net.Pipe()
	defer oldConn.Close()
	if !s.track(oldConn) {
		t.Fatal("track old conn failed")
	}
	newConn, _ := net.Pipe()
	defer newConn.Close()
	lease, err := s.checkLease(newConn, &request{
		Op: opStatus, ProtocolVersion: ProtocolVersion,
		ControllerPID: os.Getpid(), ControllerMarker: marker,
		ExpectedShimPID: os.Getpid(), ExpectedShimMarker: marker,
	})
	if err != nil {
		t.Fatalf("checkLease attach: %v", err)
	}
	if lease == "" {
		t.Fatal("no lease issued")
	}
	s.mu.Lock()
	gen, tracked := s.conns[newConn]
	s.mu.Unlock()
	if !tracked {
		t.Fatal("newly attached connection is not tracked")
	}
	if gen != s.gen {
		t.Fatalf("new conn gen = %d, want %d", gen, s.gen)
	}
}

// Unauthenticated (never-attached) connections count against the same
// maxConns bound; they cannot grow unboundedly.
func TestUnauthenticatedConnsBoundByMaxConns(t *testing.T) {
	s := &server{conns: map[net.Conn]int{}}
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < maxConns; i++ {
		serverEnd, clientEnd := net.Pipe()
		conns = append(conns, serverEnd, clientEnd)
		if !s.track(serverEnd) {
			t.Fatalf("conn %d rejected before the bound", i)
		}
	}
	extraServer, extraClient := net.Pipe()
	conns = append(conns, extraServer, extraClient)
	if s.track(extraServer) {
		t.Fatal("connection beyond maxConns accepted")
	}
}

// A superseded lease must not be able to ack the shim's exit out from
// under the new controller.
func TestStaleLeaseCannotAckExit(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta := launchFixture(t, ctx, runtime, LaunchSpec{
		ShimID: "stale-ack", Kind: KindOneshot, Path: "/usr/bin/true", Env: []string{"PATH=/usr/bin:/bin"},
	})
	waitExitJSON(t, meta.Dir)
	c1, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("first Attach: %v", err)
	}
	c2, err := Attach(ctx, meta)
	if err != nil {
		t.Fatalf("second Attach: %v", err)
	}
	if _, err := c1.roundTrip(ctx, request{Op: opAckExit, Lease: c1.lease}); !errors.Is(err, ErrLeaseSuperseded) {
		t.Fatalf("stale ack_exit = %v", err)
	}
	if err := c2.AckExit(ctx); err != nil {
		t.Fatalf("fresh ack_exit: %v", err)
	}
	waitShimGone(t, ctx, meta)
}

// --- client chunking, Close permanence, AfterFunc cancellation ---

// fakeShimServer answers every control request with {ok:true} and
// records what it received.
func fakeShimServer(t *testing.T, sock string) <-chan *request {
	t.Helper()
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	received := make(chan *request, 16)
	receivedCh := received
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReaderSize(conn, MaxStdinChunkSize+(1<<20))
				for {
					line, err := readLineLimited(br, 1<<26)
					if err != nil {
						return
					}
					var req request
					if json.Unmarshal(line, &req) != nil {
						return
					}
					receivedCh <- &req
					resp, _ := json.Marshal(response{OK: true})
					_, _ = conn.Write(append(resp, '\n'))
				}
			}(conn)
		}
	}()
	return received
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	// Literal /tmp keeps socket paths short even when TMPDIR inherits a
	// long test temp dir that would overflow the unix socket address.
	dir, err := os.MkdirTemp("/tmp", "sk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestClientChunksOversizedStdin(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "f.sock")
	received := fakeShimServer(t, sock)
	c := &Client{meta: Meta{SocketPath: sock}, sock: sock, lease: "lease-1", conns: map[net.Conn]struct{}{}}
	payload := make([]byte, 2*MaxStdinChunkSize+5)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.WriteStdin(ctx, payload, true, "turn-big"); err != nil {
		t.Fatalf("chunked WriteStdin: %v", err)
	}
	expect := []struct {
		len  int
		anch string
		cl   bool
	}{{MaxStdinChunkSize, "turn-big", false}, {MaxStdinChunkSize, "", false}, {5, "", true}}
	for i, e := range expect {
		select {
		case req := <-received:
			if len(req.Data) != e.len || req.Anchor != e.anch || req.CloseStdin != e.cl {
				t.Fatalf("chunk %d = len(%d) anchor=%q close=%v", i, len(req.Data), req.Anchor, req.CloseStdin)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("chunk %d never arrived", i)
		}
	}
}

func TestClientClosePermanentAndAfterFuncCancelled(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "f.sock")
	_ = fakeShimServer(t, sock)
	c := &Client{meta: Meta{SocketPath: sock}, sock: sock, lease: "l", conns: map[net.Conn]struct{}{}}
	ctx, cancel := context.WithCancel(context.Background())
	// A per-request AfterFunc on a cancelled context closes the conn:
	// the round trip fails cleanly instead of hanging.
	cancel()
	if _, err := c.roundTrip(ctx, request{Op: opStatus, Lease: "l"}); err == nil {
		t.Fatal("roundTrip on cancelled context succeeded")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.roundTrip(context.Background(), request{Op: opStatus, Lease: "l"}); err == nil || !strings.Contains(err.Error(), "client is closed") {
		t.Fatalf("post-Close roundTrip = %v", err)
	}
	// Close stays permanent, also for subscribe.
	if _, err := c.Subscribe(context.Background(), 0, func(Frame) error { return nil }); err == nil {
		t.Fatal("post-Close Subscribe succeeded")
	}
}

func TestDefinitiveOwnershipLossClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"wrapped ENOENT", fmt.Errorf("inspect lock: %w", &os.PathError{Op: "lstat", Path: "/x", Err: syscall.ENOENT}), true},
		{"wrapped ENOTDIR", fmt.Errorf("inspect dir: %w", &os.PathError{Op: "lstat", Path: "/x", Err: syscall.ENOTDIR}), true},
		{"errPathIdentityChanged", fmt.Errorf("lock: %w", errPathIdentityChanged), true},
		{"wrapped EIO", fmt.Errorf("inspect lock: %w", &os.PathError{Op: "lstat", Path: "/x", Err: syscall.EIO}), false},
		{"wrapped ESTALE", fmt.Errorf("inspect lock: %w", &os.PathError{Op: "lstat", Path: "/x", Err: syscall.ESTALE}), false},
		{"wrapped EACCES", fmt.Errorf("inspect lock: %w", &os.PathError{Op: "lstat", Path: "/x", Err: syscall.EACCES}), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := definitiveOwnershipLoss(tc.err); got != tc.want {
			t.Errorf("%s: definitiveOwnershipLoss(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
