package intake

// #958 delivery-version follow-up read layer.
//
// The persisted delivery facts of one issue are already served by the
// Server's read-only per-issue evidence projection (IntakeIssueEvidence:
// delivery record, review record, actual model observations, gaps) plus the
// delivered round's own PR version anchor (pr_head / pr_base / pr_merged).
// This file adds no new DTO, no new store and no model call: it renders
// what the existing per-issue read returns, plus — when the current record
// has moved past the named version — the version's own delivery-time facts
// from the round's connector-attested settled-group snapshots (#958,
// filtered to this round's authorized association set before rendering).
// When neither source describes the named version, the renderer says so
// explicitly and never presents the current record as the named version's
// evidence.

import (
	"context"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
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
func renderIssueVersion(it protocol.Item, ev *intakeapi.IssueEvidence, version string, snaps []dialog.SettledDelivery) string {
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
		} else if e, ok := snapshotForVersion(snaps, it.Issue.ID, named); ok {
			b.WriteString("> 请求版本 " + clipRunes(named, 200) + "：与当前交付记录锚点（" + clipRunes(anchorHead, 200) + "）不一致。当前记录属于另一版本；本次开工结算留档的该版本证据快照如下。\n")
			b.WriteString(renderSnapshotVersion(it.Issue.ID, named, e))
		} else {
			b.WriteString("> 请求版本 " + clipRunes(named, 200) + "：与当前交付记录锚点（" + clipRunes(anchorHead, 200) + "）不一致。当前记录属于另一版本；请求版本的测试/模型事实不在当前记录中，本次开工也没有留档该版本的证据快照，无法从这里确认，不得用当前记录冒充该版本。\n")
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
// When the current record has moved past the named version, the round's
// connector-attested settled-group snapshots (#958) may still hold that
// version's own delivery-time facts; they are rendered explicitly as the
// snapshot of the delivered round, never as the current record.
func (a *issueAccess) issueVersion(ctx context.Context, id, version string) (string, error) {
	it, ev, err := a.readItem(ctx, id)
	if err != nil {
		return "", err
	}
	return renderIssueVersion(it, ev, version, a.deliverySnapshots), nil
}

// renderSnapshotVersion renders one matched settled-group evidence entry
// as the delivered version's own facts. Called only when the current
// record's anchor does not match the named version (or has none), so the
// section never competes with the live record: it labels every line as
// the delivery-time snapshot and repeats that the current record belongs
// to another version.
func renderSnapshotVersion(id, version string, e protocol.DeliveryItemEvidence) string {
	var b strings.Builder
	b.WriteString("\n# 交付时证据快照（版本 " + clipRunes(version, 200) + "）\n\n")
	b.WriteString("> 以上是本次开工结算时确认并留档的交付版本事实，属于版本 " + clipRunes(version, 200) + "；当前工单记录已属于另一版本，以下快照不描述当前记录。\n")
	b.WriteString("- 工单 " + id + "：交付版本锚点 pr_head=" + clipRunes(e.PRHead, 200) + " pr_base=" + clipRunes(e.PRBase, 200) + "（merged=" + boolText(e.Merged) + "）\n")
	if e.Tests != "" {
		b.WriteString("- 测试依据：" + clipRunes(e.Tests, 200) + "\n")
	} else {
		b.WriteString("- 测试依据：快照未记录该版本的已确认测试依据\n")
	}
	if e.Models != "" {
		b.WriteString("- 模型：" + clipRunes(e.Models, 200) + "\n")
	} else {
		b.WriteString("- 模型：快照未记录该版本的已确认模型\n")
	}
	if e.Description != "" {
		b.WriteString("- 交付说明：" + clipRunes(e.Description, 200) + "\n")
	}
	if e.HowTo != "" {
		b.WriteString("- 使用方式：" + clipRunes(e.HowTo, 200) + "\n")
	}
	for _, u := range e.Unknowns {
		b.WriteString("- 未确认：" + clipRunes(u, 200) + "\n")
	}
	return b.String()
}

// snapshotForVersion finds, within the round's already-filtered snapshots,
// the evidence entry whose issue ID and PR head name the requested
// delivered version. Base-qualified names must match the base too.
func snapshotForVersion(snaps []dialog.SettledDelivery, id, version string) (protocol.DeliveryItemEvidence, bool) {
	for _, s := range snaps {
		for _, e := range s.Evidence {
			if e.IssueID != id || e.PRHead == "" || !sameVersion(version, e.PRHead) {
				continue
			}
			if _, base, hasBase := strings.Cut(version, "/"); hasBase && base != "" && e.PRBase != "" && e.PRBase != base {
				continue
			}
			return e, true
		}
	}
	return protocol.DeliveryItemEvidence{}, false
}

// followupSnapshotBounds bound one round's carried snapshot context: at
// most 8 settled groups and, inside them, only the round's own associated
// issues; the group's other items and their facts are dropped before
// rendering so a shared session never receives another member's items.
const (
	followupMaxSnapshotGroups = 8
)

// filterDeliverySnapshots narrows the connector-attested snapshots to the
// round's authorized association set. Intake re-filters even though the
// Connector already scoped the field: a forged or stale direct request
// must not widen what this round sees (same trust posture as SharedIssues).
// Each kept group keeps only the matched evidence entries and items; a
// group with no matched entry is dropped entirely.
func filterDeliverySnapshots(snaps []dialog.SettledDelivery, allowed []string) []dialog.SettledDelivery {
	if len(snaps) == 0 || len(allowed) == 0 {
		return nil
	}
	ok := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		if id != "" {
			ok[id] = true
		}
	}
	out := make([]dialog.SettledDelivery, 0, len(snaps))
	for _, s := range snaps {
		var ev []protocol.DeliveryItemEvidence
		var items []protocol.DeliveryItemFact
		for _, e := range s.Evidence {
			if ok[e.IssueID] {
				ev = append(ev, e)
			}
		}
		for _, it := range s.Summary.Items {
			if ok[it.IssueID] {
				items = append(items, it)
			}
		}
		if len(ev) == 0 && len(items) == 0 {
			continue
		}
		if len(out) == followupMaxSnapshotGroups {
			break
		}
		f := s
		f.Evidence, f.Summary.Items = ev, items
		out = append(out, f)
	}
	return out
}

// snapshotAnchorsContext renders the carried snapshots' available version
// anchors as one bounded prompt section so the model knows which delivered
// versions it can still read back through cv_issue_version even after the
// history window was trimmed. Only already-filtered snapshots enter.
func snapshotAnchorsContext(snaps []dialog.SettledDelivery) string {
	var b strings.Builder
	wrote := false
	for _, s := range snaps {
		for _, e := range s.Evidence {
			if e.IssueID == "" || e.PRHead == "" {
				continue
			}
			if !wrote {
				b.WriteString("\n\n# 已结算交付版本快照\n\n")
				b.WriteString("本次对话的开工结算留档了下列交付版本的证据快照（测试/模型事实属于该确切版本）。用户追问旧版本时，即使历史消息已被裁剪，也可用 cv_issue_version 传入工单 ID 与下列锚点回查：\n")
				wrote = true
			}
			b.WriteString("- 工单 " + e.IssueID + "：交付版本 pr_head=" + clipRunes(e.PRHead, 200) + " pr_base=" + clipRunes(e.PRBase, 200) + "（结算于 " + s.Summary.At.UTC().Format("2006-01-02 15:04") + "）\n")
		}
	}
	return b.String()
}
