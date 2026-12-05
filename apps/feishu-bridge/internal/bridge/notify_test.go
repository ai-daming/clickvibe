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
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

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
	svc, st, _ := frontDeskHarness(t, stateReconcile, nil)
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

const (
	prLink    = "https://github.com/1b-coach/mr-1b/pull/12"
	issueLink = "https://github.com/1b-coach/mr-1b/issues/7"

	// approveVerdictPrefix and approveVerdictSuffix frame each key-semantics
	// case with the Reviewer repro's acceptance-valid APPROVE metadata; only
	// the brief/summary middle varies.
	approveVerdictPrefix = `{"decision":"APPROVE","baseline":"abc123def","breakerState":"NORMAL","scopeAudit":"COMPLETE",`
	approveVerdictSuffix = `,"findings":["细节一"],"structuredFindings":[{"severity":"LOW","blocking":false,"summary":"细节二"}]}`
)

// renderReadyToMerge renders one ready_to_merge payload for a review report.
func renderReadyToMerge(t *testing.T, report, link string) store.OutboundPayload {
	t.Helper()
	detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
	detail.ReviewReport = report
	detail.PRURL = link
	item := (&Service{}).attentionOutbox(&store.Binding{IssueKey: testIssue},
		detail, daemonclient.Attention{ID: 12, Kind: kindReadyToMerge})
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
				binding := &store.Binding{IssueKey: testIssue, RequesterOpenID: testRequester}
				p := decodePayload(t, (&Service{}).attentionOutbox(binding, detail, attention))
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
