package intake

// #949 behavioral tests: the current event (triggering message vs authorized
// start) resolves explicitly, the prompt keeps the real speaker roles and
// original utterances, long conversations recover what the recent window
// dropped from the conversation's own archive, and the actual write count
// stays at the confirmed round's single create.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type fakeArchiveReader struct {
	records []protocol.IntakeRecord
	err     error
	calls   int
}

func (f *fakeArchiveReader) ArchiveRecords(_ context.Context, kind string, fromSeq int64, limit int, after string) ([]protocol.IntakeRecord, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	var out []protocol.IntakeRecord
	for _, rec := range f.records {
		if kind != "" && rec.Kind != kind {
			continue
		}
		if fromSeq > 0 && rec.Seq < fromSeq {
			continue
		}
		if after != "" && rec.Key <= after {
			continue
		}
		out = append(out, rec)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func msgRecord(id string, seq int64, direction, sender, text string, atts ...string) protocol.IntakeRecord {
	return protocol.IntakeRecord{
		Scope: protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv"},
		Key:   id, Kind: protocol.IntakeKindMessage, Seq: seq,
		Message: &protocol.IntakeMessage{Direction: direction, Sender: sender, Text: text, Attachments: atts},
	}
}

func attRecord(key, name string) protocol.IntakeRecord {
	return protocol.IntakeRecord{
		Scope: protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv"},
		Key:   key, Kind: protocol.IntakeKindAttachment,
		Attachment: &protocol.IntakeAttachment{Digest: strings.Repeat("a", 64), Name: name},
	}
}

func TestResolveRoundMessages(t *testing.T) {
	msgs := []dialog.Message{
		{ID: "m1", Role: "user", Text: "原始诉求"},
		{ID: "m2", Role: "assistant", Text: "助手的建议"},
		{ID: "m3", Role: "user", Text: "最新纠正"},
	}
	q := dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: dialog.TriggerStart}}
	hist, cur, stale := resolveRoundMessages(q)
	if stale {
		t.Fatalf("start round cannot be stale")
	}
	if cur != nil || len(hist) != 3 {
		t.Fatalf("start round must have no current message: %d %+v", len(hist), cur)
	}
	// Legacy inference: Start flag without an explicit Trigger keeps the
	// old behaviour (no current utterance) for old Connectors.
	q.Trigger = dialog.Trigger{}
	q.Start = true
	var ok bool
	if hist, cur, ok = resolveRoundMessages(q); cur != nil || ok {
		t.Fatalf("legacy start round must have no current message: %+v", cur)
	}
	// Explicit triggering message identity wins over window position.
	q.Start = false
	q.Trigger = dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m1"}
	hist, cur, stale = resolveRoundMessages(q)
	if cur == nil || cur.ID != "m1" || len(hist) != 0 {
		t.Fatalf("trigger identity must select m1: %+v hist=%d", cur, len(hist))
	}
	// Without an explicit ID the last user message is the current utterance.
	q.Trigger = dialog.Trigger{Kind: dialog.TriggerMessage}
	hist, cur, stale = resolveRoundMessages(q)
	if stale {
		t.Fatalf("latest user message is never stale")
	}
	if cur == nil || cur.ID != "m3" || len(hist) != 2 {
		t.Fatalf("fallback must select the last user message: %+v hist=%d", cur, len(hist))
	}
}

func TestRecoverHistoryMergesArchiveOlderThanWindow(t *testing.T) {
	var window []message
	for i := 0; i < recentWindow; i++ {
		window = append(window, message{ID: fmt.Sprintf("w%d", i), Seq: int64(30 + i), Role: "user", Text: fmt.Sprintf("近期消息%d", i)})
	}
	reader := &fakeArchiveReader{records: []protocol.IntakeRecord{
		msgRecord("old-agree", 1, "in", "", "复制地址栏就能直达对应工单页面", "att-mat-9"),
		msgRecord("old-assist", 2, "out", "assistant", "早期建议"),
		attRecord("att-mat-9", "share-flow.png"),
		msgRecord("w0", 30, "in", "", "重复的近期消息"),
	}}
	q := dialog.Request{Scope: "s", Project: "demo", Messages: window}
	// A history longer than the recent window: the archive must backfill
	// exactly what the window dropped, in order, with the note leading.
	full := append([]message{
		{ID: "old-agree", Seq: 1, Role: "user", Text: "复制地址栏就能直达对应工单页面", Attachments: []Attachment{{ID: "mat-9", Name: "share.png"}}},
		{ID: "old-assist", Seq: 2, Role: "assistant", Text: "早期建议"},
	}, window...)
	hist := recoverHistory(context.Background(), reader, q, full)
	if len(hist) != recentWindow+3 {
		t.Fatalf("recovered history length = %d", len(hist))
	}
	if hist[0].Role != "system" || !strings.Contains(hist[0].Text, "已回查") {
		t.Fatalf("recovery note must lead: %+v", hist[0])
	}
	// The note and ordering must keep the archive's chronological order, and
	// in-window duplicates must not come back twice.
	joined := ""
	for _, m := range hist {
		joined += m.Text + "\n"
	}
	if strings.Count(joined, "复制地址栏就能直达对应工单页面") != 1 || strings.Count(joined, "近期消息0") != 1 {
		t.Fatalf("recovered messages must merge once in order: %s", joined)
	}
	for _, m := range hist {
		if m.ID == "old-agree" && (len(m.Attachments) != 1 || m.Attachments[0].ID != "mat-9" || m.Attachments[0].Name != "share-flow.png") {
			t.Fatalf("recovered attachment must map back to its material: %+v", m.Attachments)
		}
	}
	if reader.calls < 2 {
		t.Fatalf("recovery must read messages and attachment metadata: %d", reader.calls)
	}
	// A short history makes no archive read at all: reads happen only when
	// the window actually dropped something.
	reader2 := &fakeArchiveReader{}
	_ = recoverHistory(context.Background(), reader2, q, full[:5])
	if reader2.calls != 0 {
		t.Fatalf("short history must not read the archive: %d", reader2.calls)
	}
}

func TestRecoverHistoryFailureKeepsWindowAndReportsBoundedGap(t *testing.T) {
	var window []message
	for i := 0; i < recentWindow+2; i++ {
		window = append(window, message{ID: fmt.Sprintf("w%d", i), Seq: int64(i + 1), Role: "user", Text: fmt.Sprintf("近期消息%d", i)})
	}
	q := dialog.Request{Scope: "s", Project: "demo", Messages: window}
	reader := &fakeArchiveReader{err: &intakeapi.Failure{Operation: "archive/records", Reason: "upstream HTTP 502"}}
	hist := recoverHistory(context.Background(), reader, q, window)
	if len(hist) != len(window)+1 {
		t.Fatalf("failed recovery must keep the whole window plus one note: %d", len(hist))
	}
	note := hist[0]
	if note.Role != "system" || !strings.Contains(note.Text, "暂不可回查") || !strings.Contains(note.Text, "upstream HTTP 502") {
		t.Fatalf("gap note must be bounded and redacted: %+v", note)
	}
	if strings.Contains(note.Text, "\n") {
		t.Fatalf("gap note must stay single-line: %q", note.Text)
	}
}

// issueTestPromptDumpScript builds a fake model CLI that dumps its full
// prompt, runs the listed tool calls, and replies with reply.
func issueTestPromptDumpScript(t *testing.T, calls []issueTestTool, reply string) string {
	t.Helper()
	script, _ := issueTestRecordedToolScript(t, calls, reply)
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	withDump := "prompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n" + string(body)
	return issueTestWriteScript(t, "dump-model.sh", withDump)
}

func startRoundRequest(trigger bool) dialog.Request {
	msgs := []dialog.Message{
		{ID: "m-req", Seq: 1, Role: "user", Text: "做一个分享功能：复制地址栏就能让别人打开对应的项目和工单页面"},
		{ID: "m-sug", Seq: 2, Role: "assistant", Text: "建议先做路由参数解析；也可以直接开工，我核实了 App.tsx，子页未核实"},
	}
	q := dialog.Request{
		Scope:   "scope-start-" + map[bool]string{true: "explicit", false: "legacy"}[trigger],
		Project: "demo", NextVersion: 1, Start: true, ArchiveSeq: 5, Messages: msgs,
	}
	if trigger {
		q.Trigger = dialog.Trigger{Kind: dialog.TriggerStart}
	}
	return q
}

// The incident behind #949: on a start round the window ends with the
// assistant's own suggestion. The generated contract input must render it
// under the assistant role with no Current Message section, keep the user's
// original utterance as the user's, and still write exactly one issue.
func TestStartRoundPreservesRolesAndWritesOnce(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"explicit-trigger", "explicit"}, {"legacy-start-flag", "legacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, srv := newIssueTestBackend(t, "demo")
			dump := filepath.Join(t.TempDir(), "prompt.txt")
			t.Setenv("PROMPT_DUMP", dump)
			script := issueTestPromptDumpScript(t, []issueTestTool{
				{name: "cv_prepare_issue", args: `{}`},
				{name: "cv_create_issue", args: `{"title":"分享功能","body":"## Goal\n- 复制地址栏直达项目和工单页面"}`},
			}, "已创建工单，可以在工单中继续。")
			h := issueTestHandler(t, srv, script)
			resp := issueTestPostOK(t, h, issueTestToken, startRoundRequest(tc.trigger == "explicit"))
			if resp.Question != "" {
				t.Fatalf("authorized start round must not ask again: %+v", resp)
			}
			if creates := backend.createLog(); len(creates) != 1 {
				t.Fatalf("start round must write exactly one issue: %+v", creates)
			}
			raw, err := os.ReadFile(dump)
			if err != nil {
				t.Fatal(err)
			}
			prompt := string(raw)
			if strings.Contains(prompt, "## Current Message") {
				t.Fatalf("start round must not carry a current user message: %s", prompt)
			}
			if !strings.Contains(prompt, "## Current Operation") {
				t.Fatalf("start round must name the operation: %s", prompt)
			}
			if !strings.Contains(prompt, "User:\n> 做一个分享功能：复制地址栏就能让别人打开对应的项目和工单页面") {
				t.Fatalf("user's original utterance must keep the user role: %s", prompt)
			}
			if !strings.Contains(prompt, "Assistant:\n> 建议先做路由参数解析") {
				t.Fatalf("assistant suggestion must keep the assistant role: %s", prompt)
			}
			if strings.Contains(prompt, "User:\n> 建议先做路由参数解析") {
				t.Fatalf("assistant suggestion must never read as the user's current speech: %s", prompt)
			}
		})
	}
}

// A message round whose window ends with an assistant reply keeps the
// triggering user message as the Current Message, both with an explicit
// identity and via the last-user fallback.
func TestMessageRoundUsesTriggeringUtterance(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, nil, "收到，继续讨论。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-msg-identity", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-go"},
		Messages: []dialog.Message{
			{ID: "m-share", Seq: 1, Role: "user", Text: "先聊聊分享功能：复制地址栏直达对应页面"},
			{ID: "m-rep", Seq: 2, Role: "assistant", Text: "我核实了 App.tsx 的路由读取方式，子页未核实"},
			{ID: "m-go", Seq: 3, Role: "user", Text: "就按这个开工，范围不变"},
		},
	}
	issueTestPostOK(t, h, issueTestToken, q)
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	if !strings.Contains(prompt, "## Current Message\n\nUser:\n> 就按这个开工，范围不变") {
		t.Fatalf("triggering message must be the current utterance: %s", prompt)
	}
	if !strings.Contains(prompt, "Assistant:\n> 我核实了 App.tsx 的路由读取方式，子页未核实") {
		t.Fatalf("interleaved assistant reply must keep its role: %s", prompt)
	}
	if strings.Contains(prompt, "User:\n> 我核实了 App.tsx") {
		t.Fatalf("assistant reply must never read as user speech: %s", prompt)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a plain message round must not write: %+v", creates)
	}
}

// #946 sharing request as the generation case: a long conversation falls out
// of the recent window, the original agreement and its attachment are
// recovered from the conversation's own archive, the latest correction
// overrides the earlier assistant suggestion, and the generated contract
// keeps the example domain as the user's example with the verified
// App.tsx / unverified subpage boundary intact. Exactly one issue is written.
func TestShareRequestGenerationOverLongHistory(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	original := "分享功能：复制地址栏 https://demo.example.com/就能直达对应的项目和工单页面，刷新后留在原页，仅用示例域名说明"
	verified := "我已核实 App.tsx 的路由读取方式；分享页子组件尚未核实"
	correction := "更正：分享页子组件也要核实后再写进结论"
	// A 25-message conversation: the original agreement and the verification
	// note sit far outside the recent window; the request carries them all,
	// as a future Connector sending more than 21 messages would.
	var msgs []dialog.Message
	msgs = append(msgs,
		dialog.Message{ID: "old-share", Seq: 1, Role: "user", Text: original, Attachments: []dialog.Attachment{{Name: "share.png", ID: "mat-9", ContentType: "image/png", Size: 12}}},
		dialog.Message{ID: "old-va", Seq: 2, Role: "assistant", Text: verified},
	)
	for i := 0; i < 20; i++ {
		msgs = append(msgs, dialog.Message{ID: fmt.Sprintf("mid-%d", i), Seq: int64(3 + i), Role: "user", Text: "中期讨论消息"})
	}
	msgs = append(msgs,
		dialog.Message{ID: "m-corr", Seq: 23, Role: "user", Text: correction},
		dialog.Message{ID: "m-ack", Seq: 24, Role: "assistant", Text: "明白，子页核实后再下结论。"},
		dialog.Message{ID: "m-go", Seq: 25, Role: "user", Text: "按上面说好的开工，范围不变"},
	)
	q := dialog.Request{
		Scope: "scope-share-long", Project: "demo", NextVersion: 1, Start: true, ArchiveSeq: 30,
		Trigger:  dialog.Trigger{Kind: dialog.TriggerStart},
		Messages: msgs,
	}
	if len(q.Messages)-1 <= recentWindow {
		t.Fatalf("test must exceed the recent window: %d", len(q.Messages))
	}
	backend.setRecords(
		msgRecord("old-share", 1, "in", "", original, "att-mat-9"),
		msgRecord("old-va", 2, "out", "assistant", verified),
		attRecord("att-mat-9", "share.png"),
	)
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: `{"title":"分享链接直达","body":"## Goal\n- 复制地址栏直达项目和工单页面，刷新留在原页\n\n已核实 App.tsx；子页核实后补齐"}`},
	}, "已创建工单，可以在工单中继续。")
	h := issueTestHandler(t, srv, script)
	issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("the authorized round must write exactly one issue: %+v", creates)
	}
	if !strings.Contains(creates[0].Body, "复制地址栏直达项目和工单页面") {
		t.Fatalf("generated body must keep the confirmed scope: %+v", creates[0])
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	for _, want := range []string{
		"已回查",
		original,
		"mat-9",
		"share.png",
		correction,
		"Assistant:\n> 我已核实 App.tsx 的路由读取方式；分享页子组件尚未核实",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("long-history prompt missing %q", want)
		}
	}
	if !strings.Contains(prompt, "User:\n> "+original) {
		t.Fatalf("recovered original agreement must keep the user role: %s", prompt)
	}
	if strings.Count(prompt, correction) < 1 || strings.Index(prompt, correction) < strings.Index(prompt, verified) {
		t.Fatalf("latest correction must follow and override the older suggestion: %s", prompt)
	}
	if backend.archiveReads() == 0 {
		t.Fatalf("recovery must read the conversation archive")
	}
}

// The same generation case when the archive read fails: the round keeps the
// usable window, reports a bounded single-line gap, and still writes only
// the confirmed single issue from the recovered-or-recent confirmed scope.
func TestShareRequestGenerationSurvivesArchiveFailure(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailArchiveRecords(true)
	correction := "更正：分享页子组件也要核实后再写进结论"
	var msgs []dialog.Message
	for i := 0; i < recentWindow+3; i++ {
		msgs = append(msgs, dialog.Message{ID: fmt.Sprintf("w%d", i), Seq: int64(i + 1), Role: "user", Text: "近期确认：仅用示例域名说明，不做硬编码"})
	}
	msgs = append(msgs,
		dialog.Message{ID: "m-corr", Role: "user", Text: correction},
		dialog.Message{ID: "m-go", Role: "user", Text: "按上面说好的开工"},
	)
	q := dialog.Request{
		Scope: "scope-share-gap", Project: "demo", NextVersion: 1, Start: true, ArchiveSeq: 40,
		Trigger:  dialog.Trigger{Kind: dialog.TriggerStart},
		Messages: msgs,
	}
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: `{"title":"分享链接直达","body":"## Goal\n- 复制地址栏直达项目和工单页面"}`},
	}, "已创建工单。")
	h := issueTestHandler(t, srv, script)
	issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 1 {
		t.Fatalf("a failed recovery must not change the write count: %+v", creates)
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	if !strings.Contains(prompt, "暂不可回查") || !strings.Contains(prompt, "upstream HTTP 502") {
		t.Fatalf("failed recovery must report a bounded gap in the prompt: %s", prompt)
	}
	if !strings.Contains(prompt, correction) {
		t.Fatalf("usable recent content must survive the failed recovery: %s", prompt)
	}
	if strings.Contains(prompt, "\nupstream HTTP 502") {
		t.Fatalf("gap cause must stay on one line: %s", prompt)
	}
}

// Natural-language authorization always judges the triggering user's own
// words: several phrasings of the same intent reach the judge verbatim.
func TestAuthorizationJudgesTriggeringUtteranceOnly(t *testing.T) {
	for _, wording := range []string{
		"开工吧，就按说好的做",
		"直接建单",
		"那就开始实现这个分享功能",
		"按之前的结论来，现在就做",
	} {
		m := &modelRunner{argv: []string{"/bin/sh", "-c", `prompt=$(cat); printf '%s' "$prompt" > "$JUDGE_DUMP"; printf '不授权。'`}, timeout: 10 * time.Second}
		dump := filepath.Join(t.TempDir(), "judge.txt")
		t.Setenv("JUDGE_DUMP", dump)
		if _, err := m.authorized(context.Background(), wording); err != nil {
			t.Fatalf("authorized(%q): %v", wording, err)
		}
		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "> "+worddingHelpers(wording)) {
			t.Fatalf("judge prompt must quote the user's own wording %q: %s", wording, raw)
		}
	}
}

func worddingHelpers(s string) string { return strings.ReplaceAll(s, "\n", "\n> ") }

// errFailReader is a non-callback failure to confirm the gap note stays
// bounded even when the error carries no Failure envelope.
func TestRecoveryGapWithoutFailureEnvelope(t *testing.T) {
	var window []message
	for i := 0; i < recentWindow+1; i++ {
		window = append(window, message{ID: fmt.Sprintf("w%d", i), Seq: int64(i + 1), Role: "user", Text: "近期消息"})
	}
	q := dialog.Request{Scope: "s", Project: "demo", Messages: window}
	reader := &fakeArchiveReader{err: errors.New("connection refused secret-token")}
	hist := recoverHistory(context.Background(), reader, q, window)
	note := hist[0].Text
	if strings.Contains(note, "connection refused secret-token") {
		t.Fatalf("raw error must not leak into the prompt: %q", note)
	}
	if !strings.Contains(note, "暂不可回查") {
		t.Fatalf("gap must be reported honestly: %q", note)
	}
}

// A queued or delayed trigger whose window already carries a newer user
// correction cannot authorize a write on its own words: the natural-language
// check runs without the stale text and is refused, so nothing is written.
func TestStaleTriggerCannotAuthorize(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: `{"title":"过期触发","body":"## Goal\n- 不应写入"}`},
	}, "已收到建单请求。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-stale-trigger", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-old"},
		Messages: []dialog.Message{
			{ID: "m-old", Seq: 1, Role: "user", Text: "开工吧，就按说好的做"},
			{ID: "m-new", Seq: 2, Role: "user", Text: "等等，先改一下范围再开工"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a stale trigger must not write an issue: %+v", creates)
	}
	if resp.Question == "" || resp.Draft != nil {
		t.Fatalf("stale-trigger round must not produce a draft: %+v", resp)
	}
}
