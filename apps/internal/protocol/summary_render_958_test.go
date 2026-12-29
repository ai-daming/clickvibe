package protocol

import (
	"strings"
	"testing"
	"time"
)

func render958Fixture() DeliverySummary {
	return DeliverySummary{
		GroupID:  "g1",
		Round:    "r-authorization-token",
		Revision: 3,
		Settled:  true,
		At:       time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
		Items: []DeliveryItemFact{
			{LocalID: "share", Title: "分享登录", IssueID: "12", State: DeskItemReleased,
				Terminal: true, Status: "closed", Merged: true},
			{LocalID: "login", Title: "登录异常", IssueID: "13", State: DeskItemReleased, Reused: true,
				Terminal: true, Status: "closed", Merged: true},
			{LocalID: "gone", Title: "撤回项", IssueID: "14", State: DeskItemReleased, Withdrawn: true},
		},
	}
}

func render958Evidence() []DeliveryItemEvidence {
	return []DeliveryItemEvidence{
		{IssueID: "12", IssueURL: "https://example/12", PRURL: "https://example/pr-12",
			PRHead: "head-12", PRBase: "base-12", Merged: true,
			Tests: "go test ./... 通过", Models: "glm-4", HowTo: "打开分享页即可体验",
			Config: "需配置 FEISHU_SECRET"},
		{IssueID: "13", PRURL: "https://example/pr-13", PRHead: "head-13", PRBase: "base-13", Merged: true},
	}
}

// The renderer is deterministic: the same facts render byte-for-byte
// identically, so two channels deliver the same summary wording.
func TestRenderDeliverySummaryDeterministic958(t *testing.T) {
	t.Parallel()
	s := render958Fixture()
	ev := render958Evidence()
	a := RenderDeliverySummary(s, ev)
	b := RenderDeliverySummary(s, ev)
	if a != b || a == "" {
		t.Fatalf("renderer not deterministic or empty: %q vs %q", a, b)
	}
}

// The body never exposes the group's Round authorization token; the
// revision stays, the token does not.
func TestRenderDeliverySummaryNoRoundToken958(t *testing.T) {
	t.Parallel()
	out := RenderDeliverySummary(render958Fixture(), render958Evidence())
	if strings.Contains(out, "r-authorization-token") {
		t.Fatalf("round token leaked into body: %s", out)
	}
	if !strings.Contains(out, "修订 3") {
		t.Fatalf("revision missing from header: %s", out)
	}
}

// Withdrawn items stay explicit and never count as delivered; only a
// merged PR renders as 已完成; evidence-backed lines carry the confirmed
// facts only, and missing how-to/config/tests stay explicit unknowns.
func TestRenderDeliverySummaryWithdrawnAndDone958(t *testing.T) {
	t.Parallel()
	out := RenderDeliverySummary(render958Fixture(), render958Evidence())
	if !strings.Contains(out, "已撤回，不计入本次交付") {
		t.Fatalf("withdrawn not stated: %s", out)
	}
	if !strings.Contains(out, "分享登录（工单 12）：已完成（PR 已合并）") {
		t.Fatalf("done item missing: %s", out)
	}
	if strings.Contains(out, "撤回项（工单 14）：已完成") {
		t.Fatalf("withdrawn counted as delivered: %s", out)
	}
	if !strings.Contains(out, "打开分享页即可体验") || !strings.Contains(out, "go test ./... 通过") {
		t.Fatalf("how-to or tests evidence missing: %s", out)
	}
	if !strings.Contains(out, "需配置 FEISHU_SECRET") || !strings.Contains(out, "glm-4") {
		t.Fatalf("config or models evidence missing: %s", out)
	}
	// Item 13 has no how-to, tests or config evidence: each stays an
	// explicit unknown, never filled by wording.
	if !strings.Contains(out, "登录异常（工单 13）（复用）：交付记录未提供使用说明") ||
		!strings.Contains(out, "登录异常（工单 13）（复用）：交付记录未提供测试依据") ||
		!strings.Contains(out, "登录异常（工单 13）（复用）：交付记录未提供配置要求") {
		t.Fatalf("missing evidence not stated as unknown: %s", out)
	}
}

// Terminal is not done: cancelled, closed-without-change and closed-but-
// unmerged items are terminal yet never render as delivered. A cancelled
// group alone reports no done items at all.
func TestRenderDeliverySummaryTerminalNotDone958(t *testing.T) {
	t.Parallel()
	// Cancelled alone.
	s := render958Fixture()
	s.Items = []DeliveryItemFact{
		{LocalID: "c", Title: "取消项", IssueID: "20", State: DeskItemReleased,
			Terminal: true, Status: "cancelled"},
	}
	out := RenderDeliverySummary(s, nil)
	if !strings.Contains(out, "取消项（工单 20）：已取消，不计入本次交付") {
		t.Fatalf("cancelled wording missing: %s", out)
	}
	if !strings.Contains(out, "已做：本次开工没有已确认完成的交付项。") {
		t.Fatalf("cancelled counted as done: %s", out)
	}

	// Closed without change: terminal, but no code change was produced.
	s.Items = []DeliveryItemFact{
		{LocalID: "nc", Title: "无变更项", IssueID: "21", State: DeskItemReleased,
			Terminal: true, Status: "closed", NoChanges: true},
	}
	out = RenderDeliverySummary(s, nil)
	if !strings.Contains(out, "无变更项（工单 21）：已确认无需改动，工单已关闭，未产生代码变更") {
		t.Fatalf("no-changes wording missing: %s", out)
	}
	if strings.Contains(out, "：已完成") {
		t.Fatalf("no-changes rendered as done: %s", out)
	}

	// Mixed: one merged done, one cancelled, one withdrawn — only the
	// merged item lands in 已做, the others stay explicitly not counted.
	s = render958Fixture()
	s.Items = append(s.Items, DeliveryItemFact{
		LocalID: "cx", Title: "取消混入", IssueID: "22", State: DeskItemReleased,
		Terminal: true, Status: "cancelled",
	})
	out = RenderDeliverySummary(s, render958Evidence())
	if !strings.Contains(out, "分享登录（工单 12）：已完成（PR 已合并）") {
		t.Fatalf("merged item not done in mixed group: %s", out)
	}
	if !strings.Contains(out, "取消混入（工单 22）：已取消，不计入本次交付") {
		t.Fatalf("mixed cancelled item missing: %s", out)
	}

	// Terminal closed but unmerged: the truth is "not on the target
	// branch", never a done claim.
	s.Items = []DeliveryItemFact{
		{LocalID: "um", Title: "未合并项", IssueID: "23", State: DeskItemReleased,
			Terminal: true, Status: "closed"},
	}
	out = RenderDeliverySummary(s, nil)
	if !strings.Contains(out, "未合并项（工单 23）：已到确认终点，但改动未确认合并（closed）") {
		t.Fatalf("closed-unmerged wording missing: %s", out)
	}
	if strings.Contains(out, "：已完成") {
		t.Fatalf("closed-unmerged rendered as done: %s", out)
	}
}

// Partial progress: a group that is not settled yet renders the running
// item's desk state and the explicit not-the-end line, and unmerged
// candidates state they are not on the target branch.
func TestRenderDeliverySummaryPartialAndDeploy958(t *testing.T) {
	t.Parallel()
	out := RenderDeliverySummary(render958Fixture(), render958Evidence())
	if !strings.Contains(out, "部署：PR 已合并，线上部署状态未知") {
		t.Fatalf("merged-but-not-deployed wording missing: %s", out)
	}
	if !strings.Contains(out, "head-12") || !strings.Contains(out, "base-12") {
		t.Fatalf("version anchor missing: %s", out)
	}

	s := render958Fixture()
	s.Items[0].Terminal = false
	s.Items[0].Status = ""
	s.Items[0].Merged = false
	s.Settled = false
	out = RenderDeliverySummary(s, nil)
	if !strings.Contains(out, "尚未确认完成") || !strings.Contains(out, "这不是整次交付的结束") {
		t.Fatalf("unsettled wording missing: %s", out)
	}
	if !strings.Contains(out, "PR 未合并或合并状态未确认") {
		t.Fatalf("unmerged wording missing: %s", out)
	}
	if strings.Contains(out, "分享登录（工单 12）：已完成") {
		t.Fatalf("non-terminal item rendered as done: %s", out)
	}
}

// Tests confirmed without a version anchor cannot be tied to the
// delivered candidate: they stay an explicit uncertainty, never a claim.
func TestRenderDeliverySummaryTestsNeedAnchor958(t *testing.T) {
	t.Parallel()
	s := render958Fixture()
	ev := []DeliveryItemEvidence{
		{IssueID: "12", Merged: true, Tests: "未锚定的测试报告", PRURL: "https://example/pr-12"},
	}
	out := RenderDeliverySummary(s, ev)
	if strings.Contains(out, "未锚定的测试报告") {
		t.Fatalf("unanchored tests cited as fact: %s", out)
	}
	if !strings.Contains(out, "测试依据缺少交付版本锚点（head/base），无法确认对应本次交付") {
		t.Fatalf("unanchored tests gap missing: %s", out)
	}

	// Confirmed uncertainties the caller recorded are echoed verbatim.
	ev[0].PRHead = "head-12"
	ev[0].PRBase = "base-12"
	ev[0].Tests = "go test ./... 通过"
	ev[0].Unknowns = []string{"回执未收到", ""}
	out = RenderDeliverySummary(s, ev)
	if !strings.Contains(out, "go test ./... 通过") || !strings.Contains(out, "回执未收到") {
		t.Fatalf("anchored tests or unknown echo missing: %s", out)
	}
}

// Gaps from the DTO are echoed bounded, and unknown desk states keep
// their raw value instead of an invented name.
func TestRenderDeliverySummaryGapsEcho958(t *testing.T) {
	t.Parallel()
	s := render958Fixture()
	s.Gaps = []string{"deliverysummary send receipt lost", strings.Repeat("长", renderClip+50)}
	out := RenderDeliverySummary(s, render958Evidence())
	if !strings.Contains(out, "deliverysummary send receipt lost") {
		t.Fatalf("gap echo missing: %s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if len([]rune(line)) > renderClip+4 {
			t.Fatalf("line over clip bound: %s", line)
		}
	}
	s.Items[0].State = "odd-state"
	s.Items[0].Terminal = false
	s.Items[0].Status = ""
	s.Items[0].Merged = false
	out = RenderDeliverySummary(s, render958Evidence())
	if !strings.Contains(out, "odd-state") {
		t.Fatalf("unknown state not kept raw: %s", out)
	}
}

// The delivered round's own recorded description renders under its done
// line, and only there: a merged item without a description keeps the
// bare done line, and no description is ever invented for a cancelled,
// withdrawn or unmerged item.
func TestRenderDeliverySummaryDescription958(t *testing.T) {
	t.Parallel()
	s := render958Fixture()
	ev := render958Evidence()
	ev[0].Description = "修复分享页渲染并补充字段"
	out := RenderDeliverySummary(s, ev)
	if !strings.Contains(out, "已完成（PR 已合并）") || !strings.Contains(out, "修复分享页渲染并补充字段") {
		t.Fatalf("description not rendered under done line: %s", out)
	}
	// Issue 13 is merged with no recorded description: no invented line.
	if strings.Count(out, "修复分享页渲染并补充字段") != 1 {
		t.Fatalf("description repeated or invented: %s", out)
	}
	// A non-delivered (cancelled) item never gains a description line.
	ev2 := []DeliveryItemEvidence{{IssueID: "13", Description: "不应出现"}}
	cancelled := DeliverySummary{GroupID: "g", Items: []DeliveryItemFact{
		{LocalID: "c", Title: "取消项", IssueID: "13", State: DeskItemReleased, Terminal: true, Status: "cancelled"},
	}}
	if strings.Contains(RenderDeliverySummary(cancelled, ev2), "不应出现") {
		t.Fatalf("cancelled item rendered a description: %s", RenderDeliverySummary(cancelled, ev2))
	}
}

// Undisclosed items (#958/#999) never name themselves: a shared-destination
// summary renders them as non-identifying aggregate lines only — no title,
// local id, issue number or anchor — while disclosed items keep their full
// facts, and the anchors of delivered evidence render as markdown links so
// both consumers show clickable references.
func TestRenderDeliverySummaryUndisclosedAndAnchors958(t *testing.T) {
	t.Parallel()
	s := DeliverySummary{GroupID: "g", Settled: true, Items: []DeliveryItemFact{
		{LocalID: "pub", Title: "公开项", IssueID: "31", State: DeskItemReleased,
			Terminal: true, Status: "closed", Merged: true},
		{LocalID: "priv", Title: "私有项", IssueID: "32", State: DeskItemReleased,
			Terminal: true, Status: "closed", Merged: true, Undisclosed: true},
		{LocalID: "wd", Title: "私有撤回", IssueID: "", State: DeskItemReleased,
			Withdrawn: true, Undisclosed: true},
	}}
	out := RenderDeliverySummary(s, []DeliveryItemEvidence{
		{IssueID: "31", IssueURL: "https://example/31", PRURL: "https://example/pr-31",
			PRHead: "h31", PRBase: "b31", Merged: true},
	})
	if !strings.Contains(out, "公开项（工单 31）：已完成（PR 已合并）") {
		t.Fatalf("disclosed item must keep its identity: %s", out)
	}
	for _, leak := range []string{"32", "私有项", "priv", "私有撤回", "wd"} {
		if strings.Contains(out, leak) {
			t.Fatalf("undisclosed item leaked %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, "1 项未在本会话披露的工单：已确认交付") ||
		!strings.Contains(out, "1 项未在本会话披露的项：已撤回") {
		t.Fatalf("aggregate undisclosed lines missing: %s", out)
	}
	// The undisclosed item blocks the all-merged deployment claim: without
	// its evidence the conservative wording stays.
	if !strings.Contains(out, "PR 未合并或合并状态未确认") {
		t.Fatalf("undisclosed item must not pass as deployed: %s", out)
	}
	// The disclosed item's evidence anchors render as markdown links.
	if !strings.Contains(out, "[工单记录](https://example/31)") || !strings.Contains(out, "[PR](https://example/pr-31)") {
		t.Fatalf("anchors must render as markdown links: %s", out)
	}
}
