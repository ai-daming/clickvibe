package intake

// Handler-level regressions for Claude Code Intake entry (#998): configured
// plain `claude -p` keeps plain assistant replies while pinning/resuming its
// preassigned UUID explicitly; admitted JSON/stream-json configurations
// unwrap the result consistently and surface malformed/error output; raw
// stdout and native transcripts remain in call evidence; the isolated
// intent-qualification call never rides the conversation session.
//
// These tests drive the real HTTP handler with a scripted Claude CLI, never a
// live model.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const claudeEntryFakeBody = `cat > "$PROMPT_DUMP"
echo "ARGV $*" >> "$FAKE_LOG"
echo "STATE $CLAUDE_CONFIG_DIR" >> "$FAKE_LOG"
echo "CWD $(pwd)" >> "$FAKE_LOG"
mode=""; id=""; prev=""; mcp=""
for a in "$@"; do
  case "$prev" in
    --session-id) id="$a"; mode="start" ;;
    --resume) id="$a"; mode="resume" ;;
    --mcp-config) mcp="$a" ;;
  esac
  prev="$a"
done
echo "MCPCFG $mcp" >> "$FAKE_LOG"
if [ -z "$id" ]; then
  echo "claude fake: missing explicit session flag" >&2
  exit 2
fi
proj="$CLAUDE_CONFIG_DIR/projects/private"
mkdir -p "$proj"
if [ "$mode" = "resume" ]; then
  if [ ! -f "$proj/$id.jsonl" ]; then
    echo "No conversation found with session ID: $id" >&2
    exit 1
  fi
elif [ -n "$FAKE_REJECT_DUPLICATE" ] && [ -f "$proj/$id.jsonl" ]; then
  echo "Session ID $id is already in use" >&2
  exit 1
fi
printf '{"type":"user","sessionId":"%s","message":{"role":"user","content":"turn"}}\n' "$id" >> "$proj/$id.jsonl"
if [ -n "$FAKE_OUT_FILE" ]; then
  if [ -n "$FAKE_REPLACE_ID" ]; then
    sed "s/__ID__/$id/g" "$FAKE_OUT_FILE"
  else
    cat "$FAKE_OUT_FILE"
  fi
else
  printf '第一轮纯文本回复'
fi
exit "${FAKE_EXIT:-0}"
`

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type claudeEntryFixture struct {
	h      http.Handler
	fake   *fakeArchiveServer
	srvURL string
	scope  protocol.IntakeScope
	data   string
	log    string
	prompt string
	token  string
}

func newClaudeEntryFixture(t *testing.T, model []string) *claudeEntryFixture {
	t.Helper()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-claude-" + t.Name(), User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.mu.Lock()
	fake.scopeSessions["callback-scope"] = scope
	fake.mu.Unlock()
	dataDir := t.TempDir()
	log := filepath.Join(t.TempDir(), "fake.log")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("PROMPT_DUMP", prompt)
	t.Setenv("FAKE_REPLACE_ID", "")
	t.Setenv("FAKE_EXIT", "")
	t.Setenv("FAKE_OUT_FILE", "")
	t.Setenv("FAKE_REJECT_DUPLICATE", "")
	// Isolate any ambient host Claude config for the per-call private state.
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	h := Handler(Config{Server: srvURL, DataDir: dataDir, Model: model, ModelTimeout: 20}, "intake-token")
	return &claudeEntryFixture{h: h, fake: fake, srvURL: srvURL, scope: scope, data: dataDir, log: log, prompt: prompt, token: "intake-token"}
}

func (f *claudeEntryFixture) post(t *testing.T, seq int64, id, text string) (int, dialog.Response) {
	t.Helper()
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &f.scope, ArchiveToken: "archive-token-1", ArchiveSeq: seq,
		Project: "demo", NextVersion: int(seq),
		Capabilities: []string{dialog.CapabilityNativeSession},
		Messages:     []dialog.Message{{ID: id, Seq: seq, Role: "user", Text: text}},
	}
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+f.token)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	var resp dialog.Response
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp
}

func (f *claudeEntryFixture) callRecords(t *testing.T) []*protocol.IntakeCall {
	t.Helper()
	rows, _, _ := f.fake.snapshot()
	var out []*protocol.IntakeCall
	for _, row := range rows {
		if row.Kind == protocol.IntakeKindCall && row.Call != nil && row.Call.CLI == "claude" {
			out = append(out, row.Call)
		}
	}
	return out
}

func (f *claudeEntryFixture) meta(t *testing.T) sessionMeta {
	t.Helper()
	return metaOnDisk(t, filepath.Join(f.data, "native-sessions"), sessionScopeKey(dialog.Request{IntakeScope: &f.scope}))
}

func claudeArgvFlag(argvLine, flag string) string {
	toks := strings.Fields(argvLine)
	for i := 0; i+1 < len(toks); i++ {
		if toks[i] == flag {
			return toks[i+1]
		}
	}
	return ""
}

// Ordinary configured `claude -p` emits plain text. Round 1 pins the
// preassigned valid UUID with --session-id, round 2 resumes it explicitly
// without replaying the prior prompt, and a restarted Handler resumes the
// same persisted identity. Raw stdout and native transcript evidence match
// the recorded call identity.
func TestClaudeEntry998PlainTextSessionReplyAndResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "claude", claudeEntryFakeBody)
	f := newClaudeEntryFixture(t, []string{script, "-p"})

	code, resp := f.post(t, 1, "m-1", "第一轮问题")
	if code != 200 || resp.Question != "第一轮纯文本回复" {
		t.Fatalf("round 1: status=%d reply=%q", code, resp.Question)
	}
	meta := f.meta(t)
	if !uuidPattern.MatchString(meta.SessionID) {
		t.Fatalf("round 1 session id = %q, want UUID", meta.SessionID)
	}
	id := meta.SessionID
	argv1 := logValue(t, f.log, "ARGV", 1)
	if got := claudeArgvFlag(argv1, "--session-id"); got != id {
		t.Fatalf("round 1 --session-id = %q, want %q (argv %q)", got, id, argv1)
	}
	if strings.Contains(argv1, "--resume") || !strings.Contains(argv1, "--mcp-config") || !strings.Contains(argv1, "--strict-mcp-config") {
		t.Fatalf("round 1 argv = %q, want start with session id and MCP config", argv1)
	}
	calls := f.callRecords(t)
	if len(calls) != 1 || calls[0].Outcome != "ok" || calls[0].Output != "第一轮纯文本回复" {
		t.Fatalf("round 1 call evidence = %+v", calls)
	}
	if calls[0].NativeSession != id {
		t.Fatalf("round 1 NativeSession = %q, want %q", calls[0].NativeSession, id)
	}
	if len(calls[0].Native) == 0 {
		t.Fatal("round 1 must archive native transcript bytes")
	}
	state1, cwd1 := logValue(t, f.log, "STATE", 1), logValue(t, f.log, "CWD", 1)
	stateFile := filepath.Join(state1, "projects", "private", id+".jsonl")
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("native session file must exist at %s: %v", stateFile, err)
	}

	// Round 2: explicit resume, no previous prompt replay, fresh MCP config.
	prompt2 := filepath.Join(t.TempDir(), "prompt2.txt")
	t.Setenv("PROMPT_DUMP", prompt2)
	code, resp = f.post(t, 2, "m-2", "第二轮问题")
	if code != 200 || resp.Question != "第一轮纯文本回复" {
		t.Fatalf("round 2: status=%d reply=%q", code, resp.Question)
	}
	argv2 := logValue(t, f.log, "ARGV", 2)
	if got := claudeArgvFlag(argv2, "--resume"); got != id || strings.Contains(argv2, "--session-id") {
		t.Fatalf("round 2 argv = %q, want only --resume %s", argv2, id)
	}
	if got := logValue(t, f.log, "STATE", 2); got != state1 {
		t.Fatalf("state dir changed: %q != %q", got, state1)
	}
	if got := logValue(t, f.log, "CWD", 2); got != cwd1 {
		t.Fatalf("cwd changed: %q != %q", got, cwd1)
	}
	if logValue(t, f.log, "MCPCFG", 2) == logValue(t, f.log, "MCPCFG", 1) {
		t.Fatal("round 2 must use a fresh MCP config file")
	}
	rawPrompt2, err := os.ReadFile(prompt2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawPrompt2), "第一轮问题") || !strings.Contains(string(rawPrompt2), "第二轮问题") {
		t.Fatalf("resumed round must not replay prior prompt: %s", rawPrompt2)
	}
	calls = f.callRecords(t)
	if len(calls) != 2 || calls[1].NativeSession != id || calls[1].Output != "第一轮纯文本回复" {
		t.Fatalf("round 2 call evidence = %+v", calls)
	}

	// A fresh Handler over the same durable DataDir restores the same id and
	// resumes it explicitly, still plain text.
	f2 := *f
	f2.h = Handler(Config{Server: f.srvURL, DataDir: f.data, Model: []string{script, "-p"}, ModelTimeout: 20}, f.token)
	prompt3 := filepath.Join(t.TempDir(), "prompt3.txt")
	t.Setenv("PROMPT_DUMP", prompt3)
	code, resp = f2.post(t, 3, "m-3", "第三轮问题")
	if code != 200 || resp.Question != "第一轮纯文本回复" {
		t.Fatalf("restart round: status=%d reply=%q", code, resp.Question)
	}
	if got := claudeArgvFlag(logValue(t, f.log, "ARGV", 3), "--resume"); got != id {
		t.Fatalf("restart round must resume the same id, got %q", got)
	}
}

// Admitted --output-format json / stream-json configurations resume
// explicitly and expose only the envelope's result as the human reply while
// keeping the raw protocol stdout in call evidence.
func TestClaudeEntry998StructuredFormatsResumeAndResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	cases := []struct {
		name, format, template, want1, want2 string
		extraArgs                            []string
	}{
		{
			name: "json", format: "json",
			template: `{"type":"result","subtype":"success","is_error":false,"session_id":"__ID__","result":"%s"}`,
			want1:    "JSON 第一轮结果",
			want2:    "JSON 第二轮结果",
		},
		{
			name: "stream-json", format: "stream-json",
			template: "{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"__ID__\"}\n" +
				"{\"type\":\"assistant\",\"session_id\":\"__ID__\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"chunk\"}]}}\n" +
				"{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":\"__ID__\",\"result\":\"%s\"}\n",
			want1:     "STREAM 第一轮结果",
			want2:     "STREAM 第二轮结果",
			extraArgs: []string{"--verbose"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := issueTestWriteScript(t, "claude", claudeEntryFakeBody)
			args := []string{script, "-p", "--output-format", tc.format}
			args = append(args, tc.extraArgs...)
			f := newClaudeEntryFixture(t, args)

			out1 := filepath.Join(t.TempDir(), "out1")
			rawTemplate1 := strings.Replace(tc.template, "%s", tc.want1, 1)
			if err := os.WriteFile(out1, []byte(rawTemplate1), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_OUT_FILE", out1)
			t.Setenv("FAKE_REPLACE_ID", "1")

			code, resp := f.post(t, 1, "m-1", "第一轮问题")
			if code != 200 || resp.Question != tc.want1 {
				t.Fatalf("round 1: status=%d reply=%q want %q", code, resp.Question, tc.want1)
			}
			if strings.Contains(resp.Question, "session_id") || strings.Contains(resp.Question, "__ID__") {
				t.Fatalf("reply leaked protocol envelope: %q", resp.Question)
			}
			meta := f.meta(t)
			id := meta.SessionID
			if !uuidPattern.MatchString(id) {
				t.Fatalf("session id = %q, want UUID", id)
			}
			calls := f.callRecords(t)
			if len(calls) != 1 {
				t.Fatalf("round 1 calls = %d, want 1", len(calls))
			}
			wantRaw1 := strings.ReplaceAll(rawTemplate1, "__ID__", id)
			if strings.TrimSpace(calls[0].Output) != strings.TrimSpace(wantRaw1) {
				t.Fatalf("raw stdout not preserved:\n got=%q\nwant=%q", calls[0].Output, wantRaw1)
			}
			if calls[0].NativeSession != id || calls[0].Outcome != "ok" {
				t.Fatalf("round 1 evidence: session=%q outcome=%q", calls[0].NativeSession, calls[0].Outcome)
			}

			// Round 2: update the structured result; must resume and unwrap.
			out2 := filepath.Join(t.TempDir(), "out2")
			rawTemplate2 := strings.Replace(tc.template, "%s", tc.want2, 1)
			if err := os.WriteFile(out2, []byte(rawTemplate2), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_OUT_FILE", out2)
			code, resp = f.post(t, 2, "m-2", "第二轮问题")
			if code != 200 || resp.Question != tc.want2 {
				t.Fatalf("round 2: status=%d reply=%q want %q", code, resp.Question, tc.want2)
			}
			argv2 := logValue(t, f.log, "ARGV", 2)
			if got := claudeArgvFlag(argv2, "--resume"); got != id || strings.Contains(argv2, "--session-id") {
				t.Fatalf("round 2 argv = %q, want --resume %s", argv2, id)
			}
			calls = f.callRecords(t)
			if len(calls) != 2 || calls[1].NativeSession != id || calls[1].Outcome != "ok" {
				t.Fatalf("round 2 evidence = %+v", calls)
			}
			wantRaw2 := strings.ReplaceAll(rawTemplate2, "__ID__", id)
			if strings.TrimSpace(calls[1].Output) != strings.TrimSpace(wantRaw2) {
				t.Fatalf("round 2 raw stdout not preserved: %q", calls[1].Output)
			}
		})
	}
}

// Malformed or error structured output fails the round with a bounded,
// redacted diagnostic instead of showing the envelope or advancing state.
func TestClaudeEntry998StructuredOutputFailuresSurface(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	cases := []struct {
		name, format, output, exit string
		wants                      []string
	}{
		{
			name: "json malformed", format: "json",
			output: `{"type":"result","session_id":"__ID__"`,
			wants:  []string{"Claude", "JSON", "无法解析"},
		},
		{
			name: "json error result", format: "json",
			output: `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"__ID__","result":"upstream failed token=intake-token"}`,
			wants:  []string{"Claude", "upstream failed", "[已脱敏]"},
		},
		{
			name: "json error result exit nonzero", format: "json", exit: "1",
			output: `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"__ID__","result":"upstream failed token=intake-token"}`,
			wants:  []string{"Claude", "upstream failed", "[已脱敏]"},
		},
		{
			name: "stream malformed line", format: "stream-json",
			output: "{\"type\":\"system\",\"session_id\":\"__ID__\"}\nnot-json\n",
			wants:  []string{"Claude", "stream-json", "第 2 行"},
		},
		{
			name: "stream missing result", format: "stream-json",
			output: `{"type":"system","subtype":"init","session_id":"__ID__"}`,
			wants:  []string{"Claude", "stream-json", "缺少 result"},
		},
		{
			name: "stream error result", format: "stream-json",
			output: "{\"type\":\"system\",\"session_id\":\"__ID__\"}\n" +
				`{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"__ID__","result":"upstream failed token=intake-token"}`,
			wants: []string{"Claude", "upstream failed", "[已脱敏]"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := issueTestWriteScript(t, "claude", claudeEntryFakeBody)
			f := newClaudeEntryFixture(t, []string{script, "-p", "--output-format", tc.format})
			out := filepath.Join(t.TempDir(), "out")
			if err := os.WriteFile(out, []byte(tc.output), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_OUT_FILE", out)
			t.Setenv("FAKE_REPLACE_ID", "1")
			if tc.exit != "" {
				t.Setenv("FAKE_EXIT", tc.exit)
			}
			code, _ := f.post(t, 1, "m-1", "失败场景输入")
			if code != 502 {
				t.Fatalf("status = %d, want 502 fail closed", code)
			}
			if n := recoveryArgvCount(t, f.log); n != 1 {
				t.Fatalf("CLI runs = %d, want exactly 1 (no automatic retry)", n)
			}
			calls := f.callRecords(t)
			if len(calls) != 1 || calls[0].Outcome != "error" {
				t.Fatalf("call records = %+v, want one error", calls)
			}
			cause := calls[0].Cause
			if strings.ContainsAny(cause, "\r\n") || len([]rune(cause)) > 420 {
				t.Fatalf("cause must be bounded single-line: %q", cause)
			}
			if strings.Contains(cause, "intake-token") {
				t.Fatalf("serialized secret leaked in cause: %q", cause)
			}
			for _, want := range tc.wants {
				if !strings.Contains(cause, want) {
					t.Fatalf("cause = %q, missing %q", cause, want)
				}
			}
			meta := f.meta(t)
			if !uuidPattern.MatchString(meta.SessionID) {
				t.Fatalf("failed round must keep its preassigned UUID, got %q", meta.SessionID)
			}
			if meta.LastSeenSeq != 0 || meta.Established {
				t.Fatalf("failed round must not advance cursor or confirm establishment: %+v", meta)
			}
		})
	}
}

// First-round failure (exit success with corrupt output, or any failure after
// Claude created the UUID file) must not loop `--session-id` to recreate an
// existing session: the next user round resumes explicitly, keeps the file,
// and the failed round's raw input/evidence stays preserved.
func TestClaudeEntry998FirstFailureExistingFileResumesNotRecreates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "claude", claudeEntryFakeBody)
	f := newClaudeEntryFixture(t, []string{script, "-p", "--output-format", "json"})
	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(bad, []byte(`{"type":"result","session_id":"__ID__"`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT_FILE", bad)
	t.Setenv("FAKE_REPLACE_ID", "1")
	// Simulate Claude rejecting a repeated creation of an existing UUID.
	t.Setenv("FAKE_REJECT_DUPLICATE", "1")

	code, _ := f.post(t, 1, "m-1", "第一轮原始输入")
	if code != 502 {
		t.Fatalf("corrupt first round status = %d, want 502", code)
	}
	calls := f.callRecords(t)
	if len(calls) != 1 || calls[0].Outcome != "error" || calls[0].Input == "" {
		t.Fatalf("failed first call must preserve its input evidence: %+v", calls)
	}
	meta := f.meta(t)
	id := meta.SessionID
	if !uuidPattern.MatchString(id) || meta.Established || meta.LastSeenSeq != 0 {
		t.Fatalf("failed first round meta = %+v", meta)
	}
	argv1 := logValue(t, f.log, "ARGV", 1)
	if claudeArgvFlag(argv1, "--session-id") != id || strings.Contains(argv1, "--resume") {
		t.Fatalf("round 1 argv = %q, want --session-id %s", argv1, id)
	}
	stateDir := logValue(t, f.log, "STATE", 1)
	stateFile := filepath.Join(stateDir, "projects", "private", id+".jsonl")
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("failed round's native file must be preserved: %v", err)
	}

	good := filepath.Join(t.TempDir(), "good")
	if err := os.WriteFile(good, []byte(`{"type":"result","subtype":"success","is_error":false,"session_id":"__ID__","result":"第二轮成功"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT_FILE", good)
	code, resp := f.post(t, 2, "m-2", "第二轮继续")
	if code != 200 || resp.Question != "第二轮成功" {
		t.Fatalf("next round: status=%d reply=%q", code, resp.Question)
	}
	argv2 := logValue(t, f.log, "ARGV", 2)
	if got := claudeArgvFlag(argv2, "--resume"); got != id || strings.Contains(argv2, "--session-id") {
		t.Fatalf("next round must resume existing UUID, not recreate it: %q", argv2)
	}
	if got := logValue(t, f.log, "STATE", 2); got != stateDir {
		t.Fatalf("state dir changed after failure: %q != %q", got, stateDir)
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("existing native file must stay intact: %v", err)
	}
	meta = f.meta(t)
	if meta.SessionID != id || !meta.Established || meta.LastSeenSeq != 2 || meta.Generation != 0 {
		t.Fatalf("recovered meta = %+v", meta)
	}
}

// An existing conversation whose UUID was recorded from Claude's JSON output
// before this fix still resumes explicitly, keeping its generation/state.
func TestClaudeEntry998LegacyJSONCapturedUUIDResumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-claude-legacy", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.mu.Lock()
	fake.scopeSessions["callback-scope"] = scope
	fake.mu.Unlock()
	dataDir := t.TempDir()
	base := filepath.Join(dataDir, "native-sessions")
	key := sessionScopeKey(dialog.Request{IntakeScope: &scope})
	root := filepath.Join(base, sessionKey(key))
	stateDir := filepath.Join(root, nativeSessionDirPrefix+intakeNativeClaude)
	id := "11111111-1111-4111-8111-111111111111"
	sessDir := filepath.Join(stateDir, "projects", "private")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(sessDir, id+".jsonl")
	if err := os.WriteFile(stateFile, []byte(`{"type":"user","sessionId":"`+id+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Older meta recorded the UUID from JSON stdout, with a completed round
	// cursor but no Established flag (old code only persisted that for Pi).
	legacy := sessionMeta{CLI: intakeNativeClaude, SessionID: id, LastSeenSeq: 1, Generation: 0}
	raw, _ := json.Marshal(legacy)
	if err := os.WriteFile(filepath.Join(root, sessionMetaName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "fake.log")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	out := filepath.Join(t.TempDir(), "out")
	if err := os.WriteFile(out, []byte(`{"type":"result","subtype":"success","is_error":false,"session_id":"`+id+`","result":"旧会话续聊成功"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LOG", log)
	t.Setenv("PROMPT_DUMP", prompt)
	t.Setenv("FAKE_OUT_FILE", out)
	t.Setenv("FAKE_REPLACE_ID", "")
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	script := issueTestWriteScript(t, "claude", claudeEntryFakeBody)
	h := Handler(Config{Server: srvURL, DataDir: dataDir, Model: []string{script, "-p", "--output-format", "json"}, ModelTimeout: 20}, "intake-token")
	f := claudeEntryFixture{h: h, fake: fake, srvURL: srvURL, scope: scope, data: dataDir, log: log, prompt: prompt, token: "intake-token"}
	code, resp := f.post(t, 2, "m-2", "继续旧会话")
	if code != 200 || resp.Question != "旧会话续聊成功" {
		t.Fatalf("legacy resume: status=%d reply=%q", code, resp.Question)
	}
	argv1 := logValue(t, log, "ARGV", 1)
	if got := claudeArgvFlag(argv1, "--resume"); got != id || strings.Contains(argv1, "--session-id") {
		t.Fatalf("legacy UUID must resume explicitly, argv = %q", argv1)
	}
	meta := f.meta(t)
	if meta.SessionID != id || meta.Generation != 0 || meta.LastSeenSeq != 2 {
		t.Fatalf("legacy meta after resume = %+v", meta)
	}
	gotBytes, err := os.ReadFile(stateFile)
	if err != nil || !strings.Contains(string(gotBytes), id) {
		t.Fatalf("legacy native file must stay in place: err=%v", err)
	}
}

// The isolated work-intent verification never rides the conversation's
// Claude session, even when JSON output parsing is active; its result text
// is still unwrapped and its state directory is separate.
func TestClaudeEntry998IsolatedIntentDoesNotRideSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "iso.log")
	stateLog := filepath.Join(t.TempDir(), "iso-state")
	out := filepath.Join(t.TempDir(), "iso-out")
	if err := os.WriteFile(out, []byte(`{"type":"result","subtype":"success","is_error":false,"session_id":"not-the-conversation","result":"独立核验文本"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := issueTestWriteScript(t, "claude", `cat >/dev/null
echo "ARGV $*" >> "`+log+`"
printf '%s' "$CLAUDE_CONFIG_DIR" > "`+stateLog+`"
cat "`+out+`"
`)
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	mgr := newNativeSessionManager(t.TempDir())
	conv, err := mgr.Conversation("conv-isolated", intakeNativeClaude)
	if err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(conv.StateDir(), "projects", "private")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	conv.mu.Lock()
	conv.sessionID = "22222222-2222-4222-8222-222222222222"
	conv.mu.Unlock()
	if err := os.WriteFile(filepath.Join(sessDir, conv.SessionID()+".jsonl"), []byte(`{"type":"user","sessionId":"`+conv.SessionID()+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conv.confirmEstablished(); err != nil {
		t.Fatal(err)
	}
	m := &modelRunner{argv: []string{script, "-p", "--output-format", "json"}, timeout: 10 * time.Second, sessionManager: mgr, session: conv}
	reply, err := m.invoke(context.Background(), "work_intent", "独立核验提示", modeltools.Handler{})
	if err != nil || reply != "独立核验文本" {
		t.Fatalf("isolated invoke reply=%q err=%v", reply, err)
	}
	rawArgv, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	argv := string(rawArgv)
	if strings.Contains(argv, "--resume") || strings.Contains(argv, "--session-id") {
		t.Fatalf("isolated intent rode the conversation session: %q", argv)
	}
	isoState, err := os.ReadFile(stateLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(isoState) == conv.StateDir() || string(isoState) == "" {
		t.Fatalf("isolated intent shared durable state dir: %q vs %q", isoState, conv.StateDir())
	}
}

// Direct model-run diagnostics for structured Claude failures stay bounded,
// redacted and truthful (malformed output vs CLI error result), including
// when the CLI exits nonzero with the error only in its JSON stdout.
func TestClaudeEntry998StructuredFailureReturnedDiagnostic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	cases := []struct {
		name, output, exit string
		wants              []string
	}{
		{
			name:   "malformed json",
			output: `{"type":"result","session_id":"s1"`,
			wants:  []string{"Claude", "JSON", "无法解析"},
		},
		{
			name: "error result exit nonzero", exit: "1",
			output: `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"s1","result":"upstream failed token=secret-token"}`,
			wants:  []string{"Claude", "upstream failed", "[已脱敏]"},
		},
		{
			name: "stream error result",
			output: `{"type":"system","session_id":"s1"}` + "\n" +
				`{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"s1","result":"upstream failed token=secret-token"}`,
			wants: []string{"Claude", "upstream failed", "[已脱敏]"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			format := "json"
			if strings.Contains(tc.name, "stream") {
				format = "stream-json"
			}
			script := issueTestWriteScript(t, "claude", `cat >/dev/null
printf '%s' "$FAKE_OUT"
exit "${FAKE_EXIT:-0}"
`)
			t.Setenv("FAKE_OUT", tc.output)
			t.Setenv("FAKE_EXIT", tc.exit)
			m := &modelRunner{argv: []string{script, "-p", "--output-format", format}, timeout: 10 * time.Second, secrets: []string{"secret-token"}}
			_, err := m.run(context.Background(), "prompt")
			if err == nil {
				t.Fatal("expected an error")
			}
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\n") || len([]rune(msg)) > 420 {
				t.Fatalf("diagnostic must be bounded single-line: %q", msg)
			}
			if strings.Contains(msg, "secret-token") {
				t.Fatalf("secret leaked in diagnostic: %q", msg)
			}
			for _, want := range tc.wants {
				if !strings.Contains(msg, want) {
					t.Fatalf("diagnostic %q missing %q", msg, want)
				}
			}
		})
	}
}

// An established structured Claude session whose resume process exits
// nonzero with empty stdout and a corruption diagnostic only on stderr must
// not let the empty-output parse error swallow the stderr cause. The round
// reports the bounded redacted stderr diagnostic, records a pending rebuild,
// does not replay automatically, and the next user round rebuilds from
// archived history with a fresh generation and session id.
func TestClaudeEntry998EmptyStructuredStdoutCorruptStderrRebuilds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	const body = `cat >/dev/null
echo "ARGV $*" >> "$FAKE_LOG"
echo "STATE $CLAUDE_CONFIG_DIR" >> "$FAKE_LOG"
mode=""; id=""; prev=""
for a in "$@"; do
  case "$prev" in
    --session-id) id="$a"; mode="start" ;;
    --resume) id="$a"; mode="resume" ;;
  esac
  prev="$a"
done
proj="$CLAUDE_CONFIG_DIR/projects/private"
mkdir -p "$proj"
if [ "$mode" = "resume" ] && [ -f "$FAKE_CORRUPT_MARK" ]; then
  printf 'not-json corrupt session\n' > "$proj/$id.jsonl"
  printf '%s' "$FAKE_ERR" >&2
  exit 1
fi
printf '{"type":"user","sessionId":"%s"}\n' "$id" >> "$proj/$id.jsonl"
if [ "$FAKE_FORMAT" = "stream-json" ]; then
  printf '{"type":"system","session_id":"%s"}\n' "$id"
  printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","result":"ok-%s"}\n' "$id" "$mode"
else
  printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","result":"ok-%s"}' "$id" "$mode"
fi
exit 0
`
	for _, format := range []string{"json", "stream-json"} {
		t.Run(format, func(t *testing.T) {
			script := issueTestWriteScript(t, "claude", body)
			f := newClaudeEntryFixture(t, []string{script, "-p", "--output-format", format})
			mark := filepath.Join(t.TempDir(), "corrupt")
			t.Setenv("FAKE_CORRUPT_MARK", mark)
			t.Setenv("FAKE_FORMAT", format)
			t.Setenv("FAKE_ERR", "Error: failed to parse session file: corrupt record token=intake-token "+strings.Repeat("x", 500))

			code, resp := f.post(t, 1, "m-1", "第一轮建立会话")
			if code != 200 || resp.Question != "ok-start" {
				t.Fatalf("round 1: status=%d reply=%q", code, resp.Question)
			}
			meta := f.meta(t)
			firstID := meta.SessionID
			if !uuidPattern.MatchString(firstID) || !meta.Established || meta.Generation != 0 {
				t.Fatalf("round 1 meta = %+v", meta)
			}
			stateDir1 := logValue(t, f.log, "STATE", 1)
			if err := os.WriteFile(mark, []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}

			code, _ = f.post(t, 2, "m-2", "第二轮遇到损坏")
			if code != 502 {
				t.Fatalf("corrupt resume status = %d, want 502", code)
			}
			if n := recoveryArgvCount(t, f.log); n != 2 {
				t.Fatalf("CLI runs after failed resume = %d, want 2 (no automatic replay)", n)
			}
			calls := f.callRecords(t)
			if len(calls) != 2 {
				t.Fatalf("call records = %d, want 2", len(calls))
			}
			cause := calls[1].Cause
			if strings.ContainsAny(cause, "\r\n") || len([]rune(cause)) > 420 {
				t.Fatalf("diagnostic must be bounded single-line: %q", cause)
			}
			if strings.Contains(cause, "intake-token") {
				t.Fatalf("secret leaked in cause: %q", cause)
			}
			for _, want := range []string{"failed to parse session file", "corrupt", "[已脱敏]"} {
				if !strings.Contains(cause, want) {
					t.Fatalf("cause = %q, missing stderr diagnostic %q", cause, want)
				}
			}
			if !strings.Contains(calls[1].Input, "第二轮遇到损坏") {
				t.Fatalf("failed round input not preserved: %q", calls[1].Input)
			}
			meta = f.meta(t)
			if meta.SessionID != firstID || meta.Generation != 0 || meta.LastSeenSeq != 1 {
				t.Fatalf("failed resume must keep identity/cursor: %+v", meta)
			}
			if meta.PendingRebuild == "" {
				t.Fatalf("corrupt stderr must record a pending rebuild: %+v", meta)
			}

			code, resp = f.post(t, 3, "m-3", "第三轮重建继续")
			if code != 200 || resp.Question != "ok-start" {
				t.Fatalf("rebuild round: status=%d reply=%q", code, resp.Question)
			}
			argv3 := logValue(t, f.log, "ARGV", 3)
			newID := claudeArgvFlag(argv3, "--session-id")
			if !uuidPattern.MatchString(newID) || newID == firstID || strings.Contains(argv3, "--resume") {
				t.Fatalf("rebuild argv = %q, want fresh --session-id, old %s", argv3, firstID)
			}
			if got := logValue(t, f.log, "STATE", 3); got == stateDir1 {
				t.Fatalf("rebuild reused old state dir %q", got)
			}
			meta = f.meta(t)
			if meta.SessionID != newID || meta.Generation != 1 || meta.PendingRebuild != "" || meta.LastSeenSeq != 3 {
				t.Fatalf("recovered meta = %+v", meta)
			}
		})
	}
}
