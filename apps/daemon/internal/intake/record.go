package intake

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Decision kinds distinguish what a recorded entry proves. Authorization,
// decision, suggestion, channel receipt and external action cannot replace
// one another when tracing a requirement.
const (
	decisionAuthorization = "authorization"
	decisionDecision      = "decision"
	decisionSuggestion    = "suggestion"
	decisionReceipt       = "receipt"
	decisionExternal      = "external_action"
)

// DecisionRecord is one append-only evidence entry in the requirement
// record. Subject and Version are independent per aspect, so adopting the
// first layout with the second name is two entries, never a whole-version
// pass. Basis names the message carrying the evidence; RevokedBy names the
// revoking entry.
type DecisionRecord struct {
	SourceID           string `json:"source_id,omitempty"`
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
	Branch             string `json:"branch,omitempty"`
	DeliveryID         string `json:"delivery_id,omitempty"`
	ID                 string `json:"id"`
	Kind               string `json:"kind"`
	Subject            string `json:"subject,omitempty"`
	Version            int64  `json:"version,omitempty"`
	Basis              string `json:"basis"`
	Actor              string `json:"actor"`
	At                 int64  `json:"at,omitempty"`
	RevokedBy          string `json:"revoked_by,omitempty"`
	// Revokes names the earlier entry this revocation record retires.
	Revokes string `json:"revokes,omitempty"`
}

type DecisionInput struct {
	Subject  string `json:"subject,omitempty"`
	Version  int64  `json:"version,omitempty"`
	SourceID string `json:"source_id,omitempty"`
	Revokes  string `json:"revokes,omitempty"`
}

// applyEvidence records part-level decisions or revocations carried by a
// discussion message. Entries only accumulate evidence: they never satisfy
// authorization and never advance the scope revision.
func (r *record) applyEvidence(in Input) error {
	if in.Kind != "message" || len(in.Decisions) > 32 {
		return ErrInvalid
	}
	if len(in.Decisions) > 0 && in.Actor != r.Origin.Requester {
		return store.ErrConflict
	}
	sources := make(map[string]Message, len(r.Messages))
	for _, message := range r.Messages {
		sources[message.ID] = message
	}
	if in.ReplacesMessageID != "" {
		previous, exists := sources[in.ReplacesMessageID]
		if !exists || previous.Actor != in.Actor || previous.Role != intakeagent.RoleUser {
			return store.ErrConflict
		}
	}
	for _, choice := range in.Decisions {
		if choice.Revokes != "" {
			if choice.Subject != "" || choice.Version != 0 || choice.SourceID != "" {
				return ErrInvalid
			}
			found := false
			for _, entry := range r.Decisions {
				if entry.ID == choice.Revokes && entry.Kind == decisionDecision && entry.Revokes == "" && entry.Basis != in.ID {
					found = r.revokeDecision(entry.ID, in.ID, in.Actor)
					break
				}
			}
			if !found {
				return store.ErrConflict
			}
			continue
		}
		if strings.TrimSpace(choice.Subject) == "" || len(choice.Subject) > maxIDLen || choice.Subject == "scope" || choice.Version <= 0 {
			return ErrInvalid
		}
		if _, exists := sources[choice.SourceID]; !exists {
			return store.ErrConflict
		}
		r.appendDecision(DecisionRecord{Kind: decisionDecision, Subject: choice.Subject, Version: choice.Version, SourceID: choice.SourceID, Basis: in.ID, Actor: in.Actor, Branch: r.Branch})
	}
	return nil
}

// MaterialEntry references one attachment fragment by message, position and
// the spec input version that carried it. It never holds material bytes.
type MaterialEntry struct {
	MessageID  string `json:"message_id"`
	Fragment   int    `json:"fragment"`
	Version    int64  `json:"version"`
	Verified   bool   `json:"verified,omitempty"`
	VerifiedAt int64  `json:"verified_at,omitempty"`
}

// proposalSnapshot is the private durable copy of the last usable offer or
// approval, taken when a follow-up message parks it for re-analysis.
type proposalSnapshot struct {
	Requester          string `json:"requester,omitempty"`
	BindingConflict    bool   `json:"binding_conflict,omitempty"`
	Status             string `json:"status,omitempty"`
	Pending            string `json:"pending,omitempty"`
	DeliveryID         string `json:"delivery_id,omitempty"`
	DeliveredAt        int64  `json:"delivered_at,omitempty"`
	OfferAt            int64  `json:"offer_at,omitempty"`
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
	ApprovedID         string `json:"approved_id,omitempty"`
	ApprovedRevision   int64  `json:"approved_revision,omitempty"`
	DuplicateNumber    int    `json:"duplicate_number,omitempty"`
	DuplicateChoice    string `json:"duplicate_choice,omitempty"`
	Revision           int64  `json:"revision,omitempty"`
	ScopeRevision      int64  `json:"scope_revision,omitempty"`
	SpecRevision       int64  `json:"spec_revision,omitempty"`
	Branch             string `json:"branch,omitempty"`
	ExplicitBranch     bool   `json:"explicit_branch,omitempty"`
	// Private copy of an authorized, still-bound create journal so a parked
	// approval can resume the exact same create operation and marker.
	CreateMarker           string `json:"create_marker,omitempty"`
	CreateTitle            string `json:"create_title,omitempty"`
	CreateBody             string `json:"create_body,omitempty"`
	CreateRepo             string `json:"create_repo,omitempty"`
	CreateBranch           string `json:"create_branch,omitempty"`
	CreateDispatchedAt     int64  `json:"create_dispatched_at,omitempty"`
	CreateApprovedID       string `json:"create_approved_id,omitempty"`
	CreateApprovedRevision int64  `json:"create_approved_revision,omitempty"`
	CreateAttempts         int    `json:"create_attempts,omitempty"`
	CreateUnsent           bool   `json:"create_unsent,omitempty"`
	LookedUp               bool   `json:"create_looked_up,omitempty"`
}

func (s proposalSnapshot) empty() bool {
	return s.Status == ""
}

func (s proposalSnapshot) hasCreateJournal() bool {
	return trustworthyIntakeMarker(s.CreateMarker) && s.CreateTitle != "" &&
		s.CreateBody != "" && s.CreateRepo != "" && s.CreateBranch != ""
}

// SpecInputCurrent reports whether the expected spec input version is still
// the known valid one and nothing waits ahead of it: no unverified material
// and no unanalyzed input. Versions absent from the record never count as
// current, so legacy sessions stay blocked from stale results.
func (s Session) SpecInputCurrent(expected int64) bool {
	return expected > 0 && expected == s.SpecRevision && s.PendingMaterials == 0 && s.UnanalyzedInputs == 0
}

// captureProposal parks the current usable offer or approval before a
// follow-up clears the live state. Consecutive follow-ups keep the original
// snapshot; a genuinely new offer or approval replaces it.
func (r *record) captureProposal() {
	var snap proposalSnapshot
	switch r.Status {
	case statusAwaitingConfirmation, statusAwaitingDuplicate:
		snap = proposalSnapshot{
			Requester: r.Origin.Requester, BindingConflict: r.BindingConflict,
			Status: r.Status, Pending: r.Pending, DeliveryID: r.DeliveryID, DeliveredAt: r.DeliveredAt,
			OfferAt: r.OfferAt, DeliveredMessageID: r.DeliveredMessageID, DuplicateNumber: r.DuplicateNumber,
			DuplicateChoice: r.DuplicateChoice, Revision: r.Revision, ScopeRevision: r.ScopeRevision,
			SpecRevision: r.SpecRevision, Branch: r.Branch, ExplicitBranch: r.ExplicitBranch,
		}
	case statusProcessing, statusRetrying, statusPaused:
		if r.validApproval() {
			snap = proposalSnapshot{
				Requester: r.Origin.Requester, BindingConflict: r.BindingConflict,
				Status: r.Status, Pending: r.Pending, ApprovedID: r.ApprovedID,
				DuplicateNumber: r.DuplicateNumber, DuplicateChoice: r.DuplicateChoice,
				ApprovedRevision: r.ApprovedRevision, Revision: r.Revision, ScopeRevision: r.ScopeRevision,
				SpecRevision: r.SpecRevision, Branch: r.Branch, ExplicitBranch: r.ExplicitBranch,
			}
			if hasCreateJournal(*r) && createJournalMatchesApproval(*r) {
				snap.CreateMarker = r.CreateMarker
				snap.CreateTitle = r.CreateTitle
				snap.CreateBody = r.CreateBody
				snap.CreateRepo = r.CreateRepo
				snap.CreateBranch = r.CreateBranch
				snap.CreateDispatchedAt = r.CreateDispatchedAt
				snap.CreateApprovedID = r.CreateApprovedID
				snap.CreateApprovedRevision = r.CreateApprovedRevision
				snap.CreateAttempts = r.CreateAttempts
				snap.CreateUnsent = r.CreateUnsent
				snap.LookedUp = r.LookedUp
			}
		} else if r.Status == statusPaused && r.Pending == pendingDiscussion && r.ApprovedID == "" {
			// A paused clarification is not an authorization, but it still
			// needs to survive a follow-up round without overwriting an
			// earlier parked offer or approval.
			if !r.Proposal.empty() {
				return
			}
			snap = proposalSnapshot{
				Requester: r.Origin.Requester, BindingConflict: r.BindingConflict,
				Status: r.Status, Pending: r.Pending,
				DuplicateNumber: r.DuplicateNumber, DuplicateChoice: r.DuplicateChoice,
				Revision: r.Revision, ScopeRevision: r.ScopeRevision,
				SpecRevision: r.SpecRevision, Branch: r.Branch, ExplicitBranch: r.ExplicitBranch,
			}
		}
	}
	if snap.empty() || (!r.Proposal.empty() && !r.proposalAdvanced(snap)) {
		return
	}
	r.Proposal = snap
}

func (r *record) proposalAdvanced(snap proposalSnapshot) bool {
	return snap.DeliveryID != r.Proposal.DeliveryID || snap.OfferAt != r.Proposal.OfferAt ||
		snap.ApprovedID != r.Proposal.ApprovedID || snap.DuplicateNumber != r.Proposal.DuplicateNumber
}

// resolveDiscussionScope settles a finished discussion round against the
// parked proposal snapshot. It marks every parked input analyzed, then,
// only when the analysis explicitly kept the scope unchanged, revalidates
// and restores the snapshot: target branch, recorded state, original
// proposer authorization and versions. Any mismatch discards the snapshot
// and reports false, leaving the fresh offer flow in charge.
func resolveDiscussionScope(r *record, row *store.IntakeRow, unchanged bool) bool {
	r.UnanalyzedInputs = 0
	snap := r.Proposal
	r.Proposal = proposalSnapshot{}
	if !unchanged || snap.empty() || r.Writing || r.Status != statusCollecting || r.Pending != "" ||
		r.DeliveryID != "" || r.OfferAt != 0 || r.ApprovedID != "" || r.ApprovedRevision != 0 ||
		!r.restoreAllowed(snap) {
		if !snap.empty() {
			clearCreateJournal(r)
		}
		return false
	}
	r.restoreProposal(snap, row)
	return true
}

func (r *record) restoreAllowed(snap proposalSnapshot) bool {
	if r.Origin == nil || snap.Requester != r.Origin.Requester || snap.Branch != r.Branch ||
		snap.ExplicitBranch != r.ExplicitBranch || snap.ScopeRevision != r.ScopeRevision || pendingMaterials(*r) > 0 {
		return false
	}
	if snap.ApprovedID == "" {
		if snap.Status == statusPaused && snap.Pending == pendingDiscussion && snap.ApprovedRevision == 0 {
			return !snap.hasCreateJournal()
		}
		return (snap.Status == statusAwaitingConfirmation || snap.Status == statusAwaitingDuplicate) && snap.ApprovedRevision == 0 && snap.DeliveryID != "" && snap.OfferAt > 0
	}
	if (snap.Status != statusProcessing && snap.Status != statusRetrying && snap.Status != statusPaused) || (snap.Pending != pendingSummary && snap.Pending != pendingReuse) {
		return false
	}
	if snap.hasCreateJournal() && (snap.CreateApprovedID != snap.ApprovedID || snap.CreateApprovedRevision != snap.ApprovedRevision) {
		return false
	}
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if m := r.Messages[i]; m.ID == snap.ApprovedID {
			return m.Role == intakeagent.RoleUser && m.Actor == r.Origin.Requester && snap.ApprovedRevision == snap.Revision
		}
	}
	return false
}

func (r *record) restoreProposal(snap proposalSnapshot, row *store.IntakeRow) {
	r.BindingConflict = snap.BindingConflict
	r.DuplicateNumber, r.DuplicateChoice = snap.DuplicateNumber, snap.DuplicateChoice
	switch snap.Status {
	case statusAwaitingConfirmation, statusAwaitingDuplicate:
		clearCreateJournal(r)
		row.NextAt = 0
		r.Status, r.Pending, r.Error, r.Attempts = snap.Status, snap.Pending, "", 0
		r.DeliveryID, r.DeliveredAt, r.OfferAt, r.DeliveredMessageID = snap.DeliveryID, snap.DeliveredAt, snap.OfferAt, snap.DeliveredMessageID
		// A parked offer is not an authorization: restoring it must leave
		// no dispatchable approval behind and must not queue work.
		r.ApprovedID, r.ApprovedRevision = "", 0
	default:
		clearCreateJournal(r)
		if snap.Status == statusPaused && snap.ApprovedID == "" {
			// Restore a parked clarification without manufacturing approval.
			r.ApprovedID, r.ApprovedRevision = "", 0
			r.Status, r.Pending, r.Error, r.Attempts, row.NextAt = statusPaused, pendingDiscussion, "", 0, 0
			return
		}
		r.ApprovedID, r.ApprovedRevision = snap.ApprovedID, r.Revision
		if snap.hasCreateJournal() {
			r.CreateMarker = snap.CreateMarker
			r.CreateTitle = snap.CreateTitle
			r.CreateBody = snap.CreateBody
			r.CreateRepo = snap.CreateRepo
			r.CreateBranch = snap.CreateBranch
			r.CreateDispatchedAt = snap.CreateDispatchedAt
			r.CreateApprovedID = snap.ApprovedID
			r.CreateApprovedRevision = r.Revision
			r.CreateAttempts = snap.CreateAttempts
			r.CreateUnsent = snap.CreateUnsent
			r.LookedUp = snap.LookedUp
		}
		if snap.Status == statusPaused {
			// A paused authorization stays parked until an explicit resume.
			r.Status, r.Pending, r.Error, r.Attempts, row.NextAt = statusPaused, snap.Pending, "", 0, 0
			return
		}
		r.Status, r.Pending, r.Error, r.Attempts, row.NextAt = statusProcessing, snap.Pending, "", 0, nowMilli()
	}
}

// markMaterialVersions records every attachment of an accounted input as an
// unverified material version the moment the message lands.
func (r *record) markMaterialVersions(in Input) {
	for i := range in.Attachments {
		r.Materials = append(r.Materials, MaterialEntry{MessageID: in.ID, Fragment: i, Version: r.SpecRevision})
	}
}

// verifyMaterials marks all material versions carried by one spec input
// version as checked and returns how many entries it settled.
func (r *record) verifyMaterials(version int64) int {
	verified := 0
	for i := range r.Materials {
		if m := &r.Materials[i]; m.Version == version && !m.Verified {
			m.Verified, m.VerifiedAt, verified = true, nowMilli(), verified+1
		}
	}
	return verified
}

func pendingMaterials(r record) int {
	pending := 0
	for _, m := range r.Materials {
		if !m.Verified {
			pending++
		}
	}
	return pending
}

func (r *record) notePreparedMaterials(tx *store.Tx, row store.IntakeRow, requests []intakeagent.Request) error {
	files := make(map[string][]Attachment)
	for _, message := range r.Messages {
		if message.Role == intakeagent.RoleUser {
			files[message.ID] = message.Attachments
		}
	}
	for _, request := range requests {
		for _, turn := range request.Turns {
			for _, read := range turn.MaterialReads {
				if read.Index < 0 || read.Index >= len(files[turn.MessageID]) {
					continue
				}
				file := files[turn.MessageID][read.Index]
				if !read.Unread {
					for index := range r.Materials {
						entry := &r.Materials[index]
						if !entry.Verified && entry.MessageID == turn.MessageID && entry.Fragment == read.Index {
							entry.Verified, entry.VerifiedAt = true, nowMilli()
						}
					}
				}
				if file.ID == "" {
					continue
				}
				meta, err := tx.MaterialMeta(file.ID)
				if err != nil {
					return err
				}
				if meta.IntakeID != row.ID || meta.Role != MaterialRoleOriginal {
					continue
				}
				state := MaterialReady
				if read.Unread || read.Partial {
					state = MaterialPartial
				}
				if err := tx.SaveMaterialState(file.ID, state, read.Locator); err != nil {
					return err
				}
				if read.Transcript != "" {
					digest := sha256.Sum256([]byte(read.Transcript))
					_, err := registerMaterial(tx, row, MaterialRegistration{Role: MaterialRoleDerived, Name: "transcript.txt", ParentID: file.ID, State: state, ContentType: "text/plain", Locator: read.Locator, OperationID: fmt.Sprintf("transcript:%s:%x", file.ID, digest), Data: []byte(read.Transcript)})
					if err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// recordDecision appends one evidence entry and returns its identifier.
func (r *record) recordDecision(kind, subject string, version int64, basis, actor string) string {
	return r.appendDecision(DecisionRecord{Kind: kind, Subject: subject, Version: version, Basis: basis, Actor: actor})
}

// authorizeScope records the scope authorization evidence bound to the
// current scope revision, branch decision and offered prompt.
func (r *record) authorizeScope(basis, actor string) {
	r.appendDecision(DecisionRecord{Kind: decisionAuthorization, Subject: "scope", Version: r.ScopeRevision,
		Basis: basis, Actor: actor, Branch: r.Branch, DeliveryID: r.DeliveryID})
}

func (r *record) appendDecision(d DecisionRecord) string {
	d.ID = fmt.Sprintf("decision:%d", len(r.Decisions)+1)
	d.At = nowMilli()
	r.Decisions = append(r.Decisions, d)
	return d.ID
}

// revokeDecision marks one decision revoked by a new evidence entry. Only
// the original proposer may revoke their own authorization or decision.
func (r *record) revokeDecision(target, basis, actor string) bool {
	for i := range r.Decisions {
		d := &r.Decisions[i]
		if d.ID != target || d.RevokedBy != "" || d.Actor != actor {
			continue
		}
		if d.Kind != decisionAuthorization && d.Kind != decisionDecision {
			return false
		}
		revokedBy := r.appendDecision(DecisionRecord{Kind: decisionDecision, Subject: d.Subject, Version: d.Version, Basis: basis, Actor: actor, Revokes: d.ID})
		// The append above may reallocate the backing array, so the target
		// is marked through its index, not the stale pointer.
		r.Decisions[i].RevokedBy = revokedBy
		return true
	}
	return false
}

func (r *record) activeAuthorization() (string, bool) {
	for i := len(r.Decisions) - 1; i >= 0; i-- {
		if d := r.Decisions[i]; d.Kind == decisionAuthorization && d.RevokedBy == "" {
			return d.ID, true
		}
	}
	return "", false
}

func (r *record) decisionEvidence(subject string, version int64) (DecisionRecord, bool) {
	for i := len(r.Decisions) - 1; i >= 0; i-- {
		if d := r.Decisions[i]; (d.Kind == decisionAuthorization || d.Kind == decisionDecision) &&
			d.Subject == subject && d.Version == version && d.RevokedBy == "" && d.Revokes == "" {
			return d, true
		}
	}
	return DecisionRecord{}, false
}

func copyDecisions(in []DecisionRecord) []DecisionRecord {
	if len(in) == 0 {
		return nil
	}
	out := make([]DecisionRecord, len(in))
	copy(out, in)
	return out
}

func copyMaterials(in []MaterialEntry) []MaterialEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]MaterialEntry, len(in))
	copy(out, in)
	return out
}

// assignSequences rebuilds transcript order from accounting order, so
// legacy records read back with the same numbering as fresh ones.
func assignSequences(r *record) {
	for i := range r.Messages {
		r.Messages[i].Sequence = int64(i + 1)
	}
}
