package intake

// Regressions for the lifecycle round entry (session_entry.go): the
// same-scope lock must cover session lookup/provision/switch BEFORE the
// round starts, unrelated scopes must progress independently, a failed
// switch/rebuild must leave memory and the durable meta file on the
// original session, and a restart after a CLI switch-back must never
// reopen the old CLI's session.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// metaOnDisk reads the durable meta file of one conversation.
func metaOnDisk(t *testing.T, base, scope string) sessionMeta {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(base, sessionKey(scope), sessionMetaName))
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	var meta sessionMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("parse meta: %v", err)
	}
	return meta
}

func TestNativeSessionRoundSameScopeMixedCLIContention(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	serial := lifecycleScript(t, "serial", serialFakeBody)
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	const scope = "conv-998"
	var wg sync.WaitGroup
	start := make(chan struct{})
	stateDirs := make([]string, 2)
	for i, cli := range []string{"codex", "claude"} {
		wg.Add(1)
		go func(i int, cli string) {
			defer wg.Done()
			<-start
			conv, release, err := mgr.Round(scope, cli)
			if err != nil {
				t.Errorf("round %s: %v", cli, err)
				return
			}
			defer release()
			// The round entry must already hold the conversation lock:
			// a second Lock here must block until release, which the
			// serialized fake log below proves end to end.
			m := lifecycleRunner(t, []string{serial}, conv)
			if _, err := m.run(context.Background(), "round"); err != nil {
				t.Errorf("round %s run: %v", cli, err)
			}
			stateDirs[i] = conv.StateDir()
		}(i, cli)
	}
	close(start)
	wg.Wait()
	if stateDirs[0] == "" || stateDirs[1] == "" {
		t.Fatalf("both rounds must complete: %q %q", stateDirs[0], stateDirs[1])
	}
	if stateDirs[0] == stateDirs[1] {
		t.Fatal("the CLI switch must allocate a fresh state generation, not reuse the old dir")
	}
	lines := logLines(t, log)
	if len(lines) != 4 {
		t.Fatalf("log = %v, want begin/end twice", lines)
	}
	for i := 0; i < 4; i += 2 {
		if lines[i] != "begin" || lines[i+1] != "end" {
			t.Fatalf("mixed-CLI same-scope rounds overlapped: %v", lines)
		}
	}
	// The goroutines race for the first round; whichever CLI comes second
	// switches. The durable meta must reflect one completed switch:
	// generation 1 with a rebuild reason and a supported CLI recorded.
	meta := metaOnDisk(t, base, scope)
	if meta.Generation != 1 || (meta.CLI != "codex" && meta.CLI != "claude") || meta.Rebuilt == "" {
		t.Fatalf("meta after switch = %+v, want one completed CLI switch at gen 1", meta)
	}
}

func TestNativeSessionRoundIndependentScopeProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	serial := lifecycleScript(t, "serial", serialFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, scope := range []string{"conv-a", "conv-b"} {
		wg.Add(1)
		go func(scope string) {
			defer wg.Done()
			<-start
			conv, release, err := mgr.Round(scope, "codex")
			if err != nil {
				t.Errorf("round %s: %v", scope, err)
				return
			}
			defer release()
			m := lifecycleRunner(t, []string{serial}, conv)
			if _, err := m.run(context.Background(), "round"); err != nil {
				t.Errorf("round %s run: %v", scope, err)
			}
		}(scope)
	}
	close(start)
	wg.Wait()
	lines := logLines(t, log)
	if len(lines) != 4 {
		t.Fatalf("log = %v, want begin/end twice", lines)
	}
	// With independent scopes the second conversation starts while the
	// first round is still inside its 0.4s fake run: both begins precede
	// any end. A scope-wide lock (or blocking the scope map) would
	// serialize them into begin,end,begin,end.
	if lines[0] != "begin" || lines[1] != "begin" {
		t.Fatalf("unrelated scopes must progress while one round is active: %v", lines)
	}
}

func TestNativeSessionRoundFailureRetainsOriginalSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	fail := filepath.Join(t.TempDir(), "fail")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	const scope = "conv-998"
	// Round 1 starts the session (the fake fails only on later rounds).
	conv, release, err := mgr.Round(scope, "codex")
	if err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv).run(context.Background(), "round 1"); err != nil {
		t.Fatalf("round 1 run: %v", err)
	}
	release()
	if got := conv.SessionID(); got != "T1" {
		t.Fatalf("session id = %q, want T1", got)
	}
	state1 := conv.StateDir()
	// Round 2 fails as an upstream resume failure (not rebuildable).
	if err := os.WriteFile(fail, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Unsetenv("FAKE_FAIL") })
	if err := os.Setenv("FAKE_FAIL", fail); err != nil {
		t.Fatal(err)
	}
	conv, release, err = mgr.Round(scope, "codex")
	if err != nil {
		t.Fatalf("round 2: %v", err)
	}
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv).run(context.Background(), "round 2"); err == nil {
		t.Fatal("expected the failing round to report an error")
	}
	release()
	if got := conv.SessionID(); got != "T1" {
		t.Fatalf("a failed round must retain the original session, got %q", got)
	}
	if conv.StateDir() != state1 {
		t.Fatal("a failed round must keep the original state dir")
	}
	if meta := metaOnDisk(t, base, scope); meta.SessionID != "T1" || meta.Generation != 0 {
		t.Fatalf("meta after failed round = %+v, want session T1 gen 0", meta)
	}
	// The failure heals without a rebuild: the next round resumes the same id.
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("FAKE_FAIL"); err != nil {
		t.Fatal(err)
	}
	conv, release, err = mgr.Round(scope, "codex")
	if err != nil {
		t.Fatalf("round 3: %v", err)
	}
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv).run(context.Background(), "round 3"); err != nil {
		t.Fatalf("round 3 run: %v", err)
	}
	release()
	argv3 := logValue(t, log, "ARGV", 3)
	if !strings.Contains(argv3, "resume T1") {
		t.Fatalf("recovered round must resume the original id, argv = %q", argv3)
	}
	if conv.Rebuilt() != "" || conv.StateDir() != state1 || conv.SessionID() != "T1" {
		t.Fatalf("recovery must not rebuild: rebuilt=%q state=%q id=%q", conv.Rebuilt(), conv.StateDir(), conv.SessionID())
	}
}

func TestNativeSessionRestartSwitchBackStartsFresh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	t.Setenv("FAKE_SESSION", "C1")
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	const scope = "conv-998"
	// Round 1 on codex records T1.
	conv, release, err := mgr.Round(scope, "codex")
	if err != nil {
		t.Fatalf("codex round: %v", err)
	}
	if _, err := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv).run(context.Background(), "r1"); err != nil {
		t.Fatalf("codex run: %v", err)
	}
	release()
	codexState := conv.StateDir()
	// Switch to claude (in-process).
	if _, release, err = mgr.Round(scope, "claude"); err != nil {
		t.Fatalf("claude round: %v", err)
	}
	release()
	if meta := metaOnDisk(t, base, scope); meta.CLI != "claude" || meta.Generation != 1 {
		t.Fatalf("meta after switch = %+v, want claude gen 1", meta)
	}
	// Restart: a fresh manager over the same base switches back to codex.
	reloaded := newNativeSessionManager(base)
	conv, release, err = reloaded.Round(scope, "codex")
	if err != nil {
		t.Fatalf("switch back: %v", err)
	}
	defer release()
	if got := conv.Rebuilt(); got == "" {
		t.Fatal("switch back must record a rebuild reason")
	}
	if got := conv.SessionID(); got != "" {
		t.Fatalf("switch back must not inherit T1, got %q", got)
	}
	if conv.StateDir() == codexState {
		t.Fatal("switch back must allocate a fresh generation, never reopen the old codex state")
	}
	meta := metaOnDisk(t, base, scope)
	if meta.CLI != "codex" || meta.Generation != 2 {
		t.Fatalf("meta after switch back = %+v, want codex gen 2", meta)
	}
	// The switch-backed round starts plain: the rebuild has no session to resume.
	ra, err := conv.roundArgv([]string{codex, "exec", "--json"})
	if err != nil {
		t.Fatalf("roundArgv: %v", err)
	}
	if strings.Contains(strings.Join(ra, " "), "resume") {
		t.Fatalf("a switch-backed session must start plain, argv = %v", ra)
	}
}
