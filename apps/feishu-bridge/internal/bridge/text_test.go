package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestIsDeterministicSlash(t *testing.T) {
	for _, text := range []string{
		" /StEeR\u3000缩短标题 ", "/reply 蓝色", "/cancel", "/resume",
		" /Retry-Merge ", "/retry-merge?", "/resolve-unmerged", "/resolve_unmerged", "/approve", "/merge",
		"/steer", "/reply?", "/resume？", "/cancel extra", "/continue", "/Continue？",
	} {
		if !IsDeterministicSlash(text) {
			t.Errorf("%q should use deterministic slash routing", text)
		}
	}
	for _, text := range []string{
		"", "merge", "approve?", "/unknown", "/steered 缩短标题",
		"/steer: 缩短标题", "/resume！", "请执行 /resume", "(/merge)",
	} {
		if IsDeterministicSlash(text) {
			t.Errorf("%q did not enter the recognized slash-command path", text)
		}
	}
}

// TestComposeOutboundTruncation: long bodies keep the GitHub link as a
// preserved suffix and stay under the 3500 rune budget with mention
// reserves.
func TestComposeOutboundTruncation(t *testing.T) {
	long := strings.Repeat("需求内容", 2000) // 8000 runes
	link := "https://github.com/1b-coach/mr-1b/pull/12"

	payload := composeOutbound(long+"\n"+link, link, nil)
	text := payload.Text
	if utf8.RuneCountInString(text) > maxFeishuText {
		t.Fatalf("text exceeds limit: %d runes", utf8.RuneCountInString(text))
	}
	if !strings.HasSuffix(text, link) {
		t.Fatalf("suffix link not preserved: %q", text[len(text)-80:])
	}
	if !strings.Contains(text, "…") {
		t.Fatalf("truncation marker missing")
	}

	// Mentions reserve formatter space: the budget shrinks accordingly.
	withMentions := composeOutbound(long, link, []string{testRequester, testApprover})
	if utf8.RuneCountInString(withMentions.Text) > maxFeishuText-2*mentionReserve+2 {
		t.Fatalf("mention reserve not respected: %d runes", utf8.RuneCountInString(withMentions.Text))
	}
	if len(withMentions.MentionOpenIDs) != 2 {
		t.Fatalf("mentions dropped")
	}

	// Short bodies append the link once and stay intact.
	small := composeOutbound("已开始处理。", link, nil)
	if small.Text != "已开始处理。\n"+link {
		t.Fatalf("small body: %q", small.Text)
	}
}

func TestTruncateAndOneLine(t *testing.T) {
	if got := truncateRunes("abcdef", 3); got != "abc…" {
		t.Fatalf("truncateRunes = %q", got)
	}
	if got := truncateRunes("abc", 5); got != "abc" {
		t.Fatalf("truncateRunes short = %q", got)
	}
	flat := oneLine("一  行\n\n内容\t整理", 100)
	if flat != "一 行 内容 整理" {
		t.Fatalf("oneLine = %q", flat)
	}
}

// TestActionKeyStability pins the durable-plan key format: the canonical
// store.ActionKey is stable across calls and unique per (bot, message).
func TestActionKeyStability(t *testing.T) {
	a := store.ActionKey(testBot, "om_msg_1")
	b := store.ActionKey(testBot, "om_msg_1")
	c := store.ActionKey(testBot, "om_msg_2")
	d := store.ActionKey("other-bot", "om_msg_1")
	if a != b {
		t.Fatalf("key not stable: %q vs %q", a, b)
	}
	if a == c || a == d {
		t.Fatalf("key not message/bot-scoped")
	}
	if strings.TrimSpace(a) == "" {
		t.Fatalf("key empty")
	}
}

func TestAttentionOutboxDoesNotClipAtOldPromptMax(t *testing.T) {
	svc := &Service{}
	binding := &store.Binding{
		Bot:             testBot,
		ChatID:          "oc_chat",
		ThreadID:        "omt_thread",
		RootMessageID:   "om_root",
		RequesterOpenID: testRequester,
	}
	tail := "TAIL_MARKER_NEED_HUMAN_ACTION"
	longPrompt := strings.Repeat("详细审查证据说明。", 120) + "\n" + tail // > 1000 runes, previously clipped at 800

	detail := daemonclient.TaskDetail{
		Task: daemonclient.Task{
			IssueKey:        "1b-coach/mr-1b#39",
			Repo:            "1b-coach/mr-1b",
			IssueNumber:     39,
			ReconcileReason: longPrompt,
			ReviewReport:    longPrompt,
		},
	}
	for _, kind := range []string{kindNeedsInput, kindReadyToMerge, kindReconcile} {
		outbox := svc.attentionOutbox(binding, detail, daemonclient.Attention{
			ID:         1,
			Kind:       kind,
			PromptText: longPrompt,
		})
		var payload store.OutboundPayload
		if err := json.Unmarshal(outbox.Payload, &payload); err != nil {
			t.Fatalf("%s: unmarshal payload: %v", kind, err)
		}
		if !strings.Contains(payload.Text, tail) {
			t.Fatalf("%s: prompt tail was truncated: %q", kind, payload.Text)
		}
	}
}

// TestStateLabelForPartialDelivery pins the label a hint quotes for a task
// state (issue #478): a merged task carrying a partial_delivery record reads
// 已合并，部分交付 — the PR merged, but the round ended with the requirement
// not finished — while every other state, and a merged task without the
// record, keep stateLabel.
func TestStateLabelForPartialDelivery(t *testing.T) {
	merged := testTask(stateMerged)
	if got := stateLabelFor(merged.State, merged.PartialDelivery != nil); got != "已合并交付" {
		t.Fatalf("ordinary merged label = %q", got)
	}
	partial := testTask(stateMerged)
	partial.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12}
	if got := stateLabelFor(partial.State, partial.PartialDelivery != nil); got != "已合并，部分交付" {
		t.Fatalf("partial merged label = %q", got)
	}
	if got := stateLabelFor(stateReconcile, true); got != stateLabel(stateReconcile) {
		t.Fatalf("non-merged state label = %q, want the plain stateLabel", got)
	}
}
