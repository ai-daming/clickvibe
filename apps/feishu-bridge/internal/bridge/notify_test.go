package bridge

// Behavioral rendering tests for the ready_to_merge notification (issue
// #226): task.ReviewReport carries the raw review JSON, but the approval
// message must show a readable, bounded summary — decisionBrief first
// (including complete Markdown JSON fenced verdicts as accepted by
// apps/daemon/internal/review.Parse), summary as fallback, trimmed original
// text for legacy/malformed input and for partial or malformed fenced
// reports, a nonempty placeholder when there is no content — while the
// complete approval/rework prompt (including /approve) and the merge link
// always survive inside maxFeishuText. Delivery itself is covered by the
// stream tests; these exercise attentionOutbox directly.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Legal fixture open ids (ou_ + exactly 32 base62 characters, the exact
// sender-trusted format). The shared testRequester/testApprover constants are
// deliberately short synthetic values kept for the auth tests; once the
// trusted open_id filter applies they are no longer mentionable, so the
// mention-policy tests here and in stream_test.go use these legal ids.
var (
	fixtureRequester = "ou_" + strings.Repeat("r", 32)
	fixtureApprover  = "ou_" + strings.Repeat("a", 32)
	fixtureApproverB = "ou_" + strings.Repeat("b", 32)
)

// TestAttentionMentionsFilterApprovers checks recipient selection and native card tags.
func TestAttentionMentionsFilterApprovers(t *testing.T) {
	corpus := []string{
		fixtureApprover,                        // kept
		fixtureApprover,                        // duplicate: stable first-seen dedupe
		fixtureApproverB,                       // kept, order preserved
		"ou_" + strings.Repeat("c", 31),        // one char short
		"ou_" + strings.Repeat("d", 33),        // one char long
		"OU_" + strings.Repeat("e", 32),        // prefix case must not fold
		" " + fixtureRequester,                 // leading space must not trim
		fixtureRequester + " \t",               // trailing space must not trim
		"ou_" + strings.Repeat("\uff46", 32),   // fullwidth letters: not [0-9a-zA-Z]
		"",                                     // empty
		"om_" + strings.Repeat("g", 32),        // message-id namespace
		"ou_" + strings.Repeat("h", 32) + "\n", // embedded newline
		"ou_" + strings.Repeat("-", 32),        // dashes: not [0-9a-zA-Z]
		"ou_aB0cD3" + strings.Repeat("z", 26),  // mixed case and digits: kept
	}
	want := attentionMentions(kindReadyToMerge, "", corpus)
	if len(want) != 3 || want[0] != fixtureApprover || want[1] != fixtureApproverB ||
		want[2] != "ou_aB0cD3"+strings.Repeat("z", 26) {
		t.Fatalf("bridge filter kept %v", want)
	}
	card := feishu.AttentionCardContent{Phase: "needs_input", Core: "core"}
	wire, err := feishu.RenderAttentionCard(card, want)
	if err != nil {
		t.Fatalf("render attention card: %v", err)
	}
	for _, id := range want {
		if !strings.Contains(cardElements(t, wire), "<at id="+id+"></at>") {
			t.Fatalf("sender dropped trusted id the bridge filter kept: %s", id)
		}
	}
	contents := cardElements(t, wire)
	if got := strings.Count(contents, "<at id="); got != len(want) {
		t.Fatalf("sender rendered %d at tags for %d trusted ids", got, len(want))
	}
	for _, id := range corpus {
		if !slices.Contains(want, id) && strings.Contains(contents, "<at id="+id+">") {
			t.Fatalf("sender rendered an excluded approver %q", id)
		}
	}
}

// cardElements decodes the rendered card JSON and joins every element's tag
// and content, so assertions see the unescaped at-markup exactly as Feishu
// would render it (the wire JSON escapes < as \u003c).
func cardElements(t *testing.T, wire string) string {
	t.Helper()
	var card struct {
		Body struct {
			Elements []struct {
				Tag, Content string
			}
		}
	}
	if err := json.Unmarshal([]byte(wire), &card); err != nil {
		t.Fatalf("decode rendered card: %v", err)
	}
	parts := make([]string, 0, len(card.Body.Elements))
	for _, el := range card.Body.Elements {
		parts = append(parts, el.Tag+"\n"+el.Content)
	}
	return strings.Join(parts, "\n")
}

// TestReconcileOutboxPhaseGuidance pins the reconcile failure notification:
// the daemon-supplied cause renders as a single flattened line under an
// explicit reconcile-phase header, the issue link stays the preserved
// suffix, and the advertised admin commands stay phase-legal — every
// suggestion requires known-settled run history, /retry-merge only
// with a pending merge, and /resume --confirm only with the live attention
// binding while merge fidelity and plain /resume ignore that equality.
func TestReconcileOutboxPhaseGuidance(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	binding := &store.Binding{
		Bot:             testBot,
		ChatID:          testChat,
		TaskID:          "t1",
		DaemonNodeID:    testNode,
		ThreadID:        "omt_thread",
		RootMessageID:   "om_root",
		RequesterOpenID: testRequester,
		IssueKey:        testIssue,
	}
	cause := "running阶段暂停，需要核对：\n执行进程失去响应\ngh: 凭据已省略 https://ci.example.com/job/9"
	for _, tc := range []struct {
		name            string
		pending         string
		runs            []daemonclient.TaskRun
		attentionRev    int64
		wantGuidance    bool
		wantPlainResume bool
		wantConfirm     bool
		wantUnmerged    bool
		wantCancel      bool
	}{
		{
			name:            "merge pending advertises resolve-unmerged",
			pending:         "merge:pr/12",
			runs:            []daemonclient.TaskRun{},
			wantGuidance:    true,
			wantPlainResume: true, wantUnmerged: true, wantCancel: true,
		},
		{
			name:            "no pending effect hides resolve-unmerged",
			runs:            []daemonclient.TaskRun{{Status: "finished"}},
			wantGuidance:    true,
			wantPlainResume: true, wantCancel: true,
		},
		{
			name:            "non-merge pending effect hides resolve-unmerged",
			pending:         "push:refs/heads/preview",
			runs:            []daemonclient.TaskRun{},
			wantGuidance:    true,
			wantPlainResume: true, wantConfirm: true, wantCancel: true,
		},
		{
			name:            "stale binding hides the delivery confirm only",
			attentionRev:    3,
			pending:         "push:refs/heads/preview",
			runs:            []daemonclient.TaskRun{},
			wantGuidance:    true,
			wantPlainResume: true, wantCancel: true,
		},
		{
			name:            "merge fidelity ignores the binding",
			attentionRev:    3,
			pending:         "merge:pr/12",
			runs:            []daemonclient.TaskRun{},
			wantGuidance:    true,
			wantPlainResume: true, wantUnmerged: true, wantCancel: true,
		},
		{
			name:         "starting run hides every command",
			pending:      "merge:pr/12",
			runs:         []daemonclient.TaskRun{{Status: "starting"}},
			wantGuidance: false,
		},
		{
			name:         "missing run history hides every command",
			wantGuidance: false,
		},
		{
			name:         "unknown future status hides every command",
			pending:      "merge:pr/12",
			runs:         []daemonclient.TaskRun{{Status: "future-unknown-status"}},
			wantGuidance: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.attentionRev == 0 {
				tc.attentionRev = 2
			}
			detail := daemonclient.TaskDetail{
				Task: testTask(stateReconcile), Runs: tc.runs, Attention: testAttention(kindReconcile, 7, tc.attentionRev),
			}
			detail.PRURL = ""
			detail.ReconcileReason = cause
			detail.PendingEffect = tc.pending
			payload := decodePayload(t, svc.attentionOutbox(binding, detail, *detail.Attention))
			if !strings.Contains(payload.Text, "人工核对") {
				t.Fatalf("notification must indicate the reconcile phase: %q", payload.Text)
			}
			if !strings.HasPrefix(payload.Text, "⚠️ 任务执行异常，进入人工核对阶段：") {
				t.Fatalf("phase header missing: %q", payload.Text)
			}
			body, ok := strings.CutPrefix(payload.Text, "⚠️ 任务执行异常，进入人工核对阶段：")
			if !ok {
				t.Fatalf("unreachable")
			}
			line, cmds, hasCmds := strings.Cut(body, "\n项目管理员可回复 ")
			if hasCmds != tc.wantGuidance {
				t.Fatalf("admin command guidance presence = %t, want %t: %q", hasCmds, tc.wantGuidance, payload.Text)
			}
			if payload.AttentionCard == nil {
				t.Fatal("reconcile card missing from stored notification")
			}
			card := payload.AttentionCard
			if hasPlainResume(card.Instructions) != tc.wantPlainResume ||
				strings.Contains(card.Instructions, "/resume --confirm") != tc.wantConfirm ||
				strings.Contains(card.Instructions, "/retry-merge") != tc.wantUnmerged ||
				strings.Contains(card.Instructions, "/resolve-unmerged") {
				t.Fatalf("unexpected card reconcile guidance: %q", card.Instructions)
			}
			if strings.Contains(card.Instructions, "/cancel") != tc.wantCancel {
				t.Fatalf("unexpected card cancellation guidance: %q", card.Instructions)
			}
			if !hasCmds {
				// Unsettled run history suppresses the whole menu; the cause
				// must still render and the link stays the suffix.
				line, _, _ = strings.Cut(body, "\n"+issueLink)
			}
			if strings.Contains(line, "\n") {
				t.Fatalf("failure cause must render as one line: %q", line)
			}
			if !strings.Contains(line, "执行进程失去响应") || !strings.Contains(line, "https://ci.example.com/job/9") {
				t.Fatalf("flattened cause must keep daemon-supplied content: %q", line)
			}
			if !strings.HasSuffix(payload.Text, "\n"+issueLink) {
				t.Fatalf("issue link must be the preserved suffix: %q", payload.Text)
			}
			if !hasCmds {
				return
			}
			if hasPlainResume(cmds) != tc.wantPlainResume ||
				strings.Contains(cmds, "/resume --confirm") != tc.wantConfirm ||
				strings.Contains(cmds, "/retry-merge") != tc.wantUnmerged ||
				strings.Contains(cmds, "/cancel") != tc.wantCancel {
				t.Fatalf("unexpected reconcile guidance for pending %q: %q", tc.pending, cmds)
			}
		})
	}
}

func TestReconcileOutboxGuidance(t *testing.T) {
	svc, st, _ := boundRoutingHarness(t, stateReconcile, nil)
	binding := harnessBinding(t, st)
	attention := testAttention(kindReconcile, 12, 2)
	const cause = "HTTP 499 (EOF) at https://api.github.com/resume?next=/resume on refs/heads/recovery/resume while handling /retry-merge and resolve_unmerged."
	const wantCause = "HTTP 499 (EOF) at https://api.github.com/resume?next=/resume on refs/heads/recovery/resume while handling ／retry-merge and resolve＿unmerged."
	for _, tc := range []struct {
		effect, stage                      string
		wantResume, wantConfirm, wantRetry bool
	}{
		{"merge:abc", "（合并交付阶段）", true, false, true},
		{"push:abc", "（开发执行阶段）", true, true, false},
		{"create_pr:abc", "（开发执行阶段）", true, true, false},
		{"update_pr_body:abc", "（开发执行阶段）", true, true, false},
		{"", "", true, false, false},
		{"other:merge:abc", "", false, false, false},
	} {
		t.Run(tc.effect, func(t *testing.T) {
			detail := daemonclient.TaskDetail{Task: testTask(stateReconcile), Attention: attention, Runs: []daemonclient.TaskRun{}}
			detail.PRURL = ""
			detail.PendingEffect = tc.effect
			detail.ReconcileReason = cause + " If the remote write did not happen, use resume."
			if tc.wantRetry {
				detail.ReconcileReason = cause + " If the merge did not land, use resolve_unmerged."
			}
			got := decodePayload(t, svc.attentionOutbox(binding, detail, *attention)).Text
			if !strings.Contains(got, tc.stage+wantCause) || strings.Contains(got, "If the ") ||
				!strings.HasSuffix(got, "\n"+issueLink) || strings.Contains(got, "/resolve-unmerged") {
				t.Fatalf("unexpected reconcile notification: %q", got)
			}
			_, advice, _ := strings.Cut(got, "\n项目管理员可回复 ")
			assertReconcileCommands(t, advice, tc.wantResume, tc.wantConfirm, tc.wantRetry)
		})
	}
}

// TestReconcileOutboxVerdictRejectionFixture is the bridge-side rendering
// check for issue #472 against the existing TaskDetail/Attention interface:
// the daemon producer hands reconcile a Task.ReconcileReason naming the
// execution phase plus the fixed verdict-validation wording and a 技术证据附录
// whose single bounded line carries the already audit-judged private request
// request (or the private audit.Privacy.Text withheld label), while attention.PromptText carries only
// the fixed phase/cause so the private excerpt never reaches a legacy
// metadata fallback. The renderer must keep the phase and the exact
// cause on one line, split the evidence onto the card appendix only, and —
// with finished run history, a matched route and the open attention —
// advertise exactly /resume and /cancel for the no-pending-effect pause.
// Command-shaped prose inside the audited request must stay neutralized and
// add no actionable command; missing run history still names the cause but
// hides the whole menu.
func TestReconcileOutboxVerdictRejectionFixture(t *testing.T) {
	const verdictCause = `Lead answer failed verdict validation: lead status "needs_input" requires a non-empty question`
	const phaseCause = "开发执行阶段暂停，需要核对：" + verdictCause
	const menu = "\n项目管理员可回复 /resume 继续暂停的阶段、/cancel 取消任务。"
	const request = "请管理员提供仓库成员邀请；不要自行回复 /resume 或 /cancel。"
	for _, tc := range []struct {
		name     string
		request  string
		runs     []daemonclient.TaskRun
		wantMenu bool
	}{
		{
			name:     "audit-judged private request",
			request:  request,
			runs:     []daemonclient.TaskRun{{Status: "finished"}},
			wantMenu: true,
		},
		{
			name: "audit privacy withheld label",
			// audit.Privacy.Text labelBudget: the fixed private-channel label
			// for an excerpt that cannot be proven safe (distinct from the
			// GitHub legacy stored-failure label).
			request:  "[withheld: text could not be proven safe]",
			runs:     []daemonclient.TaskRun{{Status: "finished"}},
			wantMenu: true,
		},
		{
			name:     "missing run history hides the whole menu",
			request:  request,
			runs:     nil,
			wantMenu: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := phaseCause + "\n\n## 技术证据附录\nLead 请求：" + tc.request
			svc, _ := newTestService(t, approverRouteConfig())
			binding := attentionSenderBinding()
			binding.RequesterOpenID = fixtureRequester
			detail := daemonclient.TaskDetail{
				Task: testTask(stateReconcile), Runs: tc.runs,
				Attention: testAttention(kindReconcile, 7, 2),
			}
			detail.PRURL = ""
			detail.PendingEffect = ""
			detail.ReconcileReason = reason
			// Producer contract: the private appendix lives only in the
			// reconcile reason; the attention prompt carries the fixed
			// phase/cause so no legacy fallback can surface the excerpt.
			detail.Attention.PromptText = phaseCause
			payload := decodePayload(t, svc.attentionOutbox(binding, detail, *detail.Attention))

			// The daemon-generated phase header and the exact validator cause
			// render flattened onto one line; the evidence appendix never
			// reaches the text fallback.
			if !strings.HasPrefix(payload.Text, "⚠️ 任务执行异常，进入人工核对阶段：") {
				t.Fatalf("reconcile phase header missing: %q", payload.Text)
			}
			body, ok := strings.CutPrefix(payload.Text, "⚠️ 任务执行异常，进入人工核对阶段：")
			if !ok || !strings.Contains(body, "开发执行阶段暂停") || !strings.Contains(body, verdictCause) {
				t.Fatalf("named phase or exact validator cause lost: %q", payload.Text)
			}
			if tc.wantMenu {
				if before, _, found := strings.Cut(body, menu); !found || before != phaseCause {
					t.Fatalf("cause must render exactly and on one line before the guidance: %q", body)
				}
			} else if line, _ := strings.CutSuffix(body, "\n"+issueLink); line != phaseCause {
				t.Fatalf("unsettled history must keep the exact one-line cause: %q", body)
			}
			if strings.Contains(payload.Text, "Lead 请求") {
				t.Fatalf("evidence appendix leaked into the text fallback: %q", payload.Text)
			}

			// No-pending-effect reconcile advertises exactly the two lawful
			// commands when the run history is settled, and nothing otherwise.
			if !tc.wantMenu {
				if strings.Contains(payload.Text, "项目管理员可回复") {
					t.Fatalf("unsettled history must hide every command: %q", payload.Text)
				}
			} else if !strings.HasSuffix(payload.Text, menu+"\n"+issueLink) {
				t.Fatalf("no-effect pause must advertise exactly /resume and /cancel: %q", payload.Text)
			}
			for _, invalid := range []string{"/resume --confirm", "/retry-merge", "/resolve-unmerged", "resolve_unmerged"} {
				if strings.Contains(payload.Text, invalid) {
					t.Fatalf("invalid command %q advertised: %q", invalid, payload.Text)
				}
			}
			for _, command := range []string{"/resume", "/cancel"} {
				want := 1
				if !tc.wantMenu {
					want = 0
				}
				if got := strings.Count(payload.Text, command); got != want {
					t.Fatalf("raw %s count = %d, want %d (embedded prose must stay neutralized): %q", command, got, want, payload.Text)
				}
			}

			// The durable card keeps the layered shape: trusted intro and
			// exact cause in the core, the audit-judged request line — with
			// its command shapes neutralized — in the appendix, and the same
			// exclusive command menu as instructions.
			card := payload.AttentionCard
			if card == nil || card.Phase != kindReconcile || card.Link != issueLink {
				t.Fatalf("card phase/link wrong: %+v", card)
			}
			if want := "⚠️ 任务执行异常，进入人工核对阶段：\n\n" + phaseCause; card.Core != want {
				t.Fatalf("card core lost the exact cause: %q", card.Core)
			}
			wantAppendix := "Lead 请求：" + tc.request
			if tc.request == request {
				wantAppendix = "Lead 请求：请管理员提供仓库成员邀请；不要自行回复 ／resume 或 ／cancel。"
			}
			if card.Appendix != wantAppendix {
				t.Fatalf("card appendix = %q, want %q", card.Appendix, wantAppendix)
			}
			if tc.wantMenu {
				if card.Instructions != strings.TrimSpace(menu) {
					t.Fatalf("card instructions = %q, want the exact exclusive menu", card.Instructions)
				}
			} else if card.Instructions != "" {
				t.Fatalf("unsettled history must leave card instructions empty: %q", card.Instructions)
			}
			if payload.AttentionDelivery != store.AttentionTextPending || !slices.Equal(payload.MentionOpenIDs, []string{fixtureRequester}) {
				t.Fatalf("delivery/mentions wrong: %v %v", payload.AttentionDelivery, payload.MentionOpenIDs)
			}
		})
	}
}

const (
	prLink    = "https://github.com/1b-coach/mr-1b/pull/12"
	issueLink = "https://github.com/1b-coach/mr-1b/issues/7"

	// approveVerdictPrefix and approveVerdictSuffix frame each key-semantics
	// case with the Reviewer repro's acceptance-valid APPROVE metadata; only
	// the brief/summary middle varies.
	approveVerdictPrefix = `{"decision":"APPROVE","baseline":"abc123def","breakerState":"NORMAL","scopeAudit":"COMPLETE",`
	approveVerdictSuffix = `,"findings":["细节一"],"structuredFindings":[{"severity":"LOW","blocking":false,"summary":"细节二"}]}`
)

// approverService returns a service whose only route is the production-like
// scoped fixture route (approverRouteConfig): a real bot+chat binding with
// well-formed configured merge approvers, so the approval guidance and its
// native mention audience behave exactly as in production.
func approverService() *Service {
	return &Service{Config: &config.Config{Routes: []config.Route{approverRouteConfig()}}}
}

// renderReadyToMerge renders one ready_to_merge payload for a review report
// through that scoped fixture route, so the approval commands, their native
// mentions and the fallback budget all see the production audience.
func renderReadyToMerge(t *testing.T, report, link string) store.OutboundPayload {
	t.Helper()
	detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
	detail.ReviewReport = report
	detail.PRURL = link
	item := approverService().attentionOutbox(attentionSenderBinding(), detail,
		daemonclient.Attention{ID: 12, Kind: kindReadyToMerge})
	return decodePayload(t, item)
}

// TestReadyToMergeOutboxRendering covers the summary selection, fallback and
// bounding matrix. The fixed header and prompt are calibrated from a legacy
// plain-text probe (which passes through verbatim), so the assertions pin the
// prompt block and summary section without hardcoding their wording.
func TestReadyToMergeOutboxRendering(t *testing.T) {
	probe := "判据探针段落：改动可直接阅读。"
	control := renderReadyToMerge(t, probe, prLink)
	i := strings.Index(control.Text, probe)
	if i < 0 {
		t.Fatalf("legacy plain text must pass through verbatim: %q", control.Text)
	}
	header, tail := control.Text[:i], control.Text[i+len(probe):]
	prompt, ok := strings.CutSuffix(tail, "\n"+prLink)
	if !ok || strings.TrimSpace(header) == "" {
		t.Fatalf("control must be header + summary + prompt + link suffix: %q", control.Text)
	}
	if !strings.Contains(prompt, "/approve") || !strings.Contains(prompt, "/merge") {
		t.Fatalf("the scoped fixture prompt must advertise the approval commands: %q", prompt)
	}

	bareVerdict := func(middle string) string { return approveVerdictPrefix + middle + approveVerdictSuffix }
	fencedVerdict := func(middle string) string { return "```json\n" + bareVerdict(middle) + "\n```" }

	for _, tc := range []struct {
		name        string
		report      string
		noPR        bool     // render without a PR: the issue link becomes the suffix
		wantText    string   // must appear inside the summary section
		original    bool     // summary section is the trimmed report itself
		placeholder bool     // summary section nonblank, wording unasserted
		ellipsis    bool     // truncated with an ellipsis
		hidden      []string // markers that must never leak into the summary
	}{
		{
			name: "brief preferred over summary",
			report: `{"decision":"APPROVE","baseline":"abc123def","breakerState":"NORMAL","scopeAudit":"COMPLETE",` +
				`"summary":"完整技术证据附录：基线对比、覆盖率与基准数据，仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",` +
				`"findings":["细节一"],"structuredFindings":[{"severity":"LOW","blocking":false,"summary":"细节二"}]}`,
			wantText: "批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",
			hidden:   []string{"{", "}", `\n`, "decisionBrief", "breakerState", `"summary"`, "完整技术证据附录"},
		},
		{
			// F1 regression guard: ReviewReport stores the complete Markdown
			// JSON fenced verdict accepted by review.Parse (exact "```json\n"
			// opener and "\n```" close, optional surrounding whitespace). The
			// fence must be stripped before JSON decoding so the brief renders
			// with real newlines and no envelope, metadata keys, or technical
			// appendix leak into the summary.
			name: "complete fenced verdict selects brief",
			report: "```json\n" +
				`{"decision":"APPROVE","baseline":"abc123def","breakerState":"NORMAL","scopeAudit":"COMPLETE",` +
				`"summary":"完整技术证据附录：基线对比、覆盖率与基准数据，仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",` +
				`"findings":["细节一"],"structuredFindings":[{"severity":"LOW","blocking":false,"summary":"细节二"}]}` +
				"\n```",
			wantText: "批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",
			hidden:   []string{"{", "}", "```", "json", `\n`, "decisionBrief", "breakerState", "baseline", `"summary"`, "完整技术证据附录"},
		},
		{
			name: "fenced verdict tolerates surrounding whitespace",
			report: " \n\t```json\n" +
				`{"decision":"APPROVE","baseline":"abc123def","breakerState":"NORMAL","scopeAudit":"COMPLETE",` +
				`"summary":"完整技术证据附录：基线对比、覆盖率与基准数据，仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",` +
				`"findings":["细节一"],"structuredFindings":[{"severity":"LOW","blocking":false,"summary":"细节二"}]}` +
				"\n```\n ",
			wantText: "批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",
			hidden:   []string{"{", "}", "```", "json", `\n`, "decisionBrief", "breakerState", "baseline", `"summary"`, "完整技术证据附录"},
		},
		{
			name: "fenced verdict blank brief falls back to summary",
			report: "```json\n" +
				`{"decision":"APPROVE","baseline":"abc123def","breakerState":"NORMAL","scopeAudit":"COMPLETE",` +
				`"summary":"发布包体积缩小近半：移除了冗余资源并合并重复请求。","decisionBrief":"   "}` +
				"\n```",
			wantText: "发布包体积缩小近半：移除了冗余资源并合并重复请求。",
			hidden:   []string{"{", "}", "```", "json", "decisionBrief", `"summary"`},
		},
		{
			// Unclosed code block: review.Parse rejects it, so the trimmed
			// original (fence included) must be preserved verbatim.
			name:     "unclosed fenced verdict keeps original text",
			report:   "```json\n" + `{"decision":"APPROVE","summary":"围栏未闭合且 JSON 中段截断`,
			original: true,
		},
		{
			// Closed fence around malformed JSON: same trimmed-original
			// preservation, with surrounding whitespace stripped.
			name:     "malformed fenced verdict keeps original text",
			report:   " \n```json\n" + `{"decision" "APPROVE", summary 修复说明}` + "\n```\n\t",
			original: true,
		},
		{
			name: "bare brief after summary keeps brief priority",
			report: bareVerdict(`"summary":"完整技术证据附录：基线对比、覆盖率与基准数据，仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。"`),
			wantText: "批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",
			hidden:   []string{"{", "}", `\n`, "decisionBrief", `"summary"`, "breakerState", "完整技术证据附录"},
		},
		{
			name: "fenced brief after summary keeps brief priority",
			report: fencedVerdict(`"summary":"完整技术证据附录：基线对比、覆盖率与基准数据，仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。"`),
			wantText: "批准合并：补丁恢复外部测试服务。\n单测与集成验证全部通过。",
			hidden:   []string{"{", "}", "```", "json", `\n`, "decisionBrief", `"summary"`, "breakerState", "完整技术证据附录"},
		},
		{
			name: "bare folded brief alias after exact key wins",
			report: bareVerdict(`"decisionBrief":"首个简报。","DecisionBrief":"末次简报胜出。",` +
				`"summary":"完整技术证据附录：仅供 Daemon 后续轮次解析，不应出现在飞书消息中。"`),
			wantText: "末次简报胜出。",
			hidden:   []string{"{", "}", "首个简报", "DecisionBrief", `"summary"`, "完整技术证据附录"},
		},
		{
			name: "fenced folded brief alias after exact key wins",
			report: fencedVerdict(`"decisionBrief":"首个简报。","DecisionBrief":"末次简报胜出。",` +
				`"summary":"完整技术证据附录：仅供 Daemon 后续轮次解析，不应出现在飞书消息中。"`),
			wantText: "末次简报胜出。",
			hidden:   []string{"{", "}", "```", "json", "首个简报", "DecisionBrief", `"summary"`, "完整技术证据附录"},
		},
		{
			name: "bare exact brief after folded alias wins",
			report: bareVerdict(`"DecisionBrief":"别名简报。","decisionBrief":"末次精确简报胜出。",` +
				`"summary":"完整技术证据附录：仅供 Daemon 后续轮次解析，不应出现在飞书消息中。"`),
			wantText: "末次精确简报胜出。",
			hidden:   []string{"{", "}", "别名简报", "DecisionBrief", `"summary"`, "完整技术证据附录"},
		},
		{
			name:     "bare folded summary key backs blank brief",
			report:   bareVerdict(`"decisionBrief":"   ","Summary":"折叠摘要键兜底成功。"`),
			wantText: "折叠摘要键兜底成功。",
			hidden:   []string{"{", "}", "decisionBrief", `"Summary"`, "breakerState"},
		},
		{
			name:     "fenced folded summary key backs blank brief",
			report:   fencedVerdict(`"decisionBrief":"   ","Summary":"折叠摘要键兜底成功。"`),
			wantText: "折叠摘要键兜底成功。",
			hidden:   []string{"{", "}", "```", "json", "decisionBrief", `"Summary"`, "breakerState"},
		},
		{
			name:     "bare unicode folded summary key backs blank brief",
			report:   bareVerdict(`"decisionBrief":" ","ſummary":"长s折叠摘要兜底成功。"`),
			wantText: "长s折叠摘要兜底成功。",
			hidden:   []string{"{", "}", "ſummary", "decisionBrief", "breakerState"},
		},
		{
			name:     "bare folded summary alias after exact key wins",
			report:   bareVerdict(`"decisionBrief":" ","summary":"首次摘要。","Summary":"末次折叠摘要胜出。"`),
			wantText: "末次折叠摘要胜出。",
			hidden:   []string{"{", "}", "首次摘要", "Summary", "decisionBrief"},
		},
		{
			name:     "bare exact summary after folded alias wins",
			report:   bareVerdict(`"decisionBrief":" ","Summary":"折叠摘要在前。","summary":"末次精确摘要胜出。"`),
			wantText: "末次精确摘要胜出。",
			hidden:   []string{"{", "}", "折叠摘要在前", "Summary", "decisionBrief"},
		},
		{
			name: "bare duplicate brief keys keep last value",
			report: bareVerdict(`"decisionBrief":"首个简报。","decisionBrief":"末次简报胜出。",` +
				`"summary":"完整技术证据附录：仅供 Daemon 后续轮次解析，不应出现在飞书消息中。"`),
			wantText: "末次简报胜出。",
			hidden:   []string{"{", "}", "首个简报", `"summary"`, "完整技术证据附录"},
		},
		{
			name:     "bare duplicate summary keys keep last value",
			report:   bareVerdict(`"decisionBrief":" ","summary":"首次摘要。","summary":"末次摘要胜出。"`),
			wantText: "末次摘要胜出。",
			hidden:   []string{"{", "}", "decisionBrief", "首次摘要"},
		},
		{
			name:     "bare blank duplicate brief falls back to summary",
			report:   bareVerdict(`"decisionBrief":"首个简报。","decisionBrief":" ","summary":"发布包体积缩小近半：移除了冗余资源并合并重复请求。"`),
			wantText: "发布包体积缩小近半：移除了冗余资源并合并重复请求。",
			hidden:   []string{"{", "}", "首个简报", "decisionBrief"},
		},
		{
			name: "bare null duplicate keeps prior brief",
			report: bareVerdict(`"summary":"完整技术证据附录：仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"空值前的简报保留。","decisionBrief":null`),
			wantText: "空值前的简报保留。",
			hidden:   []string{"{", "}", "null", `"summary"`, "完整技术证据附录"},
		},
		{
			name: "fenced null duplicate keeps prior brief",
			report: fencedVerdict(`"summary":"完整技术证据附录：仅供 Daemon 后续轮次解析，不应出现在飞书消息中。",` +
				`"decisionBrief":"空值前的简报保留。","decisionBrief":null`),
			wantText: "空值前的简报保留。",
			hidden:   []string{"{", "}", "```", "json", "null", `"summary"`, "完整技术证据附录"},
		},
		{
			name:     "bare null duplicate keeps prior summary",
			report:   bareVerdict(`"decisionBrief":" ","summary":"空值前的摘要保留。","summary":null`),
			wantText: "空值前的摘要保留。",
			hidden:   []string{"{", "}", "null", "decisionBrief"},
		},
		{
			name:     "blank brief falls back to summary",
			report:   `{"decision":"APPROVE","summary":"发布包体积缩小近半：移除了冗余资源并合并重复请求。","decisionBrief":"   "}`,
			wantText: "发布包体积缩小近半：移除了冗余资源并合并重复请求。",
			hidden:   []string{"{", "}", "decisionBrief"},
		},
		{
			name:     "missing brief falls back to summary",
			report:   `{"decision":"APPROVE","baseline":"abc","summary":"发布包体积缩小近半：移除了冗余资源并合并重复请求。"}`,
			wantText: "发布包体积缩小近半：移除了冗余资源并合并重复请求。",
			hidden:   []string{"{", "}", "decisionBrief", "baseline"},
		},
		{
			name:     "numeric brief sibling falls back to summary",
			report:   `{"decision":"APPROVE","decisionBrief":42,"summary":"类型回退验证：修复了空指针崩溃并补齐回归测试。"}`,
			wantText: "类型回退验证：修复了空指针崩溃并补齐回归测试。",
			hidden:   []string{"{", "}", "decisionBrief"},
		},
		{
			name:     "object brief sibling falls back to summary",
			report:   `{"decision":"APPROVE","decisionBrief":{"text":"对象不应整体吐出"},"summary":"类型回退验证：修复了空指针崩溃并补齐回归测试。"}`,
			wantText: "类型回退验证：修复了空指针崩溃并补齐回归测试。",
			hidden:   []string{"{", "}", "decisionBrief"},
		},
		{
			name:     "huge summary in json stays hidden",
			report:   `{"decision":"APPROVE","summary":"` + strings.Repeat("超长技术证据附录勿外显", 600) + `","decisionBrief":"批准合并：补丁恢复外部测试服务。"}`,
			wantText: "批准合并",
			hidden:   []string{"超长技术证据附录勿外显"},
		},
		{
			name:     "legacy plain text stays readable",
			report:   "手动修复了登录超时：连接池上限提高并更新了驱动版本。",
			original: true,
		},
		{
			name:     "truncated json keeps original text",
			report:   `{"decision":"APPROVE","summary":"解析在字符串中段被截断的摘要`,
			original: true,
		},
		{
			name:     "malformed json keeps original text",
			report:   `{"decision" "APPROVE", summary 修复说明}`,
			original: true,
		},
		{
			name:     "json null keeps original text",
			report:   `null`,
			original: true,
		},
		{
			name:     "json array keeps original text",
			report:   `["不应", "渲染", "数组"]`,
			original: true,
		},
		{
			name:     "json string keeps original text",
			report:   `"看着像字符串的审查报告"`,
			original: true,
		},
		{
			name:     "json number keeps original text",
			report:   `404`,
			original: true,
		},
		{
			name:     "standalone unexpected object keeps original text",
			report:   `{"other":"legacy"}`,
			original: true,
		},
		{
			name:        "empty object renders placeholder",
			report:      `{}`,
			placeholder: true,
		},
		{
			name:        "fenced padded empty object renders placeholder",
			report:      "```json\n  {}  \n```",
			placeholder: true,
			hidden:      []string{"{", "}", "```", "json"},
		},
		{
			name:        "metadata-bearing object with blank fields renders placeholder",
			report:      `{"decision":"APPROVE","baseline":"abc","decisionBrief":" ","summary":""}`,
			placeholder: true,
			hidden:      []string{"{", "}", "decision", "baseline", "decisionBrief", `"summary"`},
		},
		{
			name:        "all-blank review fields render placeholder",
			report:      `{"decisionBrief":" ","summary":"\n\t"}`,
			placeholder: true,
		},
		{
			name:        "blank report renders placeholder",
			report:      "",
			placeholder: true,
		},
		{
			name:        "whitespace report renders placeholder",
			report:      " \n\t ",
			placeholder: true,
		},
		{
			name:     "long legacy text truncates but keeps prompt and link",
			report:   strings.Repeat("首页加载优化落地：懒渲染、图片压缩与请求合并均已验证通过🖱️。", 200),
			wantText: string([]rune(strings.Repeat("首页加载优化落地：懒渲染、图片压缩与请求合并均已验证通过🖱️。", 200))[:12]),
			ellipsis: true,
		},
		{
			name:     "long brief truncates but keeps prompt and link",
			report:   `{"decision":"APPROVE","summary":"普通长度的证据摘要。","decisionBrief":"` + strings.Repeat("改动详尽描述滚动滚动", 800) + `"}`,
			wantText: "改动详尽描述滚动滚动改动详尽",
			ellipsis: true,
			hidden:   []string{"普通长度的证据摘要"},
		},
		{
			name:     "without PR the issue link is used",
			report:   `{"decision":"APPROVE","decisionBrief":"批准合并：回滚开关已就绪。","summary":"冗长证据不应出现。"}`,
			noPR:     true,
			wantText: "批准合并：回滚开关已就绪。",
			hidden:   []string{"{", "}", "冗长证据不应出现"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prURL, wantLink := prLink, prLink
			if tc.noPR {
				prURL, wantLink = "", issueLink
			}
			payload := renderReadyToMerge(t, tc.report, prURL)
			text := payload.Text
			if n := utf8.RuneCountInString(text); n > maxFeishuText {
				t.Fatalf("message exceeds maxFeishuText: %d > %d runes", n, maxFeishuText)
			}
			if !strings.HasSuffix(text, wantLink) {
				t.Fatalf("link must be the preserved suffix: %q", text)
			}
			summary, ok := strings.CutPrefix(text, header)
			if !ok {
				t.Fatalf("summary header prefix missing: %q", text)
			}
			summary, ok = strings.CutSuffix(summary, prompt+"\n"+wantLink)
			if !ok {
				t.Fatalf("summary prompt+link suffix missing: %q", text)
			}
			switch {
			case tc.original:
				if summary != strings.TrimSpace(tc.report) {
					t.Fatalf("summary must be the trimmed original: got %q, want %q", summary, strings.TrimSpace(tc.report))
				}
			case tc.placeholder:
				if strings.TrimSpace(summary) == "" {
					t.Fatalf("summary section must be a nonempty placeholder: %q", text)
				}
			}
			if tc.wantText != "" && !strings.Contains(summary, tc.wantText) {
				t.Fatalf("summary section must contain %q: %q", tc.wantText, summary)
			}
			if tc.ellipsis && !strings.Contains(text, "…") {
				t.Fatalf("truncated summary must carry an ellipsis: %q", text)
			}
			for _, marker := range tc.hidden {
				if strings.Contains(summary, marker) {
					t.Fatalf("summary leaks marker %q: %q", marker, summary)
				}
			}
			if !strings.Contains(text, prompt) {
				t.Fatalf("complete approval/rework prompt must survive: %q", text)
			}
			if !strings.Contains(text, "/approve") {
				t.Fatalf("approval prompt must name /approve: %q", text)
			}
			if !strings.Contains(text, "返工") && !strings.Contains(text, "修改意见") {
				t.Fatalf("approval prompt must carry the rework affordance: %q", text)
			}
		})
	}
}

// TestReadyToMergeApprovalCommandGate pins the F1 policy: the standalone
// approval commands (「批准」 and /approve) appear on the card instructions
// and the plain-text fallback only when the binding is scoped to its route
// and that route carries at least one valid configured approver — the exact
// audience that also becomes the native mention list. Unscoped bindings
// (including a TaskID mismatch against a route with valid approvers) and
// empty, blank-only or malformed-only approver routes — including an
// otherwise-valid id padded with whitespace — omit every approval command,
// keep the shared rework affordance (/reply and a plain rework reply), and
// preserve the summary and the GitHub link on both surfaces. The native
// card/text wire rendering of both audience states is pinned separately by
// TestReadyToMergeApprovalWireAudience.
func TestReadyToMergeApprovalCommandGate(t *testing.T) {
	const brief = "批准合并：回滚开关已就绪。"
	const report = `{"decision":"APPROVE","decisionBrief":"` + brief + `","summary":"冗长证据不应出现。"}`
	scoped := func(approvers []string) *Service {
		route := testRoute("compact")
		route.MergeApprovers = approvers
		return &Service{Config: &config.Config{Routes: []config.Route{route}}}
	}
	for _, tc := range []struct {
		name         string
		svc          *Service
		staleTask    bool // TaskID mismatch leaves even the valid route unscoped
		wantApprove  bool
		wantMentions []string
	}{
		{name: "configured valid approvers advertise approval", svc: scoped([]string{fixtureApprover, fixtureApproverB}),
			wantApprove: true, wantMentions: []string{fixtureApprover, fixtureApproverB}},
		{name: "missing approvers omit approval", svc: scoped(nil)},
		{name: "blank-only approvers omit approval", svc: scoped([]string{"", "   ", "\n\t\u3000"})},
		{name: "malformed-only approvers omit approval",
			svc: scoped([]string{testApprover, "ou_" + strings.Repeat("x", 33), " " + fixtureApprover + " "})},
		{name: "unscoped binding omits approval", svc: &Service{}},
		{name: "task mismatch leaves valid approvers unscoped", svc: scoped([]string{fixtureApprover, fixtureApproverB}),
			staleTask: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
			detail.ReviewReport = report
			detail.PRURL = prLink
			binding := attentionSenderBinding()
			if tc.staleTask {
				binding.TaskID = "superseded_task"
			}
			payload := decodePayload(t, tc.svc.attentionOutbox(binding, detail,
				daemonclient.Attention{ID: 12, Kind: kindReadyToMerge}))
			card := payload.AttentionCard
			if card == nil || card.Link != prLink {
				t.Fatalf("card missing or its link lost: %+v", card)
			}
			if !strings.HasSuffix(payload.Text, "\n"+prLink) {
				t.Fatalf("text lost the preserved link suffix: %q", payload.Text)
			}
			if !strings.Contains(payload.Text, brief) || strings.Contains(payload.Text, "冗长证据不应出现") {
				t.Fatalf("text lost its summary or exposed the appendix: %q", payload.Text)
			}
			if !strings.Contains(card.Core, mergeReadyHeader+"\n\n"+brief) {
				t.Fatalf("card lost its summary core: %q", card.Core)
			}
			for _, surface := range []string{card.Instructions, payload.Text} {
				if !strings.Contains(surface, "/reply") || !strings.Contains(surface, "打回返工") {
					t.Fatalf("rework affordance with /reply lost on %q", surface)
				}
				if tc.wantApprove {
					if !strings.Contains(surface, "仅项目管理员/合并审批人") ||
						!strings.Contains(surface, "/merge") || !strings.Contains(surface, "/approve") {
						t.Fatalf("approval guidance missing on a configured route: %q", surface)
					}
					continue
				}
				for _, command := range []string{"「批准」", "/approve", "/merge"} {
					if strings.Contains(surface, command) {
						t.Fatalf("approval command %q leaked on a route without valid approvers: %q", command, surface)
					}
				}
			}
			if !slices.Equal(payload.MentionOpenIDs, tc.wantMentions) {
				t.Fatalf("mentions = %v, want %v", payload.MentionOpenIDs, tc.wantMentions)
			}
		})
	}
}

// TestReadyToMergeApprovalWireAudience is the transport regression for the
// same gate: the real card and text senders against the local mock Feishu.
// With configured approvers both wires carry their native tags and the full
// approval guidance; without any valid configured approver both wires carry
// zero at-tags and no approval command, while the rework affordance and the
// PR link stay visible.
func TestReadyToMergeApprovalWireAudience(t *testing.T) {
	for _, tc := range []struct {
		name        string
		approvers   []string
		wantTags    []string
		wantApprove bool
	}{
		{name: "configured approvers", approvers: []string{fixtureApprover, fixtureApproverB},
			wantTags: []string{fixtureApprover, fixtureApproverB}, wantApprove: true},
		{name: "no valid approver", approvers: []string{testApprover}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := approverRouteConfig()
			route.MergeApprovers = tc.approvers
			svc := &Service{Config: &config.Config{Routes: []config.Route{route}}}
			detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
			detail.ReviewReport = "批准合并：补丁恢复外部测试服务。"
			detail.PRURL = prLink
			payload := decodePayload(t, svc.attentionOutbox(attentionSenderBinding(), detail,
				daemonclient.Attention{ID: 12, Kind: kindReadyToMerge}))
			card := feishu.AttentionCardContent(*payload.AttentionCard)
			m := newMockFeishu(t)
			client := m.client()
			ctx := context.Background()
			if _, err := client.SendAttentionCard(ctx, "oc_chat", "notify:gate-card", card, payload.MentionOpenIDs, nil); err != nil {
				t.Fatalf("SendAttentionCard: %v", err)
			}
			cardWire := cardElements(t, wireTextContent(t, m.createBody(t)))
			assertApprovalWire(t, cardWire, tc.wantTags, tc.wantApprove)
			if _, err := client.SendAttentionText(ctx, "oc_chat", "notify:gate-text", payload.Text, payload.MentionOpenIDs, nil); err != nil {
				t.Fatalf("SendAttentionText: %v", err)
			}
			assertApprovalWire(t, wireTextBody(t, m.createBody(t)), tc.wantTags, tc.wantApprove)
		})
	}
}

// assertApprovalWire pins one decoded wire body (card elements or decoded
// text content): native tags exactly for the trusted audience — cards use
// <at id=…> elements, the text fallback trailing <at user_id="…"> tags —
// no approval command (and no tag at all) on a route without valid
// configured approvers, and the rework affordance plus PR link always
// present.
func assertApprovalWire(t *testing.T, wire string, wantTags []string, wantApprove bool) {
	t.Helper()
	tags := strings.Count(wire, "<at id=") + strings.Count(wire, `<at user_id="`)
	if tags != len(wantTags) {
		t.Fatalf("wire tags = %d, want %d (%.400q)", tags, len(wantTags), wire)
	}
	for _, id := range wantTags {
		if !strings.Contains(wire, "<at id="+id+"></at>") &&
			!strings.Contains(wire, `<at user_id="`+id+`"></at>`) {
			t.Fatalf("wire lost the trusted tag for %s: %.400q", id, wire)
		}
	}
	if !strings.Contains(wire, "/reply") || !strings.Contains(wire, "打回返工") || !strings.Contains(wire, prLink) {
		t.Fatalf("wire lost the rework affordance or the PR link: %.400q", wire)
	}
	if wantApprove {
		if !strings.Contains(wire, "/merge") || !strings.Contains(wire, "/approve") {
			t.Fatalf("wire lost the approval commands: %.400q", wire)
		}
		return
	}
	for _, command := range []string{"「批准」", "/approve", "/merge"} {
		if strings.Contains(wire, command) {
			t.Fatalf("wire leaked approval command %q without valid approvers: %.400q", command, wire)
		}
	}
}

func TestAttentionCardProducer(t *testing.T) {
	for _, kind := range []string{kindNeedsInput, kindReadyToMerge, kindReconcile} {
		for _, link := range []string{prLink, "", "https://github.com/owner/repo/pull/12)\n[forged](https://example.test)", "https://github.com/owner/../pull/12", issueLink} {
			t.Run(kind+"/"+link, func(t *testing.T) {
				detail := daemonclient.TaskDetail{Task: testTask(stateReconcile)}
				detail.PRURL = link
				detail.PendingEffect = "push:sha"
				detail.ReconcileReason = "连接中止 /resolve-unmerged /retry-merge " + strings.Repeat("界🙂", 2500)
				detail.ReviewReport = "## Core\n- **Finding** with `receipt`\n" + strings.Repeat("界🙂", 2500) +
					"\n## B. 技术证据附录\nAppendix begins\n" + strings.Repeat("証🙂", 2500)
				attention := daemonclient.Attention{ID: 12, Kind: kind, PromptText: detail.ReviewReport}
				// The production-like scoped route keeps the approval prompt
				// (and its budget math) on the real configured-approver path;
				// the nil-run reconcile guidance stays empty either way.
				p := decodePayload(t, approverService().attentionOutbox(attentionSenderBinding(), detail, attention))
				wantLink := issueLink
				if link == prLink {
					wantLink = prLink
				}
				card := p.AttentionCard
				if card == nil || card.Phase != kind || card.Link != wantLink || !strings.HasSuffix(p.Text, "\n"+wantLink) {
					t.Fatalf("card or text lost its phase/link, card=%v", card != nil)
				}
				if n := utf8.RuneCountInString(p.Text); n > maxFeishuText-64 || !utf8.ValidString(p.Text) {
					t.Fatalf("fallback exceeds mention-safe budget or cuts a rune: %d", n)
				}
				if !strings.Contains(p.Text, card.Instructions) || strings.Contains(p.Text, "Appendix begins") {
					t.Fatal("fallback lost the instructions or included the appendix")
				}
				if kind == kindReconcile {
					if strings.ContainsAny(card.Core, "<>") || strings.Contains(p.Text, "/resolve-unmerged") ||
						strings.Contains(p.Text, "/retry-merge") || card.Instructions != "" {
						t.Fatal("reconcile displayed invalid commands")
					}
					return
				}
				if !strings.Contains(card.Core, "## Core\n- **Finding** with `receipt`") ||
					strings.Contains(card.Core, "Appendix begins") ||
					!strings.HasPrefix(card.Appendix, "Appendix begins") ||
					utf8.RuneCountInString(card.Appendix) != feishu.AttentionAppendixRunes {
					t.Fatal("core and appendix did not retain their independent bounds or Markdown")
				}
				if kind == kindReadyToMerge && !strings.Contains(card.Instructions, "/approve") {
					t.Fatal("approval instruction missing")
				}
			})
		}
	}
}

func TestAttentionAppendixHeadings(t *testing.T) {
	for _, heading := range []string{"# B. 技术证据附录", "## B. 技术证据附录", "# 技术证据附录", "## 技术证据附录"} {
		core, appendix := splitAttentionAppendix("## Finding\n- Fix receipt\r\n" + heading + "\r\n## B1. Evidence")
		if core != "## Finding\n- Fix receipt" || appendix != "## B1. Evidence" {
			t.Fatalf("split %q: %q | %q", heading, core, appendix)
		}
	}
}

func TestAttentionCardBrowserFixture(t *testing.T) {
	// Marshal the actual two-layer verdict the daemon persists for the
	// existing scenario: the decision brief carries the visible core, the
	// summary carries the B appendix, and the PR link stays the footer.
	report, err := json.Marshal(map[string]string{
		"decision":      "APPROVE",
		"baseline":      "abc123def",
		"breakerState":  "NORMAL",
		"scopeAudit":    "COMPLETE",
		"decisionBrief": "## Review findings\n\n- **Core finding** preserves the `receipt`.",
		"summary":       "# B. 技术证据附录\n\nAppendix evidence",
	})
	if err != nil {
		t.Fatal(err)
	}
	const link = "https://github.com/ai-daming/clickvibe/pull/238"
	p := renderReadyToMerge(t, string(report), link)
	card := p.AttentionCard
	if card == nil || !strings.Contains(card.Core, "## Review findings") ||
		!strings.Contains(card.Core, "- **Core finding** preserves the `receipt`.") ||
		card.Appendix != "Appendix evidence" || card.Link != link {
		t.Fatalf("two-layer fixture card lost its exact visible layers: %+v", card)
	}
	if strings.Contains(p.Text, "Appendix evidence") {
		t.Fatalf("text fallback must keep the appendix out: %q", p.Text)
	}
	wire, err := feishu.RenderAttentionCard(feishu.AttentionCardContent(*card), p.MentionOpenIDs)
	if err != nil {
		t.Fatal(err)
	}
	for _, visible := range []string{"- **Core finding** preserves the `receipt`.", "Appendix evidence", "[查看 PR](" + link + ")"} {
		if !strings.Contains(wire, visible) {
			t.Fatalf("rendered fixture lost visible %q", visible)
		}
	}
	t.Logf("attention card JSON %s", wire)
}

func TestAttentionAppendixIgnoresFencedExamples(t *testing.T) {
	const heading = "# B. 技术证据附录"
	report := strings.Join([]string{
		"    " + heading,
		"",
		"   ````markdown",
		heading,
		"```",
		"~~~",
		heading,
		"    ````",
		"  ```` trailing text",
		heading,
		"   `````\t",
		"",
		" ~~~~ markdown",
		heading,
		"  ~~~",
		heading,
		"  ~~~~ ",
		"",
		"## Blocking finding after both literal examples",
		"- **Preserve** the `receipt`.",
		"",
		"   ## 技术证据附录 ##\t",
		"Evidence belongs in the panel.",
	}, "\n")
	p := renderReadyToMerge(t, report, prLink)
	card := p.AttentionCard
	if strings.Count(card.Core, heading) != 6 ||
		!strings.Contains(card.Core, "## Blocking finding after both literal examples") ||
		!strings.Contains(p.Text, "## Blocking finding after both literal examples") ||
		card.Appendix != "Evidence belongs in the panel." {
		t.Fatalf("split hid part of the decision brief: core=%q appendix=%q", card.Core, card.Appendix)
	}
}

func TestAttentionAppendixFenceRequiresValidOpener(t *testing.T) {
	for _, line := range []string{"    ```markdown", "```info`string", "\t~~~markdown"} {
		core, appendix := splitAttentionAppendix(line + "\n# 技术证据附录\nEvidence")
		if core != strings.TrimSpace(line) || appendix != "Evidence" {
			t.Fatalf("invalid opener %q suppressed the appendix: core=%q appendix=%q", line, core, appendix)
		}
	}
}

// mockFeishu is a local offline Feishu HTTP surface for the REAL senders:
// the tenant token endpoint plus the message create (topic root) and reply
// endpoints, recording every wire body for exact tag assertions.
type mockFeishu struct {
	srv    *httptest.Server
	create atomic.Value // []byte
	reply  atomic.Value // []byte
}

func newMockFeishu(t *testing.T) *mockFeishu {
	t.Helper()
	m := &mockFeishu{}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-mock-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			t.Errorf("create: missing receive_id_type=chat_id")
		}
		body, _ := io.ReadAll(r.Body)
		m.create.Store(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"success","data":{"message_id":"om_new","root_id":"om_root","thread_id":"om_thr"}}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.reply.Store(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"success","data":{"message_id":"om_reply","root_id":"om_root1","thread_id":"om_thr1"}}`)
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockFeishu) client() *feishu.Client {
	return feishu.New(feishu.Options{AppID: "cli_x", AppSecret: "sec", Domain: m.srv.URL,
		OpenID: "ou_bot", HTTPClient: m.srv.Client()})
}

func (m *mockFeishu) createBody(t *testing.T) string {
	t.Helper()
	raw, _ := m.create.Load().([]byte)
	return string(raw)
}

func (m *mockFeishu) replyBody(t *testing.T) string {
	t.Helper()
	raw, _ := m.reply.Load().([]byte)
	return string(raw)
}

// wireTextContent unwraps the {"msg_type":...,"content":"<json string>"}
// envelope into the decoded content string the Feishu API would parse. For
// text messages this is still a JSON-encoded {"text": ...} object; use
// wireTextBody for those.
func wireTextContent(t *testing.T, body string) string {
	t.Helper()
	var envelope struct {
		MsgType string `json:"msg_type"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("wire envelope: %v (%.200q)", err, body)
	}
	return envelope.Content
}

// wireTextBody additionally unwraps the text content object into the plain
// text the Feishu API would deliver.
func wireTextBody(t *testing.T, body string) string {
	t.Helper()
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(wireTextContent(t, body)), &content); err != nil {
		t.Fatalf("wire text content: %v (%.200q)", err, body)
	}
	return content.Text
}

// hostileOpenID is a WELL-FORMED foreign open id, so the tests prove the
// trust boundary blocks injection rather than the format regex alone.
var hostileOpenID = "ou_evil" + strings.Repeat("x", 25)

var forgedAtMarkup = `<at user_id="` + hostileOpenID + `">请批准</at>`

// hostileAttentionDetail builds one TaskDetail per kind whose report, prompt
// or diagnostic carries forged native at-markup, so the wire tests can prove
// untrusted report/prompt text can never inject mention tags.
func hostileAttentionDetail(t *testing.T, kind string) (daemonclient.TaskDetail, daemonclient.Attention) {
	t.Helper()
	state := stateNeedsInput
	if kind == kindReadyToMerge {
		state = stateReadyMerge
	} else if kind == kindReconcile {
		state = stateReconcile
	}
	detail := daemonclient.TaskDetail{Task: testTask(state)}
	attention := testAttention(kind, 10, 2)
	switch kind {
	case kindNeedsInput:
		detail.ReviewReport = "- 修复项\n" + forgedAtMarkup
		attention.PromptText = "想确认 " + forgedAtMarkup
	case kindReadyToMerge:
		detail.ReviewReport = "批准合并：补丁恢复外部测试服务。\n" + forgedAtMarkup
	default:
		detail.ReconcileReason = "失败：" + forgedAtMarkup
		detail.PendingEffect = "push:def456"
		attention.PromptText = forgedAtMarkup
	}
	return detail, *attention
}

// attentionSenderBinding is a fully scoped binding (bot/chat route, live task
// and node linkage), so attentionOutbox selects the current merge approvers.
func attentionSenderBinding() *store.Binding {
	return &store.Binding{Bot: testBot, ChatID: testChat, TaskID: "t1", DaemonNodeID: testNode,
		IssueKey: testIssue}
}

// approverRouteConfig registers the fixture approver audience for testBot +
// testChat on the harness repo.
func approverRouteConfig() config.Route {
	route := testRoute("compact")
	route.MergeApprovers = []string{fixtureApprover, fixtureApproverB}
	return route
}

// TestAttentionSendersDeliverTrustedTagsOnly dispatches the real card and
// text senders against a local mock Feishu for every attention kind on both
// delivery shapes (new topic root and topic reply) and asserts the exact
// mention audience on the wire: the current scoped merge approvers become
// native tags — the card as <at id=…> elements, the text fallback as
// trailing <at user_id=…> — while the hostile report/prompt at-markup stays
// visibly escaped and never injects a tag, and the guidance/link blocks stay
// intact alongside the tags.
func TestAttentionSendersDeliverTrustedTagsOnly(t *testing.T) {
	for _, kind := range []string{kindNeedsInput, kindReadyToMerge, kindReconcile} {
		t.Run(kind, func(t *testing.T) {
			svc, _ := newTestService(t, approverRouteConfig())
			detail, attention := hostileAttentionDetail(t, kind)
			payload := decodePayload(t, svc.attentionOutbox(attentionSenderBinding(), detail, attention))
			if want := []string{fixtureApprover, fixtureApproverB}; !slices.Equal(payload.MentionOpenIDs, want) {
				t.Fatalf("payload mentions = %v, want %v", payload.MentionOpenIDs, want)
			}
			card := feishu.AttentionCardContent(*payload.AttentionCard)
			m := newMockFeishu(t)
			client := m.client()
			ctx := context.Background()

			// Card path: root create and topic reply. The card wire escapes
			// < as \u003c, so tags are asserted on the decoded card elements.
			if _, err := client.SendAttentionCard(ctx, "oc_chat", "notify:card-root", card, payload.MentionOpenIDs, nil); err != nil {
				t.Fatalf("SendAttentionCard: %v", err)
			}
			cardWire := cardElements(t, wireTextContent(t, m.createBody(t)))
			if got := strings.Count(cardWire, "<at id="); got != 2 ||
				!strings.Contains(cardWire, "<at id="+fixtureApprover+"></at>") ||
				!strings.Contains(cardWire, "<at id="+fixtureApproverB+"></at>") {
				t.Fatalf("card wire mentions wrong: %d tags in %.400q", got, cardWire)
			}
			if strings.Contains(cardWire, `<at user_id="`) {
				t.Fatalf("card wire injected raw at-markup from the hostile report: %.400q", cardWire)
			}
			if !strings.Contains(cardWire, "＜at user_id=\""+hostileOpenID) {
				t.Fatalf("card wire lost the visibly escaped hostile markup: %.400q", cardWire)
			}
			if _, err := client.ReplyAttentionCard(ctx, "om_root1", "notify:card-reply", card, payload.MentionOpenIDs, nil); err != nil {
				t.Fatalf("ReplyAttentionCard: %v", err)
			}
			if got := strings.Count(cardElements(t, wireTextContent(t, m.replyBody(t))), "<at id="); got != 2 {
				t.Fatalf("card reply wire mentions = %d, want 2", got)
			}

			// Text fallback path: root create and topic reply.
			if _, err := client.SendAttentionText(ctx, "oc_chat", "notify:text-root", payload.Text, payload.MentionOpenIDs, nil); err != nil {
				t.Fatalf("SendAttentionText: %v", err)
			}
			textWire := wireTextBody(t, m.createBody(t))
			assertEscapedTextMentions(t, textWire)
			if _, err := client.ReplyAttentionText(ctx, "om_root1", "notify:text-reply", payload.Text, payload.MentionOpenIDs, nil); err != nil {
				t.Fatalf("ReplyAttentionText: %v", err)
			}
			assertEscapedTextMentions(t, wireTextBody(t, m.replyBody(t)))
		})
	}
}

// assertEscapedTextMentions pins one text wire body: exactly the two trusted
// approver tags as native markup, and the hostile at-markup only in its
// visibly escaped (fullwidth ＜) form so it can never become a mention.
func assertEscapedTextMentions(t *testing.T, content string) {
	t.Helper()
	if got := strings.Count(content, `<at user_id="`); got != 2 ||
		!strings.Contains(content, "\n<at user_id=\""+fixtureApprover+"\"></at>") ||
		!strings.Contains(content, "\n<at user_id=\""+fixtureApproverB+"\"></at>") {
		t.Fatalf("text wire mentions wrong: %d tags in %.400q", got, content)
	}
	if !strings.Contains(content, "＜at user_id=\""+hostileOpenID) {
		t.Fatalf("text wire lost the visibly escaped hostile markup: %.400q", content)
	}
}

// TestLegacyNotificationFormatStillDelivers proves compatibility with older
// persisted notifications: a payload stored by the pre-filter policy (plain
// text with raw mention_open_ids carrying a legacy synthetic requester) still
// dispatches through both current channels — the generic outbox text sender
// (non-attention rows) and the attention text fallback — with the invalid
// legacy id silently dropped and the well-formed id tagged exactly once.
func TestLegacyNotificationFormatStillDelivers(t *testing.T) {
	legacyText := "⚠️ 任务执行异常，进入人工核对阶段：\n诊断正文 /resume 继续恢复\n" + prLink
	legacy, err := json.Marshal(store.OutboundPayload{
		Text: legacyText, MentionOpenIDs: []string{testRequester, fixtureApprover},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Round-trip exactly what an older outbox row persisted.
	var decoded store.OutboundPayload
	if err := json.Unmarshal(legacy, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.AttentionCard != nil || decoded.AttentionDelivery != "" {
		t.Fatal("legacy fixture must carry no card or delivery state")
	}

	m := newMockFeishu(t)
	client := m.client()
	ctx := context.Background()

	// Generic outbox path (app/outbox.go): plain send with stored mentions.
	if _, err := client.SendTextWithMentions(ctx, "oc_chat", "om_root1", decoded.Text, "notify:legacy", decoded.MentionOpenIDs); err != nil {
		t.Fatalf("SendTextWithMentions: %v", err)
	}
	content := wireTextBody(t, m.replyBody(t))
	if !strings.Contains(content, legacyText) {
		t.Fatalf("legacy text mangled: %.400q", content)
	}
	if strings.Count(content, `<at user_id="`) != 1 || strings.Contains(content, testRequester) ||
		!strings.Contains(content, "\n<at user_id=\""+fixtureApprover+"\"></at>") {
		t.Fatalf("legacy mentions wrong: %.400q", content)
	}

	// Attention text fallback path: the same legacy row delivered as the
	// attention fallback keeps the identical filtering.
	if _, err := client.ReplyAttentionText(ctx, "om_root1", "notify:legacy/text-fallback", decoded.Text, decoded.MentionOpenIDs, nil); err != nil {
		t.Fatalf("ReplyAttentionText: %v", err)
	}
	content = wireTextBody(t, m.replyBody(t))
	if strings.Count(content, `<at user_id="`) != 1 || strings.Contains(content, testRequester) {
		t.Fatalf("legacy fallback mentions wrong: %.400q", content)
	}
}

// TestAttentionNoticeIdentity pins the read side of the notify key: only
// actual attention kinds with a positive id decode, so ordinary
// notifications and foreign key shapes can never fence a reply or anchor a
// freshness check (issue #440).
func TestAttentionNoticeIdentity(t *testing.T) {
	if _, kind, id, ok := AttentionNoticeIdentity("notify:octo/demo#7:needs_input:41"); !ok || kind != kindNeedsInput || id != 41 {
		t.Fatalf("attention key must decode: ok=%v kind=%q id=%d", ok, kind, id)
	}
	for _, key := range []string{
		"notify:octo/demo#7:start",
		"notify:octo/demo#7:rework:2",
		"notify:octo/demo#7:merged",
		"notify:octo/demo#7:needs_input:0",
		"notify:octo/demo#7:needs_input:notanumber",
		"notify:octo/demo#7:needs_input:-3",
		"hint:octo/demo#7:stale-attention:om_1",
		"notify:octo/demo#7:review:41",
		"octo/demo#7",
		"",
	} {
		if _, _, _, ok := AttentionNoticeIdentity(key); ok {
			t.Fatalf("non-attention key %q must not decode", key)
		}
	}
}

// TestMergedOutboxPartialDeliveryWording pins the merged confirmation per
// task record (issue #478): an ordinary task keeps the completed-delivery
// line, while a task carrying a partial_delivery record announces the
// partial delivery — the PR merged, the source Issue stays open, the
// remaining work is listed in the PR description and /continue can start
// the next round — and never claims the requirement is finished. The link
// keeps its PR-first, Issue-fallback logic.
func TestMergedOutboxPartialDeliveryWording(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	const prLink = "https://github.com/1b-coach/mr-1b/pull/12"
	const issueLink = "https://github.com/1b-coach/mr-1b/issues/7"
	for _, tc := range []struct {
		name        string
		partial     bool
		prURL       string
		wantBody    string
		wantAbsent  []string
		wantLinkEnd string
	}{
		{
			name: "ordinary merged with a PR link", prURL: prLink,
			wantBody: "🎉 已合并交付，本次需求完成。", wantLinkEnd: prLink,
		},
		{
			name: "ordinary merged without a PR link", prURL: "",
			wantBody: "🎉 已合并交付，本次需求完成。", wantLinkEnd: issueLink,
		},
		{
			name: "partial delivery keeps the PR link", partial: true, prURL: prLink,
			wantBody:   "✅ PR 已合并，本轮为部分交付：源 Issue 保持打开，剩余事项见 PR 描述；如需开始下一轮，请回复 /continue。",
			wantAbsent: []string{"本次需求完成", "已合并交付"}, wantLinkEnd: prLink,
		},
		{
			name: "partial delivery falls back to the issue link", partial: true, prURL: "",
			wantBody:   "✅ PR 已合并，本轮为部分交付：源 Issue 保持打开，剩余事项见 PR 描述；如需开始下一轮，请回复 /continue。",
			wantAbsent: []string{"本次需求完成", "已合并交付"}, wantLinkEnd: issueLink,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := testTask(stateMerged)
			task.PRURL = tc.prURL
			if tc.partial {
				task.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12, Remaining: "- [ ] 真实机构验收"}
			}
			binding := &store.Binding{IssueKey: testIssue, Bot: testBot, ChatID: testChat}
			item := svc.mergedOutbox(binding, task)
			if item.Key != notifyKey(testIssue, "merged", "") {
				t.Fatalf("merged outbox key = %q", item.Key)
			}
			payload := decodePayload(t, item)
			if !strings.Contains(payload.Text, tc.wantBody) || !strings.HasSuffix(payload.Text, "\n"+tc.wantLinkEnd) {
				t.Fatalf("merged text = %q, want body %q with link suffix %q", payload.Text, tc.wantBody, tc.wantLinkEnd)
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(payload.Text, absent) {
					t.Fatalf("merged text %q must not claim %q", payload.Text, absent)
				}
			}
		})
	}
}

// TestReadyToMergePartialDeliveryNotice pins the approval notice of a partial
// delivery (issue #478): the approver is told, before the review report, that
// the merge leaves the source Issue open and which declared evidence the
// human agreed not to require, and is never told the task is simply done. An
// ordinary delivery keeps its unchanged intro.
func TestReadyToMergePartialDeliveryNotice(t *testing.T) {
	const prLink = "https://github.com/1b-coach/mr-1b/pull/12"
	const partialIntro = "✅ 本轮按部分交付完成，等待合并审批：合并后不关闭来源 Issue #7，本轮未交付的验收事项见 PR 描述。"
	for _, tc := range []struct {
		name       string
		partial    *daemonclient.PartialDelivery
		branch     daemonclient.TaskBranch
		wantIntro  string
		wantAbsent []string
	}{
		{name: "ordinary delivery", wantIntro: mergeReadyIntro, wantAbsent: []string{"部分交付"}},
		{
			name: "partial delivery above a non-default target branch",
			partial: &daemonclient.PartialDelivery{
				TurnID: 12, Remaining: "- [ ] 其余"},
			branch:    daemonclient.TaskBranch("release/2.x"),
			wantIntro: partialIntro + "\n🎯 非默认目标分支：`release/2.x`", wantAbsent: []string{mergeReadyIntro},
		},
		{
			name: "partial delivery without deferred evidence",
			partial: &daemonclient.PartialDelivery{
				TurnID: 12, Remaining: "- [ ] 真实机构验收"},
			wantIntro: partialIntro, wantAbsent: []string{mergeReadyPartialDeferred, mergeReadyIntro},
		},
		{
			name: "partial delivery names the deferred evidence",
			partial: &daemonclient.PartialDelivery{
				TurnID: 12, Deferred: []string{"真实机构验收", "礼玥回归"}, Remaining: "- [ ] 真实机构验收\n- [ ] 礼玥回归"},
			wantIntro:  partialIntro + "人已同意本轮不要求的验收证据：真实机构验收、礼玥回归。",
			wantAbsent: []string{mergeReadyIntro},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
			detail.PartialDelivery = tc.partial
			detail.ReviewReport = "## A. 决策简报\n\n验证通过"
			detail.PRURL = prLink
			detail.DefaultBaseBranch = "main"
			detail.EffectiveBaseBranch = tc.branch
			binding := attentionSenderBinding()
			svc, _ := newTestService(t, testRoute("compact"))
			payload := decodePayload(t, svc.attentionOutbox(binding, detail,
				daemonclient.Attention{ID: 12, Kind: kindReadyToMerge}))
			card := payload.AttentionCard
			if card == nil {
				t.Fatal("the approval notice lost its card")
			}
			for _, surface := range []string{payload.Text, card.Core} {
				if !strings.Contains(surface, tc.wantIntro+"\n"+mergeReadySummary) {
					t.Fatalf("approval notice lost its intro %q: %q", tc.wantIntro, surface)
				}
				for _, absent := range tc.wantAbsent {
					if strings.Contains(surface, absent) {
						t.Fatalf("approval notice must not say %q: %q", absent, surface)
					}
				}
				if !strings.Contains(surface, "验证通过") {
					t.Fatalf("approval notice lost its summary: %q", surface)
				}
			}
			// The partial intro replaces the first line only: the rework
			// affordance stays on the text and on the card.
			if !strings.Contains(payload.Text, "打回返工") || !strings.Contains(card.Instructions, "打回返工") {
				t.Fatalf("approval notice lost its rework affordance: %q / %q", payload.Text, card.Instructions)
			}
			if card.Phase != kindReadyToMerge || card.Link != prLink {
				t.Fatalf("a partial delivery must keep the attention kind and link: %+v", card)
			}
		})
	}
}
