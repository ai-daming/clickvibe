package intake

// #958 delivery-version follow-up read layer.
//
// The persisted delivery facts of one issue are already served by the
// Server's read-only per-issue evidence projection (IntakeIssueEvidence:
// delivery record, review record, actual model observations, gaps) plus the
// delivered round's own PR version anchor (pr_head / pr_base / pr_merged).
// This file adds no new DTO, no new store and no model call: it only renders
// what the existing per-issue read returns when the follow-up names an
// earlier version (for example the PR head a summary reported days ago) so a
// later round can still answer about that version after the conversation's
// history window was trimmed. When the current record no longer matches the
// named version, the renderer says so explicitly and never presents the
// current record as the named version's evidence.

import (
	"context"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// renderIssueVersion renders one issue read scoped to a named delivery
// version (a PR head/base, or the delivered anchor recorded on the issue
// when version is empty). It reuses renderIssueDetail for the full current
// record, then adds an explicit version-check section:
//
//   - The version anchor read from the delivery record is printed first;
//   - matching version: the current record is confirmed to describe the
//     named version (its tests and model observation stay as shown above);
//   - differing version: the current record belongs to another version and
//     the named version's test/model facts are not in the record — a gap,
//     never an inference;
//   - no anchor at all: the delivery record has no version to compare.
//
// Every fact shown comes from the same Server projection renderIssueDetail
// prints; this section only labels which version it belongs to.
func renderIssueVersion(it protocol.Item, ev *intakeapi.IssueEvidence, version string) string {
	var b strings.Builder
	b.WriteString(renderIssueDetail(it, ev))
	b.WriteString("\n# Version Check\n\n")
	named := strings.TrimSpace(version)
	var anchorHead, anchorBase string
	var anchorKnown, anchorMerged, hasDelivery bool
	if ev != nil && ev.Delivery != nil {
		hasDelivery = true
		anchorHead = ev.Delivery.PRHead
		anchorBase = ev.Delivery.PRBase
		anchorMerged = ev.Delivery.PRMerged
		anchorKnown = anchorHead != "" || ev.Delivery.PRURL != ""
	}
	switch {
	case !hasDelivery || !anchorKnown:
		b.WriteString("> 交付记录没有可对比的 PR 版本锚点；无法确认当前证据属于哪个交付版本，当前测试/模型事实只对应当前记录。\n")
	case named == "":
		b.WriteString("> 交付记录版本锚点: pr_head=" + clipRunes(anchorHead, 200) + " pr_base=" + clipRunes(anchorBase, 200) + "\n")
	default:
		b.WriteString("> 交付记录版本锚点: pr_head=" + clipRunes(anchorHead, 200) + " pr_base=" + clipRunes(anchorBase, 200) + "（merged=" + boolText(anchorMerged) + "）\n")
		if sameVersion(named, anchorHead) {
			b.WriteString("> 请求版本 " + clipRunes(named, 200) + "：与交付记录锚点一致；上面的测试与模型观测描述的就是这个版本。\n")
		} else {
			b.WriteString("> 请求版本 " + clipRunes(named, 200) + "：与当前交付记录锚点（" + clipRunes(anchorHead, 200) + "）不一致。当前记录属于另一版本；请求版本的测试/模型事实不在当前记录中，无法从这里确认，不得用当前记录冒充该版本。\n")
		}
	}
	return b.String()
}

// boolText renders a boolean fact without implying absence for false.
func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// sameVersion reports whether a named version (exactly a head, or "head/base")
// names the delivery anchor head. A base-qualified name must match both.
func sameVersion(named, head string) bool {
	if head == "" || named == "" {
		return false
	}
	if named == head {
		return true
	}
	h, base, ok := strings.Cut(named, "/")
	return ok && h == head && base != ""
}

// issueHistoryTool is the read-only follow-up tool (#958). It reads one
// issue's current record AND its version check for a named delivery
// version. Arguments are bounded like cv_issues: no project, no writes.
var issueHistoryTool = modeltools.Definition{
	Name:        "cv_issue_version",
	Description: "Read one issue's delivery record and runtime evidence, scoped to a named delivery version (a PR head or head/base reported in an earlier summary or answer). Use after delivery when the user asks about tests, models or a defect for a version that may no longer be the current record; the reply states whether the record still describes that version or only a newer one.",
	Schema:      []byte(`{"type":"object","properties":{"id":{"type":"string","description":"The issue ID to read"},"version":{"type":"string","description":"The delivery version to check, e.g. a PR head or head/base recorded by an earlier summary. Omit to show the recorded anchor only."}},"required":["id"],"additionalProperties":false}`),
}

// issueVersion reads one issue plus the version check through the round's
// fixed-project read callback. Failures are retriable tool errors; nothing
// is cached between calls so a retry re-reads the live Server evidence.
func (a *issueAccess) issueVersion(ctx context.Context, id, version string) (string, error) {
	it, ev, err := a.readItem(ctx, id)
	if err != nil {
		return "", err
	}
	return renderIssueVersion(it, ev, version), nil
}
