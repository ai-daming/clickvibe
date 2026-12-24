package intake

// Cross-platform spool guard: draining pending call evidence must never
// archive or reclaim a spool whose marker lock is still held by a live model
// child, and must hand off the same bytes unchanged once the model exits.

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// spoolHelperSignalEnv is the signal variable whose value 1 turns this test
// binary into the model-side helper process. The spool fixture path is never
// taken from the environment: the parent passes it as the last command-line
// argument after --.
const spoolHelperSignalEnv = "SPOOL_HELPER_ACTIVE"

const (
	spoolNativeFirstLine  = `{"type":"session","id":"pi-live"}` + "\n"
	spoolNativeSecondLine = `{"type":"message","id":"a2","message":{"role":"assistant","model":"glm","content":[],"usage":{"input":3,"output":1},"stopReason":"stop"}}` + "\n"
)

// TestSpoolModelHelper is the model-side helper: it only blocks reading
// stdin, then appends one legal second message line to the passed fixture,
// simulating a live model still writing its private CLI session file.
func TestSpoolModelHelper(t *testing.T) {
	// Not the helper process: return quietly like the other non-goal helpers.
	if os.Getenv(spoolHelperSignalEnv) != "1" || len(os.Args) != 4 || os.Args[1] != "-test.run=^TestSpoolModelHelper$" || os.Args[2] != "--" {
		return
	}
	// The fixture path is the last argument, passed after -- by the parent.
	orig := os.Args[len(os.Args)-1]
	if _, err := io.ReadAll(os.Stdin); err != nil {
		t.Fatalf("helper stdin: %v", err)
	}
	f, err := os.OpenFile(orig, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("helper open original: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(spoolNativeSecondLine); err != nil {
		t.Fatalf("helper append: %v", err)
	}
}

// spoolChildEnv gives the helper an independent test environment: only the
// signal variable and check path, plus Windows system roots and temp dirs and
// the POSIX TMPDIR, so the helper runs in an isolated test environment.
func spoolChildEnv(extra ...string) []string {
	var env []string
	// Only the named Windows system roots and temp dirs, plus the POSIX TMPDIR
	// (the test binary needs a writable temp root), plus the signal variable,
	// so the helper runs in an isolated test environment.
	for _, name := range []string{"SystemRoot", "SystemDrive", "TEMP", "TMP", "TMPDIR"} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return append(env, extra...)
}

func TestDrainSkipsLiveModelSpool(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-live", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	cfg := Config{Server: srvURL, DataDir: t.TempDir()}
	rc := newRoundCapture(cfg, "intake-token", dialog.Request{IntakeScope: &scope, ArchiveToken: "archive-token-1", Project: "demo"}, nil)
	c, err := rc.begin("discussion", "中断前的原始输入", "pi", "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	state := filepath.Join(c.dir, "cli-fake", "sessions")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(state, "s.jsonl")
	if err := os.WriteFile(orig, []byte(spoolNativeFirstLine), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, _, err := tw.Create(t.TempDir(), modelTempPrefix)
	if err != nil {
		t.Fatalf("tempwrite.Create: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable path: %v", err)
	}
	// The fixture path goes after -- so the helper reads it as its final
	// argument; the signal env variable selects the helper mode.
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSpoolModelHelper$", "--", orig)
	cmd.Dir = t.TempDir()
	cmd.Env = spoolChildEnv(spoolHelperSignalEnv + "=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := startModel(cmd, lock, c.occupancy); err != nil {
		t.Fatalf("startModel: %v", err)
	}
	running := true
	lockClosed := false
	defer func() {
		stdin.Close()
		if running {
			cmd.Process.Kill()
			cmd.Wait()
		}
		if !lockClosed {
			lock.Close()
		}
		if err := c.release(); err != nil {
			t.Logf("spool release during cleanup: %v", err)
		}
	}()
	// The Intake process "crashes": it releases its own spool occupancy and
	// marker lock, leaving only the model child holding the inherited lock.
	if err := c.release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("parent lock close: %v", err)
	}
	lockClosed = true

	// While the model child is live, neither drain path may archive,
	// reclaim, or rewrite the spool.
	if done := DrainPending(ctx, cfg, "intake-token"); done != 0 {
		t.Fatalf("DrainPending archived a live spool: %d", done)
	}
	rc.drainScope(ctx)
	if rows, atts, creates := fake.snapshot(); len(rows) != 0 || creates != 0 || len(atts) != 0 {
		t.Fatalf("live spool archived: records=%d creates=%d", len(rows), creates)
	}
	env, err := readSpoolEnvelope(c.dir)
	if err != nil || env.Record.Call == nil || env.Record.Call.Outcome != "running" {
		t.Fatalf("live spool env = %+v err=%v", env, err)
	}
	if _, err := os.Stat(orig); err != nil {
		t.Fatalf("spool original disturbed while model is live: %v", err)
	}

	// Let the model finish and wait for it; nothing may leak past the bound.
	if _, err := io.WriteString(stdin, "go\n"); err != nil {
		t.Fatalf("stdin write: %v", err)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd.Wait: %v", err)
	}
	running = false

	want := []byte(spoolNativeFirstLine + spoolNativeSecondLine)
	final, err := os.ReadFile(orig)
	if err != nil || !bytes.Equal(final, want) {
		t.Fatalf("final original = %q err=%v, want %q", final, err, want)
	}
	if done := DrainPending(ctx, cfg, "intake-token"); done != 1 {
		t.Fatalf("drained = %d, want 1", done)
	}
	rows, atts, creates := fake.snapshot()
	if len(rows) != 1 || creates != 0 {
		t.Fatalf("after handoff records=%d creates=%d, want 1/0", len(rows), creates)
	}
	call := rows[0].Call
	if call.Outcome != "interrupted" || call.NativeSession != "pi-live" || len(call.Native) != 1 {
		t.Fatalf("interrupted record = %+v", call)
	}
	if !bytes.Equal(atts[call.Native[0].Digest], want) {
		t.Fatalf("native bytes changed during salvage")
	}
	if ents, err := os.ReadDir(newCallSpool(cfg).entriesDir()); err == nil && len(ents) != 0 {
		t.Fatalf("spool residue after confirmed handoff: %v", ents)
	}
	if _, err := os.Stat(filepath.Join(c.dir, "cli-fake")); !os.IsNotExist(err) {
		t.Fatalf("private CLI state remained after spool removal: %v", err)
	}
}
