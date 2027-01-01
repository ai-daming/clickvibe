package protocol

import (
	"errors"
	"time"
)

// ErrDeskNotEnabled is the shared sentinel the Server's desk shell reports
// while the capability is not enabled in the current wave. Adapters map it
// to "capability not enabled" (HTTP 503), never to a failed authorized
// write, so a caller can distinguish an unimplemented capability from an
// uncertain external outcome.
var ErrDeskNotEnabled = errors.New("desk capability not enabled in this wave")

// Shared wire types for issue #955: the Desk capability through which one
// trusted Connector submit can authorize one or more associated tickets
// and drive them to safely released state across interruptions, duplicate
// calls and scope adjustments.
//
// Wave 1 lands the contract surface only. Three phases are deliberately
// separate operations, never one combined call:
//
//   - Submit/authorize replaces the full authorized item set with an
//     explicit monotonic revision (CAS on the expected current revision).
//     The Server persists the complete authorization, prerequisites and
//     create/reuse decisions before any host write. A stale revision is
//     fenced: once a newer revision is accepted, older revisions cannot
//     write, and a removed prerequisite makes the new revision stop with
//     a reported conflict instead of letting stale revisions continue.
//   - Prepare/reconcile validates the current revision's item set (missing
//     prerequisites, invalid references, dependency cycles, reuse scope)
//     before writes and reconciles unknown write results from facts.
//   - Release removes the temporary-ignore label of one item only after
//     the Connector's durable associations match the current revision and
//     backend facts (exact issue IDs, labels, Depends-on lines) are
//     verified; the receipt records what was checked. Already created
//     tickets keep their real dependency of each other regardless of
//     later revisions.
//
// The capability is optional and trusted-caller only: the submit,
// prepare and release endpoints are enabled per Connector closure, and
// the intakeapi callback always carries the Connector's own closure scope
// (DeskScope). Project, conversation and identity asserted by an Intake
// message are never accepted through this surface, and no arbitrary
// direct write exists outside these three operations. Existing endpoints
// are untouched; behaviour stays unchanged until a channel enables it.

// DeskRevision is a monotonic per-series revision number. Revision 0 means
// "no accepted revision yet". Each accepted submit assigns the next
// revision; a submit whose CAS does not match the current revision is
// rejected without any state change, and once a revision is accepted every
// later operation names it and older revisions cannot write.
// DeskPrepare with revision 0 is the recovery entry (recover-current): the
// Server resolves its own authoritative current revision and answers under
// it, so a restart or superseded round never needs a locally remembered
// revision; the Server remains the single authority for what is current.
type DeskRevision int64

// DeskItemKind distinguishes a to-be-created ticket from an explicit
// reuse of an existing issue of the same project.
type DeskItemKind string

const (
	// DeskItemNew creates a new ticket carrying the temporary-ignore label
	// from creation (TemporaryIgnoreHost / TemporaryIgnoreProofHost).
	DeskItemNew DeskItemKind = "new"
	// DeskItemReuse adopts an existing issue of the same project. Reuse
	// never changes labels or execution state of the adopted issue.
	DeskItemReuse DeskItemKind = "reuse"
)

// DeskItemState is one item's phase in the current revision. States are
// preserved across phase results so callers can always distinguish what
// exists, what is released, what is blocked and what remains.
type DeskItemState string

const (
	// DeskItemPending: authorized and persisted, not attempted yet.
	DeskItemPending DeskItemState = "pending"
	// DeskItemCreated: created and read back with the temporary-ignore
	// label; the exact issue ID below is the backend's own ID.
	DeskItemCreated DeskItemState = "created"
	// DeskItemReused: bound to the existing same-project issue.
	DeskItemReused DeskItemState = "reused"
	// DeskItemReleased: ignore label removed after verified durable
	// associations; the ticket follows ordinary claim rules again.
	DeskItemReleased DeskItemState = "released"
	// DeskItemPartiallyReleased: some releases done, some remain; after a
	// restart only the remaining items continue and released items are
	// never rebuilt.
	DeskItemPartiallyReleased DeskItemState = "partially-released"
	// DeskItemBlocked: a prerequisite was removed, a reference is invalid
	// or a dependency cycle exists; the conflict is visible before any
	// write. If the blocked item itself was already created it keeps its
	// ignore label and stays ignored.
	DeskItemBlocked DeskItemState = "blocked"
	// DeskItemUnknown: a write result could not be determined; facts must
	// be checked before any retry. An unknown intent never re-writes.
	DeskItemUnknown DeskItemState = "unknown"
)

// DeskScope identifies one trusted Connector closure and the series it
// may act on. SeriesKey is a stable opaque key the Connector assigns to
// one logical conversation/series; the Server binds it immutably to one
// project on first use. The Closure credential is the Connector's own
// trusted scope — intakeapi callbacks pass it through and never accept an
// Intake-asserted project, conversation or identity in its place.
type DeskScope struct {
	// Project is the configured Server project the series is bound to.
	Project string `json:"project"`
	// SeriesKey is the stable opaque conversation/series key. Empty is
	// invalid; it never contains a claimable identity by itself.
	SeriesKey string `json:"series_key"`
	// Closure is the bounded opaque credential of the trusted Connector
	// closure this call belongs to. Empty is invalid.
	Closure string `json:"closure"`
}

// DeskItemIntent is one item of an authorized set. After a revision is
// accepted the attempted-write content (title, body, kind, reuse target)
// is immutable for that revision: retries replay exactly this content.
// Key is the stable item key within the series and is what DependsOn
// entries name; exact issue IDs appear only after a backend readback.
type DeskItemIntent struct {
	KeepIgnored bool `json:"keep_ignored,omitempty"`
	// Key is the stable item key within the series. Empty is invalid.
	Key string `json:"key"`
	// Kind selects create (DeskItemNew) or same-project reuse
	// (DeskItemReuse).
	Kind DeskItemKind `json:"kind"`
	// ReuseIssueID is the existing issue to adopt; set only when Kind is
	// DeskItemReuse and the issue belongs to the same project. The Server
	// verifies the project binding before accepting the revision.
	ReuseIssueID string `json:"reuse_issue_id,omitempty"`
	// Title and Body are the immutable attempted-write content of a new
	// item. Empty title is invalid for DeskItemNew.
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	// DependsOn names stable item keys of this revision that must reach
	// DeskItemCreated/DeskItemReused (with exact IDs) before this item's
	// Depends-on reference is written. Cycles and references to keys
	// outside the revision are rejected at prepare, before any write.
	// No dependency never serializes items: independent creates proceed
	// in parallel.
	DependsOn []string `json:"depends_on,omitempty"`
	// RequestID is the per-item request identity reused from the existing
	// create contract: it feeds the repository request marker so retries
	// replay the same write and duplicates are recognized.
	RequestID string `json:"request_id"`
}

// DeskSubmitRequest replaces the series' full authorized item set with
// Items under the new monotonic Revision. Items absent from a later
// revision are withdrawn: an already created withdrawn item keeps its
// ignore label, is reported as such, and is never auto-closed or deleted;
// a not-yet-created withdrawn item is never created. If the withdrawn
// item was a prerequisite of surviving items the dependency is preserved
// and the conflict is reported instead of silently dropping the edge.
type DeskSubmitRequest struct {
	Scope    DeskScope    `json:"scope"`
	Revision DeskRevision `json:"revision"`
	// CAS is the expected current revision (optimistic concurrency).
	// 0 accepts only a series with no accepted revision yet.
	CAS   DeskRevision     `json:"cas"`
	Items []DeskItemIntent `json:"items"`
}

// DeskConflict is one pre-write validation finding, visible before any
// host write happens.
type DeskConflict struct {
	// Key is the affected item key, or empty for series-level findings.
	Key string `json:"key,omitempty"`
	// Reason is one of the DeskConflictReason constants.
	Reason string `json:"reason"`
	// Detail is a bounded, redacted human explanation.
	Detail string `json:"detail,omitempty"`
}

// Conflict reasons reported in DeskConflict.Reason.
const (
	// DeskConflictStaleRevision: the request's CAS does not match the
	// current revision; nothing changed.
	DeskConflictStaleRevision = "stale-revision"
	// DeskConflictPrerequisiteRemoved: a Depends-on prerequisite of a
	// surviving item was withdrawn or never created; the dependency edge
	// is preserved and the dependent item stops.
	DeskConflictPrerequisiteRemoved = "prerequisite-removed"
	// DeskConflictInvalidReference: a DependsOn or reuse target does not
	// resolve (unknown key, cross-project issue, unknown issue).
	DeskConflictInvalidReference = "invalid-reference"
	// DeskConflictDependencyCycle: the revision's dependency graph has a
	// cycle; no item of the cycle writes.
	DeskConflictDependencyCycle = "dependency-cycle"
)

// DeskItemResult is one item's phase result. It preserves the item state,
// its exact issue ID (only after a backend readback) and any bounded
// warnings; missing facts stay explicit instead of inferred.
type DeskItemResult struct {
	KeptIgnored bool          `json:"kept_ignored,omitempty"`
	Key         string        `json:"key"`
	State       DeskItemState `json:"state"`
	IssueID     string        `json:"issue_id,omitempty"`
	Warnings    []string      `json:"warnings,omitempty"`
	// Withdrawn marks an item the current authorization no longer
	// contains. Even when such an entry carries an issue ID from an older
	// revision, it is never stored as a current release association: the
	// association layer keeps only entries of the exact current revision.
	Withdrawn bool `json:"withdrawn,omitempty"`
}

// DeskSubmitResult acknowledges one accepted revision. An accepted submit
// persists the authorization before any write, so the result only reports
// acceptance and each item's starting state; creation progress is observed
// through Prepare and Release.
type DeskSubmitResult struct {
	Revision DeskRevision     `json:"revision"`
	Items    []DeskItemResult `json:"items"`
	// Warnings are bounded, non-fatal findings that do not change the
	// acceptance: the result stays the confirmed host fact while naming
	// the affected phase (for example a Connector-side record save that
	// failed and is recovered through the Server's current revision).
	Warnings []string `json:"warnings,omitempty"`
}

// DeskPrepareResult reports validation and reconciliation of the named
// revision: pre-write conflicts, current per-item states (including
// unknown results resolved against backend facts) and bounded warnings.
type DeskPrepareResult struct {
	Revision  DeskRevision     `json:"revision"`
	Items     []DeskItemResult `json:"items"`
	Conflicts []DeskConflict   `json:"conflicts,omitempty"`
}

// DeskReleaseRequest asks for the temporary-ignore label removal of the
// named items of the given revision. Release of one item happens only
// after the Connector's durable associations for it match the current
// revision and the backend facts (exact issue ID, labels, Depends-on
// references) are verified from readback; otherwise the item stays
// ignored with a warning naming what is missing.
type DeskReleaseRequest struct {
	Scope    DeskScope    `json:"scope"`
	Revision DeskRevision `json:"revision"`
	// Keys lists the item keys to release. Independent items release
	// independently; one item's failure never releases or blocks another.
	Keys []string `json:"keys"`
	// Associations is the Connector's complete durable item-key→issue
	// mapping for this revision, recorded locally before the release was
	// requested. Release verifies each entry's exact issue ID against
	// backend facts before removing any label; a missing or mismatched
	// entry keeps its item ignored with a bounded warning.
	Associations map[string]string `json:"associations,omitempty"`
}

// DeskReceipt is one durable per-item create or release record, kept
// separately from authorization and escrowed results so recovery can
// distinguish "written and confirmed" from "attempted, outcome unknown".
// Proof is the bounded opaque credential (when the backend minted one)
// bound to the original write; it is never reconstructed from a readback.
type DeskReceipt struct {
	// Key is the item key; IssueID is the exact backend issue ID.
	Key     string `json:"key"`
	IssueID string `json:"issue_id"`
	// Op is "create" or "release".
	Op string `json:"op"`
	// Revision is the authorization revision the operation belongs to.
	Revision DeskRevision `json:"revision"`
	// At is the Server time of the confirmed receipt.
	At     time.Time `json:"at"`
	Proof  string    `json:"proof,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// Receipt operations recorded in DeskReceipt.Op.
const (
	DeskReceiptCreate  = "create"
	DeskReceiptRelease = "release"
)

// DeskError is a structured desk failure carrying pre-write conflicts
// across a transport boundary. Adapters render it as a business conflict
// (HTTP 409 with this JSON body), never as a generic transport failure,
// so the caller always sees which items are affected and why before any
// host write happened.
type DeskError struct {
	Revision  DeskRevision   `json:"revision"`
	Conflicts []DeskConflict `json:"conflicts"`
}

func (e *DeskError) Error() string {
	if len(e.Conflicts) == 0 {
		return "desk: structured conflict"
	}
	return "desk: " + e.Conflicts[0].Reason
}

// DeskReleaseResult reports per-item release outcomes and the receipts of
// the releases confirmed in this call, so the caller can persist the exact
// issue mapping.
type DeskReleaseResult struct {
	Revision DeskRevision     `json:"revision"`
	Items    []DeskItemResult `json:"items"`
	Receipts []DeskReceipt    `json:"receipts,omitempty"`
	// Warnings are bounded, non-fatal findings that do not change the
	// confirmed releases; a Connector-side record failure after a
	// successful release is reported here with the affected phase instead
	// of being hidden.
	Warnings []string `json:"warnings,omitempty"`
}
