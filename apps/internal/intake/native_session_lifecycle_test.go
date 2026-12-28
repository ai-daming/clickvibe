package intake

// Scripted CLI lifecycle tests for #998 checkpoint 1: explicit
// per-conversation start/resume, stable private cwd/state, same-scope
// serialization and fresh per-round MCP injection for Codex, Claude Code
// and Pi — driven through the real invoke seam with executable fake CLI
// scripts, never a live model run. The fakes follow the documented native
// state layouts and resume wording so lifecycle classification is exercised
// end to end; live CLI verification stays a later checkpoint.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const codexFakeBody = `echo "MCP $CLICKVIBE_MCP" >> "$FAKE_LOG"
echo "CWD $(pwd)" >> "$FAKE_LOG"
echo "STATE $CODEX_HOME" >> "$FAKE_LOG"
echo "ARGV $*" >> "$FAKE_LOG"
cat >/dev/null
mkdir -p "$CODEX_HOME/sessions"
mode="start"; id=""
prev=""
for a in "$@"; do
  if [ "$mode" = "start" ] && [ "$a" = "exec" ]; then mode="exec"; fi
  if [ "$mode" = "exec" ] && [ "$a" = "resume" ]; then mode="resume"; continue; fi
  if [ "$mode" = "resume" ] && [ -z "$id" ]; then id="$a"; fi
  prev="$a"
done
if [ "$mode" = "resume" ]; then
  if [ -f "$FAKE_CORRUPT" ]; then
    echo "thread resume failed: corrupt rollout file" >&2
    exit 1
  fi
  if [ ! -f "$CODEX_HOME/sessions/rollout-1-$id.jsonl" ]; then
    echo "ERROR: No session found for thread id $id" >&2
    exit 1
  fi
  if [ -f "$FAKE_FAIL" ]; then
    echo "model request failed: upstream 500" >&2
    exit 1
  fi
  echo "{\"type\":\"thread.started\",\"thread_id\":\"$id\"}"
else
  if [ -f "$FAKE_FAIL" ]; then
    echo "model request failed: upstream 500" >&2
    exit 1
  fi
  echo '{"type":"session_meta","payload":{"id":"'$FAKE_THREAD'"}}' > "$CODEX_HOME/sessions/rollout-1-$FAKE_THREAD.jsonl"
  echo "{\"type\":\"thread.started\",\"thread_id\":\"$FAKE_THREAD\"}"
fi
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
echo '{"type":"turn.completed"}'
`

const claudeFakeBody = `echo "MCP $CLICKVIBE_MCP" >> "$FAKE_LOG"
echo "CWD $(pwd)" >> "$FAKE_LOG"
echo "STATE $CLAUDE_CONFIG_DIR" >> "$FAKE_LOG"
echo "ARGV $*" >> "$FAKE_LOG"
cat >/dev/null
proj="$CLAUDE_CONFIG_DIR/projects/work"
mkdir -p "$proj"
mode=""; id=""; prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then id="$a"; mode="start"; fi
  if [ "$prev" = "--resume" ]; then id="$a"; mode="resume"; fi
  prev="$a"
done
if [ -z "$id" ]; then
  echo "Claude fake requires --session-id or --resume" >&2
  exit 2
fi
if [ "$mode" = "resume" ]; then
  if [ -f "$FAKE_CORRUPT" ]; then
    echo "failed to parse session file" >&2
    exit 1
  fi
  if [ ! -f "$proj/$id.jsonl" ]; then
    echo "No conversation found with session ID $id" >&2
    exit 1
  fi
else
  if [ -f "$FAKE_FAIL" ]; then
    echo "request failed: upstream 500" >&2
    exit 1
  fi
fi
echo "turn" >> "$proj/$id.jsonl"
echo "ok"
`

const piFakeBody = `echo "MCP $CLICKVIBE_MCP" >> "$FAKE_LOG"
echo "CWD $(pwd)" >> "$FAKE_LOG"
echo "STATE $PI_CODING_AGENT_DIR" >> "$FAKE_LOG"
echo "ARGV $*" >> "$FAKE_LOG"
cat >/dev/null
sess="$PI_CODING_AGENT_DIR/sessions/work"
mkdir -p "$sess"
id=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then id="$a"; fi
  prev="$a"
done
if [ -z "$id" ]; then
  echo "missing --session-id" >&2
  exit 1
fi
if [ ! -f "$sess/$id.jsonl" ]; then
  if [ -f "$FAKE_MISSING" ]; then
    echo "no such session: $id" >&2
    exit 1
  fi
  echo "[]" > "$sess/$id.jsonl"
fi
if [ -f "$FAKE_CORRUPT" ]; then
  echo "failed to parse session file" >&2
  exit 1
fi
if [ -f "$FAKE_FAIL" ]; then
  echo "upstream error" >&2
  exit 1
fi
echo "turn" >> "$sess/$id.jsonl"
echo ok
`

const serialFakeBody = `echo begin >> "$FAKE_LOG"
sleep 0.4
echo end >> "$FAKE_LOG"
cat >/dev/null
echo ok
`

const codexSerialFakeBody = `echo begin >> "$FAKE_LOG"
sleep 0.4
echo end >> "$FAKE_LOG"
cat >/dev/null
mkdir -p "$CODEX_HOME/sessions"
echo '{"type":"session_meta"}' > "$CODEX_HOME/sessions/rollout-1-TSERIAL.jsonl"
echo '{"type":"thread.started","thread_id":"TSERIAL"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
echo '{"type":"turn.completed"}'
`

func lifecycleScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// lifecycleRunner builds a bare (uncaptured) modelRunner wired to one
// conversation's durable session, mirroring the production invoke seam.
func lifecycleRunner(t *testing.T, argv []string, conv *nativeConversation) *modelRunner {
	t.Helper()
	return &modelRunner{argv: argv, timeout: 15 * time.Second, session: conv}
}

// logLines returns the recorded fake CLI log entries.
func logLines(t *testing.T, log string) []string {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read fake log: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// endpointFromArgv extracts the loopback MCP endpoint URL from a recorded
// fake CLI argv line.
func endpointFromArgv(t *testing.T, argv string) string {
	t.Helper()
	i := strings.Index(argv, "http://127.0.0.1")
	if i < 0 {
		return ""
	}
	url := argv[i:]
	if j := strings.IndexAny(url, "\"' "); j >= 0 {
		url = url[:j]
	}
	return url
}

func logValue(t *testing.T, log, tag string, round int) string {
	t.Helper()
	var hits []string
	for _, line := range logLines(t, log) {
		if strings.HasPrefix(line, tag+" ") {
			hits = append(hits, strings.TrimPrefix(line, tag+" "))
		}
	}
	if len(hits) < round {
		t.Fatalf("log %s: fewer than %d %s entries: %v", log, round, tag, hits)
	}
	return hits[round-1]
}

func TestNativeSessionLifecycleCodexResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-998", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	unlock := conv.Lock()
	defer unlock()
	ctx := context.Background()
	// Round 1: start. The explicit thread id is recorded from the round's
	// own thread.started output.
	m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
	if _, err := m.run(ctx, "round 1"); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if got := conv.SessionID(); got != "T1" {
		t.Fatalf("session id = %q, want T1", got)
	}
	if got := conv.Rebuilt(); got != "" {
		t.Fatalf("rebuilt = %q, want empty", got)
	}
	state1 := logValue(t, log, "STATE", 1)
	cwd1 := logValue(t, log, "CWD", 1)
	// Codex receives the loopback endpoint through its `-c` config args, so
	// the fresh per-round injection is asserted on the argv record.
	argv1 := logValue(t, log, "ARGV", 1)
	mcp1 := endpointFromArgv(t, argv1)
	// Round 2: explicit resume of the recorded id, same stable state dir and
	// cwd, a fresh per-round MCP endpoint (round 1's is already closed).
	if _, err := m.run(ctx, "round 2"); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	argv2 := logValue(t, log, "ARGV", 2)
	// `resume <id>` follows the configured exec options (they must stay
	// before the subcommand; real Codex 0.178.0 rejects options placed
	// after it) and precedes the trailing stdin placeholder.
	if !strings.Contains(argv2, " resume T1") || !strings.Contains(argv2, "exec --json resume T1") {
		t.Fatalf("round 2 argv = %q, want configured flags then `resume T1`", argv2)
	}
	if i := strings.Index(argv2, "resume T1"); i >= 0 && strings.Contains(argv2[i:], "mcp_servers") {
		t.Fatalf("round 2 argv = %q: configured options must precede resume", argv2)
	}
	if got := logValue(t, log, "STATE", 2); got != state1 {
		t.Fatalf("state dir changed: %q != %q", got, state1)
	}
	if got := logValue(t, log, "CWD", 2); got != cwd1 {
		t.Fatalf("cwd changed: %q != %q", got, cwd1)
	}
	mcp2 := endpointFromArgv(t, logValue(t, log, "ARGV", 2))
	if mcp2 == "" || mcp2 == mcp1 {
		t.Fatalf("round 2 must inject a fresh MCP endpoint: %q then %q", mcp1, mcp2)
	}
	if state1 == os.Getenv("CODEX_HOME") {
		t.Fatalf("round must use the private durable state dir, not the host one")
	}
}

func TestNativeSessionLifecycleClaudeResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	claude := lifecycleScript(t, "claude", claudeFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-998", "claude")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	release := conv.Lock()
	defer release()
	m := lifecycleRunner(t, []string{claude, "-p"}, conv)
	if _, err := m.run(context.Background(), "round 1"); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	id := conv.SessionID()
	if id == "" || len(id) != 36 || strings.Count(id, "-") != 4 {
		t.Fatalf("claude session id = %q, want a preassigned UUID", id)
	}
	argv1 := logValue(t, log, "ARGV", 1)
	if !strings.Contains(argv1, "--session-id "+id) || strings.Contains(argv1, "--resume") {
		t.Fatalf("round 1 argv = %q, want explicit `--session-id %s`", argv1, id)
	}
	if _, err := m.run(context.Background(), "round 2"); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	argv2 := logValue(t, log, "ARGV", 2)
	if !strings.Contains(argv2, "--resume "+id) || strings.Contains(argv2, "--session-id") {
		t.Fatalf("round 2 argv = %q, want explicit `--resume %s`", argv2, id)
	}
	if got := logValue(t, log, "STATE", 2); got != logValue(t, log, "STATE", 1) {
		t.Fatal("claude state dir must stay stable across rounds")
	}
	if got := logValue(t, log, "CWD", 2); got != logValue(t, log, "CWD", 1) {
		t.Fatal("claude cwd must stay stable across rounds")
	}
	if argv1 == argv2 || !strings.Contains(argv2, "--mcp-config") {
		t.Fatal("claude round 2 must get a fresh MCP endpoint config")
	}
}

func TestNativeSessionLifecyclePiSessionID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	pi := lifecycleScript(t, "pi", piFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-998", "pi")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	release := conv.Lock()
	defer release()
	if got := conv.SessionID(); got == "" {
		t.Fatal("pi session id must be fixed before the first round")
	}
	m := lifecycleRunner(t, []string{pi, "-p"}, conv)
	if _, err := m.run(context.Background(), "round 1"); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	argv1 := logValue(t, log, "ARGV", 1)
	wantID := "--session-id " + conv.SessionID()
	if !strings.Contains(argv1, wantID) {
		t.Fatalf("round 1 argv = %q, want explicit --session-id", argv1)
	}
	if _, err := m.run(context.Background(), "round 2"); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	if got := logValue(t, log, "ARGV", 2); !strings.Contains(got, wantID) {
		t.Fatalf("pi argv must carry the same explicit id every round: %q", got)
	}
	if logValue(t, log, "MCP", 2) == logValue(t, log, "MCP", 1) {
		t.Fatal("pi round 2 must get a fresh MCP endpoint")
	}
}

func TestNativeSessionSameScopeSerialization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	serial := lifecycleScript(t, "codex", codexSerialFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-998", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	m := lifecycleRunner(t, []string{serial, "exec"}, conv)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := conv.Lock()
			defer unlock()
			if _, err := m.run(context.Background(), "round"); err != nil {
				t.Errorf("round: %v", err)
			}
		}()
	}
	wg.Wait()
	lines := logLines(t, log)
	if len(lines) != 4 {
		t.Fatalf("log = %v, want begin/end twice", lines)
	}
	for i := 0; i < 4; i += 2 {
		if lines[i] != "begin" || lines[i+1] != "end" {
			t.Fatalf("rounds overlapped: %v", lines)
		}
	}
}

func TestNativeSessionScopeIsolation(t *testing.T) {
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	a, err := mgr.Conversation("conv-a", "codex")
	if err != nil {
		t.Fatalf("conversation a: %v", err)
	}
	b, err := mgr.Conversation("conv-b", "codex")
	if err != nil {
		t.Fatalf("conversation b: %v", err)
	}
	if a.stateDir == b.stateDir || a.cwd == b.cwd {
		t.Fatal("different scopes must not share state or cwd")
	}
	if _, err := mgr.Conversation("conv-c", "unknown-cli"); err == nil {
		t.Fatal("a CLI without explicit resume support must be rejected")
	}
	// Cross-process persistence: a fresh manager over the same base reloads
	// the recorded identity instead of guessing.
	conv, err := mgr.Conversation("conv-a", "codex")
	if err != nil {
		t.Fatalf("conversation a again: %v", err)
	}
	conv.mu.Lock()
	conv.sessionID = "T1"
	if err := conv.saveMetaLocked(); err != nil {
		t.Fatalf("save meta: %v", err)
	}
	conv.mu.Unlock()
	reloaded := newNativeSessionManager(mgr.base)
	got, err := reloaded.Conversation("conv-a", "codex")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.SessionID() != "T1" {
		t.Fatalf("reloaded session id = %q, want T1", got.SessionID())
	}
	if got.StateDir() != a.StateDir() {
		t.Fatal("reloaded conversation must reuse the durable state dir")
	}
}

func TestNativeSessionCLIChangeRebuilds(t *testing.T) {
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	codex, err := mgr.Conversation("conv-998", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	codex.mu.Lock()
	codex.sessionID = "T1"
	codex.mu.Unlock()
	oldState := codex.StateDir()
	claude, err := mgr.Conversation("conv-998", "claude")
	if err != nil {
		t.Fatalf("conversation claude: %v", err)
	}
	if got := claude.Rebuilt(); got == "" {
		t.Fatal("CLI change must record a rebuild reason")
	}
	if got := claude.SessionID(); got == "" || got == "T1" || len(got) != 36 {
		t.Fatalf("CLI change must allocate a fresh Claude UUID, got %q", got)
	}
	if claude.StateDir() == oldState {
		t.Fatal("CLI change must use a fresh state dir, never resume across CLIs")
	}
	ra, err := claude.roundArgv([]string{"claude", "-p"})
	if err != nil {
		t.Fatalf("rebuilt conversation argv: %v", err)
	}
	if !strings.Contains(strings.Join(ra, " "), "--session-id "+claude.SessionID()) {
		t.Fatalf("rebuilt conversation must pin its fresh UUID, argv = %v", ra)
	}
}

// TestNativeSessionResumeErrorClassification covers the failure contract:
// missing and corrupt native state are rebuildable; any other resume
// failure keeps the session and is not rerun blindly. Each case runs a real
// failed round through the invoke seam.
func TestNativeSessionResumeErrorClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	codex := lifecycleScript(t, "codex", codexFakeBody)

	run := func(t *testing.T, setup func(base string)) (*nativeConversation, error) {
		t.Helper()
		t.Setenv("FAKE_LOG", filepath.Join(t.TempDir(), "fake.log"))
		mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
		conv, err := mgr.Conversation("conv-998", "codex")
		if err != nil {
			t.Fatalf("conversation: %v", err)
		}
		conv.mu.Lock()
		conv.sessionID = "T1"
		conv.mu.Unlock()
		state := filepath.Join(conv.stateDir, "sessions")
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "rollout-1-T1.jsonl"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if setup != nil {
			setup(conv.stateDir)
		}
		m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
		_, rerr := m.run(context.Background(), "resume round")
		return conv, rerr
	}

	t.Run("missing state is rebuildable", func(t *testing.T) {
		conv, rerr := run(t, func(state string) {
			os.Remove(filepath.Join(state, "sessions", "rollout-1-T1.jsonl"))
		})
		if rerr == nil {
			t.Fatal("expected a lifecycle failure")
		}
		var lf *lifecycleFailure
		if !errors.As(rerr, &lf) {
			t.Fatalf("want lifecycleFailure, got %T: %v", rerr, rerr)
		}
		if !lf.Rebuildable() {
			t.Fatalf("missing state must be rebuildable: %+v", lf)
		}
		if lf.Phase != "resume" {
			t.Fatalf("phase = %q", lf.Phase)
		}
		if got := conv.SessionID(); got != "T1" {
			t.Fatalf("missing state must not clear the recorded id before rebuild: %q", got)
		}
	})

	t.Run("corrupt state is rebuildable", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "corrupt")
		t.Setenv("FAKE_CORRUPT", marker)
		os.WriteFile(marker, []byte("1"), 0o600)
		_, rerr := run(t, nil)
		var lf *lifecycleFailure
		if !errors.As(rerr, &lf) {
			t.Fatalf("want lifecycleFailure, got %T: %v", rerr, rerr)
		}
		if lf.Kind != lifecycleStateCorrupt || !lf.Rebuildable() {
			t.Fatalf("corrupt state must be rebuildable: %+v", lf)
		}
	})

	t.Run("other resume failure is not rerun blindly", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "fail")
		t.Setenv("FAKE_FAIL", marker)
		os.WriteFile(marker, []byte("1"), 0o600)
		conv, rerr := run(t, nil)
		var lf *lifecycleFailure
		if !errors.As(rerr, &lf) {
			t.Fatalf("want lifecycleFailure, got %T: %v", rerr, rerr)
		}
		if lf.Rebuildable() {
			t.Fatalf("an upstream resume failure must not be classified rebuildable: %+v", lf)
		}
		if lf.Kind != lifecycleResumeFailed {
			t.Fatalf("kind = %v", lf.Kind)
		}
		if got := conv.SessionID(); got != "T1" {
			t.Fatalf("session must be kept for diagnosis, got %q", got)
		}
	})

	t.Run("start failure is reported as start", func(t *testing.T) {
		fail := filepath.Join(t.TempDir(), "fail")
		t.Setenv("FAKE_FAIL", fail)
		os.WriteFile(fail, []byte("1"), 0o600)
		t.Setenv("FAKE_THREAD", "T1")
		mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
		conv, err := mgr.Conversation("conv-fresh", "codex")
		if err != nil {
			t.Fatalf("conversation: %v", err)
		}
		m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
		_, rerr := m.run(context.Background(), "first round")
		var lf *lifecycleFailure
		if !errors.As(rerr, &lf) {
			t.Fatalf("want lifecycleFailure, got %T: %v", rerr, rerr)
		}
		if lf.Phase != "start" || lf.Kind != lifecycleStartFailed {
			t.Fatalf("start failure misclassified: %+v", lf)
		}
		if got := conv.SessionID(); got != "" {
			t.Fatalf("failed start must not record an id, got %q", got)
		}
	})
}

// TestNativeSessionDurableCapturePreserved proves the per-call capture
// contract survives the durable session: allowlisted native bytes of the
// conversation state dir land in the call spool and the session id is
// extracted into the call record.
func TestNativeSessionDurableCapturePreserved(t *testing.T) {
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-998", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	release := conv.Lock()
	defer release()
	m := lifecycleRunner(t, []string{codex, "exec", "--json"}, conv)
	if _, err := m.run(context.Background(), "round 1"); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	// The durable state dir outlives the call and holds the rollout.
	if stateFileForCLI("codex", conv.stateDir, "T1") == "" {
		t.Fatal("durable state file missing after the round")
	}
	// Capture the durable bytes exactly like invoke does for a captured call.
	call := &captureCall{dir: filepath.Join(t.TempDir(), "spool")}
	call.env.Record.Call = &protocol.IntakeCall{CLI: "codex"}
	if err := captureDurableNative(call, "codex", conv.stateDir); err != nil {
		t.Fatalf("captureDurableNative: %v", err)
	}
	if len(call.env.Record.Call.Native) == 0 {
		t.Fatal("native bytes must be captured into the call record")
	}
	if got := call.env.Record.Call.NativeSession; got != "T1" {
		t.Fatalf("NativeSession = %q, want T1", got)
	}
}

func TestNativeSessionModelMismatchDetected(t *testing.T) {
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-998", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if changed, _ := conv.NoteModel("gpt-5"); changed {
		t.Fatal("first model record is not a change")
	}
	if changed, _ := conv.NoteModel("claude-x"); !changed {
		t.Fatal("model change must be reported")
	}
	if changed, _ := conv.NoteModel("claude-x"); changed {
		t.Fatal("the same new model again is not another change")
	}
	// The recorded model survives a restart through the durable meta file.
	reloaded := newNativeSessionManager(mgr.base)
	got, err := reloaded.Conversation("conv-998", "codex")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if changed, _ := got.NoteModel("gpt-5"); !changed {
		t.Fatal("reloaded record must still detect the model change")
	}
}

// ModelMismatch decides the rebuild BEFORE the old session is used: a
// round configured with a different model must refuse to spawn on the old
// session identity, keep the user input, and mark the rebuild for a later
// critical section.
func TestNativeSessionModelMismatchRefusesRoundBeforeSpawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_THREAD", "T1")
	codex := lifecycleScript(t, "codex", codexFakeBody)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-mismatch", "codex")
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if _, err := conv.NoteModel("gpt-5"); err != nil {
		t.Fatalf("note model: %v", err)
	}
	m := lifecycleRunner(t, []string{codex, "exec", "--json", "-m", "claude-x"}, conv)
	_, rerr := m.run(context.Background(), "preserve this input")
	if rerr == nil {
		t.Fatal("expected the model-mismatch round to be refused")
	}
	var lf *lifecycleFailure
	if !errors.As(rerr, &lf) || lf.Kind != lifecycleModelChanged {
		t.Fatalf("want lifecycleModelChanged, got %v", rerr)
	}
	// The fake CLI never ran, so the log file is absent or empty.
	if raw, err := os.ReadFile(log); err == nil && strings.TrimSpace(string(raw)) != "" {
		t.Fatalf("CLI must not spawn on the old session, got %q", raw)
	}
	if conv.Rebuilt() == "" || conv.SessionID() != "" {
		t.Fatal("the mismatch must mark a rebuild and clear the old id")
	}
	if filepath.Base(conv.StateDir()) == nativeSessionDirPrefix+"codex" {
		t.Fatal("the mismatch rebuild must allocate a fresh state generation")
	}
}
