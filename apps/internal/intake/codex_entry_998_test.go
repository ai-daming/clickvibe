package intake

// Handler-level regressions for Codex Intake entry (#998): the documented
// plain `codex exec ...` argv is normalized to emit the JSONL stream needed
// for explicit session identity while the user reply exposes only assistant
// text and raw stdout stays in call evidence; an explicitly configured
// `--json` is preserved without duplication; malformed/error output and
// identity divergence fail closed without advancing state or replaying; and
// isolated intent qualification never rides the conversation session.
//
// These tests drive the real HTTP handler with a scripted Codex CLI, never a
// live model.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const codexEntryFakeBody = `cat > "$PROMPT_DUMP"
echo "ARGV $*" >> "$FAKE_LOG"
echo "STATE $CODEX_HOME" >> "$FAKE_LOG"
echo "CWD $(pwd)" >> "$FAKE_LOG"
mode=""; id=""; prev=""
for a in "$@"; do
  if [ "$prev" = "resume" ]; then id="$a"; mode="resume"; fi
  prev="$a"
done
mkdir -p "$CODEX_HOME/sessions"
if [ "$mode" = "resume" ]; then
  if [ ! -f "$CODEX_HOME/sessions/rollout-1-$id.jsonl" ]; then
    echo "ERROR: No session found for thread id $id" >&2
    exit 1
  fi
else
  id="$FAKE_THREAD"
fi
printf '{"type":"session_meta","payload":{"id":"%s"}}\n' "$id" >> "$CODEX_HOME/sessions/rollout-1-$id.jsonl"
if [ -n "$FAKE_OUT_FILE" ]; then
  if [ -n "$FAKE_REPLACE_ID" ]; then
    sed "s/__ID__/$id/g" "$FAKE_OUT_FILE"
  else
    cat "$FAKE_OUT_FILE"
  fi
else
  n=$(grep -c '^ARGV ' "$FAKE_LOG")
  printf '{"type":"thread.started","thread_id":"%s"}\n' "$id"
  printf '{"type":"item.completed","item":{"id":"item_%s","type":"agent_message","text":"助手回复 %s 第 %s 轮"}}\n' "$n" "$id" "$n"
  echo '{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":2}}'
fi
if [ -n "$FAKE_STDERR" ]; then
  printf '%s\n' "$FAKE_STDERR" >&2
fi
exit "${FAKE_EXIT:-0}"
`

type codexEntryFixture struct {
	h      http.Handler
	fake   *fakeArchiveServer
	srvURL string
	scope  protocol.IntakeScope
	data   string
	log    string
	prompt string
	token  string
}

func newCodexEntryFixture(t *testing.T, model []string) *codexEntryFixture {
	t.Helper()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-codex-" + t.Name(), User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.mu.Lock()
	fake.scopeSessions["callback-scope"] = scope
	fake.mu.Unlock()
	dataDir := t.TempDir()
	log := filepath.Join(t.TempDir(), "fake.log")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("PROMPT_DUMP", prompt)
	t.Setenv("FAKE_THREAD", "T-CODEX-1")
	t.Setenv("FAKE_OUT_FILE", "")
	t.Setenv("FAKE_REPLACE_ID", "")
	t.Setenv("FAKE_STDERR", "")
	t.Setenv("FAKE_EXIT", "")
	// Isolate any ambient host Codex config for the per-call private state.
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CODEX_HOME", "")
	h := Handler(Config{Server: srvURL, DataDir: dataDir, Model: model, ModelTimeout: 20}, "intake-token")
	return &codexEntryFixture{h: h, fake: fake, srvURL: srvURL, scope: scope, data: dataDir, log: log, prompt: prompt, token: "intake-token"}
}

func (f *codexEntryFixture) post(t *testing.T, seq int64, id, text string) (int, dialog.Response) {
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

func (f *codexEntryFixture) callRecords(t *testing.T) []*protocol.IntakeCall {
	t.Helper()
	rows, _, _ := f.fake.snapshot()
	var out []*protocol.IntakeCall
	for _, row := range rows {
		if row.Kind == protocol.IntakeKindCall && row.Call != nil && row.Call.CLI == "codex" {
			out = append(out, row.Call)
		}
	}
	return out
}

func (f *codexEntryFixture) meta(t *testing.T) sessionMeta {
	t.Helper()
	return metaOnDisk(t, filepath.Join(f.data, "native-sessions"), sessionScopeKey(dialog.Request{IntakeScope: &f.scope}))
}

func codexArgvTokens(argvLine string) []string {
	return strings.Fields(argvLine)
}

func codexArgvHasFlag(argvLine, flag string) bool {
	for _, tok := range codexArgvTokens(argvLine) {
		if tok == flag {
			return true
		}
	}
	return false
}

func codexArgvFlagCount(argvLine, flag string) int {
	n := 0
	for _, tok := range codexArgvTokens(argvLine) {
		if tok == flag {
			n++
		}
	}
	return n
}

// codexResumeID returns the id following `resume` before the trailing `-`.
func codexResumeID(t *testing.T, argvLine string) (string, bool) {
	t.Helper()
	toks := codexArgvTokens(argvLine)
	for i := 0; i+2 < len(toks); i++ {
		if toks[i] == "resume" && toks[i+2] == "-" {
			return toks[i+1], true
		}
	}
	return "", false
}

// codexMCPURL extracts the per-round ClickVibe URL from the Codex `-c`
// argument.
func codexMCPURL(argvLine string) string {
	const marker = "mcp_servers.clickvibe.url="
	for _, tok := range codexArgvTokens(argvLine) {
		if strings.HasPrefix(tok, marker) {
			return strings.Trim(tok[len(marker):], "\"")
		}
	}
	return ""
}

// The documented apps/examples/intake.json Codex argv omits --json. Intake
// must normalize the launch argv so explicit session identity works, show
// only assistant text to the user, keep exact raw JSONL in call evidence,
// and resume the recorded thread id on round 2 without replaying round 1's
// prompt or value.
func TestCodexEntry998PlainDocumentedArgvNormalizesAndResumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "codex", codexEntryFakeBody)
	f := newCodexEntryFixture(t, []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"})

	code, resp := f.post(t, 1, "m-1", "第一轮问题 CODEX_WEB_ROUND_ONE")
	if code != 200 {
		t.Fatalf("round 1 status = %d, want 200", code)
	}
	const wantReply1 = "助手回复 T-CODEX-1 第 1 轮"
	if resp.Question != wantReply1 {
		t.Fatalf("round 1 reply = %q, want plain assistant text %q", resp.Question, wantReply1)
	}
	for _, leaked := range []string{"thread.started", "agent_message", "turn.completed", "session_meta"} {
		if strings.Contains(resp.Question, leaked) {
			t.Fatalf("round 1 reply leaked raw event stream (%s): %q", leaked, resp.Question)
		}
	}
	argv1 := logValue(t, f.log, "ARGV", 1)
	if got := codexArgvFlagCount(argv1, "--json"); got != 1 {
		t.Fatalf("round 1 argv = %q, want exactly one normalized --json", argv1)
	}
	if !strings.Contains(argv1, "exec --json --skip-git-repo-check --sandbox read-only -") {
		t.Fatalf("round 1 normalized argv = %q, want documented flags then trailing -", argv1)
	}
	if _, ok := codexResumeID(t, argv1); ok || codexArgvHasFlag(argv1, "resume") {
		t.Fatalf("round 1 must start plain, argv = %q", argv1)
	}
	meta := f.meta(t)
	if meta.SessionID != "T-CODEX-1" || meta.LastSeenSeq != 1 || meta.CLI != "codex" {
		t.Fatalf("round 1 meta = %+v, want recorded thread id and cursor 1", meta)
	}
	calls := f.callRecords(t)
	if len(calls) != 1 || calls[0].Outcome != "ok" || calls[0].NativeSession != "T-CODEX-1" || len(calls[0].Native) == 0 {
		t.Fatalf("round 1 call evidence = %+v", calls)
	}
	wantRaw1 := `{"type":"thread.started","thread_id":"T-CODEX-1"}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"` + wantReply1 + `"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":2}}` + "\n"
	if calls[0].Output != wantRaw1 {
		t.Fatalf("round 1 raw stdout not preserved exactly:\n got=%q\nwant=%q", calls[0].Output, wantRaw1)
	}
	state1, cwd1 := logValue(t, f.log, "STATE", 1), logValue(t, f.log, "CWD", 1)
	mcp1 := codexMCPURL(argv1)
	if mcp1 == "" {
		t.Fatalf("round 1 argv missing per-round MCP endpoint: %q", argv1)
	}

	// Round 2: explicit resume, no previous prompt/value replay, fresh MCP
	// endpoint, raw stdout preserved again.
	prompt2 := filepath.Join(t.TempDir(), "prompt2.txt")
	t.Setenv("PROMPT_DUMP", prompt2)
	code, resp = f.post(t, 2, "m-2", "第二轮问题 CODEX_WEB_ROUND_TWO")
	if code != 200 {
		t.Fatalf("round 2 status = %d, want 200", code)
	}
	const wantReply2 = "助手回复 T-CODEX-1 第 2 轮"
	if resp.Question != wantReply2 {
		t.Fatalf("round 2 reply = %q, want %q", resp.Question, wantReply2)
	}
	argv2 := logValue(t, f.log, "ARGV", 2)
	if got := codexArgvFlagCount(argv2, "--json"); got != 1 {
		t.Fatalf("round 2 argv = %q, want exactly one --json", argv2)
	}
	if id, ok := codexResumeID(t, argv2); !ok || id != "T-CODEX-1" {
		t.Fatalf("round 2 explicit resume = %q (present=%t), want T-CODEX-1; argv = %q", id, ok, argv2)
	}
	if !strings.Contains(argv2, "resume T-CODEX-1 -") {
		t.Fatalf("round 2 argv must put resume before trailing stdin placeholder: %q", argv2)
	}
	if got := logValue(t, f.log, "STATE", 2); got != state1 {
		t.Fatalf("state dir changed across rounds: %q != %q", got, state1)
	}
	if got := logValue(t, f.log, "CWD", 2); got != cwd1 {
		t.Fatalf("cwd changed across rounds: %q != %q", got, cwd1)
	}
	mcp2 := codexMCPURL(argv2)
	if mcp2 == "" || mcp2 == mcp1 {
		t.Fatalf("round 2 must inject a fresh MCP endpoint: %q then %q", mcp1, mcp2)
	}
	rawPrompt2, err := os.ReadFile(prompt2)
	if err != nil {
		t.Fatal(err)
	}
	p2 := string(rawPrompt2)
	if !strings.Contains(p2, "第二轮问题 CODEX_WEB_ROUND_TWO") {
		t.Fatalf("round 2 prompt missing current trigger: %s", p2)
	}
	if strings.Contains(p2, "第一轮问题 CODEX_WEB_ROUND_ONE") || strings.Contains(p2, "助手回复 T-CODEX-1 第 1 轮") {
		t.Fatalf("resumed round must not replay prior prompt/reply: %s", p2)
	}
	calls = f.callRecords(t)
	if len(calls) != 2 || calls[1].Outcome != "ok" || calls[1].NativeSession != "T-CODEX-1" {
		t.Fatalf("round 2 call evidence = %+v", calls)
	}
	wantRaw2 := `{"type":"thread.started","thread_id":"T-CODEX-1"}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"` + wantReply2 + `"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":2}}` + "\n"
	if calls[1].Output != wantRaw2 {
		t.Fatalf("round 2 raw stdout not preserved exactly:\n got=%q\nwant=%q", calls[1].Output, wantRaw2)
	}
	meta = f.meta(t)
	if meta.SessionID != "T-CODEX-1" || meta.LastSeenSeq != 2 {
		t.Fatalf("round 2 meta = %+v, want same id and cursor 2", meta)
	}
}

// An explicitly configured `--json` stays byte-for-byte in place (never
// duplicated) and gets the same assistant-only reply and explicit resume.
func TestCodexEntry998ExplicitJSONPreservedNotDuplicated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "codex", codexEntryFakeBody)
	f := newCodexEntryFixture(t, []string{script, "exec", "--skip-git-repo-check", "--json", "--sandbox", "read-only", "-"})

	code, resp := f.post(t, 1, "m-1", "显式 JSON 第一轮")
	if code != 200 || resp.Question != "助手回复 T-CODEX-1 第 1 轮" {
		t.Fatalf("round 1: status=%d reply=%q", code, resp.Question)
	}
	argv1 := logValue(t, f.log, "ARGV", 1)
	if got := codexArgvFlagCount(argv1, "--json"); got != 1 {
		t.Fatalf("explicit --json duplicated: %q", argv1)
	}
	if !strings.Contains(argv1, "exec --skip-git-repo-check --json --sandbox read-only -") {
		t.Fatalf("explicit JSON argv order changed: %q", argv1)
	}
	code, resp = f.post(t, 2, "m-2", "显式 JSON 第二轮")
	if code != 200 || resp.Question != "助手回复 T-CODEX-1 第 2 轮" {
		t.Fatalf("round 2: status=%d reply=%q", code, resp.Question)
	}
	argv2 := logValue(t, f.log, "ARGV", 2)
	if got := codexArgvFlagCount(argv2, "--json"); got != 1 {
		t.Fatalf("round 2 explicit --json duplicated: %q", argv2)
	}
	if id, ok := codexResumeID(t, argv2); !ok || id != "T-CODEX-1" {
		t.Fatalf("round 2 explicit resume = %q (present=%t), argv=%q", id, ok, argv2)
	}
}

// Malformed/error output and first-round missing identity fail closed with
// bounded redacted diagnostics, keep exact raw output in call evidence, do
// not advance the seen cursor, and never automatically rerun the CLI.
func TestCodexEntry998OutputFailuresFailClosedNoReplay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	cases := []struct {
		name       string
		output     string
		stderr     string
		exit       string
		wantID     string // expected meta session id after failure
		wantSeen   int64
		wantsCause []string
	}{
		{
			name:       "malformed plain text",
			output:     "普通纯文本回复不是 JSONL\n",
			wantID:     "",
			wantSeen:   0,
			wantsCause: []string{"Codex 输出无效", "JSON"},
		},
		{
			name:       "missing terminal event",
			output:     `{"type":"thread.started","thread_id":"T-CODEX-1"}` + "\n",
			wantID:     "",
			wantSeen:   0,
			wantsCause: []string{"Codex 输出无效", "turn.completed"},
		},
		{
			name:       "first round valid terminal missing thread id",
			output:     `{"type":"item.completed","item":{"type":"agent_message","text":"没有会话标识"}}` + "\n" + `{"type":"turn.completed"}` + "\n",
			wantID:     "",
			wantSeen:   0,
			wantsCause: []string{"Codex 输出无效", "thread.started"},
		},
		{
			name:       "error event with secret",
			output:     `{"type":"thread.started","thread_id":"T-CODEX-1"}` + "\n" + `{"type":"turn.failed","error":{"message":"upstream failed token=intake-token"}}` + "\n",
			wantID:     "",
			wantSeen:   0,
			wantsCause: []string{"Codex 返回错误结果", "upstream failed", "[已脱敏]"},
		},
		{
			name:       "empty stdout nonzero with stderr cause",
			output:     "",
			stderr:     "model request failed: upstream 500 token=intake-token",
			exit:       "1",
			wantID:     "",
			wantSeen:   0,
			wantsCause: []string{"upstream 500", "[已脱敏]"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := issueTestWriteScript(t, "codex", codexEntryFakeBody)
			f := newCodexEntryFixture(t, []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"})
			out := filepath.Join(t.TempDir(), "out")
			if err := os.WriteFile(out, []byte(tc.output), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_OUT_FILE", out)
			t.Setenv("FAKE_STDERR", tc.stderr)
			t.Setenv("FAKE_EXIT", tc.exit)
			code, _ := f.post(t, 1, "m-1", "失败场景输入")
			if code != 502 {
				t.Fatalf("status = %d, want 502 fail closed", code)
			}
			if n := recoveryArgvCount(t, f.log); n != 1 {
				t.Fatalf("CLI runs = %d, want exactly 1 (no automatic retry/replay)", n)
			}
			calls := f.callRecords(t)
			if len(calls) != 1 || calls[0].Outcome != "error" || calls[0].Input == "" {
				t.Fatalf("call evidence = %+v, want one error with input preserved", calls)
			}
			if calls[0].Output != tc.output {
				t.Fatalf("raw stdout not preserved exactly:\n got=%q\nwant=%q", calls[0].Output, tc.output)
			}
			cause := calls[0].Cause
			if strings.ContainsAny(cause, "\r\n") || len([]rune(cause)) > 420 {
				t.Fatalf("cause must be bounded single-line: %q", cause)
			}
			if strings.Contains(cause, "intake-token") {
				t.Fatalf("secret leaked in cause: %q", cause)
			}
			for _, want := range tc.wantsCause {
				if !strings.Contains(cause, want) {
					t.Fatalf("cause = %q, missing %q", cause, want)
				}
			}
			meta := f.meta(t)
			if meta.SessionID != tc.wantID || meta.LastSeenSeq != tc.wantSeen {
				t.Fatalf("failed round meta = %+v, want id=%q seen=%d", meta, tc.wantID, tc.wantSeen)
			}
		})
	}
}

// A resumed round whose structured stream reports another thread id fails
// closed and preserves the recorded identity and cursor; the next round
// resumes the original id. A resumed CLI error with stderr keeps both the
// original session and the stderr cause.
func TestCodexEntry998ResumeIdentityAndFailurePreserveSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "codex", codexEntryFakeBody)
	f := newCodexEntryFixture(t, []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"})
	code, _ := f.post(t, 1, "m-1", "第一轮输入")
	if code != 200 {
		t.Fatalf("round 1 status = %d, want 200", code)
	}
	state1 := logValue(t, f.log, "STATE", 1)
	if meta := f.meta(t); meta.SessionID != "T-CODEX-1" || meta.LastSeenSeq != 1 {
		t.Fatalf("round 1 meta = %+v", meta)
	}

	// Round 2 reports another thread id in a clean stream.
	wrong := filepath.Join(t.TempDir(), "wrong-id")
	const wrongID = "T-OTHER-THREAD-ID-LONG"
	wrongRaw := `{"type":"thread.started","thread_id":"` + wrongID + `"}` + "\n" +
		`{"type":"item.completed","item":{"type":"agent_message","text":"错误线程回复"}}` + "\n" +
		`{"type":"turn.completed"}` + "\n"
	if err := os.WriteFile(wrong, []byte(wrongRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT_FILE", wrong)
	code, _ = f.post(t, 2, "m-2", "第二轮输入")
	if code != 502 {
		t.Fatalf("mismatched thread round status = %d, want 502", code)
	}
	if n := recoveryArgvCount(t, f.log); n != 2 {
		t.Fatalf("CLI runs = %d, want 2 (no automatic retry)", n)
	}
	argv2 := logValue(t, f.log, "ARGV", 2)
	if id, ok := codexResumeID(t, argv2); !ok || id != "T-CODEX-1" {
		t.Fatalf("round 2 must explicitly resume T-CODEX-1, argv=%q", argv2)
	}
	meta := f.meta(t)
	if meta.SessionID != "T-CODEX-1" || meta.LastSeenSeq != 1 || meta.Generation != 0 {
		t.Fatalf("mismatch round changed durable identity/cursor: %+v", meta)
	}
	calls := f.callRecords(t)
	if len(calls) != 2 || calls[1].Outcome != "error" || calls[1].Output != wrongRaw {
		t.Fatalf("mismatch call evidence = %+v", calls)
	}
	cause := calls[1].Cause
	if !strings.Contains(cause, "Codex") || !strings.Contains(cause, "不同的会话标识") {
		t.Fatalf("mismatch cause = %q, want identity mismatch diagnostic", cause)
	}
	if strings.ContainsAny(cause, "\r\n") || len([]rune(cause)) > 420 {
		t.Fatalf("mismatch cause must be bounded single-line: %q", cause)
	}
	if strings.Contains(cause, wrongID) {
		t.Fatalf("mismatch cause must use bounded short id, got %q", cause)
	}

	// Round 3 with only stderr on empty stdout: original id/state/cursor stay.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT_FILE", empty)
	t.Setenv("FAKE_STDERR", "model request failed: upstream 500 token=intake-token")
	t.Setenv("FAKE_EXIT", "1")
	code, _ = f.post(t, 3, "m-3", "第三轮输入")
	if code != 502 {
		t.Fatalf("stderr failure round status = %d, want 502", code)
	}
	if n := recoveryArgvCount(t, f.log); n != 3 {
		t.Fatalf("CLI runs = %d, want 3 (no automatic retry)", n)
	}
	if got := logValue(t, f.log, "STATE", 3); got != state1 {
		t.Fatalf("stderr failure changed state dir: %q != %q", got, state1)
	}
	meta = f.meta(t)
	if meta.SessionID != "T-CODEX-1" || meta.LastSeenSeq != 1 || meta.Generation != 0 {
		t.Fatalf("stderr failure changed durable identity/cursor: %+v", meta)
	}
	calls = f.callRecords(t)
	if len(calls) != 3 || calls[2].Outcome != "error" {
		t.Fatalf("stderr failure call evidence = %+v", calls)
	}
	failCause := calls[2].Cause
	if !strings.Contains(failCause, "upstream 500") || !strings.Contains(failCause, "[已脱敏]") || strings.Contains(failCause, "intake-token") {
		t.Fatalf("stderr cause not preserved/redacted: %q", failCause)
	}
	if strings.ContainsAny(failCause, "\r\n") || len([]rune(failCause)) > 420 {
		t.Fatalf("stderr cause must be bounded single-line: %q", failCause)
	}

	// Round 4 succeeds again and resumes the original id, advancing from the
	// preserved cursor rather than replaying from a new session.
	t.Setenv("FAKE_OUT_FILE", "")
	t.Setenv("FAKE_STDERR", "")
	t.Setenv("FAKE_EXIT", "")
	code, resp := f.post(t, 4, "m-4", "第四轮输入")
	if code != 200 || resp.Question != "助手回复 T-CODEX-1 第 4 轮" {
		t.Fatalf("recovered round: status=%d reply=%q", code, resp.Question)
	}
	argv4 := logValue(t, f.log, "ARGV", 4)
	if id, ok := codexResumeID(t, argv4); !ok || id != "T-CODEX-1" {
		t.Fatalf("recovered round must resume original id, argv=%q", argv4)
	}
	meta = f.meta(t)
	if meta.SessionID != "T-CODEX-1" || meta.LastSeenSeq != 4 || meta.Generation != 0 {
		t.Fatalf("recovered meta = %+v, want original id and cursor 4", meta)
	}
}

// Isolated work-intent qualification uses the normalized --json contract for
// its own reply, but never rides the conversation session or its durable
// state directory.
func TestCodexEntry998IsolatedIntentDoesNotRideSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	log := filepath.Join(t.TempDir(), "iso.log")
	stateLog := filepath.Join(t.TempDir(), "iso-state")
	script := issueTestWriteScript(t, "codex", `cat >/dev/null
echo "ARGV $*" >> "`+log+`"
printf '%s' "$CODEX_HOME" > "`+stateLog+`"
echo '{"type":"thread.started","thread_id":"T-ISOLATED"}'
echo '{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"独立核验文本"}}'
echo '{"type":"turn.completed"}'
`)
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CODEX_HOME", "")
	mgr := newNativeSessionManager(t.TempDir())
	conv, err := mgr.Conversation("conv-isolated", intakeNativeCodex)
	if err != nil {
		t.Fatal(err)
	}
	conv.mu.Lock()
	conv.sessionID = "T-CONVERSATION"
	conv.mu.Unlock()
	sessDir := filepath.Join(conv.StateDir(), "sessions")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "rollout-1-T-CONVERSATION.jsonl"), []byte(`{"type":"session_meta"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conv.confirmEstablished(); err != nil {
		t.Fatal(err)
	}
	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second, sessionManager: mgr, session: conv}
	reply, err := m.invoke(context.Background(), "work_intent", "独立核验提示", modeltools.Handler{})
	if err != nil || reply != "独立核验文本" {
		t.Fatalf("isolated invoke reply=%q err=%v", reply, err)
	}
	rawArgv, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.TrimSpace(string(rawArgv))
	if got := codexArgvFlagCount(argv, "--json"); got != 1 {
		t.Fatalf("isolated codex argv = %q, want normalized --json once", argv)
	}
	if strings.Contains(argv, "resume") || strings.Contains(argv, "T-CONVERSATION") {
		t.Fatalf("isolated intent rode the conversation session: %q", argv)
	}
	isoState, err := os.ReadFile(stateLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(isoState) == "" || string(isoState) == conv.StateDir() {
		t.Fatalf("isolated intent shared durable state dir: %q vs %q", isoState, conv.StateDir())
	}
	if got := conv.SessionID(); got != "T-CONVERSATION" {
		t.Fatalf("isolated intent changed conversation identity: %q", got)
	}
}

// A final call-output persistence failure must not publish the round's new
// Codex thread id (memory or durable meta), and the parsed raw stream stays
// in the call evidence captured for the round.
func TestCodexEntry998CallPersistFailureKeepsInitialIdentityUnpublished(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("filesystem failure fixture requires non-root POSIX modes")
	}
	script := issueTestWriteScript(t, "codex", `cat >/dev/null
mkdir -p "$CODEX_HOME/sessions"
echo '{"type":"session_meta","payload":{"id":"T-PERSIST"}}' > "$CODEX_HOME/sessions/rollout-1-T-PERSIST.jsonl"
rm -f "$FAKE_CALL_DIR/record.json"
mkdir -p "$FAKE_CALL_DIR/record.json"
mkdir -p "$FAKE_PENDING_DIR"
echo '{"type":"thread.started","thread_id":"T-PERSIST"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"persisted reply"}}'
echo '{"type":"turn.completed"}'
`)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-persist", intakeNativeCodex)
	if err != nil {
		t.Fatal(err)
	}
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-persist", User: "u", Project: "demo"}
	q := dialog.Request{Scope: "scope-persist", Project: "demo", NextVersion: 1, IntakeScope: &scope,
		Messages: []dialog.Message{{ID: "m-1", Seq: 1, Role: "user", Text: "persist input"}}}
	rc := newRoundCapture(Config{DataDir: t.TempDir()}, "", q, nil)
	callDir := spoolDirFor(rc.spool.root, rc.scope, rc.prefix()+":call:01:discussion")
	t.Setenv("FAKE_CALL_DIR", callDir)
	t.Setenv("FAKE_PENDING_DIR", pendingEnvelopePath(rc.spool.root, callDir))
	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second, session: conv, capture: rc, requireEvidence: true}
	_, rerr := m.run(context.Background(), "persist input")
	if rerr == nil || !strings.Contains(rerr.Error(), "调用留证") {
		t.Fatalf("want call evidence persistence failure, got %v", rerr)
	}
	if got := conv.SessionID(); got != "" {
		t.Fatalf("call persistence failure published cached identity %q", got)
	}
	if meta := metaOnDisk(t, mgr.base, "conv-persist"); meta.SessionID != "" || meta.LastSeenSeq != 0 {
		t.Fatalf("call persistence failure published durable identity/cursor: %+v", meta)
	}
	rc.mu.Lock()
	if len(rc.calls) != 1 {
		rc.mu.Unlock()
		t.Fatalf("calls = %d, want 1", len(rc.calls))
	}
	call := rc.calls[0]
	rc.mu.Unlock()
	call.mu.Lock()
	out := call.env.Record.Call.Output
	call.mu.Unlock()
	if !strings.Contains(out, `"thread_id":"T-PERSIST"`) || !strings.Contains(out, `"text":"persisted reply"`) {
		t.Fatalf("raw round evidence was not preserved for the failed persistence: %q", out)
	}
}

// A metadata publication failure (state-file verification or the single
// atomic identity/model write) leaves the cached and durable identity, cursor
// and model metadata untouched, preserves raw call evidence, and reports a
// record-phase failure instead of advancing the session.
func TestCodexEntry998MetadataFailurePreservesIdentityAndRollback(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission failure fixture requires non-root POSIX modes")
	}
	cases := []struct {
		name, scope, id, seedID, seedSelector, seedModel string
		seedSeen                                         int64
	}{
		{name: "initial identity unpublished", scope: "conv-meta-initial", id: "T-META"},
		{name: "older identity and model preserved", scope: "conv-meta-old", id: "T-OLD", seedID: "T-OLD", seedSelector: "new-selector", seedModel: "old-model", seedSeen: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := issueTestWriteScript(t, "codex", `cat >/dev/null
mkdir -p "$CODEX_HOME/sessions"
printf '{"type":"session_meta","payload":{"id":"%s","model":"observed-x"}}\n' "$FAKE_THREAD" > "$CODEX_HOME/sessions/rollout-1-$FAKE_THREAD.jsonl"
printf '{"type":"thread.started","thread_id":"%s"}\n' "$FAKE_THREAD"
printf '{"type":"item.completed","item":{"type":"agent_message","text":"meta reply"}}\n'
printf '{"type":"turn.completed"}\n'
`)
			t.Setenv("FAKE_THREAD", tc.id)
			mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
			conv, err := mgr.Conversation(tc.scope, intakeNativeCodex)
			if err != nil {
				t.Fatal(err)
			}
			if tc.seedID != "" {
				stateDir := conv.StateDir()
				if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(stateDir, "sessions", "rollout-1-"+tc.seedID+".jsonl"), []byte(`{"type":"session_meta"}`+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				conv.mu.Lock()
				conv.sessionID = tc.seedID
				conv.modelSelector = tc.seedSelector
				conv.model = tc.seedModel
				conv.seen = tc.seedSeen
				conv.established = true
				if err := conv.saveMetaLocked(); err != nil {
					conv.mu.Unlock()
					t.Fatal(err)
				}
				conv.mu.Unlock()
			}
			before := metaOnDisk(t, mgr.base, tc.scope)
			convRoot := filepath.Dir(conv.StateDir())
			if err := os.Chmod(convRoot, 0o500); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(convRoot, 0o700) //nolint:errcheck
			scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: tc.scope, User: "u", Project: "demo"}
			q := dialog.Request{Scope: "scope-" + tc.scope, Project: "demo", NextVersion: 1, IntakeScope: &scope,
				Messages: []dialog.Message{{ID: "m-1", Seq: 1, Role: "user", Text: "meta input"}}}
			rc := newRoundCapture(Config{DataDir: t.TempDir()}, "", q, nil)
			m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-m", "new-selector", "-"}, timeout: 10 * time.Second, session: conv, capture: rc}
			raw, rerr := m.run(context.Background(), "meta input")
			if rerr == nil {
				_ = raw
				t.Fatal("metadata write failure must surface as a record-phase error")
			}
			if !strings.Contains(rerr.Error(), "会话元数据持久化失败") {
				t.Fatalf("error = %v, want metadata persistence failure", rerr)
			}
			if got := conv.SessionID(); got != tc.seedID {
				t.Fatalf("cached identity = %q, want preserved %q", got, tc.seedID)
			}
			if meta := metaOnDisk(t, mgr.base, tc.scope); meta != before {
				t.Fatalf("durable meta changed on failed publication: got %+v want %+v", meta, before)
			}
			conv.mu.Lock()
			gotSel, gotModel, gotPending := conv.modelSelector, conv.model, conv.pendingRebuild
			conv.mu.Unlock()
			if gotSel != before.ModelSelector || gotModel != before.Model || gotPending != before.PendingRebuild {
				t.Fatalf("cached metadata changed on failed publication: selector=%q model=%q pending=%q", gotSel, gotModel, gotPending)
			}
			rc.mu.Lock()
			call := rc.calls[0]
			rc.mu.Unlock()
			call.mu.Lock()
			out, outcome, cause := call.env.Record.Call.Output, call.env.Record.Call.Outcome, call.env.Record.Call.Cause
			call.mu.Unlock()
			if !strings.Contains(out, `"text":"meta reply"`) {
				t.Fatalf("call evidence lost raw output: %q", out)
			}
			if outcome != "error" || !strings.Contains(cause, "会话元数据持久化失败") {
				t.Fatalf("call evidence outcome=%q cause=%q, want truthful record failure", outcome, cause)
			}
		})
	}
}

// Direct model-run diagnostics for Codex failures stay bounded, redacted and
// truthful for malformed output, error events, and stderr with empty stdout.
// A real Codex warning item (e.g. missing model metadata) before a
// successful turn.completed is a recoverable diagnostic: the round succeeds
// with plain assistant text, the raw warning event stays in call evidence,
// and the first-round thread id is recorded.
func TestCodexEntry998RecoveredWarningItemSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "codex", codexEntryFakeBody)
	f := newCodexEntryFixture(t, []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"})
	rawOut := `{"type":"thread.started","thread_id":"T-WARN-1"}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_0","type":"error","message":"Model metadata for probe not found. Defaulting to fallback metadata.","severity":"warning"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"恢复后的助手文本"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":20,"output_tokens":4}}` + "\n"
	out := filepath.Join(t.TempDir(), "warning-turn")
	if err := os.WriteFile(out, []byte(rawOut), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_THREAD", "T-WARN-1")
	t.Setenv("FAKE_OUT_FILE", out)
	code, resp := f.post(t, 1, "m-1", "告警后继续的输入")
	if code != 200 || resp.Question != "恢复后的助手文本" {
		t.Fatalf("recovered warning round: status=%d reply=%q", code, resp.Question)
	}
	if strings.Contains(resp.Question, "Model metadata") || strings.Contains(resp.Question, "warning") {
		t.Fatalf("warning diagnostic leaked into user reply: %q", resp.Question)
	}
	calls := f.callRecords(t)
	if len(calls) != 1 || calls[0].Outcome != "ok" || calls[0].Output != rawOut {
		t.Fatalf("raw warning output not preserved exactly in call evidence: %+v", calls)
	}
	meta := f.meta(t)
	if meta.SessionID != "T-WARN-1" || meta.LastSeenSeq != 1 {
		t.Fatalf("recovered warning round meta = %+v", meta)
	}
}

// A timeout or capture failure must not publish a new active identity from
// a partially observed thread.started event; the raw stream still remains in
// call evidence.
func TestCodexEntry998TimeoutNeverPublishesActiveIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	script := issueTestWriteScript(t, "codex", `cat >/dev/null
echo '{"type":"thread.started","thread_id":"T-TIMEOUT-1"}'
sleep 60
`)
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
	conv, err := mgr.Conversation("conv-timeout-identity", intakeNativeCodex)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRoundCapture(Config{DataDir: t.TempDir()}, "", dialogRequestForCapture("conv-timeout-identity"), nil)
	// The timeout must land long after the fake has emitted and the reader has
	// ingested the thread.started event, and long before the fake's own sleep
	// ends: a tight timeout turned the assertion into a scheduling race on a
	// loaded host (the raw call evidence could end up empty without any
	// capture loss). The 3s/60s gap keeps the order deterministic while the
	// runner still kills the fake at the timeout.
	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 3 * time.Second, session: conv, capture: rc}
	_, rerr := m.run(context.Background(), "timeout input to preserve")
	if rerr == nil || (!strings.Contains(rerr.Error(), "超时") && !strings.Contains(rerr.Error(), "timeout")) {
		t.Fatalf("want timeout failure, got %v", rerr)
	}
	if got := conv.SessionID(); got != "" {
		t.Fatalf("timeout must not publish an active session identity, got %q", got)
	}
	meta := metaOnDisk(t, mgr.base, "conv-timeout-identity")
	if meta.SessionID != "" || meta.LastSeenSeq != 0 {
		t.Fatalf("timeout changed durable identity/cursor: %+v", meta)
	}
	rc.mu.Lock()
	call := rc.calls[0]
	rc.mu.Unlock()
	call.mu.Lock()
	out, outcome := call.env.Record.Call.Output, call.env.Record.Call.Outcome
	call.mu.Unlock()
	if !strings.Contains(out, `"type":"thread.started"`) {
		t.Fatalf("raw timeout output lost the observed event: %q", out)
	}
	if outcome != "timeout" {
		t.Fatalf("call outcome = %q, want timeout", outcome)
	}
}

func TestCodexEntry998FailureReturnedDiagnostic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	cases := []struct {
		name, output, stderr, exit string
		wants                      []string
	}{
		{
			name:   "malformed output",
			output: "not-json\n",
			wants:  []string{"Codex", "JSONL", "第 1 行"},
		},
		{
			name:   "error event",
			output: `{"type":"thread.started","thread_id":"s1"}` + "\n" + `{"type":"turn.failed","error":{"message":"upstream failed token=secret-token"}}` + "\n",
			wants:  []string{"Codex", "upstream failed", "[已脱敏]"},
		},
		{
			name:   "stderr only nonzero",
			stderr: "model request failed: upstream 500 token=secret-token",
			exit:   "1",
			wants:  []string{"upstream 500", "[已脱敏]"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := issueTestWriteScript(t, "codex", `cat >/dev/null
printf '%s' "$FAKE_OUT"
printf '%s\n' "$FAKE_STDERR" >&2
exit "${FAKE_EXIT:-0}"
`)
			t.Setenv("FAKE_OUT", tc.output)
			t.Setenv("FAKE_STDERR", tc.stderr)
			t.Setenv("FAKE_EXIT", tc.exit)
			m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second, secrets: []string{"secret-token"}}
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
