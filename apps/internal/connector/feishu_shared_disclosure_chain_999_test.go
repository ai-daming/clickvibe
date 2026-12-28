package connector

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// Production-stack regression fixture for #999 F1/F3: the real Feishu
// webhook/engine path, the real Intake HTTP Handler with a scripted Claude
// CLI stand-in, the fake Feishu platform double and the mock Desk double.
// The scripted CLI records argv/state and writes the response into its
// native state file like a real CLI, so disclosure can be checked across
// two members and across generation rebuild/resume.
const chainClaudeBody = `cat > "$PROMPT_DUMP"
echo "ARGV $*" >> "$FAKE_LOG"
echo "STATE $CLAUDE_CONFIG_DIR" >> "$FAKE_LOG"
mode=""; id=""; mcp=""; prev=""
for a in "$@"; do
  case "$prev" in
    --session-id) id="$a"; mode="start" ;;
    --resume) id="$a"; mode="resume" ;;
    --mcp-config) mcp="$a" ;;
  esac
  prev="$a"
done
if [ -z "$id" ]; then
  echo "claude fake: missing explicit session flag" >&2
  exit 2
fi
proj="$CLAUDE_CONFIG_DIR/projects/private"
mkdir -p "$proj"
if [ "$mode" = "resume" ] && [ ! -f "$proj/$id.jsonl" ]; then
  echo "No conversation found with session ID: $id" >&2
  exit 1
fi
resp=$(cat "$CHAIN_RESPONSE_FILE")
case "$resp" in
  PREPARE:*)
    resp=${resp#PREPARE:}
    mcp_url=$(sed -n 's/.*"url":"\([^"]*\)".*/\1/p' "$mcp")
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$mcp_url" >/dev/null || exit 22
    ;;
esac
printf '{"type":"user","sessionId":"%s"}\n' "$id" >> "$proj/$id.jsonl"
printf 'assistant:%s\n' "$resp" >> "$proj/$id.jsonl"
printf '%s' "$resp"
`

type chainFixture struct {
	ft         *feishuTest
	logPath    string
	promptPath string
	respPath   string
}

func newChainFixture(t *testing.T) *chainFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	dir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "fake.log")
	promptPath := filepath.Join(t.TempDir(), "prompt.txt")
	respPath := filepath.Join(t.TempDir(), "response.txt")
	// The fixture channels are explicit file paths baked into the generated
	// script, not parent environment variables: the managed model
	// environment (#1015) is a closed allowlist and never inherits arbitrary
	// parent test variables.
	script := filepath.Join(dir, "claude")
	header := fmt.Sprintf("#!/bin/sh\nFAKE_LOG=%q\nPROMPT_DUMP=%q\nCHAIN_RESPONSE_FILE=%q\n",
		logPath, promptPath, respPath)
	if err := os.WriteFile(script, []byte(header+chainClaudeBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	archiveDesk := newArchiveMockDesk()
	ft := &feishuTest{t: t, desk: archiveDesk.mockDesk, feishu: newFakeFeishu("fs-secret-xyz")}
	ft.feishu.setUniqueReplyIDs(true)
	cfg := testIntake(t, []string{script, "-p"})
	cfg.Feishu = FeishuConfig{
		BaseURL:           ft.feishu.server(t).URL,
		AppID:             "cli_x",
		AppSecret:         ft.feishu.secret,
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a", "ou_b", "ou_c", "ou_app"},
		Approvers:         []string{"ou_app"},
	}
	eng, err := newEngine(archiveDesk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ft.eng = eng
	ft.hub = newFeishuHub(eng, cfg.Feishu)
	ft.srv = newFeishuWebhookServer(t, ft.hub)
	return &chainFixture{ft: ft, logPath: logPath, promptPath: promptPath, respPath: respPath}
}

func (f *chainFixture) setResponse(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(f.respPath, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *chainFixture) readPrompt(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(f.promptPath)
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	return string(raw)
}

func (f *chainFixture) logLines(t *testing.T, prefix string) []string {
	t.Helper()
	raw, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatalf("read fake log: %v", err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, prefix) {
			out = append(out, strings.TrimPrefix(line, prefix))
		}
	}
	return out
}

func newFeishuWebhookServer(t *testing.T, hub *feishuHub) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func waitHubIdle999(t *testing.T, hub *feishuHub) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if hub.idle() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("feishu hub did not become idle")
}

func waitSharedFlagState999(t *testing.T, eng *Engine, key string, wantPending bool) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		eng.mu.Lock()
		got := eng.st.st.SharedRebuilds[key]
		eng.mu.Unlock()
		if (got != "") == wantPending {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	eng.mu.Lock()
	got := eng.st.st.SharedRebuilds[key]
	eng.mu.Unlock()
	t.Fatalf("shared rebuild flag for %q = %q, want pending=%v", key, got, wantPending)
	return ""
}

func claudeFlagValue(argvLine, flag string) string {
	toks := strings.Fields(argvLine)
	for i := 0; i+1 < len(toks); i++ {
		if toks[i] == flag {
			return toks[i+1]
		}
	}
	return ""
}

func assistantRefs999(eng *Engine, chat, root string) []fsRef {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	var out []fsRef
	for _, ref := range eng.st.st.Refs {
		if ref.Kind == fsRefAssistant && ref.Chat == chat && ref.Root == root {
			out = append(out, ref)
		}
	}
	return out
}

// F1: a raw model reply longer than the Feishu transport budget is sent
// truncated. The unique tail past the budget must never enter the durable
// reference ledger or another member's next prompt, the pending-disclosure
// flag must stay set so the next member rebuilds a fresh shared generation,
// and once a later reply is fully public the topic returns to normal native
// resume across members.
func TestSharedDisclosureTruncatedTailNeverEntersLedgerOrResume999(t *testing.T) {
	f := newChainFixture(t)
	const tail = "TAIL_UNPUBLISHED_999"
	long := strings.Repeat("甲", fsMaxReply) + tail
	f.setResponse(t, long)

	if res, _ := f.ft.postEvent(fsMsgBody("evt-a", "om_a", "", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "长回复请求")); res != 200 {
		t.Fatalf("event A: %d", res)
	}
	reqA := f.ft.feishu.waitReply(t)
	if strings.Contains(reqA.text, tail) || reqA.text == long {
		t.Fatalf("transport must send only the bounded prefix, got %d runes containing tail=%v", len([]rune(reqA.text)), strings.Contains(reqA.text, tail))
	}
	waitHubIdle999(t, f.ft.hub)
	key := gateKey("om_a")
	waitSharedFlagState999(t, f.ft.eng, key, true)

	// The durable ledger must hold only the payload actually sent, never
	// the untransmitted tail from the original model string.
	refs := assistantRefs999(f.ft.eng, "oc_g", "om_a")
	if len(refs) != 1 {
		t.Fatalf("expected one confirmed assistant ledger ref, got %+v", refs)
	}
	if strings.Contains(refs[0].Text, tail) {
		t.Fatalf("unsent tail entered the durable ledger: %q", refs[0].Text)
	}
	if len([]rune(refs[0].Text)) > fsMaxReply+1 {
		t.Fatalf("ledger text exceeds delivered payload budget: %d runes", len([]rune(refs[0].Text)))
	}

	// Member B's round consumes the pending flag into SharedRebuild and
	// rebuilds the shared native generation from the ledger transcript.
	f.setResponse(t, "第二轮公开回复B_999")
	if res, _ := f.ft.postEvent(fsMsgBody("evt-b", "om_b", "om_a", "oc_g", "group", "user", `{"open_id":"ou_b"}`, "按刚才继续")); res != 200 {
		t.Fatalf("event B: %d", res)
	}
	if reqB := f.ft.feishu.waitReply(t); !strings.Contains(reqB.text, "第二轮公开回复B_999") {
		raw, _ := os.ReadFile(f.logPath)
		t.Fatalf("member B reply: %q log=%s", reqB.text, raw)
	}
	waitHubIdle999(t, f.ft.hub)
	waitSharedFlagState999(t, f.ft.eng, key, false)
	promptB := f.readPrompt(t)
	if strings.Contains(promptB, tail) {
		t.Fatalf("unsent tail reached member B's rebuild prompt: %q", promptB)
	}
	if !strings.Contains(promptB, "长回复请求") {
		t.Fatalf("public ledger history missing from rebuild prompt: %q", promptB)
	}
	argvs := f.logLines(t, "ARGV ")
	if len(argvs) != 2 {
		t.Fatalf("model invocations = %d, want 2: %q", len(argvs), argvs)
	}
	idA := claudeFlagValue(argvs[0], "--session-id")
	if idA == "" {
		t.Fatalf("round A must start explicit session, argv=%q", argvs[0])
	}
	if claudeFlagValue(argvs[1], "--session-id") == "" || claudeFlagValue(argvs[1], "--resume") != "" {
		t.Fatalf("round B must rebuild a fresh shared generation, argv=%q", argvs[1])
	}
	idB := claudeFlagValue(argvs[1], "--session-id")
	if idB == idA {
		t.Fatalf("rebuild reused old generation %q", idA)
	}

	// Member A's next round after B's fully confirmed raw reply resumes
	// B's new shared generation normally (no rebuild), across speakers.
	f.setResponse(t, "第三轮公开回复C_999")
	if res, _ := f.ft.postEvent(fsMsgBody("evt-c", "om_c", "om_a", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "继续复用")); res != 200 {
		t.Fatalf("event C: %d", res)
	}
	if reqC := f.ft.feishu.waitReply(t); !strings.Contains(reqC.text, "第三轮公开回复C_999") {
		t.Fatalf("member A follow-up reply: %q", reqC.text)
	}
	waitHubIdle999(t, f.ft.hub)
	waitSharedFlagState999(t, f.ft.eng, key, false)
	argvs = f.logLines(t, "ARGV ")
	if len(argvs) != 3 {
		t.Fatalf("model invocations = %d, want 3: %q", len(argvs), argvs)
	}
	if got := claudeFlagValue(argvs[2], "--resume"); got != idB {
		t.Fatalf("member A must resume member B's public generation %q, argv=%q", idB, argvs[2])
	}
	if strings.Contains(f.readPrompt(t), tail) {
		t.Fatalf("unsent tail reached resumed member A prompt")
	}
}

// F3 plus replacement: Intake can suppress the raw model reply and return a
// deterministic system reply (here the prepare-without-submit notice). The
// Connector must not treat a nonempty Question as proof of disclosure; the
// fully confirmed replacement reply keeps the flag pending and discards the
// Intake generation that retained the raw output, so the next member rebuilds
// from the confirmed public transcript instead of resuming undisclosed text.
func TestSharedDisclosureReplacedModelOutputInvalidatesNativeGeneration999(t *testing.T) {
	f := newChainFixture(t)
	const hidden = "RAW_MODEL_HIDDEN_999"
	f.setResponse(t, "第一轮正常公开回复A_999")
	if res, _ := f.ft.postEvent(fsMsgBody("evt-a", "om_a", "", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "初始公开讨论")); res != 200 {
		t.Fatalf("event A: %d", res)
	}
	if req := f.ft.feishu.waitReply(t); !strings.Contains(req.text, "第一轮正常公开回复A_999") {
		raw, _ := os.ReadFile(f.logPath)
		t.Fatalf("round A reply: %q log=%s", req.text, raw)
	}
	waitHubIdle999(t, f.ft.hub)
	key := gateKey("om_a")
	waitSharedFlagState999(t, f.ft.eng, key, false)

	// Member B's model invokes cv_prepare_issue and prints raw hidden text;
	// Intake replaces the reply with the deterministic no-submit notice.
	f.setResponse(t, "PREPARE:"+hidden)
	if res, _ := f.ft.postEvent(fsMsgBody("evt-b", "om_b", "om_a", "oc_g", "group", "user", `{"open_id":"ou_b"}`, "触发替换请求")); res != 200 {
		t.Fatalf("event B: %d", res)
	}
	reqB := f.ft.feishu.waitReply(t)
	if strings.Contains(reqB.text, hidden) || !strings.Contains(reqB.text, "没有完成建单提交") {
		raw, _ := os.ReadFile(f.logPath)
		t.Fatalf("replacement reply must be the system notice, got %q log=%s", reqB.text, raw)
	}
	waitHubIdle999(t, f.ft.hub)
	// Fully confirmed replacement reply must NOT clear the pending flag.
	if got := waitSharedFlagState999(t, f.ft.eng, key, true); got == "" {
		t.Fatal("replacement response must leave the rebuild flag pending")
	}
	refs := assistantRefs999(f.ft.eng, "oc_g", "om_a")
	if len(refs) != 2 {
		t.Fatalf("confirmed ledger refs = %d, want A + B public replacement: %+v", len(refs), refs)
	}
	if strings.Contains(refs[1].Text, hidden) {
		t.Fatalf("undisclosed raw model output entered the ledger: %q", refs[1].Text)
	}
	if !strings.Contains(refs[1].Text, "没有完成建单提交") {
		t.Fatalf("ledger must contain the public replacement text, got %q", refs[1].Text)
	}
	// The Intake native state still retained the raw model output in B's
	// generation; the next round must discard that whole generation.
	stateDirs := f.logLines(t, "STATE ")
	if len(stateDirs) < 2 {
		t.Fatalf("state log entries = %d, want >=2", len(stateDirs))
	}
	oldFiles, _ := filepath.Glob(filepath.Join(stateDirs[1], "projects", "private", "*.jsonl"))
	if len(oldFiles) == 0 {
		t.Fatalf("expected B's native state file under %q", stateDirs[1])
	}
	oldRaw, err := os.ReadFile(oldFiles[0])
	if err != nil || !strings.Contains(string(oldRaw), hidden) {
		t.Fatalf("fixture must retain raw model output in B's native state: err=%v raw=%q", err, string(oldRaw))
	}

	// Member A's next round rebuilds a fresh generation from the confirmed
	// public ledger: the hidden raw output must never reach its prompt.
	f.setResponse(t, "第二轮正常公开回复C_999")
	if res, _ := f.ft.postEvent(fsMsgBody("evt-c", "om_c", "om_a", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "按公开内容继续")); res != 200 {
		t.Fatalf("event C: %d", res)
	}
	if reqC := f.ft.feishu.waitReply(t); !strings.Contains(reqC.text, "第二轮正常公开回复C_999") {
		t.Fatalf("round C reply: %q", reqC.text)
	}
	waitHubIdle999(t, f.ft.hub)
	waitSharedFlagState999(t, f.ft.eng, key, false)
	promptC := f.readPrompt(t)
	if strings.Contains(promptC, hidden) {
		t.Fatalf("undisclosed raw model output reached member C's rebuild prompt: %q", promptC)
	}
	if !strings.Contains(promptC, "没有完成建单提交") {
		t.Fatalf("confirmed public replacement missing from rebuild prompt: %q", promptC)
	}
	argvs := f.logLines(t, "ARGV ")
	if len(argvs) != 3 {
		t.Fatalf("model invocations = %d, want 3: %q", len(argvs), argvs)
	}
	idA := claudeFlagValue(argvs[0], "--session-id")
	idB := claudeFlagValue(argvs[1], "--resume")
	if idA == "" || idB != idA {
		t.Fatalf("round B should resume A's generation %q, argv=%q", idA, argvs[1])
	}
	idC := claudeFlagValue(argvs[2], "--session-id")
	if idC == "" || idC == idA || claudeFlagValue(argvs[2], "--resume") != "" {
		t.Fatalf("round C must rebuild a fresh generation, argv=%q", argvs[2])
	}
	stateDirs = f.logLines(t, "STATE ")
	newFiles, _ := filepath.Glob(filepath.Join(stateDirs[len(stateDirs)-1], "projects", "private", "*.jsonl"))
	if len(newFiles) == 0 {
		t.Fatalf("expected C's fresh native state file under %q", stateDirs[len(stateDirs)-1])
	}
	newRaw, err := os.ReadFile(newFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(newRaw), hidden) {
		t.Fatalf("fresh rebuilt generation retained the undisclosed raw output: %q", string(newRaw))
	}

	// Member B resumes the fully public C generation normally.
	f.setResponse(t, "第三轮正常公开回复D_999")
	if res, _ := f.ft.postEvent(fsMsgBody("evt-d", "om_d", "om_a", "oc_g", "group", "user", `{"open_id":"ou_b"}`, "继续")); res != 200 {
		t.Fatalf("event D: %d", res)
	}
	if reqD := f.ft.feishu.waitReply(t); !strings.Contains(reqD.text, "第三轮正常公开回复D_999") {
		t.Fatalf("round D reply: %q", reqD.text)
	}
	waitHubIdle999(t, f.ft.hub)
	argvs = f.logLines(t, "ARGV ")
	if len(argvs) != 4 {
		t.Fatalf("model invocations = %d, want 4: %q", len(argvs), argvs)
	}
	if got := claudeFlagValue(argvs[3], "--resume"); got != idC {
		t.Fatalf("member B must resume public generation %q, argv=%q", idC, argvs[3])
	}
}

// Old or ambiguous response provenance and incomplete provider receipts must
// never clear the pending-disclosure flag. A later explicit, complete raw
// model reply restores the normal clear/reuse path.
func TestSharedDisclosureAmbiguousSourceAndIncompleteReceiptKeepFlag999(t *testing.T) {
	answer := dialog.Response{Question: "旧版没有来源标记的回答"}
	h := newGateHarness(t, t.TempDir(), func() dialog.Response { return answer })
	key := gateKey("om_root")
	h.post(t, "evt-old", "om_a", "om_root", "ou_a", "旧版Intake")
	_ = h.fake.waitReply(t)
	waitHubIdle999(t, h.hub)
	if h.flag(key) == "" {
		t.Fatal("an ambiguous/old response without explicit model provenance must keep the rebuild flag")
	}
	// Fully confirmed explicit raw reply then clears, exactly as #998 expects.
	answer = dialog.Response{Question: "明确来源的原始回答", ModelReply: true}
	h.post(t, "evt-new", "om_b", "om_root", "ou_b", "新版Intake")
	_ = h.fake.waitReply(t)
	waitHubIdle999(t, h.hub)
	waitFlagClear(t, h, key)

	// Incomplete receipt: provider answers code 0 but echoes no message id.
	h2 := newGateHarness(t, t.TempDir(), func() dialog.Response {
		return dialog.Response{Question: "原始回答", ModelReply: true}
	})
	h2.fake.setEmptyReplyID(true)
	key2 := gateKey("om_root")
	h2.post(t, "evt-empty", "om_c", "om_root", "ou_a", "缺少回执")
	waitHubIdle999(t, h2.hub)
	if h2.flag(key2) == "" {
		t.Fatal("an incomplete reply receipt must keep the rebuild flag")
	}
	h2.eng.mu.Lock()
	for _, ref := range h2.eng.st.st.Refs {
		if ref.Kind == fsRefAssistant {
			h2.eng.mu.Unlock()
			t.Fatalf("incomplete receipt must not record an assistant ledger ref: %+v", ref)
		}
	}
	h2.eng.mu.Unlock()
}

// A provider-confirmed reply whose durable ledger save fails cannot support
// a later rebuild from confirmed public content: the flag must stay pending.
func TestSharedDisclosureLedgerPersistFailureKeepsFlag999(t *testing.T) {
	answer := dialog.Response{Question: "原始公开回答", ModelReply: true}
	h := newGateHarness(t, t.TempDir(), func() dialog.Response { return answer })
	key := gateKey("om_root")
	h.eng.mu.Lock()
	original := h.eng.st.path
	h.eng.mu.Unlock()
	h.fake.setOnReply(func() {
		h.eng.mu.Lock()
		h.eng.st.path = filepath.Join(original, "missing-dir", "connector-state.json")
		h.eng.mu.Unlock()
	})
	h.post(t, "evt-ledger", "om_d", "om_root", "ou_a", "台账失败")
	_ = h.fake.waitReply(t)
	waitHubIdle999(t, h.hub)
	h.eng.mu.Lock()
	restored := h.eng.st.path
	flag := h.eng.st.st.SharedRebuilds[key]
	var assistant int
	for _, ref := range h.eng.st.st.Refs {
		if ref.Kind == fsRefAssistant {
			assistant++
		}
	}
	h.eng.st.path = original
	h.eng.mu.Unlock()
	if restored == original {
		t.Fatal("fixture hook did not break the store path")
	}
	if flag == "" {
		t.Fatal("a failed durable ledger write after a confirmed reply must keep the rebuild flag")
	}
	if assistant != 0 {
		t.Fatalf("failed ledger write must roll back the assistant ref, got %d", assistant)
	}
}
