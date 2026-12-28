package intake

// Focused recovery regressions for #998: confirmed missing state rebuilds
// with a provisioned fresh generation whose identity and zero cursor are
// published in one write, uncertain inspection stops before spawn with the
// original identity/input intact, proven corruption schedules one rebuild on
// the next safe round without replaying the failed attempt, and a changed
// effective model is decided before the old session is reused even after a
// process restart.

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

func codexRecoverySource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "auth.json"), []byte(`{"token":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", src)
	return src
}

func recoveryRunner(mgr *nativeSessionManager, argv ...string) *modelRunner {
	return &modelRunner{argv: argv, timeout: 15 * time.Second, sessionManager: mgr}
}

func recoveryArgvCount(t *testing.T, log string) int {
	t.Helper()
	raw, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "ARGV ") {
			n++
		}
	}
	return n
}

func recoveryAssertBounded(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\r\n") {
		t.Fatalf("diagnostic must be one bounded line: %q", msg)
	}
	if len([]rune(msg)) > 420 {
		t.Fatalf("diagnostic must stay bounded, got %d runes: %q", len([]rune(msg)), msg)
	}
}

// Confirmed missing state: provision the fresh generation's private config
// BEFORE the single identity/cursor publish, reset both memory and durable
// seen to zero, keep the next round bootstrapping until the full-history
// bootstrap succeeds, and resume natively afterwards — across a restart too.
func TestRecovery998MissingStatePublishesProvisionedZeroPositionAndResumes(t *testing.T) {
	codexRecoverySource(t)
	m, mgr := newTestManager(t)
	q := nativeTestRequest(true)
	scope := sessionScopeKey(q)
	m.argv = []string{"codex", "exec", "--json"}
	c, err := mgr.Conversation(scope, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err != nil {
		t.Fatal(err)
	}
	oldDir := c.StateDir()
	mkStateFile(t, c, "T1")
	if err := c.NoteSeen(7); err != nil {
		t.Fatal(err)
	}
	// Lose the native state file: proven absence.
	if err := os.RemoveAll(filepath.Join(oldDir, "sessions")); err != nil {
		t.Fatal(err)
	}
	_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatalf("proven loss must rebuild: %v", err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportPrompt || bootstrapRound(plan, m.session) != true {
		t.Fatalf("rebuilt round must bootstrap from full history: %+v", plan)
	}
	if c.Seen() != 0 || c.SessionID() != "" {
		t.Fatalf("rebuild must publish a fresh identity at zero cursor: id=%q seen=%d", c.SessionID(), c.Seen())
	}
	if c.StateDir() == oldDir || !strings.Contains(filepath.Base(c.StateDir()), ".1") {
		t.Fatalf("rebuild must allocate a fresh generation: %q (was %q)", c.StateDir(), oldDir)
	}
	if _, err := os.Stat(filepath.Join(c.StateDir(), "auth.json")); err != nil {
		t.Fatalf("fresh generation must be provisioned before publication: %v", err)
	}
	meta := metaOnDisk(t, mgr.base, scope)
	if meta.Generation != 1 || meta.LastSeenSeq != 0 || meta.SessionID != "" || meta.Rebuilt == "" || meta.PendingRebuild != "" {
		t.Fatalf("durable meta after missing-state rebuild = %+v", meta)
	}
	if meta.Model != "" || meta.CLI != "codex" {
		t.Fatalf("durable meta identity = %+v", meta)
	}

	// The cursor never advances before a successful full-history bootstrap:
	// another round (and a restart) still bootstraps without allocating
	// another generation.
	m.session = nil
	_, plan, release, err = m.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportPrompt || c.Seen() != 0 || metaOnDisk(t, mgr.base, scope).Generation != 1 {
		t.Fatalf("pre-bootstrap round must stay on generation 1 bootstrap: plan=%+v seen=%d meta=%+v", plan, c.Seen(), metaOnDisk(t, mgr.base, scope))
	}
	reloaded := newNativeSessionManager(mgr.base)
	c2, err := reloaded.Conversation(scope, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if c2.Seen() != 0 || c2.StateDir() != c.StateDir() || c2.SessionID() != "" || c2.Rebuilt() == "" {
		t.Fatalf("restart before bootstrap must restore zero-position fresh generation: id=%q seen=%d dir=%q", c2.SessionID(), c2.Seen(), c2.StateDir())
	}
	m2 := recoveryRunner(reloaded, "codex", "exec", "--json")
	_, plan, release, err = m2.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportPrompt || c2.Seen() != 0 {
		t.Fatalf("restarted pre-bootstrap round must still bootstrap: plan=%+v seen=%d", plan, c2.Seen())
	}

	// Simulate a successful full-history bootstrap and the caller's cursor
	// advance, then verify the next round resumes without resending history,
	// after restart as well.
	stateDir := c2.StateDir()
	sess := filepath.Join(stateDir, "sessions", "sub")
	if err := os.MkdirAll(sess, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess, "rollout-1-T2.jsonl"), []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c2.recordOutput(`{"type":"thread.started","thread_id":"T2"}`); err != nil {
		t.Fatal(err)
	}
	if err := c2.confirmEstablished(); err != nil {
		t.Fatal(err)
	}
	if err := c2.NoteSeen(3); err != nil {
		t.Fatal(err)
	}
	m2.session = nil
	_, plan, release, err = m2.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportNative || plan.Identity == nil || plan.Identity.SessionID != "T2" || bootstrapRound(plan, m2.session) {
		t.Fatalf("post-bootstrap round must resume T2 natively without bootstrap: plan=%+v", plan)
	}
	reloaded2 := newNativeSessionManager(mgr.base)
	c3, err := reloaded2.Conversation(scope, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if c3.Seen() != 3 || c3.SessionID() != "T2" || c3.StateDir() != stateDir || c3.PendingRebuild() != "" {
		t.Fatalf("restart after bootstrap must restore resumed state: id=%q seen=%d dir=%q", c3.SessionID(), c3.Seen(), c3.StateDir())
	}
	m3 := recoveryRunner(reloaded2, "codex", "exec", "--json")
	_, plan, release, err = m3.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportNative || plan.Identity == nil || plan.Identity.SessionID != "T2" || bootstrapRound(plan, m3.session) {
		t.Fatalf("restarted post-bootstrap round must resume T2 without resending history: plan=%+v", plan)
	}
}

// A provisioning or publication failure during a missing-state rebuild fails
// the round closed before spawn, keeps the old identity/cursor in memory and
// on disk, and never publishes a half-new generation.
func TestRecovery998RebuildFailurePreservesIdentityAndRestart(t *testing.T) {
	t.Run("publication failure", func(t *testing.T) {
		codexRecoverySource(t)
		m, mgr := newTestManager(t)
		m.argv = []string{"codex", "exec", "--json"}
		q := nativeTestRequest(true)
		scope := sessionScopeKey(q)
		c, err := mgr.Conversation(scope, "codex")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err != nil {
			t.Fatal(err)
		}
		oldDir := c.StateDir()
		mkStateFile(t, c, "T1")
		if err := c.NoteSeen(5); err != nil {
			t.Fatal(err)
		}
		prior := metaOnDisk(t, mgr.base, scope)
		if err := os.RemoveAll(filepath.Join(oldDir, "sessions")); err != nil {
			t.Fatal(err)
		}
		blocker := c.metaPath() + ".tmp"
		if err := os.Mkdir(blocker, 0o700); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(blocker)
		_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
		if err == nil {
			release()
			t.Fatal("blocked publication must fail the round closed")
		}
		recoveryAssertBounded(t, err)
		if plan.Transport == dialog.HistoryTransportNative || plan.Identity != nil {
			t.Fatalf("failed rebuild must not plan a native resume: %+v", plan)
		}
		if c.SessionID() != prior.SessionID || c.Seen() != prior.LastSeenSeq || c.StateDir() != oldDir {
			t.Fatalf("failed rebuild mutated memory identity: id=%q seen=%d dir=%q", c.SessionID(), c.Seen(), c.StateDir())
		}
		if durable := metaOnDisk(t, mgr.base, scope); durable != prior {
			t.Fatalf("failed rebuild changed durable meta: got %+v want %+v", durable, prior)
		}
		if err := os.RemoveAll(blocker); err != nil {
			t.Fatal(err)
		}
		fresh, err := newNativeSessionManager(mgr.base).Conversation(scope, "codex")
		if err != nil {
			t.Fatal(err)
		}
		if fresh.SessionID() != prior.SessionID || fresh.Seen() != prior.LastSeenSeq || fresh.StateDir() != oldDir {
			t.Fatalf("restart differs after failed publication: id=%q seen=%d dir=%q", fresh.SessionID(), fresh.Seen(), fresh.StateDir())
		}
	})

	t.Run("provisioning failure", func(t *testing.T) {
		codexRecoverySource(t)
		m, mgr := newTestManager(t)
		m.argv = []string{"codex", "exec", "--json"}
		q := nativeTestRequest(true)
		scope := sessionScopeKey(q)
		c, err := mgr.Conversation(scope, "codex")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err != nil {
			t.Fatal(err)
		}
		oldDir := c.StateDir()
		mkStateFile(t, c, "T1")
		if err := c.NoteSeen(5); err != nil {
			t.Fatal(err)
		}
		prior := metaOnDisk(t, mgr.base, scope)
		if err := os.RemoveAll(filepath.Join(oldDir, "sessions")); err != nil {
			t.Fatal(err)
		}
		blockedDir := filepath.Join(mgr.base, sessionKey(scope), genDirName("codex", 1))
		if err := os.WriteFile(blockedDir, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
		if err == nil {
			release()
			t.Fatal("blocked provisioning must fail the round closed")
		}
		recoveryAssertBounded(t, err)
		if plan.Transport == dialog.HistoryTransportNative {
			t.Fatalf("failed provisioning must not plan a native resume: %+v", plan)
		}
		if c.SessionID() != prior.SessionID || c.Seen() != prior.LastSeenSeq || c.StateDir() != oldDir || c.Rebuilt() != "" {
			t.Fatalf("failed provisioning mutated memory: id=%q seen=%d dir=%q rebuilt=%q", c.SessionID(), c.Seen(), c.StateDir(), c.Rebuilt())
		}
		if durable := metaOnDisk(t, mgr.base, scope); durable != prior {
			t.Fatalf("failed provisioning changed durable meta: got %+v want %+v", durable, prior)
		}
	})
}

// Uncertain inspection (unreadable state root) must stop before spawn with
// the original identity, cursor, durable meta and user input intact.
func TestRecovery998UncertainStateStopsBeforeSpawn(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission-based uncertainty fixture requires non-root POSIX modes")
	}
	codexRecoverySource(t)
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	m, mgr := newTestManager(t)
	m.argv = []string{codex, "exec", "--json"}
	q := nativeTestRequest(true)
	scope := sessionScopeKey(q)
	c, err := mgr.Conversation(scope, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err != nil {
		t.Fatal(err)
	}
	mkStateFile(t, c, "T1")
	if err := c.NoteSeen(5); err != nil {
		t.Fatal(err)
	}
	prior := metaOnDisk(t, mgr.base, scope)
	sessions := filepath.Join(c.StateDir(), "sessions")
	if err := os.Chmod(sessions, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sessions, 0o700) })
	_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
	if err == nil {
		release()
		t.Fatal("uncertain state must stop before spawn")
	}
	recoveryAssertBounded(t, err)
	var lf *lifecycleFailure
	if !errors.As(err, &lf) || lf.Kind != lifecycleResumeFailed || lf.Rebuildable() {
		t.Fatalf("uncertain state must be a non-rebuildable resume failure, got %v", err)
	}
	if plan.Transport == dialog.HistoryTransportNative || plan.Identity != nil {
		t.Fatalf("uncertain state must not plan a native resume: %+v", plan)
	}
	if c.SessionID() != prior.SessionID || c.Seen() != prior.LastSeenSeq || c.StateDir() != filepath.Join(mgr.base, sessionKey(scope), nativeSessionDirPrefix+"codex") || c.Rebuilt() != "" {
		t.Fatalf("uncertain state must keep original identity/evidence: id=%q seen=%d dir=%q rebuilt=%q", c.SessionID(), c.Seen(), c.StateDir(), c.Rebuilt())
	}
	if durable := metaOnDisk(t, mgr.base, scope); durable != prior {
		t.Fatalf("uncertain state must not rewrite meta: got %+v want %+v", durable, prior)
	}
	// The invoke pre-spawn check applies the same fail-closed rule: no CLI
	// spawn, original identity and input preserved, bounded diagnostic.
	m.session = c
	runner := &modelRunner{argv: []string{codex, "exec", "--json"}, timeout: 15 * time.Second, session: c}
	_, rerr := runner.run(context.Background(), "preserve this user input")
	if rerr == nil {
		t.Fatal("uncertain state must also fail in the invoke pre-spawn check")
	}
	recoveryAssertBounded(t, rerr)
	if n := recoveryArgvCount(t, log); n != 0 {
		t.Fatalf("uncertain state must not spawn the CLI, ARGV entries=%d", n)
	}
	if c.SessionID() != prior.SessionID || c.Seen() != prior.LastSeenSeq {
		t.Fatal("failed uncertain invoke must keep identity and cursor")
	}
	if durable := metaOnDisk(t, mgr.base, scope); durable != prior {
		t.Fatalf("failed uncertain invoke must not rewrite meta: %+v", durable)
	}
}

// Proven corruption fails the round closed, keeps identity/cursor/evidence
// and records one pending rebuild. The next user round rebuilds into a
// provisioned fresh generation (no automatic replay of the failed attempt)
// and only after its full-history bootstrap succeeds does the following
// round resume natively, including after a restart.
func TestRecovery998CorruptStateRebuildsOnNextSafeRound(t *testing.T) {
	codexRecoverySource(t)
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	q := nativeTestRequest(true)
	scopeID := sessionScopeKey(q)
	conv, err := mgr.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	oldDir := conv.StateDir()
	m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
	if _, err := m.run(context.Background(), "round 1"); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if err := conv.NoteSeen(5); err != nil {
		t.Fatal(err)
	}
	oldFile := stateFileForCLI("codex", oldDir, "T1")
	if oldFile == "" {
		t.Fatal("round 1 must create the native state file")
	}
	oldBytes, err := os.ReadFile(oldFile)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt")
	if err := os.WriteFile(corrupt, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CORRUPT", corrupt)
	_, rerr := m.run(context.Background(), "round 2 corrupt user input to preserve")
	if rerr == nil {
		t.Fatal("corrupt resume must fail closed")
	}
	recoveryAssertBounded(t, rerr)
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Kind != lifecycleStateCorrupt || !lf.Rebuildable() || lf.Phase != "resume" {
		t.Fatalf("corrupt resume must classify proven corruption, got %v", rerr)
	}
	if conv.SessionID() != "T1" || conv.Seen() != 5 {
		t.Fatalf("corrupt failure must keep identity/cursor: id=%q seen=%d", conv.SessionID(), conv.Seen())
	}
	meta := metaOnDisk(t, mgr.base, scopeID)
	if meta.PendingRebuild == "" || meta.SessionID != "T1" || meta.LastSeenSeq != 5 {
		t.Fatalf("corrupt failure must persist pending rebuild with identity/cursor intact: %+v", meta)
	}
	if got, err := os.ReadFile(oldFile); err != nil || string(got) != string(oldBytes) {
		t.Fatalf("CLI-owned corrupt state must stay byte-identical as evidence: err=%v", err)
	}
	if n := recoveryArgvCount(t, log); n != 2 {
		t.Fatalf("no automatic replay of the failed attempt allowed, ARGV entries=%d", n)
	}
	if fake := metaOnDisk(t, mgr.base, scopeID); fake.PendingRebuild == "" {
		t.Fatal("pending rebuild must survive the failed round")
	}

	// Restart and perform the next safe user round: it rebuilds from the
	// complete archive into a provisioned fresh generation, not resuming
	// the corrupt file, and does not spawn before the entry rebuild.
	reloaded := newNativeSessionManager(mgr.base)
	conv2, err := reloaded.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if conv2.PendingRebuild() == "" || conv2.SessionID() != "T1" || conv2.Seen() != 5 {
		t.Fatalf("restart must restore pending rebuild with identity/cursor: pending=%q id=%q seen=%d", conv2.PendingRebuild(), conv2.SessionID(), conv2.Seen())
	}
	entry := recoveryRunner(reloaded, "codex", "exec", "--json")
	_, plan, release, err := entry.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatalf("next safe round rebuild failed: %v", err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportPrompt || bootstrapRound(plan, conv2) != true {
		t.Fatalf("corrupt rebuild round must bootstrap from full history: %+v", plan)
	}
	if conv2.StateDir() == oldDir || conv2.Seen() != 0 || conv2.SessionID() != "" || conv2.PendingRebuild() != "" {
		t.Fatalf("corrupt rebuild must publish fresh generation at zero cursor: id=%q seen=%d dir=%q pending=%q", conv2.SessionID(), conv2.Seen(), conv2.StateDir(), conv2.PendingRebuild())
	}
	if _, err := os.Stat(filepath.Join(conv2.StateDir(), "auth.json")); err != nil {
		t.Fatalf("fresh generation must be provisioned: %v", err)
	}
	meta = metaOnDisk(t, mgr.base, scopeID)
	if meta.PendingRebuild != "" || meta.Generation != 1 || meta.LastSeenSeq != 0 || meta.Rebuilt == "" {
		t.Fatalf("meta after corrupt rebuild = %+v", meta)
	}
	if n := recoveryArgvCount(t, log); n != 2 {
		t.Fatalf("rebuild entry must not spawn automatically, ARGV entries=%d", n)
	}
	if got, err := os.ReadFile(oldFile); err != nil || string(got) != string(oldBytes) {
		t.Fatalf("prior generation evidence must stay untouched: err=%v", err)
	}

	// Next user round runs the full-history bootstrap on the fresh generation.
	os.Remove(corrupt)
	t.Setenv("FAKE_THREAD", "T2")
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv2).run(context.Background(), "round 3 after rebuild"); err != nil {
		t.Fatalf("post-rebuild bootstrap round: %v", err)
	}
	if n := recoveryArgvCount(t, log); n != 3 {
		t.Fatalf("exactly one invocation for the next user round expected, ARGV entries=%d", n)
	}
	if conv2.SessionID() != "T2" {
		t.Fatalf("bootstrap round must record fresh session id T2, got %q", conv2.SessionID())
	}
	if err := conv2.NoteSeen(8); err != nil {
		t.Fatal(err)
	}
	entry = recoveryRunner(reloaded, "codex", "exec", "--json")
	_, plan, release, err = entry.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportNative || plan.Identity == nil || plan.Identity.SessionID != "T2" || bootstrapRound(plan, entry.session) {
		t.Fatalf("round after successful rebuild bootstrap must resume natively: %+v", plan)
	}
	reloaded2 := newNativeSessionManager(mgr.base)
	conv3, err := reloaded2.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if conv3.Seen() != 8 || conv3.SessionID() != "T2" {
		t.Fatalf("restart after successful rebuild must restore T2/seen 8, got id=%q seen=%d", conv3.SessionID(), conv3.Seen())
	}
	entry2 := recoveryRunner(reloaded2, "codex", "exec", "--json")
	_, plan, release, err = entry2.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportNative || plan.Identity == nil || plan.Identity.SessionID != "T2" || bootstrapRound(plan, entry2.session) {
		t.Fatalf("restart after successful rebuild must still resume T2 without bootstrap: %+v", plan)
	}
}

// A configured model change must be detected before the old session is used
// even after a process restart: the old effective model was persisted, the
// changed round is refused before spawn, and the next round starts a fresh
// session under the new model.
func TestRecovery998ModelChangeAfterRestartRebuildsBeforeSpawn(t *testing.T) {
	codexRecoverySource(t)
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	const scopeID = "conv-998-model"
	conv, err := mgr.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json", "-m", "model-one"}, conv).run(context.Background(), "first round"); err != nil {
		t.Fatalf("first round: %v", err)
	}
	if got := metaOnDisk(t, base, scopeID); got.Model != "model-one" || got.SessionID != "T1" {
		t.Fatalf("successful round must persist effective model and session id: %+v", got)
	}
	if n := recoveryArgvCount(t, log); n != 1 {
		t.Fatalf("first round ARGV entries=%d", n)
	}

	restarted := newNativeSessionManager(base)
	conv2, err := restarted.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := lifecycleRunner(t, []string{codex, "exec", "--json", "-m", "model-two"}, conv2).run(context.Background(), "changed model input to preserve")
	if rerr == nil {
		t.Fatal("changed model round must be refused before spawn")
	}
	recoveryAssertBounded(t, rerr)
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Kind != lifecycleModelChanged {
		t.Fatalf("want lifecycleModelChanged, got %v", rerr)
	}
	if n := recoveryArgvCount(t, log); n != 1 {
		t.Fatalf("changed model must not spawn the old session, ARGV entries=%d", n)
	}
	if raw, err := os.ReadFile(log); err != nil || strings.Contains(string(raw), "resume T1") {
		t.Fatalf("old session was resumed across model change: err=%v log=%q", err, string(raw))
	}
	meta := metaOnDisk(t, base, scopeID)
	if meta.ModelSelector != "model-two" || meta.Model != "" || meta.Generation != 1 || meta.SessionID != "" || meta.Rebuilt == "" || meta.LastSeenSeq != 0 {
		t.Fatalf("model-change rebuild meta = %+v", meta)
	}
	if filepath.Base(conv2.StateDir()) == nativeSessionDirPrefix+"codex" {
		t.Fatal("model-change rebuild must allocate a fresh generation")
	}
	if _, err := os.Stat(filepath.Join(conv2.StateDir(), "auth.json")); err != nil {
		t.Fatalf("model-change fresh generation must be provisioned: %v", err)
	}

	// The next round bootstraps under the new model on a fresh start, and a
	// later restart with the same model resumes that new session.
	t.Setenv("FAKE_THREAD", "T2")
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json", "-m", "model-two"}, conv2).run(context.Background(), "bootstrap new model"); err != nil {
		t.Fatalf("post-change bootstrap round: %v", err)
	}
	if conv2.SessionID() != "T2" || metaOnDisk(t, base, scopeID).Model != "model-two" || metaOnDisk(t, base, scopeID).ModelSelector != "model-two" {
		t.Fatalf("new session under new model = id %q meta %+v", conv2.SessionID(), metaOnDisk(t, base, scopeID))
	}
	if err := conv2.NoteSeen(4); err != nil {
		t.Fatal(err)
	}
	restarted2 := newNativeSessionManager(base)
	conv3, err := restarted2.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json", "-m", "model-two"}, conv3).run(context.Background(), "same model resumes new session"); err != nil {
		t.Fatalf("same-model resume after restart: %v", err)
	}
	lastArgv := logValue(t, log, "ARGV", recoveryArgvCount(t, log))
	if !strings.Contains(lastArgv, "resume T2") {
		t.Fatalf("same-model restart must resume the new session T2, argv=%q", lastArgv)
	}
}

// Model metadata persistence failures must surface and roll back memory so
// the durable record and cached conversation never disagree; a model-change
// rebuild failure likewise preserves the old identity, cursor and model.
func TestRecovery998ModelPersistenceAndRebuildFailurePreserveState(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission-based failure fixture requires non-root POSIX modes")
	}
	codexRecoverySource(t)
	_, mgr := newTestManager(t)
	q := nativeTestRequest(true)
	scope := sessionScopeKey(q)
	c, err := mgr.Conversation(scope, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.NoteModel("model-one"); err != nil {
		t.Fatal(err)
	}
	if err := c.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err != nil {
		t.Fatal(err)
	}
	mkStateFile(t, c, "T1")
	if err := c.NoteSeen(5); err != nil {
		t.Fatal(err)
	}
	prior := metaOnDisk(t, mgr.base, scope)
	convDir := filepath.Dir(c.StateDir())
	if err := os.Chmod(convDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(convDir, 0o700) })
	changed, merr := c.NoteModel("model-two")
	if merr == nil {
		t.Fatal("NoteModel persistence failure must surface")
	}
	recoveryAssertBounded(t, merr)
	if !changed {
		t.Fatal("changed report should reflect model-one -> model-two")
	}
	c.mu.Lock()
	cachedModel := c.model
	c.mu.Unlock()
	if cachedModel != "model-one" {
		t.Fatalf("failed NoteModel must roll back cached model, got %q", cachedModel)
	}
	if got := metaOnDisk(t, mgr.base, scope); got != prior {
		t.Fatalf("failed NoteModel must leave durable meta unchanged: got %+v want %+v", got, prior)
	}
	mismatch, rerr := c.ModelMismatch("model-two")
	if mismatch || rerr == nil {
		t.Fatalf("failed model-change rebuild must surface: mismatch=%v err=%v", mismatch, rerr)
	}
	recoveryAssertBounded(t, rerr)
	if c.SessionID() != "T1" || c.Seen() != 5 || c.StateDir() != filepath.Join(mgr.base, sessionKey(scope), nativeSessionDirPrefix+"codex") || c.Rebuilt() != "" {
		t.Fatalf("failed model-change rebuild mutated identity: id=%q seen=%d dir=%q rebuilt=%q", c.SessionID(), c.Seen(), c.StateDir(), c.Rebuilt())
	}
	if got := metaOnDisk(t, mgr.base, scope); got != prior {
		t.Fatalf("failed model-change rebuild changed durable meta: got %+v want %+v", got, prior)
	}
	if err := os.Chmod(convDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mismatch, rerr = c.ModelMismatch("model-two")
	if rerr != nil || !mismatch {
		t.Fatalf("retry after permission fix must rebuild once: mismatch=%v err=%v", mismatch, rerr)
	}
	if c.SessionID() != "" || c.Seen() != 0 || c.StateDir() == filepath.Join(mgr.base, sessionKey(scope), nativeSessionDirPrefix+"codex") {
		t.Fatalf("successful model-change rebuild identity = id=%q seen=%d dir=%q", c.SessionID(), c.Seen(), c.StateDir())
	}
	meta := metaOnDisk(t, mgr.base, scope)
	if meta.ModelSelector != "model-two" || meta.Model != "" || meta.Generation != 1 || meta.LastSeenSeq != 0 || meta.Rebuilt == "" {
		t.Fatalf("successful model-change rebuild meta = %+v", meta)
	}
}

func codexObservedModelScript(t *testing.T) string {
	t.Helper()
	old := `echo '{"type":"session_meta","payload":{"id":"'$FAKE_THREAD'"}}' > "$CODEX_HOME/sessions/rollout-1-$FAKE_THREAD.jsonl"`
	next := `echo '{"type":"session_meta","payload":{"id":"'$FAKE_THREAD'","model":"'$FAKE_MODEL_OBSERVED'"}}' > "$CODEX_HOME/sessions/rollout-1-$FAKE_THREAD.jsonl"`
	if !strings.Contains(codexFakeBody, old) {
		t.Fatal("fake codex fixture changed: observed-model replacement missing")
	}
	return lifecycleScript(t, "codex", strings.Replace(codexFakeBody, old, next, 1))
}

// A stable configured selector alias (e.g. provider-qualified name) while
// call evidence reports a distinct observed model name must keep resuming
// across rounds and restarts without rebuilding every second round; a real
// selector change or observed-model change still rebuilds.
func TestRecovery998StableSelectorDistinctObservedModelResumesAcrossRestart(t *testing.T) {
	codexRecoverySource(t)
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	t.Setenv("FAKE_MODEL_OBSERVED", "glm-5.2")
	codex := codexObservedModelScript(t)
	base := filepath.Join(t.TempDir(), "sessions")
	const scopeID = "conv-998-alias"
	const selector = "zai/glm-5.2-highspeed"

	runCaptured := func(t *testing.T, conv *nativeConversation, selector string) error {
		t.Helper()
		m := &modelRunner{
			argv:    []string{codex, "exec", "--json", "-m", selector},
			timeout: 15 * time.Second,
			session: conv,
			capture: newRoundCapture(Config{DataDir: t.TempDir()}, "", dialogRequestForCapture("scope-"+scopeID+"-"+selector), nil),
		}
		_, err := m.run(context.Background(), "round")
		return err
	}

	mgr := newNativeSessionManager(base)
	conv, err := mgr.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := runCaptured(t, conv, selector); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	meta := metaOnDisk(t, base, scopeID)
	if meta.Model != "glm-5.2" || meta.ModelSelector != selector || meta.SessionID != "T1" || meta.Generation != 0 {
		t.Fatalf("first round must persist observed model and selector separately: %+v", meta)
	}
	if err := conv.NoteSeen(2); err != nil {
		t.Fatal(err)
	}

	restarted := newNativeSessionManager(base)
	conv2, err := restarted.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := runCaptured(t, conv2, selector); err != nil {
		t.Fatalf("round 2 same selector after restart: %v", err)
	}
	if n := recoveryArgvCount(t, log); n != 2 {
		t.Fatalf("round 2 must run once, ARGV entries=%d", n)
	}
	if argv2 := logValue(t, log, "ARGV", 2); !strings.Contains(argv2, "resume T1") {
		t.Fatalf("stable selector after restart must resume T1, argv=%q", argv2)
	}
	meta = metaOnDisk(t, base, scopeID)
	if meta.Generation != 0 || meta.Model != "glm-5.2" || meta.ModelSelector != selector || meta.PendingRebuild != "" || meta.SessionID != "T1" {
		t.Fatalf("stable alias must not rebuild or mark pending: %+v", meta)
	}

	// A real selector change still rebuilds before using the old session.
	restarted2 := newNativeSessionManager(base)
	conv3, err := restarted2.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := lifecycleRunner(t, []string{codex, "exec", "--json", "-m", "zai/glm-5.2-latest"}, conv3).run(context.Background(), "selector change")
	var lf *lifecycleFailure
	if rerr == nil || !errors.As(rerr, &lf) || lf.Kind != lifecycleModelChanged {
		t.Fatalf("real selector change must rebuild before spawn, got %v", rerr)
	}
	if n := recoveryArgvCount(t, log); n != 2 {
		t.Fatalf("selector change must not spawn on old session, ARGV entries=%d", n)
	}
	meta = metaOnDisk(t, base, scopeID)
	if meta.Generation != 1 || meta.ModelSelector != "zai/glm-5.2-latest" || meta.Model != "" || meta.SessionID != "" {
		t.Fatalf("selector change rebuild meta = %+v", meta)
	}

	// The next round bootstraps under the new selector and records its own
	// distinct observed name; a further restart resumes it.
	t.Setenv("FAKE_THREAD", "T2")
	t.Setenv("FAKE_MODEL_OBSERVED", "glm-5.2-latest-observed")
	if err := runCaptured(t, conv3, "zai/glm-5.2-latest"); err != nil {
		t.Fatalf("bootstrap after selector change: %v", err)
	}
	meta = metaOnDisk(t, base, scopeID)
	if meta.Model != "glm-5.2-latest-observed" || meta.ModelSelector != "zai/glm-5.2-latest" || meta.SessionID != "T2" || meta.Generation != 1 || meta.PendingRebuild != "" {
		t.Fatalf("bootstrap after selector change meta = %+v", meta)
	}
	if err := conv3.NoteSeen(3); err != nil {
		t.Fatal(err)
	}
	restarted3 := newNativeSessionManager(base)
	conv4, err := restarted3.Conversation(scopeID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := runCaptured(t, conv4, "zai/glm-5.2-latest"); err != nil {
		t.Fatalf("round after selector bootstrap restart: %v", err)
	}
	if argv := logValue(t, log, "ARGV", recoveryArgvCount(t, log)); !strings.Contains(argv, "resume T2") {
		t.Fatalf("new selector round must resume T2, argv=%q", argv)
	}
}

// An observed-model change (same selector) is recorded together with its
// pending rebuild in one metadata publish: a save failure rolls both memory
// and disk back to the previous observed model with no pending mark, and a
// later successful publish advances both consistently so the next round
// rebuilds from archived history.
func TestRecovery998ObservedModelChangeSingleWriteAndSaveFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission-based failure fixture requires non-root POSIX modes")
	}
	codexRecoverySource(t)
	m, mgr := newTestManager(t)
	m.argv = []string{"codex", "exec", "--json"}
	q := nativeTestRequest(true)
	scope := sessionScopeKey(q)
	c, err := mgr.Conversation(scope, "codex")
	if err != nil {
		t.Fatal(err)
	}
	changed, err := c.NoteRoundModel("sonnet", "claude-sonnet-4-20260101")
	if err != nil || changed {
		t.Fatalf("first observed model must persist without change mark: changed=%v err=%v", changed, err)
	}
	meta := metaOnDisk(t, mgr.base, scope)
	if meta.ModelSelector != "sonnet" || meta.Model != "claude-sonnet-4-20260101" || meta.PendingRebuild != "" {
		t.Fatalf("initial selector/observed meta = %+v", meta)
	}
	prior := meta

	convDir := filepath.Dir(c.StateDir())
	if err := os.Chmod(convDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(convDir, 0o700) })
	changed, err = c.NoteRoundModel("sonnet", "claude-sonnet-4-20260202")
	if err == nil {
		t.Fatal("observed-model save failure must surface")
	}
	recoveryAssertBounded(t, err)
	if !changed {
		t.Fatal("observed-model change must report changed")
	}
	c.mu.Lock()
	cachedModel, cachedSelector, cachedPending := c.model, c.modelSelector, c.pendingRebuild
	c.mu.Unlock()
	if cachedModel != prior.Model || cachedSelector != prior.ModelSelector || cachedPending != "" {
		t.Fatalf("failed observed-model save must roll back memory: model=%q selector=%q pending=%q", cachedModel, cachedSelector, cachedPending)
	}
	if got := metaOnDisk(t, mgr.base, scope); got != prior {
		t.Fatalf("failed observed-model save must keep the previous durable model without pending: got %+v want %+v", got, prior)
	}

	if err := os.Chmod(convDir, 0o700); err != nil {
		t.Fatal(err)
	}
	changed, err = c.NoteRoundModel("sonnet", "claude-sonnet-4-20260202")
	if err != nil || !changed {
		t.Fatalf("retry observed-model save: changed=%v err=%v", changed, err)
	}
	meta = metaOnDisk(t, mgr.base, scope)
	if meta.ModelSelector != "sonnet" || meta.Model != "claude-sonnet-4-20260202" || meta.PendingRebuild == "" {
		t.Fatalf("observed-model change must publish model and pending together: %+v", meta)
	}
	if err := c.recordOutput(`{"type":"thread.started","thread_id":"T1"}`); err != nil {
		t.Fatal(err)
	}
	mkStateFile(t, c, "T1")
	if err := c.NoteSeen(5); err != nil {
		t.Fatal(err)
	}
	_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportPrompt {
		t.Fatalf("observed-model pending rebuild must bootstrap: %+v", plan)
	}
	meta = metaOnDisk(t, mgr.base, scope)
	if meta.Generation != 1 || meta.PendingRebuild != "" || meta.Model != "claude-sonnet-4-20260202" || meta.ModelSelector != "sonnet" || meta.LastSeenSeq != 0 {
		t.Fatalf("observed-model rebuild meta = %+v", meta)
	}
}
