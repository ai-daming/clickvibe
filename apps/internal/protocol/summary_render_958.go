package protocol

import (
	"strconv"
	"strings"
)

// Shared, deterministic rendering of one start group's delivery summary
// for issue #958. It is the single user-facing text both channels reuse
// (the Feishu original-topic card and the Web requirement dialog): no
// model, no inference, no private material — only the DeliverySummary DTO
// plus per-item checkable evidence anchors the caller already confirmed.
// Missing evidence stays an explicit gap; it is never filled by wording.

// DeliveryItemEvidence carries one item's checkable delivery anchors and
// the bounded, redacted facts the summary can cite: where the issue and
// the delivered PR live (Head/Base are the version anchor a later
// follow-up checks the current evidence against), what tests or checks
// actually ran, how the result can be experienced, and what must be
// configured before it works. Every text field is optional: an absent
// field renders as an explicit gap, never as an inference. There is no
// deployment field on purpose — the Server has no deployment records, so
// the renderer always states deployment as unknown and never lets a
// merged PR pass as deployed.
type DeliveryItemEvidence struct {
	IssueID  string `json:"issue_id,omitempty"`
	IssueURL string `json:"issue_url,omitempty"`
	PRURL    string `json:"pr_url,omitempty"`
	PRHead   string `json:"pr_head,omitempty"`
	PRBase   string `json:"pr_base,omitempty"`
	Merged   bool   `json:"merged,omitempty"`
	// Tests is the bounded, redacted test/check basis of the delivered
	// head. Empty means: no confirmed basis — the summary must not claim
	// tests passed.
	Tests string `json:"tests,omitempty"`
	// HowTo is the bounded way to experience this item's result.
	HowTo string `json:"how_to,omitempty"`
	// Config is the bounded content the user must configure before the
	// result works.
	Config string `json:"config,omitempty"`
}

// renderClip bounds every free-text evidence line the renderer echoes; the
// renderer never widens what the Server already redacted, it only keeps
// each line bounded.
const renderClip = 280

// RenderDeliverySummary renders the one per-start delivery summary as
// short user-facing text: what was done (withdrawn items explicitly not
// counted, incomplete items never pass as done), how to experience it,
// the test scope, the unverified items (including the always-unknown
// deployment state — a merged PR is never reported as live), the required
// configuration, and the checkable anchors (issue and PR URLs with the
// delivered Head/Base). The caller passes the evidence it actually
// confirmed; unmatched or absent entries render as gaps. The output is
// deterministic: the same facts render byte-for-byte identically.
func RenderDeliverySummary(s DeliverySummary, ev []DeliveryItemEvidence) string {
	byIssue := make(map[string]DeliveryItemEvidence, len(ev))
	for _, e := range ev {
		if e.IssueID != "" {
			byIssue[e.IssueID] = e
		}
	}

	var b strings.Builder
	w := func(s string) { b.WriteString(s + "\n") }

	w("# 交付总结（第 " + s.Round + " 轮 · 修订 " + strconv.FormatInt(int64(s.Revision), 10) + "）")

	done := false
	var doneLines, openLines, howLines, testLines, confLines, anchorLines []string
	missingTests := false
	for _, it := range s.Items {
		name := it.Title
		if name == "" {
			name = it.LocalID
		}
		e := byIssue[it.IssueID]
		ref := name
		if it.IssueID != "" {
			ref += "（工单 " + it.IssueID + "）"
		}
		if it.Reused {
			ref += "（复用）"
		}
		switch {
		case it.Withdrawn:
			openLines = append(openLines, "- "+ref+"：已撤回，不计入本次交付")
		case !it.Terminal:
			openLines = append(openLines, "- "+ref+"：尚未确认完成（"+deskStateText(it.State)+"）")
		default:
			done = true
			line := "- " + ref + "：已完成"
			doneLines = append(doneLines, line)
			if e.HowTo != "" {
				howLines = append(howLines, "- "+ref+"："+clipRender(e.HowTo))
			}
			if e.Tests != "" {
				testLines = append(testLines, "- "+ref+"："+clipRender(e.Tests))
			} else if !it.Withdrawn {
				missingTests = true
			}
			if e.Config != "" {
				confLines = append(confLines, "- "+ref+"："+clipRender(e.Config))
			}
			if e.IssueURL != "" || e.PRURL != "" {
				anchorLines = append(anchorLines, renderAnchors(ref, e))
			}
		}
	}

	if done {
		w("已做：")
		for _, l := range doneLines {
			w(l)
		}
	} else {
		w("已做：本次开工没有已确认完成的交付项。")
	}
	if len(howLines) > 0 {
		w("")
		w("使用方式：")
		for _, l := range howLines {
			w(l)
		}
	}
	if len(testLines) > 0 {
		w("")
		w("测试范围：")
		for _, l := range testLines {
			w(l)
		}
	} else if done {
		w("")
		w("测试范围：没有已确认的测试或检查依据；配置了检查不等于实际执行或通过。")
	}
	if missingTests && len(testLines) > 0 {
		w("- 部分交付项没有已确认的测试依据，见上列各项。")
	}

	if len(openLines) > 0 || !s.Settled {
		w("")
		w("未完成 / 未计入：")
		for _, l := range openLines {
			w(l)
		}
		if !s.Settled {
			w("- 本次开工还有项目未到确认终点，这不是整次交付的结束。")
		}
	}
	for _, g := range s.Gaps {
		w("- " + clipRender(g))
	}

	w("")
	if s.settledAllMerged(byIssue) {
		w("部署：PR 已合并，线上部署状态未知（合并不代表已上线）。")
	} else {
		w("部署：PR 未合并或合并状态未确认，改动尚未确认进入目标分支。")
	}

	if len(confLines) > 0 {
		w("")
		w("需配置：")
		for _, l := range confLines {
			w(l)
		}
	}
	if len(anchorLines) > 0 {
		w("")
		w("依据：")
		for _, l := range anchorLines {
			w(l)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// settledAllMerged reports whether every delivered (non-withdrawn,
// terminal) item's confirmed evidence says its PR merged. Without per-item
// evidence it answers false, so the renderer states the conservative,
// checkable wording instead of assuming a merge.
func (s DeliverySummary) settledAllMerged(byIssue map[string]DeliveryItemEvidence) bool {
	seen := false
	for _, it := range s.Items {
		if it.Withdrawn || !it.Terminal || it.IssueID == "" {
			continue
		}
		e, ok := byIssue[it.IssueID]
		if !ok || !e.Merged {
			return false
		}
		seen = true
	}
	return seen
}

// renderAnchors renders one item's checkable references on one bounded
// line: the issue record and the delivered PR with its exact Head/Base —
// the version anchor a later follow-up checks the current PR and evidence
// against (a moved current PR never rewrites the delivered round).
func renderAnchors(ref string, e DeliveryItemEvidence) string {
	parts := []string{"- " + ref}
	if e.IssueURL != "" {
		parts = append(parts, "工单记录 "+e.IssueURL)
	}
	if e.PRURL != "" {
		pr := "PR " + e.PRURL
		if e.PRHead != "" {
			pr += "（head " + clipRender(e.PRHead) + " / base " + clipRender(e.PRBase) + "）"
		}
		parts = append(parts, pr)
	}
	return strings.Join(parts, " · ")
}

// deskStateText repeats the shared Desk vocabulary wording; it invents no
// new state name and leaves unknown states as their raw value.
func deskStateText(st DeskItemState) string {
	switch st {
	case DeskItemPending:
		return "已授权待开工"
	case DeskItemCreated:
		return "工单已创建"
	case DeskItemReused:
		return "复用既有工单"
	case DeskItemReleased:
		return "已放行执行"
	case DeskItemPartiallyReleased:
		return "部分放行"
	case DeskItemBlocked:
		return "受阻塞"
	case DeskItemUnknown:
		return "状态未知"
	}
	return string(st)
}

// clipRender bounds one echoed evidence line without changing its content.
func clipRender(s string) string {
	r := []rune(s)
	if len(r) <= renderClip {
		return s
	}
	return string(r[:renderClip]) + "…"
}
