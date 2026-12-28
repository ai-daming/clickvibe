package intake

// Failure-path regressions for the durable native session (#998 checkpoint
// on failure classification): rebuildability is anchored to proven
// missing/corrupt native state, phase-specific bounded redacted diagnostics
// cover launch/timeout/unknown-resume/capture/record failures, the native
// cursor never advances on these paths, and a rebuild allocates a fresh
// state generation whose identity a restart restores exactly.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// dialogRequestForCapture builds the minimal capture request scope.
func dialogRequestForCapture(scope string) dialog.Request {
	return dialog.Request{Scope: scope, Project: "demo"}
}

// mkStateFile plants a proven-present native state file for id inside the
// conversation's durable directory.
func mkStateFile(t *testing.T, conv *nativeConversation, id string) string {
	t.Helper()
	dir := filepath.Join(conv.stateDir, "sessions", "sub")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-1-"+id+".jsonl")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Classification is anchored to the actual state file: a proven absence is
// rebuildable even with unrelated wording; corrupt wording only counts with
// the file present; upstream/auth/unknown wording with the file present is
// NOT rebuildable; unreadable state directories are uncertain, never
// rebuildable.
func TestNativeSessionFailureClassificationAnchoredToState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-based uncertainty fixture requires POSIX modes")
	}
	base := t.TempDir()
	mgr := newNativeSessionManager(filepath.Join(base, "sessions"))
	conv, err := mgr.Conversation("conv-classify", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	conv.mu.Lock()
	conv.sessionID = "T7"
	conv.mu.Unlock()

	// Proven missing: no state file anywhere.
	if lf := conv.classifyRunError(errors.New("boom"), "boom"); lf == nil || lf.Kind != lifecycleStateMissing || !lf.Rebuildable() {
		t.Fatalf("proven absent state: want missing/rebuildable, got %+v", lf)
	}
	mkStateFile(t, conv, "T7")

	// Corrupt wording with the file present: corrupt, rebuildable.
	if lf := conv.classifyRunError(errors.New("x"), "failed to parse session file"); lf == nil || lf.Kind != lifecycleStateCorrupt || !lf.Rebuildable() {
		t.Fatalf("corrupt: want corrupt/rebuildable, got %+v", lf)
	}

	// The bare `not found` wording with the file present must NOT be
	// misread as missing native state (regression: it once was).
	if lf := conv.classifyRunError(errors.New("x"), "ERROR: token not found"); lf == nil || lf.Kind != lifecycleResumeFailed || lf.Rebuildable() {
		t.Fatalf("not-found wording with file present: want non-rebuildable resume failure, got %+v", lf)
	}
	// Upstream / auth wording likewise.
	if lf := conv.classifyRunError(errors.New("x"), "request failed: upstream 500"); lf == nil || lf.Kind != lifecycleResumeFailed || lf.Rebuildable() {
		t.Fatalf("upstream: want non-rebuildable resume failure, got %+v", lf)
	}

	// Uncertain state walk: the sessions root exists but is unreadable, so
	// absence is not proven and nothing may be classified rebuildable.
	if err := os.Chmod(filepath.Join(conv.stateDir, "sessions"), 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(conv.stateDir, "sessions"), 0o700) //nolint:errcheck
	if lf := conv.classifyRunError(errors.New("x"), "anything"); lf == nil || lf.Kind != lifecycleResumeFailed || lf.Rebuildable() {
		t.Fatalf("uncertain walk: want non-rebuildable resume failure, got %+v", lf)
	}
}

// A recorded session whose state file is proven gone fails BEFORE the CLI
// spawns: the input is preserved, the native cursor does not advance, and
// the diagnostic is the rebuildable missing-state phase.
func TestNativeSessionMissingStateFailsBeforeSpawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-missing", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
	if _, err := m.run(context.Background(), "round 1"); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	// The recorded state disappears (state dir lost/cleaned).
	if err := os.RemoveAll(filepath.Join(conv.stateDir, "sessions")); err != nil {
		t.Fatal(err)
	}
	_, rerr := m.run(context.Background(), "round 2 input to preserve")
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Phase != "resume" || lf.Kind != lifecycleStateMissing || !lf.Rebuildable() {
		t.Fatalf("want rebuildable missing-state resume failure, got %v", rerr)
	}
	// Round 1 spawned legitimately; round 2 must not have: no second
	// ARGV entry, and round 1's argv carries no resume flag.
	argvs := []string{}
	if raw, err := os.ReadFile(log); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.HasPrefix(l, "ARGV ") {
				argvs = append(argvs, l)
			}
		}
	}
	if len(argvs) != 1 {
		t.Fatalf("round 2 must not spawn on missing state, ARGV entries: %v", argvs)
	}
	if strings.Contains(argvs[0], "resume") {
		t.Fatalf("no resume may be attempted on missing state: %q", argvs[0])
	}
}

// Pi's prefilled id only becomes established when the round actually
// created its session file; a Pi round that produced no matching file is a
// reported record-phase failure, never a silently established resume id.
func TestNativeSessionPiEstablishmentRequiresStateFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-pi-est", "pi")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	id := conv.SessionID()
	if id == "" {
		t.Fatal("Pi must carry a prefilled id")
	}
	// No file: not established, and the confirmation reports it.
	if err := conv.confirmEstablished(); err == nil {
		t.Fatal("a Pi round without its state file must not become established")
	}
	if conv.checkState() != nil {
		t.Fatal("an unestablished Pi id is not a pre-spawn failure (first round creates it)")
	}
	// The file appears: established, and later rounds may resume it.
	sess := filepath.Join(conv.stateDir, "sessions", "work")
	if err := os.MkdirAll(sess, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess, id+".jsonl"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conv.confirmEstablished(); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if lf := conv.checkState(); lf != nil {
		t.Fatalf("established id with state must pass pre-spawn check: %+v", lf)
	}
}

// Confirmed corruption, a model/CLI switch and switching back must start a
// genuinely fresh Pi session: the prefilled id changes with the rebuild
// generation, so the pre-rebuild session file is never reopened, and prior
// evidence (old files, old generations) stays on disk untouched.
func TestNativeSessionPiRebuildOpensFreshSessionID(t *testing.T) {
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-pi-fresh", "pi")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	id0 := conv.SessionID()
	dir0 := conv.StateDir()
	sess := filepath.Join(dir0, "sessions", "work")
	if err := os.MkdirAll(sess, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess, id0+".jsonl"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Confirmed corruption rebuilds in place: fresh generation, fresh id.
	if err := conv.rebuild("状态文件损坏"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	id1 := conv.SessionID()
	if id1 == "" || id1 == id0 {
		t.Fatalf("rebuild must allocate a fresh Pi id, got %q (was %q)", id1, id0)
	}
	if conv.StateDir() == dir0 {
		t.Fatal("rebuild must allocate a fresh state generation")
	}
	if _, err := os.Stat(filepath.Join(sess, id0+".jsonl")); err != nil {
		t.Fatal("prior generation evidence must stay untouched")
	}
	// Switch to Codex and back: still another fresh Pi id, never the old
	// file.
	if _, err := mgr.Conversation("conv-pi-fresh", "codex"); err != nil {
		t.Fatalf("switch to codex: %v", err)
	}
	back, err := mgr.Conversation("conv-pi-fresh", "pi")
	if err != nil {
		t.Fatalf("switch back: %v", err)
	}
	if id2 := back.SessionID(); id2 == "" || id2 == id0 || id2 == id1 {
		t.Fatalf("switch back must open another fresh Pi session, got %q", id2)
	}
	// A restart restores the exact current generation and id.
	reloaded := newNativeSessionManager(mgr.base)
	again, err := reloaded.Conversation("conv-pi-fresh", "pi")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if again.SessionID() != back.SessionID() || again.StateDir() != back.StateDir() {
		t.Fatalf("restart must restore id/dir: %q/%q != %q/%q",
			again.SessionID(), again.StateDir(), back.SessionID(), back.StateDir())
	}
}

// A rebuild's fresh generation is durable: a restart lands on the same
// numbered state directory, not the pre-rebuild one.
func TestNativeSessionRebuildGenerationSurvivesRestart(t *testing.T) {
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-gen", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	mkStateFile(t, conv, "T9")
	conv.mu.Lock()
	conv.sessionID = "T9"
	conv.mu.Unlock()
	if err := conv.rebuild("状态文件损坏"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	dir := conv.StateDir()
	if filepath.Base(dir) == nativeSessionDirPrefix+"codex" {
		t.Fatal("rebuild must leave the generation-0 directory behind")
	}
	reloaded := newNativeSessionManager(mgr.base)
	got, err := reloaded.Conversation("conv-gen", "codex")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.StateDir() != dir {
		t.Fatalf("restart must restore the rebuilt generation, got %q want %q", got.StateDir(), dir)
	}
	if got.SessionID() != "" || got.Rebuilt() == "" {
		t.Fatalf("reloaded identity must be the fresh rebuild: id=%q rebuilt=%q", got.SessionID(), got.Rebuilt())
	}
}

// A timeout on a session round is a phase-specific lifecycle failure that
// keeps the session and the input; it is never rebuildable, so the caller
// cannot blindly rerun it as a rebuild.
func TestNativeSessionTimeoutIsPhaseSpecificAndNotRebuildable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	pi := lifecycleScript(t, "pi", serialFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-timeout", "pi")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	m := &modelRunner{argv: []string{pi, "-p"}, timeout: 80 * time.Millisecond, session: conv}
	_, rerr := m.run(context.Background(), "timeout input to preserve")
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Phase != "timeout" || lf.Rebuildable() {
		t.Fatalf("want non-rebuildable timeout-phase lifecycle failure, got %v", rerr)
	}
	if conv.SessionID() == "" {
		t.Fatal("a timeout keeps the conversation's recorded identity")
	}
}

// A launch failure is a phase-specific lifecycle failure, not a plain
// launch error, and it is not rebuildable.
func TestNativeSessionLaunchFailureIsPhaseSpecific(t *testing.T) {
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-launch", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	// A recognized CLI name whose file is not executable fails at launch.
	nx := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(nx, []byte("not an executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := lifecycleRunner(t, []string{nx, "exec"}, conv)
	_, rerr := m.run(context.Background(), "launch input")
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Phase != "launch" || lf.Rebuildable() {
		t.Fatalf("want non-rebuildable launch-phase lifecycle failure, got %v", rerr)
	}
}

// A session identity persistence failure surfaces as a record-phase
// failure: the durable meta write is never silently advanced past, and the
// recorded identity (in memory) is unchanged so a retry stays same-session.
func TestNativeSessionMetaPersistFailureSurfaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("read-only directory fixture requires POSIX modes")
	}
	base := t.TempDir()
	mgr := newNativeSessionManager(filepath.Join(base, "sessions"))
	conv, err := mgr.Conversation("conv-meta", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	// Round 1 establishes the id in memory and on disk.
	m := lifecycleRunner(t, []string{"/nonexistent-cli", "exec"}, conv)
	if _, rerr := m.run(context.Background(), "x"); rerr == nil {
		t.Fatal("expected the launch failure")
	}
	// Break the meta write, then simulate a successful output round.
	if err := os.Chmod(filepath.Join(mgr.base, sessionKey("conv-meta")), 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(mgr.base, sessionKey("conv-meta")), 0o700) //nolint:errcheck
	conv.mu.Lock()
	conv.sessionID = "T1"
	conv.mu.Unlock()
	if err := conv.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err == nil {
		t.Fatal("meta persistence failure must surface from recordOutput")
	}
	if err := conv.recordSessionIdentity("T2"); err == nil {
		t.Fatal("meta persistence failure must surface from recordSessionIdentity")
	}
	if got := conv.SessionID(); got != "T1" {
		t.Fatalf("failed identity write must preserve the cached id, got %q", got)
	}
}

// A capture failure must not be reported as a clean round: the round fails
// with a capture-phase lifecycle failure while the durable state and the
// input stay intact.
func TestNativeSessionCaptureFailureFailsTheRound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes and POSIX modes required")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-capture", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	// An unreadable entry inside the durable state breaks the per-call
	// native capture after the CLI round succeeded.
	sessions := filepath.Join(conv.stateDir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(sessions, "rollout-1-blocked.jsonl")
	if err := os.WriteFile(blocked, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(blocked, 0o600) //nolint:errcheck
	m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
	rc := newRoundCapture(Config{DataDir: t.TempDir()}, "", dialogRequestForCapture("conv-capture"), nil)
	m.capture = rc
	_, rerr := m.run(context.Background(), "capture input to preserve")
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Phase != "capture" || lf.Rebuildable() {
		t.Fatalf("want non-rebuildable capture-phase failure, got %v", rerr)
	}
	// A failed capture round must not publish a new active identity even
	// though the raw stdout observed thread.started; the raw stream stays in
	// the call evidence.
	if got := conv.SessionID(); got != "" {
		t.Fatalf("capture failure must not publish an active session id, got %q", got)
	}
	if meta := metaOnDisk(t, mgr.base, "conv-capture"); meta.SessionID != "" {
		t.Fatalf("capture failure persisted an active session id: %+v", meta)
	}
	rc.mu.Lock()
	call := rc.calls[0]
	rc.mu.Unlock()
	call.mu.Lock()
	out := call.env.Record.Call.Output
	call.mu.Unlock()
	if !strings.Contains(out, `"type":"thread.started"`) {
		t.Fatalf("call evidence lost raw thread.started output: %q", out)
	}
}
