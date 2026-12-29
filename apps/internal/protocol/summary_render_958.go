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
// the delivered PR live (Head/Base are the version anchor; the Tests and
// Models facts belong to that exact candidate, so a renderer cites them
// only together with the anchor they were confirmed against), what tests
// or checks actually ran, which model ran them, how the result can be
// experienced, and what must be configured before it works. Every text
// field is optional: an absent field renders as an explicit gap, never as
// an inference. There is no deployment field on purpose — the Server has
// no deployment records, so the renderer always states deployment as
// unknown and never lets a merged PR pass as deployed.
type DeliveryItemEvidence struct {
	// Binding block: which start group and fact version this entry
	// belongs to. The evidence reader fills Project and IssueID/IssueURL;
	// the settling side stamps GroupID/Version/Status/At from its own
	// settled group before persisting, so a consumer can match an entry
	// to the exact DeliverySummary.Version() it renders — never to the
	// issue ID alone (an issue can hold several rounds' evidence).
	GroupID string `json:"group_id,omitempty"`
	Version string `json:"version,omitempty"`
	Project string `json:"project,omitempty"`
	// Status is the item's confirmed Desk state word at settlement; At is
	// the settlement time. Both are set by the settling side.
	Status   string `json:"status,omitempty"`
	At       string `json:"at,omitempty"`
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
	// Description is the bounded delivery description the delivered round
	// itself recorded. Empty means the record provides none — the renderer
	// invents no wording and the item stays a bare done line.
	Description string `json:"description,omitempty"`
	// Models names the bounded model identity confirmed for this
	// candidate's runs. Empty means: not recorded — the summary must not
	// guess which model produced the result.
	Models string `json:"models,omitempty"`
	// HowTo is the bounded way to experience this item's result.
	HowTo string `json:"how_to,omitempty"`
	// Config is the bounded content the user must configure before the
	// result works.
	Config string `json:"config,omitempty"`
	// Unknowns lists bounded, explicit uncertainties the confirming side
	// recorded for this item (e.g. lost receipt, unverified claim). The
	// renderer echoes them verbatim and never resolves them by wording.
	Unknowns []string `json:"unknowns,omitempty"`
}

// renderClip bounds every free-text evidence line the renderer echoes; the
// renderer never widens what the Server already redacted, it only keeps
// each line bounded.
const renderClip = 280

// RenderDeliverySummary renders the one per-start delivery summary as
// short user-facing text: what was done (only a merged PR counts as a
// delivered item — cancelled, closed-without-change and unmerged items
// are terminal but never pass as done), how to experience it, the test
// and model scope, the unverified items (including the always-unknown
// deployment state — a merged PR is never reported as live), the required
// configuration, and the checkable anchors (issue and PR URLs with the
// delivered Head/Base). The body never repeats the group's Round
// authorization token. The caller passes the evidence it actually
// confirmed; unmatched or absent entries render as explicit unknowns.
// The output is deterministic: the same facts render byte-for-byte
// identically.
func RenderDeliverySummary(s DeliverySummary, ev []DeliveryItemEvidence) string {
	byIssue := make(map[string]DeliveryItemEvidence, len(ev))
	for _, e := range ev {
		if e.IssueID != "" {
			byIssue[e.IssueID] = e
		}
	}

	var b strings.Builder
	w := func(s string) { b.WriteString(s + "\n") }

	w("# 交付总结（修订 " + strconv.FormatInt(int64(s.Revision), 10) + "）")

	done := false
	var doneLines, openLines, howLines, testLines, confLines, modelLines, unknownLines, anchorLines []string
	// Undisclosed items (#999) never name themselves: they aggregate into
	// non-identifying count lines per delivery bucket, in the same order
	// as the identifying sections below.
	uDone, uWithdrawn, uCancelled, uOpen := 0, 0, 0, 0
	for _, it := range s.Items {
		if it.Undisclosed {
			switch {
			case it.Withdrawn:
				uWithdrawn++
			case it.Status == "cancelled":
				uCancelled++
			case it.Terminal && it.Merged:
				uDone++
				done = true
			default:
				uOpen++
			}
			continue
		}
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
		case it.Status == "cancelled":
			openLines = append(openLines, "- "+ref+"：已取消，不计入本次交付")
		case it.NoChanges:
			openLines = append(openLines, "- "+ref+"：已确认无需改动，工单已关闭，未产生代码变更")
		case it.Merged:
			done = true
			doneLines = append(doneLines, "- "+ref+"：已完成（PR 已合并）")
			if e.Description != "" {
				doneLines = append(doneLines, "- "+ref+"："+clipRender(e.Description))
			}
			if e.HowTo != "" {
				howLines = append(howLines, "- "+ref+"："+clipRender(e.HowTo))
			} else {
				howLines = append(howLines, "- "+ref+"：交付记录未提供使用说明")
			}
			switch {
			case e.Tests == "":
				testLines = append(testLines, "- "+ref+"：交付记录未提供测试依据")
			case e.PRHead == "":
				// Tests without the version anchor they were confirmed
				// against cannot be tied to this delivered candidate; they
				// stay an uncertainty, never a claim.
				unknownLines = append(unknownLines, "- "+ref+"：测试依据缺少交付版本锚点（head/base），无法确认对应本次交付")
			default:
				testLines = append(testLines, "- "+ref+"："+clipRender(e.Tests))
			}
			if e.Models != "" {
				modelLines = append(modelLines, "- "+ref+"："+clipRender(e.Models))
			}
			if e.Config != "" {
				confLines = append(confLines, "- "+ref+"："+clipRender(e.Config))
			} else {
				confLines = append(confLines, "- "+ref+"：交付记录未提供配置要求")
			}
			for _, u := range e.Unknowns {
				if u != "" {
					unknownLines = append(unknownLines, "- "+ref+"："+clipRender(u))
				}
			}
			if e.IssueURL != "" || e.PRURL != "" {
				anchorLines = append(anchorLines, renderAnchors(ref, e))
			}
		default:
			// Terminal but not a delivered result: closed without merge,
			// or another final state the DTO records. The raw status (or,
			// absent that, the last confirmed tick stage) is echoed as-is.
			final := it.Status
			if final == "" {
				final = it.Stage
			}
			openLines = append(openLines, "- "+ref+"：已到确认终点，但改动未确认合并（"+final+"）")
		}
	}
	if uDone > 0 {
		doneLines = append(doneLines, "- "+strconv.Itoa(uDone)+" 项未在本会话披露的工单：已确认交付，详情见其工单会话")
	}
	if uWithdrawn > 0 {
		openLines = append(openLines, "- "+strconv.Itoa(uWithdrawn)+" 项未在本会话披露的项：已撤回，不计入本次交付")
	}
	if uCancelled > 0 {
		openLines = append(openLines, "- "+strconv.Itoa(uCancelled)+" 项未在本会话披露的工单：已取消，不计入本次交付")
	}
	if uOpen > 0 {
		openLines = append(openLines, "- "+strconv.Itoa(uOpen)+" 项未在本会话披露的工单：未到确认终点，未计入本次交付")
	}
	if done {
		w("已做：")
		for _, l := range doneLines {
			w(l)
		}
	} else {
		w("已做：本次开工没有已确认完成的交付项。")
	}
	if len(openLines) > 0 || !s.Settled {
		w("")
		w("未计入 / 未完成：")
		for _, l := range openLines {
			w(l)
		}
	}
	if !s.Settled {
		w("- 本次开工还有项目未到确认终点，这不是整次交付的结束。")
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
	}
	if len(modelLines) > 0 || len(unknownLines) > 0 {
		w("")
		w("模型与不确定项：")
		for _, l := range modelLines {
			w(l)
		}
		for _, l := range unknownLines {
			w(l)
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
// merged) item's confirmed evidence says its PR merged. Without per-item
// evidence it answers false, so the renderer states the conservative,
// checkable wording instead of assuming a merge.
func (s DeliverySummary) settledAllMerged(byIssue map[string]DeliveryItemEvidence) bool {
	seen := false
	for _, it := range s.Items {
		if it.Withdrawn || !it.Merged || it.IssueID == "" {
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
// against (a moved current PR never rewrites the delivered round). The
// anchors are markdown links: both consumers render them as ordinary
// clickable links (the Feishu card body is a markdown element; the Web
// dialog renders the text through the same markdown renderer as every
// message).
func renderAnchors(ref string, e DeliveryItemEvidence) string {
	parts := []string{"- " + ref}
	if e.IssueURL != "" {
		parts = append(parts, "[工单记录]("+e.IssueURL+")")
	}
	if e.PRURL != "" {
		pr := "[PR](" + e.PRURL + ")"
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
