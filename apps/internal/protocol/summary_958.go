package protocol

import (
	"context"
	"time"
)

// Shared delivery-summary contract declarations for issue #958 (wave 1:
// declarations and pure derivations only). No channel sends, no model
// calls, no wiring: the Feishu/Web delivery and the Intake narration
// belong to later waves. The types below give every consumer one durable
// per-start fact group and its versioned summary, built strictly on the
// existing vocabularies — StartGroup identities and Desk item states
// (#957), the confirmed progress tick (ProgressSummary stage/terminal)
// and the actual issue IDs — instead of new parallel status names.

// DeliverySummary is one start group's versioned, user-facing delivery
// fact snapshot (#958). It is a pure projection of Connector-owned
// durable facts (StartGroup receipt plus ProgFacts ticks): no model
// output, no raw diagnostics beyond the bounded Gap lines, no private
// conversation material. Server never calls a model over it; when
// natural-language explanation is needed, Intake reads this DTO through
// the Server evidence boundary and narrates it itself.
type DeliverySummary struct {
	// GroupID is the durable StartGroup identity this summary belongs to.
	// One start = one summary, never a conversation-wide aggregate: two
	// interleaved starts settle and summarize independently.
	GroupID string `json:"group_id"`
	// Round and Revision repeat the group's authorization identity so a
	// later follow-up can trace a summary back to the exact authorization.
	Round    string             `json:"round"`
	Revision DeskRevision       `json:"revision"`
	Items    []DeliveryItemFact `json:"items"`
	// Settled reports that every non-withdrawn item of the group has
	// reached a confirmed terminal delivery fact — the trigger condition
	// for the one per-start summary. It is derived, never assumed: a
	// group whose RoundDone only marks the submission end (items still
	// running) stays unsettled, and a partially handled scope never
	// reports the whole start finished.
	Settled bool `json:"settled"`
	// At is the group's durable UpdatedAt — the facts version anchor.
	At time.Time `json:"at"`
	// Gaps are bounded, redacted one-line diagnostics for facts the
	// summary could not confirm (lost notice, unavailable service,
	// missing evidence). Confirmed results are always kept in Items;
	// a gap never silently upgrades or downgrades them.
	Gaps []string `json:"gaps,omitempty"`
}

// DeliveryItemFact is one item's delivery fact inside a summary. State is
// the shared Desk vocabulary (#957); Stage is the item's last confirmed
// authoritative 工单 status word (desk status vocabulary, empty before the
// first confirmed read) and Terminal reports that this status is a real
// end (closed — merged or no-changes — or cancelled). Withdrawn items are kept explicitly so a withdrawn item is
// never counted as delivered; the issue ID anchors every checkable
// reference (issue record, per-issue progress card, later follow-up).
type DeliveryItemFact struct {
	LocalID   string        `json:"local_id"`
	Title     string        `json:"title,omitempty"`
	IssueID   string        `json:"issue_id,omitempty"`
	Reused    bool          `json:"reused,omitempty"`
	State     DeskItemState `json:"state"`
	Withdrawn bool          `json:"withdrawn,omitempty"`
	Stage     string        `json:"stage,omitempty"`
	// Undisclosed is a channel-side rendering fact, never a persisted
	// settlement fact: the delivering channel sets it for one item of a
	// SHARED destination whose issue identity was never confirmed
	// disclosed to that destination (#958/#999). The renderer then emits
	// a non-identifying aggregate line for the item — its title, local
	// id and issue binding must be empty when this flag is set, and no
	// evidence is cited for it.
	Undisclosed bool `json:"undisclosed,omitempty"`
	Terminal    bool `json:"terminal,omitempty"`
	// Status, Merged and NoChanges repeat the item's final delivery result
	// facts from the shared item record: the closing status ("closed",
	// "cancelled", ...), whether the delivered PR actually merged into the
	// target branch, and whether the team reported no changes were needed.
	// Terminal alone never means "done": a cancelled or a closed-without-
	// change item is terminal but is not a delivered result, and the
	// renderer reads these fields — not Terminal — for the per-item truth.
	Status    string `json:"status,omitempty"`
	Merged    bool   `json:"merged,omitempty"`
	NoChanges bool   `json:"no_changes,omitempty"`
}

// Version is the summary's facts version: the stable group identity plus
// the group's last confirmed change. Two summaries of the same group with
// the same version are the same facts — channel consumers use it to gate
// re-delivery exactly like the per-group card version digest (#957), so a
// recovery after a lost notice never floods the original conversation.
func (s DeliverySummary) Version() string {
	return s.GroupID + "/" + s.At.UTC().Format("060102150405")
}

// Equal is the deterministic content equivalence for summaries; an absent
// and an empty Items/Gaps slice are the same content.
func (s DeliverySummary) Equal(o DeliverySummary) bool {
	if s.GroupID != o.GroupID || s.Round != o.Round || s.Revision != o.Revision ||
		s.Settled != o.Settled || !s.At.Equal(o.At) ||
		len(s.Items) != len(o.Items) || len(s.Gaps) != len(o.Gaps) {
		return false
	}
	for i := range s.Items {
		if s.Items[i] != o.Items[i] {
			return false
		}
	}
	for i := range s.Gaps {
		if s.Gaps[i] != o.Gaps[i] {
			return false
		}
	}
	return true
}

// DeliveryEvidenceReader is the stable read boundary the settlement calls
// (#958). It adapts the production Server projection's unique batch
// signature — DeliveryItemEvidence(ctx, project, issueIDs)
// []DeliveryItemEvidence (apps/internal/server/intakeevidence_958.go) —
// one call per project with the exact issue identities the group owns.
// Entries are matched back to their items by IssueID: an absent entry,
// an unknown issue or a payload whose PR anchors do not match the
// expected head/base of the delivered candidate stays absent — the
// settle fact persists without a payload plus an explicit gap. The read
// is bounded by the settlement's read timeout and always called outside
// the engine state lock; the connector owns the durable persistence (the
// settle record carries the group/version/project binding, the payload
// is never widened here), and the reader never writes.
type DeliveryEvidenceReader interface {
	DeliveryItemEvidence(ctx context.Context, project string, issueIDs []string) []DeliveryItemEvidence
}
