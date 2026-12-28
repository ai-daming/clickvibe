package protocol

import (
	"strings"
	"testing"
	"time"
)

func render958Fixture() DeliverySummary {
	return DeliverySummary{
		GroupID:  "g1",
		Round:    "r1",
		Revision: 3,
		Settled:  true,
		At:       time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
		Items: []DeliveryItemFact{
			{LocalID: "share", Title: "分享登录", IssueID: "12", State: DeskItemReleased, Terminal: true},
			{LocalID: "login", Title: "登录异常", IssueID: "13", State: DeskItemReleased, Terminal: true, Reused: true},
			{LocalID: "gone", Title: "撤回项", IssueID: "14", State: DeskItemReleased, Withdrawn: true},
		},
	}
}

func render958Evidence() []DeliveryItemEvidence {
	return []DeliveryItemEvidence{
		{IssueID: "12", IssueURL: "https://example/12", PRURL: "https://example/pr-12",
			PRHead: "head-12", PRBase: "base-12", Merged: true,
			Tests: "go test ./... 通过", HowTo: "打开分享页即可体验", Config: "需配置 FEISHU_SECRET"},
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

// Withdrawn items stay explicit and never count as delivered; delivered
// items carry done wording; evidence-backed lines carry the confirmed
// facts only.
func TestRenderDeliverySummaryWithdrawnAndDone958(t *testing.T) {
	t.Parallel()
	out := RenderDeliverySummary(render958Fixture(), render958Evidence())
	if !strings.Contains(out, "已撤回，不计入本次交付") {
		t.Fatalf("withdrawn not stated: %s", out)
	}
	if !strings.Contains(out, "分享登录（工单 12）：已完成") {
		t.Fatalf("done item missing: %s", out)
	}
	if strings.Contains(out, "撤回项（工单 14）：已完成") {
		t.Fatalf("withdrawn counted as delivered: %s", out)
	}
	if !strings.Contains(out, "打开分享页即可体验") || !strings.Contains(out, "go test ./... 通过") {
		t.Fatalf("how-to or tests evidence missing: %s", out)
	}
	if !strings.Contains(out, "需配置 FEISHU_SECRET") {
		t.Fatalf("config evidence missing: %s", out)
	}
}

// Missing evidence stays an explicit gap; a merged PR never passes as
// deployed, and unmerged candidates state they are not on the target
// branch. Anchors carry the delivered Head/Base.
func TestRenderDeliverySummaryGapsAndDeploy958(t *testing.T) {
	t.Parallel()
	out := RenderDeliverySummary(render958Fixture(), render958Evidence())
	if !strings.Contains(out, "部署：PR 已合并，线上部署状态未知") {
		t.Fatalf("merged-but-not-deployed wording missing: %s", out)
	}
	if !strings.Contains(out, "head-12") || !strings.Contains(out, "base-12") {
		t.Fatalf("version anchor missing: %s", out)
	}
	// Item 13 has no Tests evidence: the summary must not claim its tests.
	if strings.Contains(out, "登录异常：go test") || !strings.Contains(out, "部分交付项没有已确认的测试依据") {
		t.Fatalf("missing per-item tests gap not stated: %s", out)
	}

	s := render958Fixture()
	s.Items[0].Terminal = false
	s.Settled = false
	out = RenderDeliverySummary(s, nil)
	if !strings.Contains(out, "尚未确认完成") || !strings.Contains(out, "这不是整次交付的结束") {
		t.Fatalf("unsettled wording missing: %s", out)
	}
	if !strings.Contains(out, "PR 未合并或合并状态未确认") {
		t.Fatalf("unmerged wording missing: %s", out)
	}

	// Cancellation is never a completion: an unsettled group without
	// terminal facts reports no done items at all.
	if !strings.Contains(out, "分享登录（工单 12）：尚未确认完成") {
		t.Fatalf("non-terminal item rendered as done: %s", out)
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
	out = RenderDeliverySummary(s, render958Evidence())
	if !strings.Contains(out, "odd-state") {
		t.Fatalf("unknown state not kept raw: %s", out)
	}
}
