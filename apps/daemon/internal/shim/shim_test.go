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
	"path/filepath"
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

// waitShimGone polls until the shim process is definitively gone.
func waitShimGone(t *testing.T, ctx context.Context, meta Meta) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		matches, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
		if err == nil && !matches {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("shim pid %d still alive after ack/TTL", meta.ShimPID)
}

// teardownShim kills a still-alive child, waits for exit, acks, and
// waits for the shim process to leave — the inverse of a clean run.
func teardownShim(t *testing.T, ctx context.Context, meta Meta) {
	t.Helper()
	// If the shim process is already gone (acked via a normal test path),
	// nothing is stranded: return promptly without a 24h-TTL kill detour.
	if matches, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime); err == nil && !matches {
		return
	}
	client, err := Attach(ctx, meta)
	if err == nil {
		st, serr := client.Status(ctx)
		if serr == nil && st.Alive {
			_ = client.Signal(ctx, syscall.SIGKILL)
		}
	}
	waitExitJSON(t, meta.Dir)
	client, err = Attach(ctx, meta)
	if err == nil {
		_ = client.AckExit(ctx)
	}
	waitShimGone(t, ctx, meta)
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
	meta, err := Launch(ctx, os.Args[0], runtime, spec)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })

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
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "oneshot-secret", Kind: KindOneshot,
		Path: "/bin/sh", Args: []string{"-c", `printf %s "$SHIM_PROBE"`},
		Env: []string{"SHIM_PROBE=probe-secret-value"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	_, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "bad-child", Kind: KindOneshot, Path: "/nonexistent/child-binary-xyz",
	})
	if err == nil {
		t.Fatal("Launch succeeded for a nonexistent child executable")
	}
	if !strings.Contains(err.Error(), "start child") || strings.Contains(err.Error(), "exit status") {
		t.Fatalf("startup error lacks the real cause: %v", err)
	}
	// Shim binary that is not the shim: it exits without publishing meta.
	_, err = Launch(ctx, "/usr/bin/true", runtime, LaunchSpec{
		ShimID: "bad-shim", Kind: KindOneshot, Path: "/usr/bin/true",
	})
	if err == nil || !strings.Contains(err.Error(), "before publishing meta") {
		t.Fatalf("Launch with non-shim binary: %v", err)
	}
	// Unsafe shim ids are rejected outright.
	if _, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{ShimID: "../escape", Kind: KindOneshot, Path: "/usr/bin/true"}); err == nil {
		t.Fatal("Launch accepted an unsafe shim id")
	}
}

func TestAttachRejectsTamperedMeta(t *testing.T) {
	ctx := testTimeout(t)
	runtime := t.TempDir()
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "tampered", Kind: KindOneshot, Path: "/usr/bin/true",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "path-resolve", Kind: KindOneshot,
		Path: "sh", Args: []string{"-c", `printf %s "$DAEMON_ONLY_VAR"`},
		Env: []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("Launch with bare child name: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "duplex-cat", TaskID: "t2", Kind: KindDuplex,
		Path: "/bin/cat", Env: []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "duplex-sleep", Kind: KindDuplex,
		Path: "/bin/sh", Args: []string{"-c", "sleep 30"}, Env: []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "duplex-replace", Kind: KindDuplex,
		Path: "/bin/sh", Args: []string{"-c", "sleep 30"}, Env: []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	meta, err := launchForTest(ctx, os.Args[0], runtime, LaunchSpec{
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
	meta, err := Launch(ctx, os.Args[0], runtime, LaunchSpec{
		ShimID: "stale-ack", Kind: KindOneshot, Path: "/usr/bin/true", Env: []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { teardownShim(t, ctx, meta) })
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
	dir, err := os.MkdirTemp("", "sk")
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
