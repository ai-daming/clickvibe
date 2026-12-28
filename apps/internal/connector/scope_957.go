package connector

import (
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Shared contract declarations for issue #957 (wave 1: declarations only).
// No behaviour is wired yet: Intake semantic judgment, Connector execution
// and Web/Feishu rendering belong to the next workers. The types below give
// them one durable, Connector-owned scope fact and one durable per-start
// group receipt, built on the existing Desk authoritative item states and
// issue IDs instead of new parallel status vocabularies.

// ActiveScope is the Connector-owned durable exact ProposalScope of a
// conversation (#957), bound to the current active DevRound token. Unlike
// the prior durable per-start receipts (DeskRev/DeskItems, Pending), it is
// the single source of the scope that cards, authorization and execution
// must all use while the round token is valid: an ordinary follow-up that
// does not change the scope keeps both the scope and the token, while a
// scope change, an explicit pause or a contradicting requirement updates or
// clears it together with the token. Nil means the conversation has no
// active multi-item scope (legacy single-item behaviour unchanged).
type ActiveScope struct {
	// Round is the DevRound token this scope is bound to. The scope is
	// executable only while it equals the conversation's current DevRound;
	// a mismatching token stays expired exactly as before.
	Round string `json:"round"`
	// Scope is the complete exact scope agreed for this round.
	Scope dialog.ProposalScope `json:"scope"`
	// Paused records an explicit user deferral: the scope stays recoverable
	// for the discussion, but its start entry is invalidated until the user
	// resumes it.
	Paused bool `json:"paused,omitempty"`
}

// StartGroup is one durable receipt of a single start of an ActiveScope
// (#957). Unlike the single-issue DevRound consumption, starting the same
// conversation again never overwrites a previous group: each start appends
// its own group so partial results, interruptions and withdrawals stay
// attributable and recoverable per group. Per-item authoritative facts
// reuse the Desk vocabulary (protocol.DeskItemState, exact issue IDs,
// protocol.DeskRevision) — no new status names.
type StartGroup struct {
	// ID is the stable opaque identity of this start group.
	ID string `json:"id"`
	// Round is the DevRound token that authorized this start.
	Round string `json:"round"`
	// Revision is the Desk authorization revision this group submitted.
	Revision protocol.DeskRevision `json:"revision"`
	// Items is the per-item outcome set. It is intentionally sparse under
	// interruption: an item never attempted yet is simply absent or still
	// DeskItemPending, and missing facts stay explicit instead of inferred.
	Items []ScopeItemOutcome `json:"items"`
	// Phase is the group's overall phase: one of the shared round states
	// (RoundRunning, RoundDone, RoundFailed). Running covers the partial
	// and interrupted middle states — the counts below are read from Items,
	// never assumed complete.
	Phase string `json:"phase"`
	// Reason is one bounded, redacted line naming why the group stopped
	// short (failed or interrupted only).
	Reason string `json:"reason,omitempty"`
	// UpdatedAt is the last confirmed change of this group's facts.
	UpdatedAt time.Time `json:"updated_at"`
}

// ScopeItemOutcome is one item's durable outcome inside a StartGroup.
// LocalID is the proposal-local identity of the ActiveScope; Key is the
// stable Desk item key of the submitted revision; IssueID is the actual
// backend issue ID after a confirmed readback (empty until then).
type ScopeItemOutcome struct {
	LocalID string                 `json:"local_id"`
	Key     string                 `json:"key,omitempty"`
	// Title is the durable item title captured from the exact authorizing
	// scope at group append. Groups never join the current ActiveScope by
	// local ID (IDs repeat across starts); adapters use this title, else
	// the issue title by the actual issue ID.
	Title string `json:"title,omitempty"`
	State   protocol.DeskItemState `json:"state"`
	// IssueID is the actual issue this item created or reused.
	IssueID string `json:"issue_id,omitempty"`
	// Reused marks an item that adopted an existing issue instead of
	// creating a new one.
	Reused bool `json:"reused,omitempty"`
	// DependsOn repeats the item's proposal-local dependencies so a group
	// receipt stays self-describing for recovery and display.
	DependsOn []string `json:"depends_on,omitempty"`
	// Withdrawn marks an item the current scope no longer contains: an
	// already created withdrawn item keeps its ignore label and is never
	// released; a not-yet-created one is never created.
	Withdrawn bool `json:"withdrawn,omitempty"`
}

// CountCreated reports how many items of the group reached a confirmed
// created or reused state with an actual issue ID.
func (g StartGroup) CountCreated() int {
	n := 0
	for _, it := range g.Items {
		if !it.Withdrawn && it.IssueID != "" && (it.State == protocol.DeskItemCreated || it.State == protocol.DeskItemReused || it.State == protocol.DeskItemReleased) {
			n++
		}
	}
	return n
}

// CountReleased reports how many non-withdrawn items had their
// temporary-ignore label removed.
func (g StartGroup) CountReleased() int {
	n := 0
	for _, it := range g.Items {
		if !it.Withdrawn && it.State == protocol.DeskItemReleased {
			n++
		}
	}
	return n
}

// HasConfirmedCreates reports whether the group holds at least one item
// whose creation or adoption is a confirmed fact (a real issue ID, not
// withdrawn). Adapters use it to never report「本次未创建」when partial
// success already happened (#957).
func (g StartGroup) HasConfirmedCreates() bool {
	for _, it := range g.Items {
		if !it.Withdrawn && it.IssueID != "" && (it.State == protocol.DeskItemCreated ||
			it.State == protocol.DeskItemReused || it.State == protocol.DeskItemReleased ||
			it.State == protocol.DeskItemPartiallyReleased) {
			return true
		}
	}
	return false
}
