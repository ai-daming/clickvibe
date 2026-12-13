package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

type plainTextJSON struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardEnvelopeJSON struct {
	Schema string `json:"schema"`
	Config struct {
		UpdateMulti bool `json:"update_multi"`
	} `json:"config"`
	Header struct {
		Title    plainTextJSON `json:"title"`
		Template string        `json:"template"`
	} `json:"header"`
	Body struct {
		Elements []json.RawMessage `json:"elements"`
	} `json:"body"`
}

// decodeCard parses intakeCardJSON output, asserting envelope invariants.
func decodeCard(t *testing.T, card IntakeCardContent) cardEnvelopeJSON {
	t.Helper()
	var env cardEnvelopeJSON
	if err := json.Unmarshal([]byte(intakeCardJSON(card)), &env); err != nil {
		t.Fatalf("intakeCardJSON produced invalid JSON: %v", err)
	}
	if env.Schema != "2.0" {
		t.Errorf("schema = %q, want 2.0", env.Schema)
	}
	if !env.Config.UpdateMulti {
		t.Errorf("config.update_multi = false, want true")
	}
	if env.Header.Title.Tag != "plain_text" {
		t.Errorf("header title tag = %q, want plain_text", env.Header.Title.Tag)
	}
	return env
}

func joinedElements(env cardEnvelopeJSON) string {
	data, _ := json.Marshal(env.Body.Elements)
	return string(data)
}

func TestIntakeCardJSONPhaseHeaders(t *testing.T) {
	cases := []struct{ phase, title, template string }{
		{"intake", "点点正在分析需求", "blue"},
		{"running", "点点正在开发中", "blue"},
		{"reviewing", "点点正在审查代码", "indigo"},
		{"merging", "点点正在合并 PR", "wathet"},
		{"needs_input", "等待补充信息", "orange"},
		{"ready_to_merge", "等待合并审批", "orange"},
		{"queued", "等待调度", "grey"},
		{"reconcile", "需要人工核对", "red"},
		{"merged", "已完成并合并", "green"},
		{"cancelled", "本轮处理结束", "grey"},
	}
	for _, tc := range cases {
		env := decodeCard(t, IntakeCardContent{Phase: tc.phase, Timeline: []string{"步骤一"}})
		if env.Header.Title.Content != tc.title || env.Header.Template != tc.template {
			t.Errorf("phase %q header = (%q, %q), want (%q, %q)",
				tc.phase, env.Header.Title.Content, env.Header.Template, tc.title, tc.template)
		}
		// The merged compact layout always emits its readable summary line
		// first; every other phase shows only the progress panel.
		wantElements := 1
		if tc.phase == "merged" {
			wantElements = 2
		}
		if len(env.Body.Elements) != wantElements {
			t.Errorf("phase %q body elements = %d, want %d", tc.phase, len(env.Body.Elements), wantElements)
		}
	}
}

func TestIntakeCardJSONFallbackHeaders(t *testing.T) {
	// Empty and unknown phases share the legacy defaults in every state.
	states := []struct {
		name              string
		finished, waiting bool
		title, template   string
	}{
		{"active", false, false, "点点正在处理", "blue"},
		{"finished", true, false, "本轮处理结束", "grey"},
		{"finished waiting", true, true, "等待补充信息", "grey"},
	}
	for _, phase := range []string{"", "deploying", "MERGED", " needs_input ", "intake!"} {
		for _, st := range states {
			env := decodeCard(t, IntakeCardContent{Phase: phase, Finished: st.finished, WaitingForInput: st.waiting})
			if env.Header.Title.Content != st.title || env.Header.Template != st.template {
				t.Errorf("phase %q %s: header = (%q, %q), want (%q, %q)",
					phase, st.name, env.Header.Title.Content, env.Header.Template, st.title, st.template)
			}
		}
	}
}

func TestIntakeCardJSONResultDedupLegacyTitle(t *testing.T) {
	const issue = "https://github.com/acme/widget/issues/7"
	cases := []struct {
		name            string
		result          string
		waiting         bool
		wantElements    int
		wantResultBlock bool
	}{
		// A result equal to the new phase title must keep its block.
		{"result equals phase title", "已完成并合并 " + issue, false, 3, true},
		// A result equal to the legacy finished title must stay dropped.
		{"result equals legacy title", "等待补充信息", true, 2, false},
	}
	for _, tc := range cases {
		// Phase-less finished cards keep the pre-phase renderer byte-for-byte,
		// including the legacy-title dedup; the merged phase renders the
		// compact layout instead and is covered by the merged tests below.
		legacy := IntakeCardContent{Timeline: []string{"步骤一"}, Result: tc.result,
			IssueURL: issue, Finished: true, WaitingForInput: tc.waiting}
		env := decodeCard(t, legacy)
		if len(env.Body.Elements) != tc.wantElements {
			t.Errorf("%s: body elements = %d, want %d", tc.name, len(env.Body.Elements), tc.wantElements)
		}
		var link struct {
			Tag     string `json:"tag"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(env.Body.Elements[0], &link); err != nil {
			t.Fatalf("%s: first block invalid: %v", tc.name, err)
		}
		if link.Tag != "markdown" || link.Content != "[查看 Issue]("+issue+")" {
			t.Errorf("%s: first block = (%q, %q), want issue link", tc.name, link.Tag, link.Content)
		}
		if !tc.wantResultBlock {
			continue
		}
		var result struct {
			Tag  string        `json:"tag"`
			Text plainTextJSON `json:"text"`
		}
		if err := json.Unmarshal(env.Body.Elements[1], &result); err != nil {
			t.Fatalf("%s: result block invalid: %v", tc.name, err)
		}
		if result.Tag != "div" || result.Text.Content != "已完成并合并" {
			t.Errorf("%s: result block = (%q, %q), want div with issue URL stripped", tc.name, result.Tag, result.Text.Content)
		}
	}
}

func TestIntakeCardJSONFoldFollowsFinished(t *testing.T) {
	for _, tc := range []struct {
		finished bool
		expanded bool
	}{{false, true}, {true, false}} {
		env := decodeCard(t, IntakeCardContent{Phase: "running", Timeline: []string{"步骤一"}, Finished: tc.finished})
		var panel struct {
			Expanded bool `json:"expanded"`
		}
		if err := json.Unmarshal(env.Body.Elements[0], &panel); err != nil {
			t.Fatalf("progress panel invalid: %v", err)
		}
		if panel.Expanded != tc.expanded {
			t.Errorf("finished=%v expanded = %v, want %v", tc.finished, panel.Expanded, tc.expanded)
		}
	}
}

// --- Issue #240: compact merged rendering. ---

// mergedCardPanel decodes body element index as the merged detail panel.
type mergedCardPanel struct {
	Tag      string `json:"tag"`
	Expanded bool   `json:"expanded"`
	Header   struct {
		Title plainTextJSON `json:"title"`
	} `json:"header"`
	Elements []json.RawMessage `json:"elements"`
}

func decodeMergedPanel(t *testing.T, env cardEnvelopeJSON, index int) mergedCardPanel {
	t.Helper()
	var panel mergedCardPanel
	if err := json.Unmarshal(env.Body.Elements[index], &panel); err != nil {
		t.Fatalf("merged panel invalid: %v", err)
	}
	if panel.Tag != "collapsible_panel" {
		t.Fatalf("merged panel tag = %q, want collapsible_panel", panel.Tag)
	}
	return panel
}

// mergedRowJSON mirrors the native wire shape of the merged summary row: a
// bare single-line div, or the same div nested in a zero-padding
// interactive_container whose open_url behavior makes the whole row
// clickable.
type mergedRowJSON struct {
	Tag  string `json:"tag"`
	Text struct {
		Tag     string `json:"tag"`
		Content string `json:"content"`
		Lines   int    `json:"lines"`
	} `json:"text"`
	Padding   string            `json:"padding"`
	Elements  []json.RawMessage `json:"elements"`
	Behaviors []struct {
		Type       string `json:"type"`
		DefaultURL string `json:"default_url"`
	} `json:"behaviors"`
}

// mergedRowText asserts one decoded row carries a single-line plain_text
// and returns its content.
func mergedRowText(t *testing.T, row mergedRowJSON, what string) string {
	t.Helper()
	if row.Text.Tag != "plain_text" || row.Text.Lines != 1 {
		t.Fatalf("%s text = (%q, lines:%d), want a single-line plain_text", what, row.Text.Tag, row.Text.Lines)
	}
	return row.Text.Content
}

// decodeMergedSummary decodes body element index as the merged summary row
// and returns its visible plain text. It pins the native wire structure; a
// nonempty wantLink additionally pins the compact clickable container
// (zero padding, exactly one open_url default_url) around the behavior-free
// div, an empty one the bare single-line div without any behavior.
func decodeMergedSummary(t *testing.T, env cardEnvelopeJSON, index int, wantLink string) string {
	t.Helper()
	var row mergedRowJSON
	if err := json.Unmarshal(env.Body.Elements[index], &row); err != nil {
		t.Fatalf("merged summary row invalid: %v", err)
	}
	if wantLink == "" {
		if row.Tag != "div" || len(row.Behaviors) != 0 || len(row.Elements) != 0 {
			t.Fatalf("merged summary row = (tag %q, behaviors:%d, elements:%d), want a bare single-line div",
				row.Tag, len(row.Behaviors), len(row.Elements))
		}
		return mergedRowText(t, row, "bare summary row")
	}
	if row.Tag != "interactive_container" || row.Padding != "0px" || len(row.Elements) != 1 {
		t.Fatalf("merged summary row = (tag %q, padding %q, elements:%d), want the compact clickable container",
			row.Tag, row.Padding, len(row.Elements))
	}
	if len(row.Behaviors) != 1 || row.Behaviors[0].Type != "open_url" || row.Behaviors[0].DefaultURL != wantLink {
		t.Fatalf("merged summary behaviors = %+v, want exactly open_url → %q", row.Behaviors, wantLink)
	}
	var div mergedRowJSON
	if err := json.Unmarshal(row.Elements[0], &div); err != nil {
		t.Fatalf("nested summary div invalid: %v", err)
	}
	if div.Tag != "div" || len(div.Behaviors) != 0 || len(div.Elements) != 0 {
		t.Fatalf("nested summary div = (tag %q, behaviors:%d, elements:%d), want a behavior-free single-line div",
			div.Tag, len(div.Behaviors), len(div.Elements))
	}
	return mergedRowText(t, div, "nested summary div")
}

// TestIntakeCardJSONMergedCompactLayout pins the compact merged layout: the
// green 已完成并合并 header, exactly one visible native summary row — a
// single-line plain_text div with the exact mixed literal title (issue
// number plus title, unescaped), whole-row clickable through the PR via an
// open_url behavior on a zero-padding interactive_container — and a
// default-collapsed panel holding the worker summaries and timeline while
// the merged final text never counts as detail.
func TestIntakeCardJSONMergedCompactLayout(t *testing.T) {
	const issue = "https://github.com/acme/widget/issues/240"
	const pr = "https://github.com/acme/widget/pull/9"
	card := IntakeCardContent{
		Phase: "merged", Finished: true,
		MergedIssue: "#240", MergedTitle: `[WIP] 修复 *卡片* 布局`, MergedLink: pr,
		Result: mergedFinalText + " " + issue, IssueURL: issue,
		Summary:  []string{"本轮已派发 2 个 Worker · 执行中 0 · 已完成 2 · 未完成 0", "🛠️ 组件接入 · 已完成"},
		Timeline: []string{"🧑‍✈️ Lead 已开始", "已派发 🛠️ 组件接入"},
	}
	env := decodeCard(t, card)
	if env.Header.Title.Content != "已完成并合并" || env.Header.Template != "green" {
		t.Fatalf("merged header = (%q, %q), want (已完成并合并, green)", env.Header.Title.Content, env.Header.Template)
	}
	if len(env.Body.Elements) != 2 {
		t.Fatalf("merged body elements = %d, want summary row + panel", len(env.Body.Elements))
	}
	if body := joinedElements(env); strings.Contains(body, "查看 Issue") || strings.Contains(body, mergedFinalText) {
		t.Fatalf("merged body leaks legacy blocks: %s", body)
	}
	wantText := "✅ #240：[WIP] 修复 *卡片* 布局"
	if line := decodeMergedSummary(t, env, 0, pr); line != wantText {
		t.Fatalf("merged summary text = %q, want %q literal and unescaped", line, wantText)
	}
	panel := decodeMergedPanel(t, env, 1)
	if panel.Expanded {
		t.Errorf("merged panel expanded = true, want default-collapsed")
	}
	if panel.Header.Title.Content != "处理过程" {
		t.Errorf("merged panel header = %q, want 处理过程", panel.Header.Title.Content)
	}
	if len(panel.Elements) != 2 {
		t.Fatalf("merged panel children = %d, want worker summary + timeline (merged final text dropped)", len(panel.Elements))
	}
	for i, child := range panel.Elements {
		var div struct {
			Tag  string        `json:"tag"`
			Text plainTextJSON `json:"text"`
		}
		if err := json.Unmarshal(child, &div); err != nil {
			t.Fatalf("panel child %d invalid: %v", i, err)
		}
		if div.Tag != "div" || strings.TrimSpace(div.Text.Content) == "" {
			t.Errorf("panel child %d = (%q, %q), want a non-blank div", i, div.Tag, div.Text.Content)
		}
	}
	var summary struct {
		Text plainTextJSON `json:"text"`
	}
	if err := json.Unmarshal(panel.Elements[0], &summary); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(card.Summary, "\n"); summary.Text.Content != want {
		t.Errorf("panel summary = %q, want %q", summary.Text.Content, want)
	}
}

// TestIntakeCardJSONMergedPartialDelivery pins the partial-delivery merged
// card (issue #478): the header reads 已合并（部分交付） on the green
// template, the partial final text never counts as detail, and the readable
// completion fallback states the source Issue stays open instead of
// claiming the requirement finished.
func TestIntakeCardJSONMergedPartialDelivery(t *testing.T) {
	const issue = "https://github.com/acme/widget/issues/240"
	card := IntakeCardContent{
		Phase: "merged", Finished: true, MergedPartial: true,
		Result: mergedPartialFinalText, IssueURL: issue,
		Timeline: []string{"🧑‍✈️ Lead 已开始"},
	}
	env := decodeCard(t, card)
	if env.Header.Title.Content != "已合并（部分交付）" || env.Header.Template != "green" {
		t.Fatalf("partial merged header = (%q, %q), want (已合并（部分交付）, green)", env.Header.Title.Content, env.Header.Template)
	}
	if body := joinedElements(env); strings.Contains(body, mergedFinalText) || strings.Contains(body, mergedPartialFinalText) {
		t.Fatalf("partial merged body leaks the final text: %s", body)
	}

	// Without label, title or a valid destination the readable fallback
	// names the partial delivery, never a completed requirement.
	bare := IntakeCardContent{Phase: "merged", Finished: true, MergedPartial: true}
	if fallback := decodeMergedSummary(t, decodeCard(t, bare), 0, ""); fallback != "✅ 已合并（部分交付），源 Issue 保持打开。" {
		t.Fatalf("partial readable fallback = %q", fallback)
	}
}

// TestMergedFinalText pins the final text the producer folds into a merged
// snapshot: the partial-delivery wording when the task records one (issue
// #478), the completed-delivery wording otherwise.
func TestMergedFinalText(t *testing.T) {
	for _, tc := range []struct {
		name     string
		partial  bool
		wantText string
	}{
		{name: "ordinary merged", wantText: "已合并交付"},
		{name: "partial delivery", partial: true, wantText: "已合并（部分交付）"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MergedFinalText(tc.partial); got != tc.wantText {
				t.Fatalf("merged final text = %q, want %q", got, tc.wantText)
			}
		})
	}
}

// TestIntakeCardJSONMergedSummaryFallbacks covers the readable degradations
// of the compact summary row: missing title, missing issue label, unsafe or
// absent link destinations (bare readable div), literal destinations kept
// verbatim, injection attempts that stay inert literal text, and the
// link-only label.
func TestIntakeCardJSONMergedSummaryFallbacks(t *testing.T) {
	const pr = "https://github.com/acme/widget/pull/9"
	const issue = "https://github.com/acme/widget/issues/240"
	cases := []struct {
		name       string
		card       IntakeCardContent
		want       string // exact visible row text
		wantLink   string // expected open_url default_url; "" pins the bare div
		wantBlocks int    // total body elements for this card
	}{
		{
			name: "label and title", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#240", MergedTitle: "修复布局", MergedLink: pr, Timeline: []string{"步骤一"}},
			want: "✅ #240：修复布局", wantLink: pr, wantBlocks: 2,
		},
		{
			name: "label only falls back to the link", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#240", MergedLink: pr, Timeline: []string{"步骤一"}},
			want: "✅ #240", wantLink: pr, wantBlocks: 2,
		},
		{
			name: "missing link stays a bare readable div", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#240", MergedTitle: "修复布局", Timeline: []string{"步骤一"}},
			want: "✅ #240：修复布局", wantLink: "", wantBlocks: 2,
		},
		{
			name: "raw spaces become %20 while parens stay verbatim", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedLink: "https://github.com/a/b/pull/9 (预览)", Timeline: []string{"步骤一"}},
			want: "✅ #1", wantLink: "https://github.com/a/b/pull/9%20(预览)", wantBlocks: 2,
		},
		{
			name: "raw backslashes become %5C while query, fragment and existing percent escapes stay verbatim", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedLink: `https://github.com/a/b/pull/9\)evil?q=%E7%A0%81&x=1#锚点`, Timeline: []string{"步骤一"}},
			want: "✅ #1", wantLink: `https://github.com/a/b/pull/9%5C)evil?q=%E7%A0%81&x=1#锚点`, wantBlocks: 2,
		},
		{
			name: "percent escapes pass through without double-encoding", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedLink: "https://github.com/a/b/pull/9%28x%20y%29", Timeline: []string{"步骤一"}},
			want: "✅ #1", wantLink: "https://github.com/a/b/pull/9%28x%20y%29", wantBlocks: 2,
		},
		{
			name: "unsafe PR scheme falls back to the safe Issue URL", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#240", MergedLink: "javascript:alert(1)", IssueURL: issue, Timeline: []string{"步骤一"}},
			want: "✅ #240", wantLink: issue, wantBlocks: 2,
		},
		{
			name: "malformed PR host falls back to the Issue URL", card: IntakeCardContent{Phase: "merged",
				MergedIssue: "#240", MergedLink: "https://bad|host/pull/9", IssueURL: issue},
			want: "✅ #240", wantLink: issue, wantBlocks: 1,
		},
		{
			name: "host-less and scheme-less targets keep the readable div", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedTitle: "修复布局", MergedLink: "github.com/a/b", Timeline: []string{"步骤一"}},
			want: "✅ #1：修复布局", wantLink: "", wantBlocks: 2,
		},
		{
			name: "userinfo destinations are refused", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedTitle: "修复布局", MergedLink: "https://user:pass@github.com/a/b/pull/9"},
			want: "✅ #1：修复布局", wantLink: "", wantBlocks: 1,
		},
		{
			name: "control characters and disallowed whitespace are refused", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedTitle: "修复布局", MergedLink: "https://github.com/a/b/pull/9\t\ndefault_url=evil"},
			want: "✅ #1：修复布局", wantLink: "", wantBlocks: 1,
		},
		{
			name: "every unsafe destination keeps the readable div", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedTitle: "修复布局", MergedLink: "javascript:alert(1)", IssueURL: "ftp://x/y"},
			want: "✅ #1：修复布局", wantLink: "", wantBlocks: 1,
		},
		{
			name: "HTML and autolink markup stays literal text", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedTitle: `<https://x.y> & <b>x</b>`, MergedLink: pr, Timeline: []string{"步骤一"}},
			want: `✅ #1：<https://x.y> & <b>x</b>`, wantLink: pr, wantBlocks: 2,
		},
		{
			name: "multiline historical title is flattened, capped, punctuation kept",
			card: IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#1",
				MergedTitle: "第一行\t第二行，继续！" + strings.Repeat("字", 130), MergedLink: pr, Timeline: []string{"步骤一"}},
			want:       "✅ #1：第一行 第二行，继续！" + strings.Repeat("字", 89) + "…",
			wantLink:   pr,
			wantBlocks: 2,
		},
		{
			name: "link-injection title stays one inert literal line", card: IntakeCardContent{Phase: "merged", Finished: true,
				MergedIssue: "#1", MergedTitle: "点](http://evil 的标题", MergedLink: pr, Timeline: []string{"步骤一"}},
			want: `✅ #1：点](http://evil 的标题`, wantLink: pr, wantBlocks: 2,
		},
		{
			name: "no text no link with detail keeps the readable line plus the panel",
			card: IntakeCardContent{Phase: "merged", Finished: true,
				Timeline: []string{"步骤一"}},
			want: "✅ 本次需求已完成合并。", wantLink: "", wantBlocks: 2,
		},
		{
			name: "empty payload keeps one readable completion line", card: IntakeCardContent{Phase: "merged", Finished: true},
			want: "✅ 本次需求已完成合并。", wantLink: "", wantBlocks: 1,
		},
	}
	for _, tc := range cases {
		env := decodeCard(t, tc.card)
		if len(env.Body.Elements) != tc.wantBlocks {
			t.Errorf("%s: body elements = %d, want %d", tc.name, len(env.Body.Elements), tc.wantBlocks)
			continue
		}
		if line := decodeMergedSummary(t, env, 0, tc.wantLink); line != tc.want {
			t.Errorf("%s: summary text = %q, want %q", tc.name, line, tc.want)
		}
	}
}

// TestIntakeCardJSONMergedTitleRuneCap pins the defensive rune cap:
// titles at or under the cap stay verbatim, one rune over is cut with an
// ellipsis regardless of glyph width — the cap only bounds the wire
// payload, while Feishu's native plain_text lines:1 bounds the visible
// line.
func TestIntakeCardJSONMergedTitleRuneCap(t *testing.T) {
	const pr = "https://github.com/acme/widget/pull/9"
	cases := []struct{ name, title, want string }{
		{
			name:  "title exactly at the cap stays whole",
			title: strings.Repeat("字", mergedTitleRuneCap),
			want:  "✅ #240：" + strings.Repeat("字", mergedTitleRuneCap),
		},
		{
			name:  "one cjk rune over the cap gains the ellipsis",
			title: strings.Repeat("字", mergedTitleRuneCap+1),
			want:  "✅ #240：" + strings.Repeat("字", mergedTitleRuneCap) + "…",
		},
		{
			name:  "ascii runes count as one rune each",
			title: strings.Repeat("a", mergedTitleRuneCap+5),
			want:  "✅ #240：" + strings.Repeat("a", mergedTitleRuneCap) + "…",
		},
	}
	for _, tc := range cases {
		env := decodeCard(t, IntakeCardContent{Phase: "merged", Finished: true,
			MergedIssue: "#240", MergedTitle: tc.title, MergedLink: pr, Timeline: []string{"步骤一"}})
		if line := decodeMergedSummary(t, env, 0, pr); line != tc.want {
			t.Errorf("%s: summary text = %q, want %q", tc.name, line, tc.want)
		}
	}
}

// TestIntakeCardJSONMergedReproTitle pins the issue #240 review fixture:
// the long Chinese repro title stays exact — the native single-line row
// bounds the display, so no width estimation trims it — on the clickable
// PR row, degrades identically over the safe Issue fallback, and keeps the
// full literal text on the bare readable div when no destination is valid.
func TestIntakeCardJSONMergedReproTitle(t *testing.T) {
	const repro = "优化飞书桥接任务合并完成后的进度卡片显示与历史消息兼容并保留执行详情和回退链接"
	const pr = "https://github.com/ai-daming/clickvibe/pull/291"
	const issue = "https://github.com/ai-daming/clickvibe/issues/240"
	cases := []struct{ name, link, issueURL, wantLink string }{
		{"PR destination", pr, "", pr},
		{"unsafe PR falls back to the Issue", "javascript:alert(1)", issue, issue},
		{"no destination keeps the bare readable div", "", "", ""},
	}
	for _, tc := range cases {
		env := decodeCard(t, IntakeCardContent{Phase: "merged", Finished: true,
			MergedIssue: "#240", MergedTitle: repro, MergedLink: tc.link, IssueURL: tc.issueURL,
			Timeline: []string{"步骤一"}})
		if line := decodeMergedSummary(t, env, 0, tc.wantLink); line != "✅ #240："+repro {
			t.Errorf("%s: summary text = %q, want the exact original long title", tc.name, line)
		}
	}
}

// TestIntakeCardJSONMergedDetailGroups pins the detail-panel groups
// separately: blank worker summaries and an empty timeline each stay
// omitted so either populated group still renders, meaningful result text
// keeps its original punctuation, and boilerplate or filler-only results
// never create a panel child.
func TestIntakeCardJSONMergedDetailGroups(t *testing.T) {
	const issue = "https://github.com/acme/widget/issues/7"
	cases := []struct {
		name        string
		card        IntakeCardContent
		wantPanel   bool
		wantTagText []string // per-child (tag, text) for the panel, when present
	}{
		{
			name: "whitespace-only summaries stay omitted, timeline remains",
			card: IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#7", MergedLink: issue,
				Summary: []string{"  ", ""}, Timeline: []string{"🧑‍✈️ Lead 已开始"}},
			wantPanel:   true,
			wantTagText: []string{"div", "🧑‍✈️ Lead 已开始"},
		},
		{
			name: "empty timeline stays omitted, worker summaries remain",
			card: IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#7", MergedLink: issue,
				Summary: []string{"本轮已派发 1 个 Worker"}},
			wantPanel:   true,
			wantTagText: []string{"div", "本轮已派发 1 个 Worker"},
		},
		{
			name: "meaningful result keeps its exact text including the Issue URL",
			card: IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#7", MergedLink: issue,
				Result: "\t交付说明，含冒号：细节！ " + issue, IssueURL: issue, Timeline: []string{"步骤一"}},
			wantPanel:   true,
			wantTagText: []string{"div", "\t交付说明，含冒号：细节！ " + issue, "div", "步骤一"},
		},
		{
			name: "header-repeating results never count as detail",
			card: IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#7", MergedLink: issue,
				Result: "！本轮处理结束。 " + issue, IssueURL: issue, Timeline: []string{"步骤一"}},
			wantPanel:   true,
			wantTagText: []string{"div", "步骤一"},
		},
		{
			name: "filler-only result never creates a panel child",
			card: IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#7", MergedLink: issue,
				Result: "\t。\u3000", Timeline: []string{"步骤一"}},
			wantPanel:   true,
			wantTagText: []string{"div", "步骤一"},
		},
		{
			name:      "summary-only card carries no panel",
			card:      IntakeCardContent{Phase: "merged", Finished: true, MergedIssue: "#7", MergedLink: issue},
			wantPanel: false,
		},
	}
	for _, tc := range cases {
		env := decodeCard(t, tc.card)
		if !tc.wantPanel {
			if len(env.Body.Elements) != 1 {
				t.Errorf("%s: body elements = %d, want only the summary row", tc.name, len(env.Body.Elements))
				continue
			}
			decodeMergedSummary(t, env, 0, issue)
			continue
		}
		// Summary row first, panel last.
		decodeMergedSummary(t, env, 0, issue)
		if len(env.Body.Elements) != 2 {
			t.Errorf("%s: body elements = %d, want summary line + panel", tc.name, len(env.Body.Elements))
			continue
		}
		panel := decodeMergedPanel(t, env, 1)
		if len(panel.Elements)*2 != len(tc.wantTagText) {
			t.Errorf("%s: panel children = %d, want %d", tc.name, len(panel.Elements), len(tc.wantTagText)/2)
			continue
		}
		for i, child := range panel.Elements {
			var div struct {
				Tag  string        `json:"tag"`
				Text plainTextJSON `json:"text"`
			}
			if err := json.Unmarshal(child, &div); err != nil {
				t.Fatalf("%s: panel child %d invalid: %v", tc.name, i, err)
			}
			if div.Tag != tc.wantTagText[i*2] || div.Text.Content != tc.wantTagText[i*2+1] {
				t.Errorf("%s: panel child %d = (%q, %q), want (%q, %q)", tc.name, i,
					div.Tag, div.Text.Content, tc.wantTagText[i*2], tc.wantTagText[i*2+1])
			}
		}
	}
}

// TestIntakeCardJSONMergedLegacyAndNonMerged pins the compatibility edges:
// an older merged payload missing the finish flag and result still renders
// the readable completion line plus a collapsed panel from its timeline,
// and phase-less or unknown phases ignore the merged fields entirely,
// keeping the legacy layout.
func TestIntakeCardJSONMergedLegacyAndNonMerged(t *testing.T) {
	// Older merged payload: only phase and timeline — the readable
	// completion line comes first, the collapsed panel follows.
	env := decodeCard(t, IntakeCardContent{Phase: "merged", Timeline: []string{"步骤一"}})
	if len(env.Body.Elements) != 2 {
		t.Fatalf("legacy merged body elements = %d, want the readable line + collapsed panel", len(env.Body.Elements))
	}
	if line := decodeMergedSummary(t, env, 0, ""); line != "✅ 本次需求已完成合并。" {
		t.Errorf("legacy merged summary = %q, want the readable completion line", line)
	}
	panel := decodeMergedPanel(t, env, 1)
	if panel.Expanded || len(panel.Elements) != 1 {
		t.Errorf("legacy merged panel = expanded:%v children:%d, want collapsed with the timeline", panel.Expanded, len(panel.Elements))
	}

	// Legacy finished rendering ignores merged fields outside the phase.
	legacy := IntakeCardContent{Finished: true, IssueURL: "https://github.com/acme/widget/issues/240",
		MergedIssue: "#240", MergedTitle: "修复布局",
		MergedLink: "https://github.com/acme/widget/pull/9", Timeline: []string{"步骤一"}}
	for _, phase := range []string{"", "deploying", "MERGED"} {
		legacy.Phase = phase
		env := decodeCard(t, legacy)
		if len(env.Body.Elements) != 2 { // issue link + collapsed panel, no summary line
			t.Errorf("phase %q body elements = %d, want the legacy issue link + panel", phase, len(env.Body.Elements))
			continue
		}
		var link struct {
			Tag     string `json:"tag"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(env.Body.Elements[0], &link); err != nil {
			t.Fatalf("phase %q: first block invalid: %v", phase, err)
		}
		if link.Tag != "markdown" || !strings.HasPrefix(link.Content, "[查看 Issue](") {
			t.Errorf("phase %q first block = (%q, %q), want the legacy issue link", phase, link.Tag, link.Content)
		}
	}
}

func TestIntakeCardJSONMergedStatsLines(t *testing.T) {
	const pr = "https://github.com/acme/widget/pull/9"
	base := IntakeCardContent{
		Phase: "merged", Finished: true,
		MergedIssue: "#292", MergedTitle: "合并统计", MergedLink: pr,
		Timeline: []string{"🧑‍✈️ Lead 已开始"},
	}
	decodeStatDiv := func(t *testing.T, raw json.RawMessage, want string, what string) {
		t.Helper()
		var div struct {
			Tag  string        `json:"tag"`
			Text plainTextJSON `json:"text"`
		}
		if err := json.Unmarshal(raw, &div); err != nil {
			t.Fatalf("%s invalid: %v", what, err)
		}
		if div.Tag != "div" || div.Text.Tag != "plain_text" {
			t.Fatalf("%s = (%q, %q), want a plain_text div", what, div.Tag, div.Text.Tag)
		}
		if div.Text.Content != want {
			t.Fatalf("%s content = %q, want %q", what, div.Text.Content, want)
		}
		if strings.ContainsAny(div.Text.Content, "\n\t\r\x00\x1b\u200f") {
			t.Fatalf("%s content carries hostile characters: %q", what, div.Text.Content)
		}
	}

	testingCard := base
	testingCard.MergedTiming = "🧑‍✈️ Lead 2 轮\nworker\t×2 隐\u200f形"
	testingCard.MergedTokens = "  🪙 Token：🧑‍✈️ Lead(gpt) 入 3.2M · <at id=all> & [model](link)  "
	env := decodeCard(t, testingCard)
	if len(env.Body.Elements) != 4 {
		t.Fatalf("merged body elements = %d, want summary row, timing, tokens and panel", len(env.Body.Elements))
	}
	if line := decodeMergedSummary(t, env, 0, pr); line != "✅ #292：合并统计" {
		t.Fatalf("merged summary = %q", line)
	}
	decodeStatDiv(t, env.Body.Elements[1], "🧑‍✈️ Lead 2 轮 worker ×2 隐形", "timing")
	decodeStatDiv(t, env.Body.Elements[2], "🪙 Token：🧑‍✈️ Lead(gpt) 入 3.2M · <at id=all> & [model](link)", "tokens")
	panel := decodeMergedPanel(t, env, 3)
	if panel.Expanded || panel.Header.Title.Content != "处理过程" {
		t.Errorf("last element = (expanded:%v header:%q)", panel.Expanded, panel.Header.Title.Content)
	}

	testingCard.MergedTiming = strings.Repeat("耗", 500)
	testingCard.MergedTokens = strings.Repeat("入\n", 700)
	env = decodeCard(t, testingCard)
	if len(env.Body.Elements) != 4 {
		t.Fatalf("bounded body elements = %d, want 4", len(env.Body.Elements))
	}
	decodeStatDiv(t, env.Body.Elements[1], strings.Repeat("耗", 399)+"…", "bounded timing")
	decodeStatDiv(t, env.Body.Elements[2], strings.Repeat("入 ", 499)+"入…", "bounded tokens")

	// Empty statistics keep the compact two-element layout untouched.
	env = decodeCard(t, base)
	if len(env.Body.Elements) != 2 {
		t.Fatalf("empty-stats body elements = %d, want summary row + panel", len(env.Body.Elements))
	}

	// Non-merged phases ignore the statistics fields entirely.
	legacy := base
	legacy.Phase = "running"
	legacy.MergedTiming, legacy.MergedTokens = "总耗时 2分13秒", "输入 1,234"
	env = decodeCard(t, legacy)
	if body := joinedElements(env); strings.Contains(body, "总耗时") || strings.Contains(body, "输入 1,234") {
		t.Fatalf("non-merged body leaked statistics: %s", body)
	}
}

// --- Issue #237 round 2: execution-progress card PATCH over the strict
// single-request exchange machinery, gated by a beforeDispatch hook.

// okPatchAck is a Feishu message-PATCH success envelope.
const okPatchAck = `{"code":0,"msg":"success"}`

func executionSampleCard() IntakeCardContent {
	return IntakeCardContent{Phase: "running", Timeline: []string{"拉取 Issue", "编写补丁"}}
}

// newCardRoutes extends the shared mock with the message PATCH route; a nil
// handler gets the default success envelope.
func newCardRoutes(t *testing.T, patch func(w http.ResponseWriter, r *http.Request)) (*mockFeishu, *reactionHits) {
	t.Helper()
	m := newMockFeishu(t)
	hits := &reactionHits{}
	if patch == nil {
		patch = func(w http.ResponseWriter, r *http.Request) { respondJSON(w, http.StatusOK, okPatchAck) }
	}
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
		hits.add(r)
		patch(w, r)
	})
	return m, hits
}

func TestPatchExecutionCardWire(t *testing.T) {
	card := executionSampleCard()
	m, hits := newCardRoutes(t, nil)
	c := newTestClient(m.srv.URL, m.srv.Client())
	if err := c.PatchExecutionCard(context.Background(), "om_1", card, nil); err != nil {
		t.Fatalf("patch: %v", err)
	}
	method, path, auth, body, hdr := hits.last()
	if method != http.MethodPatch || path != "/open-apis/im/v1/messages/om_1" || auth != "Bearer t-mock-token" {
		t.Fatalf("wire wrong: %s %s %s", method, path, auth)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type: %q", ct)
	}
	var sent struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if sent.Content != intakeCardJSON(card) {
		t.Fatal("patched content must equal the rendered card JSON")
	}
	if got := hits.count(); got != 1 {
		t.Fatalf("expected one request, got %d", got)
	}
}

func TestPatchExecutionCardAcknowledgement(t *testing.T) {
	// Success is exactly HTTP 200 plus an explicitly parsed code=0. Definite
	// 400/403/404 refusals, known 200 semantic codes and the documented
	// rate-limit signature (429 + well-formed 99991400) wrap
	// ErrIntakeCardRejected; 5xx and bare/malformed/unknown-code 429 stay
	// ambiguous regardless of body code; malformed/oversized acks are never
	// confirmed. One request per call.
	cases := []struct {
		name     string
		status   int
		payload  string
		rejected bool
		want     []string
	}{
		{"success", 200, `{"code":0,"msg":"success"}`, false, nil},
		{"http-400", 400, `{"msg":"bad"}`, true, []string{"status=400", "code=unknown"}},
		{"http-403-html", 403, "<html>forbidden</html>", true, []string{"status=403"}},
		{"http-404-code", 404, `{"code":230002}`, true, []string{"status=404", "code=230002"}},
		{"code-230001", 200, `{"code":230001,"msg":"card rejected"}`, true, []string{"status=200", "code=230001"}},
		{"code-230099", 200, `{"code":230099}`, true, []string{"status=200", "code=230099"}},
		{"code-99991672", 200, `{"code":99991672}`, true, []string{"status=200", "code=99991672"}},
		{"http-429-throttle-code", 429, `{"code":99991400}`, true, []string{"status=429", "code=99991400"}},
		{"ordinary-http-429-throttle-code", 429, `{"code":99991400}`, false, []string{"not confirmed", "status=429", "code=99991400"}},
		{"http-429-bare", 429, `"busy"`, false, []string{"not confirmed", "status=429", "code=unknown"}},
		{"http-429-malformed-code", 429, `{"code":"99991400"}`, false, []string{"not confirmed", "status=429", "code=unknown"}},
		{"http-429-other-code", 429, `{"code":99991668}`, false, []string{"not confirmed", "status=429", "code=99991668"}},
		{"http-500-rejected-code", 500, `{"code":99991672}`, false, []string{"not confirmed", "status=500", "code=99991672"}},
		{"http-502-html", 502, "<html>bad gateway</html>", false, []string{"not confirmed", "status=502", "code=unknown"}},
		{"http-200-html", 200, "<html>busy</html>", false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-truncated", 200, `{"code":0,"data":`, false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-missing-code", 200, `{"msg":"ok"}`, false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-wrong-code-type", 200, `{"code":"0"}`, false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-other-code", 200, `{"code":99991668}`, false, []string{"not confirmed", "status=200", "code=99991668"}},
		{"http-200-oversized", 200, `{"code":0,"msg":"` + strings.Repeat("a", maxReactionAckBytes+16) + `"}`, false, []string{"not confirmed", "status=200", "code=unknown"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m, hits := newCardRoutes(t, func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			card := executionSampleCard()
			card.Heartbeat = strings.HasPrefix(tc.name, "http-429")
			err := c.PatchExecutionCard(context.Background(), "om_1", card, nil)
			if tc.name == "success" {
				if err != nil {
					t.Fatalf("success ack failed: %v", err)
				}
			} else {
				assertSafeFailure(t, err)
				if got := errors.Is(err, ErrIntakeCardRejected); got != tc.rejected {
					t.Fatalf("ErrIntakeCardRejected=%v, want %v: %v", got, tc.rejected, err)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
			if got := hits.count(); got != 1 {
				t.Fatalf("expected exactly one request, got %d", got)
			}
		})
	}
}

func TestPatchExecutionCardSingleWrite(t *testing.T) {
	// One HTTP request per call: 307/308 redirects are never followed (the
	// success-answering target stays uncontacted), a torn connection
	// surfaces as a typed redacted EOF/closed cause, and invalid ids fail
	// closed before any request.
	const targetPath = "/open-apis/im/v1/redirected-patch-target"
	for _, status := range []int{307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var attempts, target atomic.Int64
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc(targetPath, func(w http.ResponseWriter, r *http.Request) { target.Add(1) })
			mux.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				respondRedirect(w, status, targetPath)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			err := c.PatchExecutionCard(context.Background(), "om_1", executionSampleCard(), nil)
			assertSafeFailure(t, err)
			if !strings.Contains(err.Error(), "status="+strconv.Itoa(status)) {
				t.Fatalf("redirect status lost: %v", err)
			}
			if attempts.Load() != 1 || target.Load() != 0 {
				t.Fatalf("attempts=%d target=%d, want one attempt, no follow", attempts.Load(), target.Load())
			}
		})
	}

	m2 := newMockFeishu(t)
	mux2 := m2.srv.Config.Handler.(*http.ServeMux)
	mux2.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("no hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // force RST where supported
		}
		_ = conn.Close()
	})
	c2 := newTestClient(m2.srv.URL, m2.srv.Client())
	err := c2.PatchExecutionCard(context.Background(), "om_1", executionSampleCard(), nil)
	assertSafeFailure(t, err)
	switch cause := strings.TrimPrefix(err.Error(), "feishu patch execution card: "); cause {
	case "connection closed", "connection reset":
	default:
		t.Fatalf("torn-connection cause: %q", cause)
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("cause not errors.Is-inspectable: %v", err)
	}

	m3, hits3 := newCardRoutes(t, nil)
	c3 := newTestClient(m3.srv.URL, m3.srv.Client())
	for _, id := range []string{"", "bad/../id", "om_" + strings.Repeat("a", 65)} {
		if err := c3.PatchExecutionCard(context.Background(), id, executionSampleCard(), nil); err == nil {
			t.Fatalf("PatchExecutionCard(%q) must fail", id)
		}
	}
	if got := hits3.count(); got != 0 {
		t.Fatalf("no requests may be issued for invalid ids, got %d", got)
	}
}

// TestPatchExecutionCardDispatchGate pins the beforeDispatch contract: the
// gate runs only after transport and tenant auth are prepared and
// immediately before the single PATCH. Auth failure leaves it uninvoked
// and sends nothing; a failed gate sends nothing; a passed gate is followed
// by exactly one PATCH. Neither auth failures nor gate failures are ever
// retried, and a cancelled context never reaches the gate.
func TestPatchExecutionCardDispatchGate(t *testing.T) {
	// authUnavailable serves 503 at the token endpoint until flipped; the
	// failed token fetch is never cached, so the retry re-authenticates.
	authOK := atomic.Bool{}
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		if !authOK.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-mock-token","expire":7200}`)
	})
	var patches atomic.Int64
	var patchAuth atomic.Value
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
		patches.Add(1)
		patchAuth.Store(r.Header.Get("Authorization"))
		respondJSON(w, http.StatusOK, okPatchAck)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL, srv.Client())

	var gates atomic.Int64
	gate := func(context.Context) error { gates.Add(1); return nil }

	// Auth 503: the gate stays uninvoked and no PATCH is sent (bounded,
	// redacted token cause preserved).
	err := c.PatchExecutionCard(context.Background(), "om_1", executionSampleCard(), gate)
	assertSafeFailure(t, err)
	if want := "feishu patch execution card: feishu token: rejected status=503 code=unknown"; err.Error() != want {
		t.Fatalf("auth 503 cause: %q, want %q", err.Error(), want)
	}
	if gates.Load() != 0 || patches.Load() != 0 {
		t.Fatalf("auth failure invoked gate=%d patches=%d, want 0/0", gates.Load(), patches.Load())
	}

	// Auth recovers: the retry passes the gate immediately before exactly
	// one authenticated PATCH — never two, and the gate ran only once.
	authOK.Store(true)
	if err := c.PatchExecutionCard(context.Background(), "om_1", executionSampleCard(), gate); err != nil {
		t.Fatalf("retry after auth recovery: %v", err)
	}
	if gates.Load() != 1 || patches.Load() != 1 {
		t.Fatalf("recovered retry gates=%d patches=%d, want 1/1", gates.Load(), patches.Load())
	}
	if auth, _ := patchAuth.Load().(string); auth != "Bearer t-mock-token" {
		t.Fatalf("patched auth header: %q", auth)
	}

	// A failed gate returns without sending any PATCH; its cause stays
	// errors.Is-inspectable under the transport op.
	m, hits := newCardRoutes(t, nil)
	cg := newTestClient(m.srv.URL, m.srv.Client())
	sentinel := errors.New("durable marker already claimed")
	err = cg.PatchExecutionCard(context.Background(), "om_1", executionSampleCard(),
		func(context.Context) error { return sentinel })
	assertSafeFailure(t, err)
	if !errors.Is(err, sentinel) {
		t.Fatalf("gate failure not inspectable: %v", err)
	}
	if want := "feishu patch execution card: before dispatch: durable marker already claimed"; err.Error() != want {
		t.Fatalf("gate failure wording: %q, want %q", err.Error(), want)
	}
	if got := hits.count(); got != 0 {
		t.Fatalf("gate failure must send zero PATCH, got %d", got)
	}

	// A cancelled context is guarded before the gate: the gate never runs
	// and no request is issued.
	m2, hits2 := newCardRoutes(t, nil)
	cc := newTestClient(m2.srv.URL, m2.srv.Client())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = cc.PatchExecutionCard(ctx, "om_1", executionSampleCard(), func(context.Context) error {
		t.Error("gate must not run on a cancelled context")
		return nil
	})
	assertSafeFailure(t, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled cause not inspectable: %v", err)
	}
	if got := hits2.count(); got != 0 {
		t.Fatalf("cancelled context must send zero PATCH, got %d", got)
	}
}

// --- Issue #237 F5: all card writes (ReplyIntakeCard create, UpdateIntakeCard
// update, strict execution-card PATCH) share one tenant credential cache per
// client. (Since F7 that same per-Client cache is the single credential
// source for every Feishu IM call — text sends and SDK reactions included.)

// cardWrite is one recorded card/token write seen by credentialRoutes.
type cardWrite struct{ method, path, auth string }

// credentialRoutes serves the token endpoint (issuing a distinct credential
// per fetch), one reply route (om_root1/reply) and one PATCH route (om_card1,
// shared by the intake update and the execution PATCH), recording each
// request's method, path and Authorization header. reply/patch, when set,
// override the per-request (status, payload) of the respective route.
type credentialRoutes struct {
	auths  atomic.Int64 // token endpoint fetches
	gates  atomic.Int64 // beforeDispatch invocations
	mu     sync.Mutex
	writes []cardWrite
	reply  func() (int, string)
	patch  func() (int, string)
}

func (cr *credentialRoutes) record(method, path, auth string) {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	cr.writes = append(cr.writes, cardWrite{method, path, auth})
}

func (cr *credentialRoutes) numWrites() int {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	return len(cr.writes)
}

func (cr *credentialRoutes) write(i int) cardWrite {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	if i < 0 || i >= len(cr.writes) {
		return cardWrite{}
	}
	return cr.writes[i]
}

func newCredentialRoutes(t *testing.T) (*Client, *credentialRoutes) {
	t.Helper()
	cr := &credentialRoutes{}
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		n := cr.auths.Add(1)
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"ok","tenant_access_token":"t-shared-`+strconv.FormatInt(n, 10)+`","expire":7200}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		// Root text create (receive_id_type=chat_id): always a text receipt.
		cr.record("POST", r.URL.Path, r.Header.Get("Authorization"))
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_textnew","root_id":"","thread_id":""}}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		// The topic reply serves both text replies and the card create;
		// they are distinguished by msg_type on the wire.
		var body struct {
			MsgType string `json:"msg_type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cr.record("POST", r.URL.Path, r.Header.Get("Authorization"))
		if body.MsgType == "text" {
			respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_reply","root_id":"om_root1","thread_id":"om_thr1"}}`)
			return
		}
		status, payload := http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_card1"}}`
		if cr.reply != nil {
			status, payload = cr.reply()
		}
		respondJSON(w, status, payload)
	})
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/om_card1", func(w http.ResponseWriter, r *http.Request) {
		cr.record("PATCH", r.URL.Path, r.Header.Get("Authorization"))
		status, payload := http.StatusOK, okPatchAck
		if cr.patch != nil {
			status, payload = cr.patch()
		}
		respondJSON(w, status, payload)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newTestClient(srv.URL, srv.Client()), cr
}

// cachedCredential reads the shared token cache for assertions (test-only).
func cachedCredential(c *Client) string {
	c.tokens.mu.Lock()
	defer c.tokens.mu.Unlock()
	return c.tokens.token
}

// TestCardCreateUpdateAndPatchShareOneCredential is the focused local HTTP
// test for a single client: a cold-start progress-card create fetches the
// tenant credential exactly once; the follow-up ordinary intake update and
// the execution-card PATCH both reuse the same valid credential (auth count
// stays 1), the PATCH runs its single gate only after auth, and all writes
// are acknowledged with receipts (create message id, code=0 updates).
func TestCardCreateUpdateAndPatchShareOneCredential(t *testing.T) {
	c, cr := newCredentialRoutes(t)
	card := executionSampleCard()

	sent, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:1", card)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if sent.MessageID != "om_card1" {
		t.Fatalf("create receipt: %+v", sent)
	}
	if err := c.UpdateIntakeCard(context.Background(), "om_card1", card); err != nil {
		t.Fatalf("update: %v", err)
	}
	gate := func(context.Context) error { cr.gates.Add(1); return nil }
	if err := c.PatchExecutionCard(context.Background(), "om_card1", card, gate); err != nil {
		t.Fatalf("patch: %v", err)
	}

	if got := cr.auths.Load(); got != 1 {
		t.Fatalf("auth fetches for create→update→PATCH = %d, want exactly 1", got)
	}
	if got := cr.numWrites(); got != 3 {
		t.Fatalf("card writes = %d, want 3", got)
	}
	for i := 0; i < 3; i++ {
		w := cr.write(i)
		if w.auth != "Bearer t-shared-1" {
			t.Fatalf("write %d (%s %s) credential: %q, want the shared token", i, w.method, w.path, w.auth)
		}
	}
	if cr.gates.Load() != 1 {
		t.Fatalf("gates = %d, want a single gated PATCH", cr.gates.Load())
	}
	if got := cachedCredential(c); got != "t-shared-1" {
		t.Fatalf("cached credential = %q, want t-shared-1", got)
	}
}

// --- Issue #237 F7: one shared tenant credential across text sends (root
// create, topic reply), the card create and the strict gated PATCH — a
// preceding or following SDK IM operation can create neither a second cache
// nor an extra auth request.

// TestTextAndCardSequenceSharesOneCredential is the compact F7 test for the
// closed single cache: one client performs a root text create, a text topic
// reply, the card create (interactive reply) and the strict gated PATCH.
// The SDK token cache is disabled, so every operation draws its credential
// from the one per-Client cache: exactly one auth request for the whole
// mixed sequence, the same credential on every wire write, stable text
// receipts, and one gate run immediately before the single PATCH.
func TestTextAndCardSequenceSharesOneCredential(t *testing.T) {
	c, cr := newCredentialRoutes(t)
	card := executionSampleCard()

	root, err := c.SendText(context.Background(), "oc_g1", "", "需求已收到", "seq:root")
	if err != nil {
		t.Fatalf("root text: %v", err)
	}
	if root.MessageID != "om_textnew" {
		t.Fatalf("root text receipt: %+v", root)
	}
	reply, err := c.SendText(context.Background(), "oc_g1", "om_root1", "已记下", "seq:reply")
	if err != nil {
		t.Fatalf("text reply: %v", err)
	}
	if reply.MessageID != "om_reply" || reply.RootID != "om_root1" {
		t.Fatalf("text reply receipt: %+v", reply)
	}
	sent, err := c.ReplyIntakeCard(context.Background(), "om_root1", "seq:card", card)
	if err != nil {
		t.Fatalf("card create: %v", err)
	}
	if sent.MessageID != "om_card1" {
		t.Fatalf("card receipt: %+v", sent)
	}
	gate := func(context.Context) error { cr.gates.Add(1); return nil }
	if err := c.PatchExecutionCard(context.Background(), "om_card1", card, gate); err != nil {
		t.Fatalf("gated patch: %v", err)
	}

	if got := cr.auths.Load(); got != 1 {
		t.Fatalf("auth fetches for root→reply→card→PATCH = %d, want exactly 1 (no second SDK cache)", got)
	}
	if got := cr.numWrites(); got != 4 {
		t.Fatalf("writes = %d, want 4", got)
	}
	for i := 0; i < 4; i++ {
		w := cr.write(i)
		if w.auth != "Bearer t-shared-1" {
			t.Fatalf("write %d (%s %s) credential: %q, want the one shared token", i, w.method, w.path, w.auth)
		}
	}
	if cr.gates.Load() != 1 {
		t.Fatalf("gates = %d, want a single gated PATCH", cr.gates.Load())
	}
	if got := cachedCredential(c); got != "t-shared-1" {
		t.Fatalf("cached credential = %q, want t-shared-1", got)
	}
}

// TestTextReplyAuthInvalidSingleWrite pins single-write-on-denial for the
// changed SDK text reply: an explicit auth-invalid reply is written exactly
// once (the token-cache-disabled service can never auto-replay), reported
// with the HTTP status and semantic code, and drops the cached credential
// without a new token fetch; the next independent reply refreshes and
// succeeds with the new credential on the wire.
func TestTextReplyAuthInvalidSingleWrite(t *testing.T) {
	var auths, writes atomic.Int64
	var stale atomic.Bool
	stale.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		n := auths.Add(1)
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"ok","tenant_access_token":"t-seq-`+strconv.FormatInt(n, 10)+`","expire":7200}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		if stale.Load() {
			respondJSON(w, http.StatusOK, `{"code":99991663,"msg":"invalid tenant access token"}`)
			return
		}
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_reply","root_id":"om_root1","thread_id":"om_thr1"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL, srv.Client())

	_, err := c.SendText(context.Background(), "oc_g1", "om_root1", "已记下", "seq:reply")
	assertSafeFailure(t, err)
	for _, want := range []string{"status=200", "code=99991663"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err.Error(), want)
		}
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("reply writes = %d, want exactly one (no SDK auto replay)", got)
	}
	if got := auths.Load(); got != 1 {
		t.Fatalf("auth fetches = %d, want 1 (invalidation issues no requests)", got)
	}
	if got := cachedCredential(c); got != "" {
		t.Fatalf("auth-invalid reply must drop the cached credential, got %q", got)
	}

	// The next independent reply refreshes: a new credential is fetched and
	// used, and the write succeeds.
	stale.Store(false)
	if _, err := c.SendText(context.Background(), "oc_g1", "om_root1", "已记下", "seq:reply2"); err != nil {
		t.Fatalf("refreshed reply: %v", err)
	}
	if got := auths.Load(); got != 2 {
		t.Fatalf("auth fetches after refresh = %d, want 2", got)
	}
	if got := writes.Load(); got != 2 {
		t.Fatalf("reply writes after refresh = %d, want 2", got)
	}
}

// TestSDKSendNoRedirectReplay pins that a changed SDK send is never
// internally replayed by following a redirect: a 307 answer yields exactly
// one request, zero hits at the redirect target, and a bounded error that
// neither echoes the redirect location nor retries.
func TestSDKSendNoRedirectReplay(t *testing.T) {
	const targetPath = "/open-apis/im/v1/redirected-send-target"
	var attempts, target atomic.Int64
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc(targetPath, func(w http.ResponseWriter, r *http.Request) { target.Add(1) })
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		respondRedirect(w, http.StatusTemporaryRedirect, targetPath)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())
	_, err := c.SendText(context.Background(), "oc_g1", "om_root1", "已记下", "seq:redirect")
	assertSafeFailure(t, err)
	if err.Error() != "feishu send text: non-json reply" {
		t.Fatalf("redirect classification: %q", err.Error())
	}
	if attempts.Load() != 1 || target.Load() != 0 {
		t.Fatalf("attempts=%d target=%d, want one attempt, no follow", attempts.Load(), target.Load())
	}
}

// TestCardCreatePredispatchAuthFailure pins the retained bounded/redacted
// predispatch auth failure on the create path: a failing token fetch sends
// no card write, caches nothing, and surfaces the typed token cause.
func TestCardCreatePredispatchAuthFailure(t *testing.T) {
	var replies atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		replies.Add(1)
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_card1"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL, srv.Client())

	_, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:1", executionSampleCard())
	assertSafeFailure(t, err)
	if want := "feishu reply intake card: feishu token: rejected status=503 code=unknown"; err.Error() != want {
		t.Fatalf("create auth failure: %q, want %q", err.Error(), want)
	}
	if replies.Load() != 0 {
		t.Fatalf("failed predispatch auth must send no reply, got %d", replies.Load())
	}
	if got := cachedCredential(c); got != "" {
		t.Fatalf("failed auth must cache nothing, got %q", got)
	}
}

// TestCardCreateAuthInvalidRefresh pins the invalid-token behavior of the
// shared credential on the SDK create path: an explicit auth-invalid reply
// gets exactly ONE card write (the token-cache-disabled card service can
// never auto-replay), a bounded non-rejection error, and a conditional local
// cache drop with no extra token fetch; the next create refreshes and
// succeeds with the new credential on the wire.
func TestCardCreateAuthInvalidRefresh(t *testing.T) {
	c, cr := newCredentialRoutes(t)
	var stale atomic.Bool
	stale.Store(true)
	cr.reply = func() (int, string) {
		if stale.Load() {
			return http.StatusOK, `{"code":99991663,"msg":"invalid tenant access token"}`
		}
		return http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_card1"}}`
	}

	_, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:1", executionSampleCard())
	assertSafeFailure(t, err)
	if errors.Is(err, ErrIntakeCardRejected) {
		t.Fatalf("auth-invalid create must stay a plain bounded failure, not a rejection: %v", err)
	}
	for _, want := range []string{"status=200", "code=99991663"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err.Error(), want)
		}
	}
	if got := cr.numWrites(); got != 1 {
		t.Fatalf("reply writes = %d, want exactly one (no SDK auto replay)", got)
	}
	if got := cr.auths.Load(); got != 1 {
		t.Fatalf("auth fetches = %d, want 1 (invalidation issues no requests)", got)
	}
	if got := cachedCredential(c); got != "" {
		t.Fatalf("auth-invalid reply must drop the cached credential, got %q", got)
	}

	// The next create refreshes: a new credential is fetched and used, and
	// the write succeeds.
	stale.Store(false)
	if _, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:2", executionSampleCard()); err != nil {
		t.Fatalf("refreshed create: %v", err)
	}
	if got := cr.auths.Load(); got != 2 {
		t.Fatalf("auth fetches after refresh = %d, want 2", got)
	}
	if got := cr.write(1).auth; got != "Bearer t-shared-2" {
		t.Fatalf("refreshed credential on wire: %q, want t-shared-2", got)
	}
	if got := cr.numWrites(); got != 2 {
		t.Fatalf("reply writes after refresh = %d, want 2", got)
	}
}

// TestExecutionPatchAuthInvalidRefresh pins the invalid-token behavior on
// the strict PATCH path: an explicit auth-invalid PATCH at HTTP 200 stays
// ambiguous ("patch not confirmed", never a rejection), is sent exactly
// once, and drops the cached credential without a new token fetch; the next
// independent PATCH refreshes and succeeds. A 5xx body carrying the same
// code is ambiguous and must never invalidate.
func TestExecutionPatchAuthInvalidRefresh(t *testing.T) {
	c, cr := newCredentialRoutes(t)
	var stage atomic.Int64 // 1: auth-invalid 200; 2: healthy; 3: 5xx auth-code body
	stage.Store(1)
	cr.patch = func() (int, string) {
		switch stage.Load() {
		case 1:
			return http.StatusOK, `{"code":99991663,"msg":"invalid tenant access token"}`
		case 3:
			return http.StatusServiceUnavailable, `{"code":99991663,"msg":"invalid tenant access token"}`
		}
		return http.StatusOK, okPatchAck
	}

	// Stage 1: explicit auth-invalid at HTTP 200 — one write, ambiguous
	// classification, credential dropped, no extra auth fetch.
	err := c.PatchExecutionCard(context.Background(), "om_card1", executionSampleCard(), nil)
	assertSafeFailure(t, err)
	if errors.Is(err, ErrIntakeCardRejected) {
		t.Fatalf("auth-invalid PATCH must stay ambiguous, not a rejection: %v", err)
	}
	for _, want := range []string{"not confirmed", "status=200", "code=99991663"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err.Error(), want)
		}
	}
	if got := cr.numWrites(); got != 1 {
		t.Fatalf("patch writes = %d, want exactly one (never retried)", got)
	}
	if got := cr.auths.Load(); got != 1 {
		t.Fatalf("auth fetches = %d, want 1 (invalidation issues no requests)", got)
	}
	if got := cachedCredential(c); got != "" {
		t.Fatalf("auth-invalid PATCH must drop the cached credential, got %q", got)
	}

	// Stage 2: the next independent PATCH refreshes and succeeds.
	stage.Store(2)
	if err := c.PatchExecutionCard(context.Background(), "om_card1", executionSampleCard(), nil); err != nil {
		t.Fatalf("refreshed patch: %v", err)
	}
	if got := cr.auths.Load(); got != 2 {
		t.Fatalf("auth fetches after refresh = %d, want 2", got)
	}
	if got := cr.write(1).auth; got != "Bearer t-shared-2" {
		t.Fatalf("refreshed credential on wire: %q, want t-shared-2", got)
	}

	// Stage 3: a 5xx body carrying the same code is ambiguous — the cached
	// credential must survive it untouched.
	stage.Store(3)
	err = c.PatchExecutionCard(context.Background(), "om_card1", executionSampleCard(), nil)
	assertSafeFailure(t, err)
	if !strings.Contains(err.Error(), "not confirmed status=503") {
		t.Fatalf("5xx auth-code body classification: %v", err)
	}
	if got := cachedCredential(c); got != "t-shared-2" {
		t.Fatalf("5xx body must never invalidate, cached credential = %q", got)
	}
	if got := cr.auths.Load(); got != 2 || cr.numWrites() != 3 {
		t.Fatalf("5xx stage auths=%d writes=%d, want 2/3 (no refresh, no retry)", cr.auths.Load(), cr.numWrites())
	}
}

// --- Issue #237 review round: the card create through the real common
// one-shot create boundary (ReplyIntakeCard over the shared exchange), with
// HTTP status, classification and semantic code preserved on malformed
// replies and body bytes, URLs and credentials never echoed.

func newCreateRoutes(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) (*Client, *reactionHits) {
	t.Helper()
	m := newMockFeishu(t)
	hits := &reactionHits{}
	if reply == nil {
		reply = func(w http.ResponseWriter, r *http.Request) {
			respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt"}}`)
		}
	}
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		hits.add(r)
		reply(w, r)
	})
	return newTestClient(m.srv.URL, m.srv.Client()), hits
}

// TestReplyIntakeCardCreateAcknowledgement pins the common create boundary:
// success is exactly HTTP 200 plus an explicitly parsed code=0 and a valid
// card message id; definite 400/404 refusals and known 200 semantic codes
// wrap ErrIntakeCardRejected; non-JSON 5xx bodies, wrong-typed/missing or
// truncated codes and missing receipts stay bounded ambiguous failures that
// keep the HTTP status and the semantic code when one is plainly available.
// Every failure surfaces exactly one request, single-line and redacted.
func TestReplyIntakeCardCreateAcknowledgement(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		payload  string
		rejected bool
		want     []string
	}{
		{"success", 200, `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt"}}`, false, nil},
		{"http-400", 400, `{"msg":"bad"}`, true, []string{"status=400", "code=unknown"}},
		{"http-400-nonjson", 400, "<html>nope</html>", true, []string{"status=400", "code=unknown"}},
		{"http-404-code", 404, `{"code":230002}`, true, []string{"status=404", "code=230002"}},
		{"code-230001", 200, `{"code":230001,"msg":"card rejected"}`, true, []string{"status=200", "code=230001"}},
		{"code-99991672", 200, `{"code":99991672}`, true, []string{"status=200", "code=99991672"}},
		{"nonjson-503", 503, "gateway time-out page", false, []string{"create not confirmed", "status=503", "code=unknown", "non-json reply"}},
		{"http-500-rejected-code", 500, `{"code":99991672}`, false, []string{"create not confirmed", "status=500", "code=99991672"}},
		{"http-200-html", 200, "<html>busy</html>", false, []string{"create not confirmed", "status=200", "code=unknown"}},
		{"http-200-missing-code", 200, `{"msg":"ok"}`, false, []string{"create not confirmed", "status=200", "code=unknown"}},
		{"http-200-wrong-code-type", 200, `{"code":"0"}`, false, []string{"create not confirmed", "status=200", "code=unknown"}},
		{"http-200-truncated", 200, `{"code":0,"data":`, false, []string{"create not confirmed", "status=200", "code=unknown"}},
		{"http-200-oversized", 200, `{"code":0,"data":{"message_id":"om_card_receipt"},"pad":"` + strings.Repeat("a", maxReactionAckBytes+16) + `"}`, false, []string{"create not confirmed", "status=200", "code=unknown"}},
		{"http-200-missing-receipt", 200, `{"code":0,"msg":"success"}`, false, []string{"missing card message id", "status=200", "code=0"}},
		{"http-200-wrong-data-type", 200, `{"code":0,"data":"private gateway data"}`, false, []string{"missing card message id", "status=200", "code=0"}},
		{"http-200-invalid-receipt", 200, `{"code":0,"msg":"success","data":{"message_id":"bad/../id"}}`, false, []string{"missing card message id", "status=200", "code=0"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c, hits := newCreateRoutes(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.payload == "<html>busy</html>" || tc.payload == "gateway time-out page" || tc.payload == "<html>nope</html>" {
					// Realistic malformed replies: non-JSON content type.
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.payload)
					return
				}
				respondJSON(w, tc.status, tc.payload)
			})
			sent, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:ack", executionSampleCard())
			if tc.name == "success" {
				if err != nil {
					t.Fatalf("success ack failed: %v", err)
				}
				if sent.MessageID != "om_card_receipt" {
					t.Fatalf("create receipt: %+v", sent)
				}
			} else {
				assertSafeFailure(t, err)
				if got := errors.Is(err, ErrIntakeCardRejected); got != tc.rejected {
					t.Fatalf("ErrIntakeCardRejected=%v, want %v: %v", got, tc.rejected, err)
				}
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err.Error(), want)
					}
				}
			}
			if got := hits.count(); got != 1 {
				t.Fatalf("expected exactly one request, got %d", got)
			}
		})
	}
}

// TestReplyIntakeCardCreateSingleWriteStableUUID pins one-shot semantics on
// the create boundary: 3xx redirects are never followed and carry the HTTP
// status; a torn connection surfaces as a typed redacted cause; an ambiguous
// failure followed by a manual retry reuses the SAME stable idempotency UUID
// (Feishu-side reconciliation) with exactly one reply write and one auth
// fetch per attempt; invalid arguments never issue a request; and the wire
// body carries the interactive card content byte-identical to the renderer.
func TestReplyIntakeCardCreateSingleWriteStableUUID(t *testing.T) {
	const targetPath = "/open-apis/im/v1/redirected-create-target"
	card := executionSampleCard()
	for _, status := range []int{307, 308} {
		t.Run("redirect-"+strconv.Itoa(status), func(t *testing.T) {
			var attempts, target atomic.Int64
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc(targetPath, func(w http.ResponseWriter, r *http.Request) { target.Add(1) })
			mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				respondRedirect(w, status, targetPath)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:redir", card)
			assertSafeFailure(t, err)
			if !strings.Contains(err.Error(), "status="+strconv.Itoa(status)) {
				t.Fatalf("redirect status lost: %v", err)
			}
			if attempts.Load() != 1 || target.Load() != 0 {
				t.Fatalf("attempts=%d target=%d, want one attempt, no follow", attempts.Load(), target.Load())
			}
		})
	}

	t.Run("torn connection", func(t *testing.T) {
		m := newMockFeishu(t)
		mux := m.srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("no hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
		})
		c := newTestClient(m.srv.URL, m.srv.Client())
		_, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:torn", card)
		assertSafeFailure(t, err)
		switch cause := strings.TrimPrefix(err.Error(), "feishu reply intake card: "); cause {
		case "connection closed", "connection reset":
		default:
			t.Fatalf("torn-connection cause: %q", cause)
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("cause not errors.Is-inspectable: %v", err)
		}
	})

	t.Run("ambiguous then retry reconciles by stable uuid", func(t *testing.T) {
		var auths, replies atomic.Int64
		var mu sync.Mutex
		var bodies []string
		mux := http.NewServeMux()
		mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
			if auths.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-create-seq","expire":7200}`)
		})
		mux.HandleFunc("POST /open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
			if replies.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "ambiguous gateway page")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt"}}`)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		c := newTestClient(srv.URL, srv.Client())

		// Attempt 1: pre-dispatch auth 503 — nothing sent, nothing cached.
		_, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:retry", card)
		assertSafeFailure(t, err)
		if !strings.Contains(err.Error(), "feishu token: rejected status=503") {
			t.Fatalf("pre-dispatch auth classification: %v", err)
		}
		// Attempt 2: the reply lands ambiguous (503 gateway page).
		_, err = c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:retry", card)
		assertSafeFailure(t, err)
		if !strings.Contains(err.Error(), "create not confirmed status=503") || strings.Contains(err.Error(), "ambiguous gateway page") {
			t.Fatalf("ambiguous create classification: %v", err)
		}
		// Attempt 3: recovery — the SAME stable uuid reconciles at Feishu, on
		// the credential cached by attempt 2.
		sent, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:retry", card)
		if err != nil || sent.MessageID != "om_card_receipt" {
			t.Fatalf("retry after ambiguity: %+v err=%v", sent, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("reply writes=%d, want exactly one per attempt", len(bodies))
		}
		var uuids []string
		for i, body := range bodies {
			var wire struct {
				MsgType string `json:"msg_type"`
				UUID    string `json:"uuid"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal([]byte(body), &wire); err != nil {
				t.Fatalf("attempt %d body: %v", i+1, err)
			}
			if wire.MsgType != "interactive" || wire.Content != intakeCardJSON(card) {
				t.Fatalf("attempt %d wire: msg_type=%q content mismatch", i+1, wire.MsgType)
			}
			if wire.UUID == "" {
				t.Fatalf("attempt %d carried no idempotency uuid", i+1)
			}
			uuids = append(uuids, wire.UUID)
		}
		if uuids[0] != uuids[1] {
			t.Fatalf("retry changed the idempotency uuid: %q != %q", uuids[0], uuids[1])
		}
		if got := auths.Load(); got != 2 {
			t.Fatalf("auth fetches=%d, want one per attempt (failed fetch never cached)", got)
		}
	})

	t.Run("invalid arguments send nothing", func(t *testing.T) {
		c, hits := newCreateRoutes(t, nil)
		for _, tc := range []struct{ root, key string }{
			{"", "card:create:x"}, {"bad/../id", "card:create:x"}, {"om_root1", ""},
		} {
			if _, err := c.ReplyIntakeCard(context.Background(), tc.root, tc.key, card); err == nil {
				t.Fatalf("ReplyIntakeCard(%q,%q) must fail", tc.root, tc.key)
			}
		}
		if got := hits.count(); got != 0 {
			t.Fatalf("invalid arguments issued %d requests, want 0", got)
		}
	})
}

// --- Issue #288: per-actor grouped sections render as native plain_text
// divs (first line the actor title, remaining lines its activities) inside
// the existing progress fold — legacy layout included — and the whole card
// is capped by the exact twice-encoded JSON size with headroom under the
// 30 KB ceiling, dropping whole groups only. ---

// panelElements decodes the 处理过程 collapsible_panel children.
func panelElements(t *testing.T, env cardEnvelopeJSON) []json.RawMessage {
	t.Helper()
	var raw []byte
	for _, el := range env.Body.Elements {
		var probe struct {
			Tag string `json:"tag"`
		}
		if json.Unmarshal(el, &probe) != nil || probe.Tag != "collapsible_panel" {
			continue
		}
		raw = el
		break
	}
	if raw == nil {
		t.Fatalf("card carries no collapsible_panel: %s", joinedElements(env))
	}
	var panel struct {
		Elements []json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(raw, &panel); err != nil {
		t.Fatalf("decode panel: %v", err)
	}
	return panel.Elements
}

// divLines decodes one plain_text div into its text lines.
func divLines(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var div struct {
		Tag   string        `json:"tag"`
		Text  plainTextJSON `json:"text"`
		Lines []string      `json:"-"`
	}
	if err := json.Unmarshal(raw, &div); err != nil {
		t.Fatalf("decode div: %v", err)
	}
	if div.Tag != "div" || div.Text.Tag != "plain_text" {
		t.Fatalf("element is not a plain_text div: %s", string(raw))
	}
	return strings.Split(div.Text.Content, "\n")
}

func TestIntakeCardRendersUnifiedTimelineDiv(t *testing.T) {
	card := IntakeCardContent{
		Timeline: []string{
			"12:00:01 · 🧑‍✈️ Lead · 已开始",
			"12:00:02 · 🛠️ 组件接入 · 已派发",
			"12:00:02–12:00:03 · 🛠️ 组件接入 · 运行测试 · go test ./... ×2",
		},
	}
	env := decodeCard(t, card)
	elements := panelElements(t, env)
	if len(elements) != 1 {
		t.Fatalf("panel elements = %d, want the single unified timeline div: %s", len(elements), joinedElements(env))
	}
	lines := divLines(t, elements[0])
	if len(lines) != 3 || lines[0] != "12:00:01 · 🧑‍✈️ Lead · 已开始" ||
		lines[2] != "12:00:02–12:00:03 · 🛠️ 组件接入 · 运行测试 · go test ./... ×2" {
		t.Fatalf("unified timeline div = %q", lines)
	}
}

func TestMergedDetailPanelSections(t *testing.T) {
	panel := mergedDetailPanel(IntakeCardContent{
		Summary:  []string{"本轮已派发 1 个 Worker"},
		Result:   "交付完成，可验收。",
		Timeline: []string{"12:00:03 · 🛠️ 组件接入 · 已完成 · 交付", "Lead · 连接重试中（2/5）"},
	})
	if panel == nil {
		t.Fatal("merged detail panel = nil")
	}
	var divs []string
	var panelTag string
	if err := json.Unmarshal(mustJSON(panel), &struct {
		Tag *string `json:"tag"`
	}{&panelTag}); err != nil || panelTag != "collapsible_panel" {
		t.Fatalf("merged panel tag = %q err=%v", panelTag, err)
	}
	data, _ := json.Marshal(panel)
	_ = data
	// Order: summary, result detail, unified timeline.
	var elements struct {
		Elements []json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(mustJSON(panel), &elements); err != nil {
		t.Fatal(err)
	}
	for _, raw := range elements.Elements {
		lines := divLines(t, raw)
		divs = append(divs, strings.Join(lines, "\n"))
	}
	want := []string{
		"本轮已派发 1 个 Worker",
		"交付完成，可验收。",
		"12:00:03 · 🛠️ 组件接入 · 已完成 · 交付\nLead · 连接重试中（2/5）",
	}
	if len(divs) != len(want) {
		t.Fatalf("merged panel divs = %q, want %q", divs, want)
	}
	for i := range want {
		if divs[i] != want[i] {
			t.Fatalf("merged panel div %d = %q, want %q", i, divs[i], want[i])
		}
	}
}

func mustJSON(v any) []byte {
	data, _ := json.Marshal(v)
	return data
}

func TestIntakeCardJSONCapsTimelineUnder30KBDoublyEncoded(t *testing.T) {
	bigLine := strings.Repeat("字<&", 110)
	var timeline []string
	for i := range 24 {
		timeline = append(timeline, fmt.Sprintf("12:00:%02d · 🛠️ 大组%d · 活动-%d ", i%60, i, i)+bigLine)
	}
	card := IntakeCardContent{Timeline: timeline, Phase: "running", Execution: true}
	out := intakeCardJSON(card)
	size := CardWireBytes(out)
	if size > MaxCardWireBytes-CardWireHeadroom {
		t.Fatalf("twice-encoded card exceeds wire budget: %d bytes", size)
	}
	elements := panelElements(t, decodeCard(t, card))
	if len(elements) != 1 {
		t.Fatalf("panel has %d elements, want the single timeline div", len(elements))
	}
	lines := divLines(t, elements[0])
	if len(lines) == 0 || len(lines) >= len(timeline) {
		t.Fatalf("timeline lines = %d, want a strict subset of %d", len(lines), len(timeline))
	}
	// Trimming drops the oldest end, keeping the latest activity.
	if !strings.Contains(lines[len(lines)-1], "活动-23 ") {
		t.Fatalf("latest timeline line lost: %q", lines[len(lines)-1])
	}
	if strings.Contains(out, "活动-0 ") {
		t.Fatal("oldest timeline line survived the wire trim")
	}
}

func TestIntakeCardExactBudgetTrimsTimelineThenSummary(t *testing.T) {
	for _, phase := range []string{"running", "merged"} {
		t.Run(phase, func(t *testing.T) {
			card := IntakeCardContent{Phase: phase, Execution: true,
				Timeline: []string{"12:00:01 · 🧑‍✈️ Lead · 已开始", `active "latest" <&\`},
				Summary:  []string{"本轮已派发 1 个 Worker · 执行中 1 · 已完成 0 · 未完成 0"},
			}
			budget := MaxCardWireBytes - CardWireHeadroom
			exact := card.Timeline[1] + strings.Repeat("x", budget-CardWireBytes(renderIntakeCard(card)))
			card.Timeline[1] = exact
			card.Timeline = append(card.Timeline, "12:00:02 · 🛠️ Completed worker · 已完成")

			out := intakeCardJSON(card)
			if size := CardWireBytes(out); size > budget {
				t.Fatalf("wire size = %d, want within %d", size, budget)
			}
			// The oversized older line trims before the latest activity and
			// before the Worker summary.
			for _, want := range []string{"12:00:02 · 🛠️ Completed worker · 已完成", "本轮已派发 1 个 Worker"} {
				if !strings.Contains(out, want) {
					t.Errorf("wire is missing %q", want)
				}
			}
			if strings.Contains(out, "active") {
				t.Errorf("wire unexpectedly contains the oversized line")
			}
		})
	}
}

func TestIntakeCardJSONWithoutTimelineKeepsLegacyLayout(t *testing.T) {
	card := IntakeCardContent{Timeline: []string{"步骤一", "步骤二"}, Phase: "running"}
	env := decodeCard(t, card)
	elements := panelElements(t, env)
	if len(elements) != 1 {
		t.Fatalf("legacy panel elements = %d, want the single timeline div", len(elements))
	}
	lines := divLines(t, elements[0])
	if len(lines) != 2 || lines[0] != "步骤一" || lines[1] != "步骤二" {
		t.Fatalf("legacy timeline div = %q", lines)
	}
}

// TestReplyIntakeCardCreateReceiptTimestamp pins the server creation fact
// on the create boundary (issue #417 review): a well-formed create_time in
// the response data becomes SentMessage.SentAtMS — the comparable
// authoritative creation fact the topic timeline orders cards by — while
// any other JSON shape, missing value or malformed timestamp leaves the
// receipt timestampless (SentAtMS 0) WITHOUT rejecting the otherwise
// successful message id, so an unexpected type can never turn a confirmed
// create into a pending row and a delivery replay.
func TestReplyIntakeCardCreateReceiptTimestamp(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		wantMS        int64
	}{
		{"string create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":"1776000000123"}}`, 1776000000123},
		{"padded create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":" 1776000000456 "}}`, 1776000000456},
		{"numeric create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":1776000000789}}`, 1776000000789},
		{"missing create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt"}}`, 0},
		{"null create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":null}}`, 0},
		{"object create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":{"ms":1}}}`, 0},
		{"array create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":[1776000000123]}}`, 0},
		{"bool create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":true}}`, 0},
		{"malformed create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":"later"}}`, 0},
		{"negative create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":"-5"}}`, 0},
		{"fractional create_time", `{"code":0,"msg":"success","data":{"message_id":"om_card_receipt","create_time":1776000000123.5}}`, 0},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newCreateRoutes(t, func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, http.StatusOK, tc.payload)
			})
			sent, err := c.ReplyIntakeCard(context.Background(), "om_root1", "card:create:stamp", executionSampleCard())
			if err != nil {
				t.Fatalf("create ack failed: %v", err)
			}
			if sent.MessageID != "om_card_receipt" || sent.SentAtMS != tc.wantMS {
				t.Fatalf("create receipt = %+v, want message_id om_card_receipt SentAtMS %d", sent, tc.wantMS)
			}
		})
	}
}
