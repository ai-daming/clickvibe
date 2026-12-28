package intake

// #949 behavioral tests. These prove the intake-side contract through the
// real HTTP handler / tool boundary with a scripted fake model CLI:
//   - explicit current-event identity: start rounds carry no user speech,
//     message rounds render the triggering user message, unrecognized roles
//     never render as User, and missing/non-user triggers fail closed;
//   - stale triggers produce no stale draft or reply;
//   - long conversations recover both early original agreement and recent
//     corrections just outside the window from the conversation's own
//     archive, within recoverMaxMessages and bounded paging, keeping usable
//     data and honest gaps on partial/failed reads;
//   - archived repository tool results (IntakeKindCall) carry provenance
//     and are verified against the current project snapshot; archived
//     assistant assertions remain unverified claims;
//   - evidence/material/repository failures block drafts and writes while
//     preserving usable content, and independently complete scope proceeds;
//   - the #946 share request is checked end-to-end for full written body,
//     verified-vs-unverified boundary, correction ordering, example domain as
//     illustrative only, and actual create counts.
//
// What these tests do NOT prove: the scripted fake CLI is not a real model,
// so the tests establish the prompt content, deterministic guards, evidence
// verification and persistence/count behavior, not real model reasoning or
// live Web/Feishu rendering. #949 controls remain explicit and the example
// domain stays illustrative despite the earlier #946 Issue body.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type fakeArchiveReader struct {
	records   []protocol.IntakeRecord
	err       error
	failAfter int // when >0, return err starting at call failAfter+1
	calls     int
	queries   []string
}

func (f *fakeArchiveReader) ArchiveRecords(_ context.Context, kind string, fromSeq int64, limit int, after string) ([]protocol.IntakeRecord, error) {
	f.calls++
	f.queries = append(f.queries, fmt.Sprintf("kind=%s from=%d limit=%d after=%s", kind, fromSeq, limit, after))
	if f.err != nil && (f.failAfter == 0 || f.calls > f.failAfter) {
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
		out = append(out, rec)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].Key < out[j].Key
	})
	if after != "" {
		idx := -1
		for i := range out {
			if out[i].Key == after {
				idx = i
				break
			}
		}
		if idx >= 0 {
			out = out[idx+1:]
		} else {
			out = nil
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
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

func toolOutput(text string, isErr bool) string {
	raw, _ := json.Marshal(map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": isErr,
	})
	return string(raw)
}

func callRecord(key string, seq int64, at, model, cli string, tools ...protocol.IntakeToolCall) protocol.IntakeRecord {
	return protocol.IntakeRecord{
		Scope: protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv"},
		Key:   key, Kind: protocol.IntakeKindCall, Seq: seq, Time: at,
		Call: &protocol.IntakeCall{
			Kind: "discussion", Model: model, CLI: cli, Input: "prompt", Output: "reply",
			Tools: tools, Outcome: "ok",
		},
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

func testArchiveScope() *protocol.IntakeScope {
	return &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv", Project: "demo"}
}

type fakeEvidenceSource struct {
	files    map[string]string
	fail     map[string]bool
	reads    []string
	searches []string
}

func (s *fakeEvidenceSource) Files(_ context.Context, filter string) (string, error) {
	var paths []string
	for p := range s.files {
		if filter == "" || strings.Contains(p, filter) {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return strings.Join(paths, "\n"), nil
}

func (s *fakeEvidenceSource) Search(_ context.Context, query string) (string, error) {
	s.searches = append(s.searches, query)
	if s.fail["search:"+query] {
		return "", errors.New("search failed")
	}
	var lines []string
	for p, content := range s.files {
		for i, line := range strings.Split(content, "\n") {
			if strings.Contains(line, query) {
				lines = append(lines, fmt.Sprintf("%s:%d:%s", p, i+1, line))
			}
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

func (s *fakeEvidenceSource) Read(_ context.Context, path string, _ int) (string, error) {
	s.reads = append(s.reads, path)
	if s.fail[path] {
		return "", errors.New("read failed")
	}
	content, ok := s.files[path]
	if !ok {
		return "", errors.New("path not in snapshot")
	}
	return content, nil
}

// ---------------------------------------------------------------------------
// 1) Current-event identity and fail-closed explicit triggers
// ---------------------------------------------------------------------------

func TestResolveRoundMessagesFailClosed(t *testing.T) {
	msgs := []dialog.Message{
		{ID: "m1", Role: "user", Text: "原始诉求"},
		{ID: "m2", Role: "assistant", Text: "助手的建议"},
		{ID: "m3", Role: "user", Text: "最新纠正"},
		{ID: "m4", Role: "auditor", Text: "未识别角色"},
	}
	t.Run("explicit start", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: dialog.TriggerStart}})
		if res.Gap != "" || res.Stale || res.Current != nil || len(res.Hist) != len(msgs) {
			t.Fatalf("start round must have no current message and all history: %+v", res)
		}
	})
	t.Run("legacy start flag", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs, Start: true})
		if res.Gap != "" || res.Current != nil {
			t.Fatalf("legacy start must keep no current message: %+v", res)
		}
	})
	t.Run("explicit message identity", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs[:2], Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m1"}})
		if res.Gap != "" || res.Stale || res.Current == nil || res.Current.ID != "m1" || len(res.Hist) != 0 {
			t.Fatalf("explicit trigger must select m1: %+v", res)
		}
	})
	t.Run("explicit message missing id", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: dialog.TriggerMessage}})
		if res.Gap == "" || res.Current != nil {
			t.Fatalf("explicit message without id must fail closed: %+v", res)
		}
	})
	t.Run("explicit message not in window", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "gone"}})
		if res.Gap == "" || res.Current != nil {
			t.Fatalf("missing explicit trigger must not fall back to another user message: %+v", res)
		}
	})
	t.Run("explicit trigger non-user role", func(t *testing.T) {
		for _, id := range []string{"m2", "m4"} {
			res := resolveRoundMessages(dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: id}})
			if res.Gap == "" || res.Current != nil {
				t.Fatalf("non-user trigger %s must fail closed: %+v", id, res)
			}
		}
	})
	t.Run("unknown trigger kind", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: "other", MessageID: "m1"}})
		if res.Gap == "" || res.Current != nil {
			t.Fatalf("unknown trigger kind must fail closed: %+v", res)
		}
	})
	t.Run("legacy last user message", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs[:3]})
		if res.Gap != "" || res.Stale || res.Current == nil || res.Current.ID != "m3" || len(res.Hist) != 2 {
			t.Fatalf("legacy request must use last user message: %+v", res)
		}
	})
	t.Run("legacy without user message", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: []dialog.Message{{ID: "a", Role: "assistant", Text: "建议"}}})
		if res.Gap == "" || res.Current != nil {
			t.Fatalf("legacy request with only assistant messages must fail closed: %+v", res)
		}
	})
	t.Run("stale trigger", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{Messages: msgs, Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m1"}})
		if !res.Stale || res.Current == nil || res.Current.ID != "m1" {
			t.Fatalf("trigger overtaken by newer user message must be stale: %+v", res)
		}
	})
	t.Run("newer assistant does not make stale", func(t *testing.T) {
		res := resolveRoundMessages(dialog.Request{
			Messages: []dialog.Message{{ID: "u", Role: "user", Text: "请求"}, {ID: "a", Role: "assistant", Text: "回复"}},
			Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "u"},
		})
		if res.Stale || res.Current == nil || res.Current.ID != "u" {
			t.Fatalf("only a newer user correction stales a trigger: %+v", res)
		}
	})
}

func TestUnrecognizedRolesNeverRenderAsUser(t *testing.T) {
	hist := []message{
		{Role: "user", Text: "用户话语"},
		{Role: "assistant", Text: "助手话语"},
		{Role: "lead", Text: "负责人话语"},
		{Role: "server", Text: "服务端话语"},
		{Role: "auditor", Text: "审计角色话语"},
		{Role: "", Text: "空角色话语"},
	}
	raw := buildDiscussPrompt("demo", hist, nil)
	for _, want := range []string{
		"User:\n> 用户话语",
		"Assistant:\n> 助手话语",
		"Lead:\n> 负责人话语",
		"Server:\n> 服务端话语",
		"Unknown:\n> 审计角色话语",
		"Unknown:\n> 空角色话语",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prompt missing role pairing %q: %s", want, raw)
		}
	}
	for _, forbidden := range []string{"User:\n> 审计角色话语", "User:\n> 空角色话语"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("unrecognized role rendered as User: %s", raw)
		}
	}
	// Archived unknown senders keep their role and render as Unknown too.
	archived, ok := archiveMessage(msgRecord("m-audit", 5, "out", "auditor", "归档审计话语"), nil)
	if !ok || archived.Role != "auditor" {
		t.Fatalf("archived sender role must be preserved: %+v %v", archived, ok)
	}
	raw = buildDiscussPrompt("demo", []message{archived}, nil)
	if !strings.Contains(raw, "Unknown:\n> 归档审计话语") || strings.Contains(raw, "User:\n> 归档审计话语") {
		t.Fatalf("archived unknown sender must not render as User: %s", raw)
	}
}

func TestExplicitTriggerFailClosedZeroWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"missing-trigger-message", "gone"},
		{"assistant-role-trigger", "m-assist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, srv := newIssueTestBackend(t, "demo")
			dump := filepath.Join(t.TempDir(), "prompt.txt")
			t.Setenv("PROMPT_DUMP", dump)
			script := issueTestPromptDumpScript(t, []issueTestTool{
				{name: "cv_prepare_issue", args: `{}`},
				{name: "cv_create_issue", args: `{"title":"错误写入","body":"## Goal\n- 不应写入"}`},
			}, "已创建。")
			h := issueTestHandler(t, srv, script)
			q := dialog.Request{
				Scope: "scope-bad-trigger", Project: "demo", NextVersion: 1,
				Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: tc.id},
				Messages: []dialog.Message{
					{ID: "m-user", Seq: 1, Role: "user", Text: "开工吧，就按说好的做"},
					{ID: "m-assist", Seq: 2, Role: "assistant", Text: "建议先做后端"},
				},
			}
			resp := issueTestPostOK(t, h, issueTestToken, q)
			if creates := backend.createLog(); len(creates) != 0 {
				t.Fatalf("invalid trigger must not write: %+v", creates)
			}
			if resp.Draft != nil || resp.Question == "" || !strings.Contains(resp.Question, "未生成草稿或建单") {
				t.Fatalf("invalid trigger must fail closed with a visible reason: %+v", resp)
			}
			if _, err := os.Stat(dump); !os.IsNotExist(err) {
				t.Fatalf("model must not run for an invalid explicit trigger (stat err=%v)", err)
			}
		})
	}
}

func TestStaleTriggerProducesNoStaleDraftOrReply(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: `{"title":"过期工单","body":"## Goal\n- 过期触发内容"}`},
	}, "已创建过期工单。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-stale-trigger", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-old"},
		Messages: []dialog.Message{
			{ID: "m-old", Seq: 1, Role: "user", Text: "开工吧，就按旧的登录超时方案做"},
			{ID: "m-new", Seq: 2, Role: "user", Text: "先暂缓，范围改成分享链接直达，旧方案不要建单"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("stale trigger must not write: %+v", creates)
	}
	if resp.Draft != nil || resp.Question == "" || !strings.Contains(resp.Question, "取代") {
		t.Fatalf("stale trigger must be refused without a stale draft or reply: %+v", resp)
	}
	if strings.Contains(resp.Question, "过期工单") || strings.Contains(resp.Question, "已创建") {
		t.Fatalf("stale trigger reply must not carry stale model content: %+v", resp)
	}
	if _, err := os.Stat(dump); !os.IsNotExist(err) {
		t.Fatalf("model must not run for a stale trigger (stat err=%v)", err)
	}
}

// ---------------------------------------------------------------------------
// 2) Cross-turn recovery bounds, two ends, partial/failed reads
// ---------------------------------------------------------------------------

// Full scoped main-discussion bootstrap (#998): a truncated window is
// backfilled completely from the archive — no 20/60 bound, no omitted
// middle; exhausting the paging budget would be a reported gap, never a
// silent trim. A short ordinary round stays read-free.
func TestRecoveryPreservesBothEndsAndAppliesBounds(t *testing.T) {
	const total = 1300
	original := "原始约定：复制地址栏就能直达对应的项目和工单页面"
	oldSuggestion := "早期建议：先硬编码示例域名并自动跳到默认页"
	correction := "最新更正：示例域名只作说明不得硬编码，分享页子组件核实后再写"
	records := make([]protocol.IntakeRecord, 0, total)
	for seq := int64(1); seq <= total; seq++ {
		text := fmt.Sprintf("中间历史消息-%d", seq)
		role, dir := "user", "in"
		if seq%2 == 0 {
			role, dir = "assistant", "out"
		}
		switch seq {
		case 1:
			text = original
		case 2:
			text, role, dir = oldSuggestion, "assistant", "out"
		case 1270:
			text = correction
		}
		records = append(records, msgRecord(fmt.Sprintf("m%04d", seq), seq, dir, role, text))
	}
	// The request carries the last 20 window messages plus 5 dropped turns
	// the Connector already included.
	hist := make([]message, 0, 25)
	for seq := int64(1276); seq <= total; seq++ {
		role := "user"
		if seq%2 == 0 {
			role = "assistant"
		}
		text := fmt.Sprintf("中间历史消息-%d", seq)
		if seq == 1270 {
			text = correction
		}
		hist = append(hist, message{ID: fmt.Sprintf("m%04d", seq), Seq: seq, Role: role, Text: text})
	}
	q := dialog.Request{
		Scope: "s", Project: "demo", ArchiveToken: "at-test", IntakeScope: testArchiveScope(),
		Messages: nil,
	}
	reader := &fakeArchiveReader{records: records}
	rec := recoverConversation(context.Background(), reader, nil, q, hist, false, false, 0, "")
	joinedNotes := strings.Join(rec.Notes, " ")
	if !strings.Contains(joinedNotes, "已回查") || !strings.Contains(joinedNotes, "1275 条") {
		t.Fatalf("recovery must report the full backfill honestly: %v", rec.Notes)
	}
	if strings.Contains(joinedNotes, "省略历史中段") {
		t.Fatalf("no middle may be omitted under full bootstrap: %v", rec.Notes)
	}
	// Every message of the conversation is present exactly once, in
	// chronological order — including the earliest agreement and the
	// mid-conversation correction the old 20/60 window used to drop.
	if len(rec.Hist) != total {
		t.Fatalf("full bootstrap must recover all %d messages, got %d", total, len(rec.Hist))
	}
	seenText := map[string]int{}
	for _, m := range rec.Hist {
		seenText[m.Text]++
	}
	if seenText[original] != 1 {
		t.Fatalf("early original agreement must be preserved exactly once: %d", seenText[original])
	}
	if seenText[correction] != 1 {
		t.Fatalf("recent archived correction just outside the window must be preserved: %d", seenText[correction])
	}
	if seenText[oldSuggestion] != 1 {
		t.Fatalf("early suggestion must be recovered once for correction ordering: %d", seenText[oldSuggestion])
	}
	// Chronological order: original < old suggestion < correction < window.
	idx := func(text string) int {
		for i, m := range rec.Hist {
			if m.Text == text {
				return i
			}
		}
		return -1
	}
	if !(idx(original) < idx(oldSuggestion) && idx(oldSuggestion) < idx(correction)) {
		t.Fatalf("recovered history must stay chronological: orig=%d sug=%d corr=%d", idx(original), idx(oldSuggestion), idx(correction))
	}
	if len(reader.queries) > 10 {
		t.Fatalf("recovery reads must stay bounded: %d queries %v", len(reader.queries), reader.queries)
	}
	// A short history reads no archived messages: the recent window was not
	// truncated, so only on-demand call-evidence recovery may run.
	short := hist[len(hist)-5:]
	reader2 := &fakeArchiveReader{records: records}
	rec2 := recoverConversation(context.Background(), reader2, nil, q, short, false, false, 0, "")
	for _, query := range reader2.queries {
		if strings.Contains(query, "kind="+protocol.IntakeKindMessage) {
			t.Fatalf("short history must not read archived messages: %v", reader2.queries)
		}
	}
	if len(rec2.Hist) != 5 {
		t.Fatalf("short history changed: %d", len(rec2.Hist))
	}
	// The same short history without archive credentials makes zero archive
	// requests at all: carried history is usable without authentication.
	reader3 := &fakeArchiveReader{records: records}
	unauthQ := q
	unauthQ.ArchiveToken = ""
	unauthQ.IntakeScope = nil
	rec3 := recoverConversation(context.Background(), reader3, nil, unauthQ, short, false, false, 0, "")
	if reader3.calls != 0 {
		t.Fatalf("unauthenticated short history must make zero archive requests: %d", reader3.calls)
	}
	if len(rec3.Evidence) != 0 {
		t.Fatalf("unauthenticated short history must stay read-free and unblocked: %+v", rec3)
	}
	// A full carried window without archive credentials also makes zero
	// archive requests and keeps the carried history usable (#949 Start
	// compatibility defect: 21 carried messages must not invoke
	// ArchiveRecords unauthenticated).
	reader4 := &fakeArchiveReader{records: records}
	full := hist[len(hist)-21:]
	if len(full) != 21 {
		t.Fatalf("fixture must carry 21 messages: %d", len(full))
	}
	rec4 := recoverConversation(context.Background(), reader4, nil, unauthQ, full, false, false, 0, "")
	if reader4.calls != 0 {
		t.Fatalf("unauthenticated full window must make zero archive requests: %d", reader4.calls)
	}
	if len(rec4.Hist) != 21 {
		t.Fatalf("unauthenticated full window must keep carried history without gaps: %+v", rec4)
	}
}

// Archived-message backfill failures are non-blocking gaps (notes only):
// missing discussion memory degrades the prompt but never pauses a write
// by itself. Usable window and dropped request messages survive.
func TestRecoveryFailureKeepsUsableDataAndReportsGaps(t *testing.T) {
	original := "原始约定：复制地址栏直达工单页面"
	recent := "近期更正：示例域名只作说明"
	var window []message
	for i := 0; i < recentWindow; i++ {
		window = append(window, message{ID: fmt.Sprintf("w%02d", i), Seq: int64(1281 + i), Role: "user", Text: fmt.Sprintf("近期消息%d", i)})
	}
	var dropped []message
	for i := 0; i < 5; i++ {
		dropped = append(dropped, message{ID: fmt.Sprintf("d%d", i), Seq: int64(1276 + i), Role: "user", Text: fmt.Sprintf("请求已带出的历史%d", i)})
	}
	dropped[4].Text = recent
	hist := append(append([]message(nil), dropped...), window...)
	q := dialog.Request{Scope: "s", Project: "demo", ArchiveToken: "at-test", IntakeScope: testArchiveScope()}
	reader := &fakeArchiveReader{err: &intakeapi.Failure{Operation: "archive/records", Reason: "upstream HTTP 502"}}
	rec := recoverConversation(context.Background(), reader, nil, q, hist, false, false, 0, "")
	noteText := strings.Join(rec.Notes, " ")
	if !strings.Contains(noteText, "回读失败") || !strings.Contains(noteText, "upstream HTTP 502") {
		t.Fatalf("gap must be reported with bounded redacted cause: %v", rec.Notes)
	}
	if strings.Contains(noteText, "\n") {
		t.Fatalf("notes must stay single-line: %q", noteText)
	}
	joined := ""
	for _, m := range rec.Hist {
		joined += m.Text + "\n"
	}
	if !strings.Contains(joined, recent) || strings.Count(joined, "近期消息") != recentWindow {
		t.Fatalf("failed recovery must keep usable window and dropped request messages: %s", joined)
	}
	// A reader failure without a Failure envelope must not leak raw text.
	reader2 := &fakeArchiveReader{err: errors.New("connection refused secret-token")}
	rec2 := recoverConversation(context.Background(), reader2, nil, q, hist, false, false, 0, "")
	allNotes := strings.Join(rec2.Notes, " ")
	if strings.Contains(allNotes, "secret-token") {
		t.Fatalf("raw error leaked into gap note: %q", allNotes)
	}
	if !strings.Contains(allNotes, "读取失败（原因未明）") {
		t.Fatalf("unknown failure must still report an honest non-blocking gap: %v", rec2.Notes)
	}
	// Partial error: the early page read succeeded, the later read failed;
	// earlier usable messages must survive alongside the gap.
	var partial []protocol.IntakeRecord
	partial = append(partial, msgRecord("old-agree", 1, "in", "user", original))
	for i := 2; i <= 230; i++ {
		partial = append(partial, msgRecord(fmt.Sprintf("old-%d", i), int64(i), "in", "user", fmt.Sprintf("旧消息%d", i)))
	}
	reader3 := &fakeArchiveReader{records: partial, err: &intakeapi.Failure{Operation: "archive/records", Reason: "upstream HTTP 503"}, failAfter: 1}
	rec3 := recoverConversation(context.Background(), reader3, nil, q, hist, false, false, 0, "")
	joined3 := ""
	for _, m := range rec3.Hist {
		joined3 += m.Text + "\n"
	}
	if !strings.Contains(joined3, original) || !strings.Contains(joined3, recent) {
		t.Fatalf("partial error must keep already-read early data and usable window: %s", joined3)
	}
	if !strings.Contains(strings.Join(rec3.Notes, " "), "503") {
		t.Fatalf("partial failure cause must be reported: %v", rec3.Notes)
	}
}

// ---------------------------------------------------------------------------
// 3) Archived repository tool evidence: provenance, verification, bounds
// ---------------------------------------------------------------------------

func TestRecoverRepositoryEvidenceVerifiesCurrentSnapshot(t *testing.T) {
	appPath := "apps/web-console/src/App.tsx"
	archived := "export default function App() { return <Routes><ShareRoute/></Routes> } // TAILMARK"
	current := "export default function App() { return <Routes><ShareRoute/></Routes> } // TAILMARK"
	// A long history is needed to trigger recovery; the tool call itself is
	// archived evidence from an earlier round.
	var hist []message
	for i := 0; i < recentWindow; i++ {
		hist = append(hist, message{ID: fmt.Sprintf("h%02d", i), Seq: int64(101 + i), Role: "user", Text: fmt.Sprintf("讨论 App.tsx 的路由入口 %d", i)})
	}
	call := callRecord("m-early:call:01:discussion", 51, "2026-12-26T06:00:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `","start":1}`, Output: toolOutput(archived, false)})
	q := dialog.Request{Scope: "s", Project: "demo", ArchiveToken: "at-test", IntakeScope: testArchiveScope()}

	t.Run("verified identical", func(t *testing.T) {
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{call}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: current}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Status != "verified" || rec.Evidence[0].Tool != "cv_read" || rec.Evidence[0].Path != appPath {
			t.Fatalf("unexpected evidence: %+v", rec.Evidence)
		}
		it := rec.Evidence[0]
		if it.CallKey != "m-early:call:01:discussion" || it.CallSeq != 51 || it.CallTime != "2026-12-26T06:00:00Z" || it.CallModel != "scripted-model" || it.CallCLI != "scripted-cli" {
			t.Fatalf("provenance lost: %+v", it)
		}
		if it.ArchivedDigest == "" || it.CurrentDigest != it.ArchivedDigest {
			t.Fatalf("version digests missing/mismatched: %+v", it)
		}
		if len(src.reads) == 0 || src.reads[0] != appPath {
			t.Fatalf("current source access must verify the archived path: %v", src.reads)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		for _, want := range []string{
			"## Recovered Repository Evidence",
			"### cv_read 读取文件 " + appPath,
			"call=m-early:call:01:discussion seq=51 time=2026-12-26T06:00:00Z",
			"model=scripted-model cli=scripted-cli",
			"已核实，与当前项目快照一致（版本相同）",
			"sha256:" + it.ArchivedDigest,
			"助手文字断言不是已核实证据",
		} {
			if !strings.Contains(raw, want) {
				t.Fatalf("evidence prompt missing %q: %s", want, raw)
			}
		}
	})

	t.Run("version changed uses current snapshot", func(t *testing.T) {
		changed := "export default function App() { return <Routes><NewShareRoute/></Routes> } // CURRENT"
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{call}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: changed}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Status != "changed" || rec.Evidence[0].Current != changed {
			t.Fatalf("expected changed evidence with current result: %+v", rec.Evidence)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		for _, want := range []string{
			"版本已变化",
			"归档结果仅作历史来源",
			"当前快照结果为准",
			"<NewShareRoute/>",
		} {
			if !strings.Contains(raw, want) {
				t.Fatalf("changed evidence prompt missing %q: %s", want, raw)
			}
		}
	})

	t.Run("source verification failure is unverified: notes on ordinary rounds", func(t *testing.T) {
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{call}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: current}, fail: map[string]bool{appPath: true}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Status != "unverified" {
			t.Fatalf("failed current verification must be unverified: %+v", rec.Evidence)
		}
		if !strings.Contains(strings.Join(rec.Notes, " "), "核实归档证据失败") {
			t.Fatalf("verification gap must stay visible in the notes: %v", rec.Notes)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		if !strings.Contains(raw, "未核实") || strings.Contains(raw, "已核实，与当前项目快照一致（版本相同）") {
			t.Fatalf("unverified evidence must not claim verification: %s", raw)
		}
	})

	t.Run("previously declared but irrelevant archived gap never gates the write (#995)", func(t *testing.T) {
		startQ := q
		startQ.Start = true
		// The archived read once declared itself creation evidence, but it is
		// no longer relevant to the current write. Its snapshot verification
		// failure stays a visible unverified note; an old declaration never
		// becomes a current-round barrier.
		declared := callRecord("m-early:call:02:discussion", 52, "2026-12-26T06:00:00Z", "scripted-model", "scripted-cli",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `","start":1,"operations":["create"]}`, Output: toolOutput(archived, false)})
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{declared}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: current}, fail: map[string]bool{appPath: true}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, startQ, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Status != "unverified" {
			t.Fatalf("previously declared evidence must stay honest unverified: %+v", rec.Evidence)
		}
		if !strings.Contains(strings.Join(rec.Notes, " "), "核实归档证据失败") {
			t.Fatalf("the gap must stay visible as a bounded note: %v", rec.Notes)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		if strings.Contains(raw, "不会提交草稿或建单") {
			t.Fatalf("an archived gap must never render as a write barrier: %s", raw)
		}
	})

	t.Run("undeclared archival verification failure never blocks an operation round (#995)", func(t *testing.T) {
		startQ := q
		startQ.Start = true
		// The archived read is exploratory (no operations marker): an
		// unrelated or legacy read whose snapshot verification fails stays a
		// visible note and never pauses the write by itself.
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{call}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: current}, fail: map[string]bool{appPath: true}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, startQ, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Status != "unverified" {
			t.Fatalf("undeclared unverified evidence must stay honest: %+v", rec.Evidence)
		}
		if !strings.Contains(strings.Join(rec.Notes, " "), "核实归档证据失败") {
			t.Fatalf("the gap must stay visible in the notes: %v", rec.Notes)
		}
	})

	t.Run("ranged-read identity keeps line-scoped provenance (#998)", func(t *testing.T) {
		// Two reads of one path from different starts are two distinct
		// targets: the later whole-file read must not erase the earlier
		// line-scoped evidence, and both keep their own verification.
		wide := callRecord("call-wide", 60, "2026-12-26T06:10:00Z", "m", "c",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `","start":1}`, Output: toolOutput(archived, false)})
		lines := callRecord("call-lines", 50, "2026-12-26T06:00:00Z", "m", "c",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `","start":40}`, Output: toolOutput(archived, false)})
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{lines, wide}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: current}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		if len(rec.Evidence) != 2 {
			t.Fatalf("both ranges must stay separate evidence: %+v", rec.Evidence)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		if !strings.Contains(raw, "### cv_read 读取文件 "+appPath+"（自第 40 行起）") {
			t.Fatalf("line-scoped evidence must keep its range in the label: %s", raw)
		}
		if strings.Count(raw, "已核实，与当前项目快照一致（版本相同）") != 2 {
			t.Fatalf("each range must be verified on its own: %s", raw)
		}
	})

	t.Run("start parsed once from full Input before clipping (#998)", func(t *testing.T) {
		// The stored display Input is clipped at 300 runes; the start line
		// sits beyond the clip boundary in the full archived Input, so
		// verification, identity and label must use the value parsed once
		// from the full Input.
		longPath := "very/deeply/nested/" + strings.Repeat("segment/", 40) + "target.go"
		if len(longPath) <= 300 {
			t.Fatalf("fixture path must exceed the display clip bound: %d", len(longPath))
		}
		longCall := callRecord("call-long", 70, "2026-12-26T06:20:00Z", "m", "c",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + longPath + `","start":276}`, Output: toolOutput(archived, false)})
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{longCall}}
		src := &fakeEvidenceSource{files: map[string]string{longPath: current}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Status != "verified" || rec.Evidence[0].Start != 276 {
			t.Fatalf("start must be parsed from the full Input and drive verification: %+v", rec.Evidence)
		}
		if len(src.reads) == 0 || src.reads[0] != longPath {
			t.Fatalf("current snapshot read must target the full path: %v", src.reads)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		if !strings.Contains(raw, "### cv_read 读取文件 "+longPath+"（自第 276 行起）") {
			t.Fatalf("label must carry the start parsed from the full Input: %s", raw)
		}
	})

	t.Run("no literal evidence filtering and no count cap (#995)", func(t *testing.T) {
		// The user discussed auth middleware without ever naming the file;
		// the old literal filter dropped this read and the #995 issue body
		// then wrongly claimed the auth entry was unverified.
		authPath := "apps/internal/server/http.go"
		var records []protocol.IntakeRecord
		for i := 1; i <= 12; i++ {
			records = append(records, callRecord(fmt.Sprintf("call-%02d", i), int64(i), "t", "m", "c",
				protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"doc` + fmt.Sprint(i) + `.md"}`, Output: toolOutput("文档内容", false)}))
		}
		records = append(records, callRecord("auth-call", 99, "2026-12-26T06:00:00Z", "m", "c",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + authPath + `","start":1}`, Output: toolOutput(current, false)}))
		reader := &fakeArchiveReader{records: records}
		src := &fakeEvidenceSource{files: map[string]string{authPath: current}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		foundAuth := false
		for _, it := range rec.Evidence {
			if it.Path == authPath && it.Status == "verified" {
				foundAuth = true
			}
		}
		if !foundAuth {
			t.Fatalf("archived auth-source evidence must survive without literal filtering (#995): %+v", rec.Evidence)
		}
		if len(rec.Evidence) != 13 {
			t.Fatalf("no evidence count cap may drop archived reads (#998): got %d", len(rec.Evidence))
		}
	})

	t.Run("assistant assertion alone is not evidence", func(t *testing.T) {
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{
			msgRecord("m-assist", 50, "out", "assistant", "我已核实 App.tsx 的路由读取方式，子页也已确认"),
		}}
		histWithClaim := append([]message{{ID: "m-assist-claim", Seq: 1, Role: "assistant", Text: "我已核实 App.tsx，子页也已确认"}}, hist[:recentWindow-1]...)
		for i := range histWithClaim {
			if i > 0 {
				histWithClaim[i].Seq = int64(101 + i)
			}
		}
		rec := recoverConversation(context.Background(), reader, nil, q, histWithClaim, false, false, 0, "")
		if len(rec.Evidence) != 0 {
			t.Fatalf("archived assistant text must not become tool evidence: %+v", rec.Evidence)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		if strings.Contains(raw, "### cv_read") {
			t.Fatalf("no archived tool call exists to render: %s", raw)
		}
		if !strings.Contains(raw, "Assistant:\n> 我已核实 App.tsx") {
			t.Fatalf("assistant assertion must stay an assistant claim: %s", raw)
		}
	})

	t.Run("bounded result and failed archived tool", func(t *testing.T) {
		long := strings.Repeat("x", 2500) + "TAILMARK"
		longCall := callRecord("m-long:call:01:discussion", 52, "t", "m", "c",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `"}`, Output: toolOutput(long, false)},
			protocol.IntakeToolCall{Name: "cv_material", Input: `{"id":"m1"}`, Output: toolOutput("secret material", false)},
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"missing.ts"}`, Output: toolOutput("failed read", true)})
		reader := &fakeArchiveReader{records: []protocol.IntakeRecord{longCall}}
		src := &fakeEvidenceSource{files: map[string]string{appPath: long}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		if len(rec.Evidence) != 1 || rec.Evidence[0].Tool != "cv_read" {
			t.Fatalf("only successful repository evidence should be kept: %+v", rec.Evidence)
		}
		raw := buildDiscussPromptWithContext("demo", rec.Hist, nil, rec)
		if strings.Contains(raw, "TAILMARK") {
			t.Fatalf("archived result excerpt must be bounded: %s", raw)
		}
		if strings.Contains(raw, "failed read") || strings.Contains(raw, "secret material") {
			t.Fatalf("failed/non-repo tool results must not become evidence: %s", raw)
		}
	})
}

// ---------------------------------------------------------------------------
// 4) #946 long-history acceptance with full body and actual counts
// ---------------------------------------------------------------------------

const expectedShareBody = `## Problem & Evidence
- #946 讨论中的分享诉求：复制地址栏就能让别人打开对应的项目和工单页面，刷新后留在原页
- 示例域名 https://demo.example.com/ 仅用于说明，不作为硬编码约束
- 已核实：apps/web-console/src/App.tsx 的路由读取方式（归档 cv_read 工具结果与当前项目快照一致）
- 未核实：分享页子组件边界尚未读取当前源码，按未知处理

## Goal
- 复制分享链接直达对应项目和工单页面；同址刷新保留当前页面
- 切换项目或工单后直接复制当前地址栏，同样直达对应页面
- 其他有权限的成员打开同一链接同样直达，无需额外入口
- 路由解析以 URL 为入口；示例域名仅作说明，不升级为固定约束

## Non-goals
- 不将示例域名硬编码为硬性约束
- 不把未核实的子页边界写成已确认事实

## Acceptance Criteria
- [ ] 直接打开分享链接直达对应项目和工单页面
- [ ] 目标页面内刷新仍留在原页面
- [ ] 切换项目或工单后直接复制当前地址栏，打开后直达对应页面
- [ ] 其他有权限的成员打开同一链接同样直达，刷新后留在原页面
- [ ] 推荐在已核实的 App.tsx 路由入口上实现；子页边界核实前标为未确认`

func shareLongHistoryFixture(t *testing.T) ([]protocol.IntakeRecord, []dialog.Message, []message) {
	t.Helper()
	// 归档原话覆盖 #946/#949 的全部验收点：直达、刷新留页、切换项目或
	// 工单后复制当前地址栏、其他有权限的人打开链接、示例域名仅作说明。
	original := "分享诉求：复制地址栏 https://demo.example.com/ 就能直达对应的项目和工单页面，刷新后留在原页；切换项目或工单后直接复制当前地址栏也要直达对应页面；其他有权限的人打开链接同样直达；示例域名仅作说明"
	oldSuggestion := "建议先硬编码示例域名并做路由跳转；我已核实 App.tsx，子页也已核实"
	correction := "更正：示例域名只作说明不得硬编码；分享页子组件未核实前不要写成已确认；App.tsx 的路由读取方式已核实"
	appTSX := "export default function App() {\n  const params = new URLSearchParams(window.location.search);\n  return <ShareRoute project={params.get('project')} issue={params.get('issue')} />;\n}"
	type msgSpec struct {
		seq  int64
		role string
		text string
	}
	specs := []msgSpec{
		{1000, "user", original},
		{2000, "assistant", oldSuggestion},
	}
	for i := 3; i <= 8; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		specs = append(specs, msgSpec{int64(i * 1000), role, fmt.Sprintf("中期讨论消息-%d", i)})
	}
	specs = append(specs, msgSpec{9000, "user", correction})
	for i := 10; i <= 29; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		text := fmt.Sprintf("近期上下文-%d：复制地址栏直达对应项目和工单页面", i)
		if i == 28 {
			text = "按最初说好的分享链接范围继续，示例域名只作说明"
		}
		specs = append(specs, msgSpec{int64(i * 1000), role, text})
	}
	specs = append(specs, msgSpec{30000, "assistant", "范围已经清楚，可点击开始开发。"})
	records := []protocol.IntakeRecord{
		attRecord("att-mat-9", "share.png"),
		callRecord("m-orig:call:01:discussion", 1001, "2026-12-26T06:00:00Z", "scripted-model", "scripted-cli",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"apps/web-console/src/App.tsx","start":1,"operations":["create"]}`, Output: toolOutput(appTSX, false)}),
	}
	var winMsgs []dialog.Message
	for _, sp := range specs {
		dir := "in"
		if sp.role == "assistant" {
			dir = "out"
		}
		var atts []string
		var msgAtts []dialog.Attachment
		if sp.seq == 1000 {
			atts = []string{"att-mat-9"}
			msgAtts = []dialog.Attachment{{ID: "mat-9", Name: "share.png", ContentType: "image/png", Size: 12}}
		}
		records = append(records, msgRecord(fmt.Sprintf("m-%d", sp.seq), sp.seq, dir, sp.role, sp.text, atts...))
		msgAtts = nil // window carries no material bytes; attachment is recovered from archive
		winMsgs = append(winMsgs, dialog.Message{ID: fmt.Sprintf("m-%d", sp.seq), Seq: sp.seq, Role: sp.role, Text: sp.text, Attachments: msgAtts})
	}
	// The Connector window is the last 21 messages (Start round includes
	// the assistant readiness reply).
	window21 := append([]dialog.Message(nil), winMsgs[len(winMsgs)-21:]...)
	var hist []message
	for _, m := range window21 {
		hist = append(hist, message{ID: m.ID, Seq: m.Seq, Role: m.Role, Text: m.Text, Attachments: m.Attachments})
	}
	return records, window21, hist
}

func TestShareRequestGenerationOverLongHistory(t *testing.T) {
	records, window21, _ := shareLongHistoryFixture(t)
	appTSX := "export default function App() {\n  const params = new URLSearchParams(window.location.search);\n  return <ShareRoute project={params.get('project')} issue={params.get('issue')} />;\n}"
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"apps/web-console/src/App.tsx": appTSX})
	backend.setRecords(records...)
	createArgs, err := json.Marshal(map[string]any{"title": "分享链接直达对应项目和工单页面", "body": expectedShareBody})
	if err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: string(createArgs)},
	}, "已创建工单，可以在工单中继续。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-share-long", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 30000,
		ArchiveToken: "at-share", IntakeScope: &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-share", Project: "demo"},
		Messages: window21,
	}
	if len(q.Messages) != 21 {
		t.Fatalf("fixture must model the 21-message connector window: %d", len(q.Messages))
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("authorized start round must not conflict: %+v", resp)
	}
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("actual create count = %d, want exactly 1: %+v", len(creates), creates)
	}
	got := creates[0]
	if got.Project != "demo" || got.Title != "分享链接直达对应项目和工单页面" || got.Body != expectedShareBody || got.RequestID == "" {
		t.Fatalf("written issue mismatch:\ngot title=%q body=\n%s\nwant body=\n%s", got.Title, got.Body, expectedShareBody)
	}
	if resp.Draft == nil || resp.Draft.RequestID != got.RequestID {
		t.Fatalf("response draft must match the created candidate: %+v", resp.Draft)
	}
	if backend.archiveReads() == 0 || backend.sourceCallsFor("read") == 0 {
		t.Fatalf("long-history recovery must read archive and current source: archive=%d sourceRead=%d", backend.archiveReads(), backend.sourceCallsFor("read"))
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	original := "分享诉求：复制地址栏 https://demo.example.com/ 就能直达对应的项目和工单页面，刷新后留在原页；切换项目或工单后直接复制当前地址栏也要直达对应页面；其他有权限的人打开链接同样直达；示例域名仅作说明"
	oldSuggestion := "建议先硬编码示例域名并做路由跳转；我已核实 App.tsx，子页也已核实"
	correction := "更正：示例域名只作说明不得硬编码；分享页子组件未核实前不要写成已确认；App.tsx 的路由读取方式已核实"
	for _, want := range []string{
		"## Recovery Notes",
		"已回查",
		"User:\n> " + original,
		"Assistant:\n> " + oldSuggestion,
		"User:\n> " + correction,
		"Assistant:\n> 范围已经清楚，可点击开始开发。",
		"## Recovered Repository Evidence",
		"### cv_read 读取文件 apps/web-console/src/App.tsx",
		"call=m-orig:call:01:discussion seq=1001 time=2026-12-26T06:00:00Z",
		"model=scripted-model cli=scripted-cli",
		"已核实，与当前项目快照一致（版本相同）",
		"new URLSearchParams(window.location.search)",
		"助手文字断言不是已核实证据",
		"material_id=mat-9",
		"share.png",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("long-history generation prompt missing %q: %s", want, prompt)
		}
	}
	if strings.Contains(prompt, "User:\n> "+oldSuggestion) || strings.Contains(prompt, "User:\n> 范围已经清楚") {
		t.Fatalf("assistant messages must never render as User: %s", prompt)
	}
	if strings.Index(prompt, correction) < strings.Index(prompt, oldSuggestion) {
		t.Fatalf("latest user correction must follow the older suggestion: %s", prompt)
	}
	if strings.Count(prompt, "### cv_read") != 1 {
		t.Fatalf("only the archived App.tsx read should be verified evidence (subpage unread): %s", prompt)
	}
	// Example domain stays illustrative, not a hardcoded constraint.
	if !strings.Contains(got.Body, "示例域名 https://demo.example.com/ 仅用于说明，不作为硬编码约束") {
		t.Fatalf("example domain must stay illustrative in the written body: %s", got.Body)
	}
	// The response must not surface a gap for a fully verified round.
	if resp.Question != "" && strings.Contains(resp.Question, "未创建") {
		t.Fatalf("verified start round must not report a write gap: %+v", resp)
	}
}

func TestShareRequestVersionAndGapCases(t *testing.T) {
	records, window21, _ := shareLongHistoryFixture(t)
	appPath := "apps/web-console/src/App.tsx"
	currentApp := "export default function App() { return <Routes><NewShareRoute/></Routes> } // CURRENT"
	archivedApp := "export default function App() {\n  const params = new URLSearchParams(window.location.search);\n  return <ShareRoute project={params.get('project')} issue={params.get('issue')} />;\n}"

	newBackend := func(t *testing.T) (*issueTestBackend, string) {
		backend, srv := newIssueTestBackend(t, "demo")
		return backend, srv
	}

	t.Run("version change is verified against current snapshot and written once", func(t *testing.T) {
		backend, srv := newBackend(t)
		backend.setSource(map[string]string{appPath: currentApp})
		backend.setRecords(records...)
		body := expectedShareBody + "\n- 版本变化：归档 App.tsx 为旧版本，已按当前项目快照核实后修正"
		createArgs, _ := json.Marshal(map[string]any{"title": "分享链接直达对应项目和工单页面", "body": body})
		dump := filepath.Join(t.TempDir(), "prompt.txt")
		t.Setenv("PROMPT_DUMP", dump)
		script := issueTestPromptDumpScript(t, []issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_create_issue", args: string(createArgs)},
		}, "已按当前快照核实并创建工单。")
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-share-version", Project: "demo", NextVersion: 1,
			Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 30000,
			ArchiveToken: "at-share", IntakeScope: &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-share", Project: "demo"},
			Messages: window21,
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		if resp.Conflict != "" {
			t.Fatalf("version change verified against current snapshot must proceed: %+v", resp)
		}
		creates := backend.createLog()
		if len(creates) != 1 || creates[0].Body != body {
			t.Fatalf("actual create count/body mismatch: %+v", creates)
		}
		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatal(err)
		}
		prompt := string(raw)
		for _, want := range []string{
			"版本已变化",
			"归档结果仅作历史来源",
			"当前快照结果为准",
			"<NewShareRoute/>",
			"<ShareRoute project=", // archived version still shown as provenance
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("version-change prompt missing %q: %s", want, prompt)
			}
		}
	})

	t.Run("archival scan failure is a non-blocking gap; the write gate stays with declared reads (#995)", func(t *testing.T) {
		// An unrelated archival failure (the history scan failing) must not
		// pause the whole Start: the round proceeds on the usable window,
		// reports the gap honestly, and the write gate remains with the
		// current round's own declared reads (roundGuard).
		backend, srv := newBackend(t)
		backend.setSource(map[string]string{appPath: currentApp})
		backend.setRecords(records...)
		backend.setFailArchiveRecords(true)
		createArgs, _ := json.Marshal(map[string]any{"title": "分享链接直达对应项目和工单页面", "body": expectedShareBody})
		dump := filepath.Join(t.TempDir(), "prompt.txt")
		t.Setenv("PROMPT_DUMP", dump)
		script := issueTestPromptDumpScript(t, []issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_create_issue", args: string(createArgs)},
		}, "已创建。")
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-share-gap", Project: "demo", NextVersion: 1,
			Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 30000,
			ArchiveToken: "at-share", IntakeScope: &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-share", Project: "demo"},
			Messages: window21,
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		creates := backend.createLog()
		if len(creates) != 1 || creates[0].Body != expectedShareBody {
			t.Fatalf("an unrelated archival failure must not block the confirmed write: %+v", creates)
		}
		if resp.Question != "" && strings.Contains(resp.Question, "未创建工单") {
			t.Fatalf("non-blocking archival gap must not pause the write: %+v", resp)
		}
		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatal(err)
		}
		prompt := string(raw)
		usable := "按最初说好的分享链接范围继续，示例域名只作说明"
		for _, want := range []string{"## Recovery Notes", "回读失败", "upstream HTTP 502", usable} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("archive-failure prompt missing %q: %s", want, prompt)
			}
		}
		if strings.Contains(prompt, "示例域名仅作说明") {
			// The early original agreement is not fabricated when its read
			// failed; only usable recent content is present.
			t.Fatalf("failed archive read must not invent unrecovered original history: %s", prompt)
		}
	})

	t.Run("previously declared archived verification failure stays a note and writes once (#995)", func(t *testing.T) {
		backend, srv := newBackend(t)
		backend.setSource(map[string]string{appPath: currentApp})
		backend.setFailSourcePath(appPath)
		backend.setRecords(records...)
		createArgs, _ := json.Marshal(map[string]any{"title": "不应写入", "body": expectedShareBody})
		dump := filepath.Join(t.TempDir(), "prompt.txt")
		t.Setenv("PROMPT_DUMP", dump)
		script := issueTestPromptDumpScript(t, []issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_create_issue", args: string(createArgs)},
		}, "已创建。")
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-share-verify-gap", Project: "demo", NextVersion: 1,
			Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 30000,
			ArchiveToken: "at-share", IntakeScope: &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-share", Project: "demo"},
			Messages: window21,
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		creates := backend.createLog()
		if len(creates) != 1 || creates[0].Body != expectedShareBody {
			t.Fatalf("a stale archived declaration must never gate the confirmed write: %+v", creates)
		}
		if resp.Question != "" && strings.Contains(resp.Question, "未创建工单") {
			t.Fatalf("an archived verification failure must not pause the write: %+v", resp)
		}
		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatal(err)
		}
		prompt := string(raw)
		if !strings.Contains(prompt, "未核实") || strings.Contains(prompt, "已核实，与当前项目快照一致（版本相同）") {
			t.Fatalf("verification failure must not claim verified evidence: %s", prompt)
		}
		if !strings.Contains(prompt, archivedApp) && !strings.Contains(prompt, "URLSearchParams") {
			t.Fatalf("archived provenance must still be visible as unverified: %s", prompt)
		}
	})
}

// ---------------------------------------------------------------------------
// 5) Start flow: pending preview, ordinary follow-up, hold/scope change,
//    material/repository failures with usable content preserved
// ---------------------------------------------------------------------------

func TestStartRoundPendingPreviewDoesNotSilentlyWrite(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_use_draft", args: `{}`},
	}, "已提交草稿操作。")
	h := issueTestHandler(t, srv, script)
	pending := &dialog.Draft{Version: 1, RequestID: "req-preview", Title: "旧预览", Body: "旧范围正文", IssueDigest: issueDigest(nil)}
	q := dialog.Request{
		Scope: "scope-start-pending", Project: "demo", NextVersion: 2,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, Pending: pending,
		Messages: []dialog.Message{
			{ID: "m-old", Seq: 1, Role: "user", Text: "先出个预览"},
			{ID: "m-new", Seq: 2, Role: "user", Text: "先暂缓，范围改成分享链接直达"},
			{ID: "m-reply", Seq: 3, Role: "assistant", Text: "你先确认是否要改。"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("start click with an already pending preview must not silently write: %+v", creates)
	}
	if resp.Draft != nil || resp.Question == "" || !strings.Contains(resp.Question, "没有对草稿做操作") {
		t.Fatalf("pending preview action without current user words must be refused: %+v", resp)
	}
}

// Corrected verification (#949 Lead review): the earlier version of this
// test triggered the follow-up round with m-orig while m-follow was already
// newer, so it "passed" via the stale-trigger refusal and never exercised an
// ordinary follow-up; its fabricated Start body also described a different
// scope. This version uses a real normal conversation entry: the newest user
// message (an ordinary question) triggers the discussion round with the
// original scope carried in the window, the follow-up writes nothing, and
// the subsequent Start click writes exactly once with the original scope
// plus the follow-up answer. It also verifies explicitly that a
// scope-change/hold message and a replayed old entry cannot execute the old
// scope. Like every test in this file it drives the real Intake HTTP
// handler, a local backend and a scripted model CLI: that proves prompt
// content, guards and write counts deterministically; it does not prove
// natural LLM generation or channel UI rendering.
func TestOrdinaryFollowUpThenStartWritesConfirmedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	// First round: a real ordinary follow-up question is the newest user
	// message and the round trigger; the original scope stays in the window.
	// The scripted discussion model only answers the question.
	scriptTalk := issueTestToolScript(t, nil, "入口标题可以先用项目名，范围不变。")
	backend.setItems("demo")
	h := issueTestHandler(t, srv, scriptTalk)
	q := dialog.Request{
		Scope: "scope-followup", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-follow"},
		Messages: []dialog.Message{
			{ID: "m-orig", Seq: 1000, Role: "user", Text: "复制地址栏直达对应的项目和工单页面"},
			{ID: "m-a", Seq: 2000, Role: "assistant", Text: "建议先做路由参数解析"},
			{ID: "m-follow", Seq: 3000, Role: "user", Text: "入口标题用什么比较好？"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if len(backend.createLog()) != 0 || resp.Draft != nil || resp.Question == "" {
		t.Fatalf("ordinary follow-up must not create or draft: %+v creates=%+v", resp, backend.createLog())
	}

	// A scope-change/hold message after the follow-up must not execute the
	// old entry: its own round is refused by the independent authorization
	// judge (zero writes), and replaying the old trigger cannot run either —
	// it is overtaken by newer user messages and fails closed as stale.
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine only whether\"*)\n    printf '不授权。'\n    ;;\n  *)\n")
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: `{"title":"越权写入","body":"## Goal\n- 不应写入"}`},
	} {
		payload := issueTestRPC(t, i+1, c.name, c.args)
		fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n", issueTestShellQuote(payload))
	}
	b.WriteString("    printf '已提交。'\n    ;;\nesac\n")
	scriptHold := issueTestWriteScript(t, "model.sh", b.String())
	hHold := issueTestHandler(t, srv, scriptHold)
	qHold := dialog.Request{
		Scope: "scope-followup-hold", Project: "demo", NextVersion: 2,
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-hold"},
		Messages: []dialog.Message{
			{ID: "m-orig", Seq: 1000, Role: "user", Text: "复制地址栏直达对应的项目和工单页面"},
			{ID: "m-a", Seq: 2000, Role: "assistant", Text: "建议先做路由参数解析"},
			{ID: "m-follow", Seq: 3000, Role: "user", Text: "入口标题用什么比较好？"},
			{ID: "m-a2", Seq: 4000, Role: "assistant", Text: "入口标题可以先用项目名，范围不变。"},
			{ID: "m-hold", Seq: 5000, Role: "user", Text: "先暂缓，暂时不要建单"},
		},
	}
	respHold := issueTestPostOK(t, hHold, issueTestToken, qHold)
	if len(backend.createLog()) != 0 || respHold.Draft != nil || !strings.Contains(respHold.Question, "暂时没有建单") {
		t.Fatalf("hold message must not write or draft: %+v creates=%+v", respHold, backend.createLog())
	}
	// Replaying the old entry (the original scope words as the trigger)
	// while newer user messages exist must fail closed with zero model-side
	// writes: an old authorization entry cannot execute old content.
	qOld := qHold
	qOld.Scope = "scope-followup-old-entry"
	qOld.NextVersion = 3
	qOld.Trigger = dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-orig"}
	respOld := issueTestPostOK(t, hHold, issueTestToken, qOld)
	if len(backend.createLog()) != 0 || respOld.Draft != nil || !strings.Contains(respOld.Question, "取代") {
		t.Fatalf("old entry replayed after hold must be refused stale with zero writes: %+v creates=%+v", respOld, backend.createLog())
	}

	// Then the user clicks Start: the start round has no fresh user speech,
	// keeps the original scope from history including the follow-up answer,
	// and writes exactly once with that confirmed scope (not a different
	// scope).
	createBody := "## Goal\n- 复制地址栏直达对应项目和工单页面\n- 入口标题先用项目名，范围不变"
	createArgs, _ := json.Marshal(map[string]any{"title": "分享链接直达", "body": createBody})
	scriptStart := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: string(createArgs)},
	}, "已创建工单。")
	h2 := issueTestHandler(t, srv, scriptStart)
	q2 := dialog.Request{
		Scope: "scope-followup-start", Project: "demo", NextVersion: 4,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart},
		Messages: []dialog.Message{
			{ID: "m-orig", Seq: 1000, Role: "user", Text: "复制地址栏直达对应的项目和工单页面"},
			{ID: "m-a", Seq: 2000, Role: "assistant", Text: "建议先做路由参数解析"},
			{ID: "m-follow", Seq: 3000, Role: "user", Text: "入口标题用什么比较好？"},
			{ID: "m-a2", Seq: 4000, Role: "assistant", Text: "入口标题可以先用项目名，范围不变。"},
		},
	}
	resp2 := issueTestPostOK(t, h2, issueTestToken, q2)
	if resp2.Conflict != "" {
		t.Fatalf("ordinary follow-up does not block a valid start click: %+v", resp2)
	}
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Body != createBody {
		t.Fatalf("ordinary follow-up start must write exactly once with the confirmed original scope: %+v", creates)
	}
}

func TestHoldOrScopeChangeMessageCannotAuthorize(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"hold", "先暂缓，暂时不要建单"},
		{"scope-change", "把范围改成只做分享壳子，旧的先别动"},
		{"ordinary-question", "这个入口的标题用什么比较好？"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, srv := newIssueTestBackend(t, "demo")
			// The discussion script proposes a write, while the independent
			// authorization judge refuses it (the message does not explicitly
			// ask to start).
			var b strings.Builder
			b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
			b.WriteString("  *\"Determine only whether\"*)\n    printf '不授权。'\n    ;;\n  *)\n")
			for i, c := range []issueTestTool{
				{name: "cv_prepare_issue", args: `{}`},
				{name: "cv_create_issue", args: `{"title":"越权写入","body":"## Goal\n- 不应写入"}`},
			} {
				payload := issueTestRPC(t, i+1, c.name, c.args)
				fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n", issueTestShellQuote(payload))
			}
			b.WriteString("    printf '已提交。'\n    ;;\nesac\n")
			script := issueTestWriteScript(t, "model.sh", b.String())
			h := issueTestHandler(t, srv, script)
			q := dialog.Request{
				Scope: "scope-hold-" + tc.name, Project: "demo", NextVersion: 1,
				Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-trigger"},
				Messages: []dialog.Message{
					{ID: "m-prev", Seq: 1, Role: "user", Text: "按旧范围开工吧"},
					{ID: "m-a", Seq: 2, Role: "assistant", Text: "好的。"},
					{ID: "m-trigger", Seq: 3, Role: "user", Text: tc.text},
				},
			}
			resp := issueTestPostOK(t, h, issueTestToken, q)
			if creates := backend.createLog(); len(creates) != 0 {
				t.Fatalf("%s message must not write: %+v", tc.name, creates)
			}
			if resp.Draft != nil || resp.Question == "" || !strings.Contains(resp.Question, "暂时没有建单") {
				t.Fatalf("%s message must not produce a draft or create: %+v", tc.name, resp)
			}
		})
	}
}

func TestStartRoundEvidenceFailuresBlockWriteButKeepUsable(t *testing.T) {
	title := "分享链接直达"
	body := "## Goal\n- 复制地址栏直达对应项目和工单页面"
	createArgs, _ := json.Marshal(map[string]any{"title": title, "body": body})

	t.Run("material failure blocks write, usable material stays readable", func(t *testing.T) {
		backend, srv := newIssueTestBackend(t, "demo")
		backend.setMaterials(map[string][]byte{"mat-good": []byte("可用材料：复制地址栏直达工单页面"), "mat-bad": []byte("坏材料内容")})
		backend.setFailMaterial("mat-bad")
		script, outDir := issueTestRecordedToolScript(t, []issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_material", args: `{"id":"mat-bad","operations":["create"]}`},
			{name: "cv_material", args: `{"id":"mat-good"}`},
			{name: "cv_create_issue", args: string(createArgs)},
		}, "已创建。")
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-start-material-gap", Project: "demo", NextVersion: 1,
			Trigger: dialog.Trigger{Kind: dialog.TriggerStart},
			Messages: []dialog.Message{
				{ID: "m-u", Seq: 1, Role: "user", Text: "按附件和已确认范围开工",
					Attachments: []dialog.Attachment{
						{ID: "mat-bad", Name: "broken.png", ContentType: "image/png", Size: 10},
						{ID: "mat-good", Name: "requirements.txt", ContentType: "text/plain", Size: 24},
					}},
				{ID: "m-a", Seq: 2, Role: "assistant", Text: "范围已清楚，可点击开始开发。"},
			},
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		if creates := backend.createLog(); len(creates) != 0 {
			t.Fatalf("material failure affecting confirmed scope must write zero: %+v", creates)
		}
		if resp.Draft != nil || resp.Question == "" || !strings.Contains(resp.Question, "未创建工单") || !strings.Contains(resp.Question, "读取材料失败") || !strings.Contains(resp.Question, "mat-bad") {
			t.Fatalf("material gap must be visible with zero writes: %+v", resp)
		}
		goodOut, err := os.ReadFile(filepath.Join(outDir, "3.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(goodOut), "可用材料：复制地址栏直达工单页面") {
			t.Fatalf("usable sibling material must remain readable: %s", goodOut)
		}
	})

	t.Run("repository read failure blocks write", func(t *testing.T) {
		backend, srv := newIssueTestBackend(t, "demo")
		backend.setSource(map[string]string{"README.md": "项目说明"})
		backend.setFailSourcePath("README.md")
		script := issueTestToolScript(t, []issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_read", args: `{"path":"README.md","operations":["create"]}`},
			{name: "cv_create_issue", args: string(createArgs)},
		}, "已创建。")
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-start-repo-gap", Project: "demo", NextVersion: 1,
			Trigger: dialog.Trigger{Kind: dialog.TriggerStart},
			Messages: []dialog.Message{
				{ID: "m-u", Seq: 1, Role: "user", Text: "按项目实现说明开工"},
				{ID: "m-a", Seq: 2, Role: "assistant", Text: "范围已清楚，可点击开始开发。"},
			},
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		if creates := backend.createLog(); len(creates) != 0 {
			t.Fatalf("repository read failure must write zero: %+v", creates)
		}
		if resp.Draft != nil || resp.Question == "" || !strings.Contains(resp.Question, "未创建工单") || !strings.Contains(resp.Question, "读取项目文件失败") || !strings.Contains(resp.Question, "README.md") {
			t.Fatalf("repository failure must show a visible gap: %+v", resp)
		}
	})

	t.Run("independently complete confirmed scope proceeds", func(t *testing.T) {
		backend, srv := newIssueTestBackend(t, "demo")
		backend.setMaterials(map[string][]byte{"mat-good": []byte("可用材料：复制地址栏直达工单页面")})
		script := issueTestToolScript(t, []issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_material", args: `{"id":"mat-good"}`},
			{name: "cv_create_issue", args: string(createArgs)},
		}, "已创建工单。")
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-start-complete", Project: "demo", NextVersion: 1,
			Trigger: dialog.Trigger{Kind: dialog.TriggerStart},
			Messages: []dialog.Message{
				{ID: "m-u", Seq: 1, Role: "user", Text: "按已确认范围开工",
					Attachments: []dialog.Attachment{{ID: "mat-good", Name: "requirements.txt", ContentType: "text/plain", Size: 24}}},
				{ID: "m-a", Seq: 2, Role: "assistant", Text: "范围已清楚，可点击开始开发。"},
			},
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		if resp.Conflict != "" {
			t.Fatalf("complete confirmed scope must not conflict: %+v", resp)
		}
		creates := backend.createLog()
		if len(creates) != 1 || creates[0].Title != title || creates[0].Body != body {
			t.Fatalf("independently complete scope must write exactly once with full body: %+v", creates)
		}
		if backend.materialReads() == 0 {
			t.Fatalf("successful material read must be observable")
		}
	})
}

// Compatibility regression for the #949 Start defect: the connector window
// carries up to 21 historical messages. With archive disabled (no
// ArchiveToken and no IntakeScope) a confirmed Start must make zero archive
// requests and write exactly once from the carried history alone.
func TestStartArchiveDisabledWritesOnceWithZeroArchiveRequests(t *testing.T) {
	title := "分享链接直达"
	body := "## Goal\n- 复制地址栏直达对应项目和工单页面"
	createArgs, _ := json.Marshal(map[string]any{"title": title, "body": body})
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: string(createArgs)},
	}, "已创建工单。")
	h := issueTestHandler(t, srv, script)
	var msgs []dialog.Message
	for i := 1; i <= 20; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		msgs = append(msgs, dialog.Message{ID: fmt.Sprintf("w%02d", i), Seq: int64(i), Role: role, Text: fmt.Sprintf("历史消息%d：复制地址栏直达对应项目和工单页面", i)})
	}
	msgs = append(msgs, dialog.Message{ID: "w21", Seq: 21, Role: "assistant", Text: "范围已经清楚，可点击开始开发。"})
	q := dialog.Request{
		Scope: "scope-start-no-archive", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 21,
		Messages: msgs,
	}
	if len(q.Messages) != 21 {
		t.Fatalf("fixture must model the full 21-message connector window: %d", len(q.Messages))
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("confirmed start without archive binding must not conflict: %+v", resp)
	}
	if reads := backend.archiveReads(); reads != 0 {
		t.Fatalf("archive-disabled start must make zero archive requests, got %d", reads)
	}
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != title || creates[0].Body != body {
		t.Fatalf("confirmed start must write exactly once from carried history: %+v", creates)
	}
	if resp.Question != "" && strings.Contains(resp.Question, "未创建") {
		t.Fatalf("successful start must not report a write gap: %+v", resp)
	}
}

// A Start after a short code investigation: the recent window is short, so
// no message backfill runs, but the actual captured prior cv_read call from
// the investigation round is recovered on demand and verified against the
// current project snapshot, and the confirmed write carries its provenance.
func TestStartAfterShortInvestigationUsesCapturedEvidence(t *testing.T) {
	appPath := "apps/web-console/src/App.tsx"
	appTSX := "export default function App() { return <ShareRoute/>; } // INVESTIGATED"
	title := "分享链接直达"
	body := "## Goal\n- 按已核实的 App.tsx 路由入口实现分享直达"
	createArgs, _ := json.Marshal(map[string]any{"title": title, "body": body})
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{appPath: appTSX})
	captured := callRecord("m-investigate:call:01:discussion", 5, "2026-12-26T05:00:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `","start":1}`, Output: toolOutput(appTSX, false)})
	backend.setRecords(captured)
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: string(createArgs)},
	}, "已按已核实的入口创建工单。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-start-short-evidence", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 9,
		ArchiveToken: "at-short", IntakeScope: testArchiveScope(),
		Messages: []dialog.Message{
			{ID: "s-u1", Seq: 6, Role: "user", Text: "调查一下 App.tsx 里分享入口怎么写的"},
			{ID: "s-a1", Seq: 7, Role: "assistant", Text: "已查看 App.tsx，路由入口清楚。"},
			{ID: "s-u2", Seq: 8, Role: "user", Text: "按这个范围开工"},
			{ID: "s-a2", Seq: 9, Role: "assistant", Text: "范围已经清楚，可点击开始开发。"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("start with verified captured evidence must not conflict: %+v", resp)
	}
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != title || creates[0].Body != body {
		t.Fatalf("start with verified evidence must write exactly once: %+v", creates)
	}
	if backend.sourceCallsFor("read") == 0 {
		t.Fatalf("captured evidence must be verified against the current snapshot")
	}
	// Message backfill must not run for the short window; only the on-demand
	// call-evidence read happens.
	if reads := backend.archiveReads(); reads == 0 {
		t.Fatalf("captured prior cv_read must be recovered from the archive")
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	for _, want := range []string{
		"## Recovered Repository Evidence",
		"### cv_read 读取文件 " + appPath,
		"call=m-investigate:call:01:discussion seq=5 time=2026-12-26T05:00:00Z",
		"model=scripted-model cli=scripted-cli",
		"已核实，与当前项目快照一致（版本相同）",
		"export default function App() { return <ShareRoute/>; }",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("start prompt missing captured-evidence provenance %q: %s", want, prompt)
		}
	}
}

// Real Start handler, #995 contrast (#998): the archived line-scoped auth
// read keeps its provenance and its verified evidence rides the Start
// prompt, while an unrelated archival read whose snapshot verification
// fails — previously declared for the write, now irrelevant — stays a
// visible note and never blocks the confirmed write.
func TestStartArchivedEvidenceRetainedWithUnrelatedGap(t *testing.T) {
	authPath := "apps/internal/server/http.go"
	authFile := strings.Repeat("// filler line\n", 39) + "func requireOperator(r *http.Request) (string, bool) { ... } // LINE-40-REGION"
	authBody := "func requireOperator(r *http.Request) (string, bool) { ... } // LINE-40-REGION"
	title := "保留认证弹窗的实现依据"
	body := "## Goal\n- 按已核实的认证入口实现弹窗保留"
	createArgs, _ := json.Marshal(map[string]any{"title": title, "body": body})
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{authPath: authFile, "docs/legacy.md": "旧文档"})
	backend.setFailSourcePath("docs/legacy.md")
	authCall := callRecord("m-auth:call:01:discussion", 12, "2026-12-26T05:00:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + authPath + `","start":40}`, Output: toolOutput(authBody, false)})
	// An unrelated docs read from the same earlier round that once declared
	// itself creation evidence; its current snapshot verification now fails
	// (file changed since), and the stale declaration still never gates the
	// current write.
	docsCall := callRecord("m-docs:call:01:discussion", 11, "2026-12-26T05:00:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"docs/legacy.md","start":1,"operations":["create"]}`, Output: toolOutput("旧文档内容", false)})
	backend.setRecords(docsCall, authCall)
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: string(createArgs)},
	}, "已创建工单。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-start-auth-evidence", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 9,
		ArchiveToken: "at-auth", IntakeScope: testArchiveScope(),
		Messages: []dialog.Message{
			{ID: "a-u1", Seq: 6, Role: "user", Text: "先看看认证入口怎么写的，弹窗要保留"},
			{ID: "a-a1", Seq: 7, Role: "assistant", Text: "已查看认证入口，实现方式清楚。"},
			{ID: "a-u2", Seq: 8, Role: "user", Text: "按这个范围开工"},
			{ID: "a-a2", Seq: 9, Role: "assistant", Text: "范围已经清楚，可点击开始开发。"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != title || creates[0].Body != body {
		t.Fatalf("unrelated archival gap must not block the confirmed write: %+v %+v", creates, resp)
	}
	if resp.Question != "" && strings.Contains(resp.Question, "未创建工单") {
		t.Fatalf("unrelated archival gap must not pause the write: %+v", resp)
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	for _, want := range []string{
		"## Recovered Repository Evidence",
		"### cv_read 读取文件 " + authPath + "（自第 40 行起）",
		"call=m-auth:call:01:discussion seq=12",
		"已核实，与当前项目快照一致（版本相同）",
		"LINE-40-REGION",
		// The unrelated gap stays visible as unverified, without blocking.
		"docs/legacy.md",
		"未核实",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("start prompt missing archived-evidence entry %q: %s", want, prompt)
		}
	}
}

// Real Start handler, #995 replay in full (#998): the discussion first keeps
// the auth dialog, is then corrected to default no auth, and the archived
// line-scoped auth read of http.go starting at line 276 keeps its provenance
// and rides the Start prompt verified against the current snapshot, while an
// unrelated historical docs read whose verification fails stays a visible
// note — and the confirmed write happens exactly once with no
// "auth entry not yet verified" claim anywhere.
func TestStartDefaultNoAuthKeepsVerifiedAuthEvidence(t *testing.T) {
	authPath := "apps/internal/server/http.go"
	authFile := strings.Repeat("// filler line\n", 275) + "func requireOperator(r *http.Request) (string, bool) { ... } // LINE-276-REGION"
	authBody := "func requireOperator(r *http.Request) (string, bool) { ... } // LINE-276-REGION"
	title := "分享直达改为默认免认证"
	body := "## Goal\n- 按最新更正默认免认证，不再保留认证弹窗；认证入口已按归档证据核实"
	createArgs, _ := json.Marshal(map[string]any{"title": title, "body": body})
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{authPath: authFile, "docs/legacy.md": "旧文档"})
	backend.setFailSourcePath("docs/legacy.md")
	// The earlier investigation rounds actually read http.go from line 276
	// and an unrelated legacy doc; both are archived real tool calls.
	authCall := callRecord("m-auth:call:01:discussion", 12, "2026-12-26T05:00:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + authPath + `","start":276}`, Output: toolOutput(authBody, false)})
	docsCall := callRecord("m-docs:call:01:discussion", 11, "2026-12-26T05:00:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"docs/legacy.md","start":1}`, Output: toolOutput("旧文档内容", false)})
	backend.setRecords(docsCall, authCall)
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", dump)
	script := issueTestPromptDumpScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: string(createArgs)},
	}, "已按已核实的认证入口创建工单。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-start-default-noauth", Project: "demo", NextVersion: 1,
		Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: 9,
		ArchiveToken: "at-auth", IntakeScope: testArchiveScope(),
		Messages: []dialog.Message{
			{ID: "r-u1", Seq: 1, Role: "user", Text: "第一轮：认证弹窗要保留"},
			{ID: "r-a1", Seq: 2, Role: "assistant", Text: "好的，保留认证弹窗。"},
			{ID: "r-u2", Seq: 3, Role: "user", Text: "更正：改为默认免认证"},
			{ID: "r-a2", Seq: 4, Role: "assistant", Text: "已更正为默认免认证。"},
			{ID: "r-u3", Seq: 5, Role: "user", Text: "先核实一下认证入口的实现"},
			{ID: "r-a3", Seq: 6, Role: "assistant", Text: "已查看认证入口，实现方式清楚。"},
			{ID: "r-u4", Seq: 8, Role: "user", Text: "按这个范围开工"},
			{ID: "r-a4", Seq: 9, Role: "assistant", Text: "范围已经清楚，可点击开始开发。"},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("start with verified archived auth evidence must not conflict: %+v", resp)
	}
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != title || creates[0].Body != body {
		t.Fatalf("the corrected default-no-auth scope must write exactly once: %+v", creates)
	}
	if backend.sourceCallsFor("read") == 0 {
		t.Fatalf("archived auth evidence must be verified against the current snapshot")
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	for _, want := range []string{
		"## Recovered Repository Evidence",
		"### cv_read 读取文件 " + authPath + "（自第 276 行起）",
		"call=m-auth:call:01:discussion seq=12",
		"已核实，与当前项目快照一致（版本相同）",
		"LINE-276-REGION",
		"## Recent Conversation",
		"保留",
		"默认免认证",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("start prompt missing verified auth evidence or the correction %q: %s", want, prompt)
		}
	}
	// The unrelated historical read failure stays visible as unverified
	// without blocking, and the auth entry is never claimed unverified.
	if !strings.Contains(prompt, "docs/legacy.md") || !strings.Contains(prompt, "未核实") {
		t.Fatalf("unrelated gap must stay visible as unverified: %s", prompt)
	}
	for _, banned := range []string{"认证入口尚未核实", "实际认证入口尚未核实", "不会提交草稿或建单"} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("start prompt must not carry %q: %s", banned, prompt)
		}
	}
}

// cappedCallReader models an archive that pages forward from a lower
// bound and returns at most pageSize records per call, so a forward scan
// from the beginning caps out before reaching recent records.
type cappedCallReader struct {
	records  []protocol.IntakeRecord
	pageSize int
	failFrom int64 // when >0, fail reads with fromSeq >= failFrom
	queries  []string
}

func (f *cappedCallReader) ArchiveRecords(_ context.Context, kind string, fromSeq int64, limit int, after string) ([]protocol.IntakeRecord, error) {
	f.queries = append(f.queries, fmt.Sprintf("kind=%s from=%d limit=%d after=%s", kind, fromSeq, limit, after))
	if f.failFrom > 0 && fromSeq >= f.failFrom {
		return nil, &intakeapi.Failure{Operation: "archive/records", Reason: "upstream HTTP 503"}
	}
	var out []protocol.IntakeRecord
	for _, rec := range f.records {
		if kind != "" && rec.Kind != kind {
			continue
		}
		if fromSeq > 0 && rec.Seq < fromSeq {
			continue
		}
		out = append(out, rec)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].Key < out[j].Key
	})
	if after != "" {
		idx := -1
		for i := range out {
			if out[i].Key == after {
				idx = i
				break
			}
		}
		if idx >= 0 {
			out = out[idx+1:]
		} else {
			out = nil
		}
	}
	if len(out) > f.pageSize || limit > 0 && len(out) > limit {
		if f.pageSize < limit || limit <= 0 {
			out = out[:f.pageSize]
		} else {
			out = out[:limit]
		}
	}
	return out, nil
}

// Full call-evidence scan (#998): no early-scan cap and no recent-window
// probe — the latest archived cv_read is always considered and verified
// against the current snapshot. A scan failure is a coverage gap: it is
// reported honestly and never blocks, on any round.
func TestCallEvidenceProbeCoversLatestWhenEarlyScanCaps(t *testing.T) {
	appPath := "apps/web-console/src/App.tsx"
	archived := "export default function App() { return <ShareRoute/>; } // LATEST"
	var records []protocol.IntakeRecord
	for i := 1; i <= 3*recoverPageSize+1; i++ {
		records = append(records, callRecord(fmt.Sprintf("old-call-%05d", i), int64(i), "t", "m", "c",
			protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"old/` + fmt.Sprint(i) + `.ts"}`, Output: toolOutput("old", false)}))
	}
	recent := callRecord("recent-call", 995, "2026-12-26T06:30:00Z", "scripted-model", "scripted-cli",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `","start":1}`, Output: toolOutput(archived, false)})
	records = append(records, recent)
	var hist []message
	for i := 0; i < recentWindow; i++ {
		hist = append(hist, message{ID: fmt.Sprintf("h%02d", i), Seq: int64(1000 + i), Role: "user", Text: "讨论 App.tsx 的路由入口"})
	}
	q := dialog.Request{Scope: "s", Project: "demo", ArchiveToken: "at-test", IntakeScope: testArchiveScope()}
	appTSX := archived

	t.Run("full scan recovers the latest call", func(t *testing.T) {
		reader := &cappedCallReader{records: records, pageSize: recoverPageSize}
		src := &fakeEvidenceSource{files: map[string]string{appPath: appTSX}}
		rec := recoverConversation(context.Background(), reader, func(context.Context) (protocol.Source, error) { return src, nil }, q, hist, false, false, 0, "")
		found := false
		for _, it := range rec.Evidence {
			if it.CallKey == "recent-call" && it.Status == "verified" && it.Path == appPath {
				found = true
			}
		}
		if !found {
			t.Fatalf("latest captured cv_read must be recovered and verified: %+v", rec.Evidence)
		}
		joined := strings.Join(rec.Notes, " ")
		if strings.Contains(joined, "分页上限") {
			t.Fatalf("a scan under the paging budget must not report a cap: %v", rec.Notes)
		}
	})

	t.Run("scan failure stays non-blocking on every round (#995)", func(t *testing.T) {
		// An archival scan failure is a coverage gap, not a verdict on any
		// write-critical fact: it never blocks, on an ordinary or an
		// operation round; the current round's own declared reads gate the
		// write through the round guard.
		reader := &fakeArchiveReader{err: &intakeapi.Failure{Operation: "archive/records", Reason: "upstream HTTP 503"}}
		rec := recoverConversation(context.Background(), reader, nil, q, hist, false, false, 0, "")
		if !strings.Contains(strings.Join(rec.Notes, " "), "503") {
			t.Fatalf("gap must carry a bounded redacted cause: %v", rec.Notes)
		}
		startQ := q
		startQ.Start = true
		rec2 := recoverConversation(context.Background(), reader, nil, startQ, hist, false, false, 0, "")
		if !strings.Contains(strings.Join(rec2.Notes, " "), "503") {
			t.Fatalf("the operation round must still report the gap: %v", rec2.Notes)
		}
	})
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
		if _, err := m.authorized(context.Background(), wording, nil, nil); err != nil {
			t.Fatalf("authorized(%q): %v", wording, err)
		}
		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "<<<USER\n"+wording+"\nUSER>>>") {
			t.Fatalf("judge prompt must quote the user's own wording %q between the markers: %s", wording, raw)
		}
	}
}

func worddingHelpers(s string) string { return strings.ReplaceAll(s, "\n", "\n> ") }

// ---------------------------------------------------------------------------
// 4) Native-transport rounds and full bootstrap (#998)
// ---------------------------------------------------------------------------

// A resumed native session carries the conversation memory: an ordinary
// round makes zero archive reads. A native operation round still recovers
// the archived repository evidence the write gate needs.
func TestNativeRoundSkipsMessageBackfillKeepsEvidence(t *testing.T) {
	appPath := "apps/internal/server/http.go"
	archived := "package http // 认证入口"
	var records []protocol.IntakeRecord
	for i := 1; i <= 40; i++ {
		records = append(records, msgRecord(fmt.Sprintf("old-%02d", i), int64(i), "in", "user", fmt.Sprintf("更早消息%d", i)))
	}
	records = append(records, callRecord("auth-call", 99, "t", "m", "c",
		protocol.IntakeToolCall{Name: "cv_read", Input: `{"path":"` + appPath + `"}`, Output: toolOutput(archived, false)}))
	hist := make([]message, 0, 25)
	for i := 20; i <= 44; i++ {
		hist = append(hist, message{ID: fmt.Sprintf("old-%02d", i), Seq: int64(i), Role: "user", Text: fmt.Sprintf("更早消息%d", i)})
	}
	q := dialog.Request{Scope: "s", Project: "demo", ArchiveToken: "at-test", IntakeScope: testArchiveScope()}

	// A live native session (seen at the archive top) makes only one bounded
	// catch-up read from its own seen boundary — never a backfill of history
	// it already carries. seen=0 cannot be native at production (a session
	// with committed memory always has seen > 0; a preassigned Pi id alone
	// never counts), so the old zero-read assertion becomes a bounded-read one.
	reader := &fakeArchiveReader{records: records}
	rec := recoverConversation(context.Background(), reader, nil, q, hist, true, false, 44, "")
	if reader.calls != 1 || !strings.Contains(strings.Join(reader.queries, ";"), "from=45") {
		t.Fatalf("native ordinary round must make exactly one bounded catch-up read: %v", reader.queries)
	}
	if len(rec.CatchUp) != 0 || !rec.Complete {
		t.Fatalf("caught-up native round must carry no catch-up: %+v", rec)
	}
	if len(rec.Evidence) != 0 {
		t.Fatalf("native ordinary round must stay evidence-free: %+v", rec)
	}

	// Accepted messages archived after the session's seen boundary ride the
	// next native round once as catch-up (#998 unseen-message contract).
	readerSeen := &fakeArchiveReader{records: records}
	recSeen := recoverConversation(context.Background(), readerSeen, nil, q, hist, true, false, 10, "")
	if !recSeen.Complete || len(recSeen.CatchUp) == 0 {
		t.Fatalf("native round must catch up accepted unseen messages: %+v", recSeen)
	}

	startQ := q
	startQ.Start = true
	reader2 := &fakeArchiveReader{records: records}
	src := &fakeEvidenceSource{files: map[string]string{appPath: archived}}
	rec2 := recoverConversation(context.Background(), reader2, func(context.Context) (protocol.Source, error) { return src, nil }, startQ, hist, true, false, 44, "")
	found := false
	for _, k := range reader2.queries {
		if strings.Contains(k, "kind="+protocol.IntakeKindMessage) && !strings.Contains(k, "from=45") {
			t.Fatalf("native round must not backfill messages even on Start: %v", reader2.queries)
		}
		if strings.Contains(k, "kind="+protocol.IntakeKindCall) {
			found = true
		}
	}
	if !found {
		t.Fatalf("native Start round must recover archived call evidence: %v", reader2.queries)
	}
	auth := false
	for _, it := range rec2.Evidence {
		if it.Path == appPath && it.Status == "verified" {
			auth = true
		}
	}
	if !auth {
		t.Fatalf("native Start round must keep the verified auth evidence (#995): %+v", rec2.Evidence)
	}
}

// The prompt for a native round renders only the current event (plus the
// system-provided recovery notes), never the history section; archived
// evidence gaps render as honest notes, never as a write barrier (#995).
func TestNativePromptSendsCurrentEventOnlyWithRecoveryNotes(t *testing.T) {
	hist := []message{
		{ID: "m1", Seq: 1, Role: "user", Text: "第一轮：保留认证弹窗"},
		{ID: "m2", Seq: 2, Role: "assistant", Text: "好的，保留认证弹窗"},
	}
	cur := &message{ID: "m3", Seq: 3, Role: "user", Text: "更正：改为默认免认证"}
	recovered := recoveredContext{
		Notes: []string{
			"（已回查 2 条请求窗口之外的归档消息，按原会话顺序排列。）",
			"核实归档证据失败：读取文件 apps/internal/server/http.go（upstream HTTP 503）",
		},
	}
	raw := buildDiscussPromptWithContext("demo", nil, cur, recovered)
	if strings.Contains(raw, "## Recent Conversation") || strings.Contains(raw, "保留认证弹窗") {
		t.Fatalf("native round prompt must not carry history: %s", raw)
	}
	if !strings.Contains(raw, "## Current Message") || !strings.Contains(raw, "默认免认证") {
		t.Fatalf("native round prompt must carry the current event: %s", raw)
	}
	if !strings.Contains(raw, "## Recovery Notes") || !strings.Contains(raw, "已回查 2 条") {
		t.Fatalf("native round prompt must keep recovery notes: %s", raw)
	}
	if !strings.Contains(raw, "核实归档证据失败") {
		t.Fatalf("the archived evidence gap must stay visible as a note: %s", raw)
	}
	if strings.Contains(raw, "不会提交草稿或建单") {
		t.Fatalf("an archived evidence gap must never render as a write barrier: %s", raw)
	}
	// A prompt-transport round (new/rebuilt session bootstrap) renders the
	// same recovered context with the full history section.
	rawFull := buildDiscussPromptWithContext("demo", hist, cur, recovered)
	if !strings.Contains(rawFull, "## Recent Conversation") || !strings.Contains(rawFull, "保留认证弹窗") {
		t.Fatalf("bootstrap prompt must carry the full history: %s", rawFull)
	}
}
