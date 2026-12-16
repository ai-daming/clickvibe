package intake

import (
	"testing"

	intakeagent "github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const parkedTestMarker = "<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef -->"

func parkedJournalRecord() record {
	return record{
		Session: Session{
			Status:        statusProcessing,
			Revision:      3,
			ScopeRevision: 4,
			SpecRevision:  5,
			Origin:        &Origin{Requester: "requester-1"},
			Messages: []Message{
				{ID: "approval-1", Role: intakeagent.RoleUser, Actor: "requester-1"},
			},
		},
		Branch:                 "feature/x",
		ExplicitBranch:         true,
		ApprovedID:             "approval-1",
		ApprovedRevision:       3,
		Pending:                pendingSummary,
		CreateMarker:           parkedTestMarker,
		CreateTitle:            "Fix login timeout",
		CreateBody:             "Body from the approved draft.",
		CreateRepo:             "owner/repo",
		CreateBranch:           "feature/x",
		CreateDispatchedAt:     1234,
		CreateApprovedID:       "approval-1",
		CreateApprovedRevision: 3,
		CreateAttempts:         2,
		CreateUnsent:           true,
		LookedUp:               true,
	}
}

func TestParkedCreateJournalSnapshotRestoresExactJournal(t *testing.T) {
	row := &store.IntakeRow{}
	r := parkedJournalRecord()

	r.captureProposal()
	if r.Proposal.empty() {
		t.Fatal("captureProposal did not park the approved proposal")
	}

	// Simulate the follow-up intake turn that parks the proposal, clears the
	// live journal and authorization, and hands the message to discussion.
	clearCreateJournal(&r)
	r.ApprovedID, r.ApprovedRevision = "", 0
	r.Revision++
	r.SpecRevision++
	r.UnanalyzedInputs++
	// The discussion analysis has settled the scope back to collecting.
	r.Status, r.Pending = statusCollecting, ""

	if !resolveDiscussionScope(&r, row, true) {
		t.Fatal("unchanged discussion should restore the parked approval")
	}
	if r.Proposal.Status != "" {
		t.Fatalf("proposal snapshot was not consumed: %+v", r.Proposal)
	}
	if r.Status != statusProcessing || r.Pending != pendingSummary {
		t.Fatalf("restored state = %s/%s, want %s/%s", r.Status, r.Pending, statusProcessing, pendingSummary)
	}
	if r.ApprovedID != "approval-1" || r.ApprovedRevision != r.Revision {
		t.Fatalf("restored approval = %q/%d, want approval-1/%d", r.ApprovedID, r.ApprovedRevision, r.Revision)
	}
	if r.CreateMarker != parkedTestMarker || r.CreateTitle != "Fix login timeout" ||
		r.CreateBody != "Body from the approved draft." || r.CreateRepo != "owner/repo" ||
		r.CreateBranch != "feature/x" || r.CreateDispatchedAt != 1234 {
		t.Fatalf("restored journal payload drifted: %+v", r)
	}
	if r.CreateAttempts != 2 || !r.CreateUnsent || !r.LookedUp {
		t.Fatalf("restored journal bookkeeping = attempts:%d unsent:%v lookedUp:%v", r.CreateAttempts, r.CreateUnsent, r.LookedUp)
	}
	if r.CreateApprovedID != "approval-1" || r.CreateApprovedRevision != r.Revision {
		t.Fatalf("journal approval binding = %q/%d, want approval-1/%d", r.CreateApprovedID, r.CreateApprovedRevision, r.Revision)
	}
	if !createJournalMatchesApproval(r) || !hasCreateJournal(r) {
		t.Fatalf("restored journal does not match current approval: %+v", r)
	}
	if r.UnanalyzedInputs != 0 {
		t.Fatalf("UnanalyzedInputs = %d, want 0", r.UnanalyzedInputs)
	}
}

func TestParkedCreateJournalSnapshotRejectedClearsJournal(t *testing.T) {
	row := &store.IntakeRow{}
	r := parkedJournalRecord()

	r.captureProposal()
	r.ApprovedID, r.ApprovedRevision = "", 0
	r.Revision++
	r.SpecRevision++
	r.Status, r.Pending = statusCollecting, ""
	r.ScopeRevision++ // scope moved: restoration must be denied

	if resolveDiscussionScope(&r, row, true) {
		t.Fatal("changed scope must not restore the parked approval")
	}
	if !r.Proposal.empty() {
		t.Fatalf("rejected proposal snapshot survived: %+v", r.Proposal)
	}
	if r.ApprovedID != "" || r.ApprovedRevision != 0 {
		t.Fatalf("rejected restore left authorization: %q/%d", r.ApprovedID, r.ApprovedRevision)
	}
	if hasCreateJournal(r) || r.CreateMarker != "" || r.CreateApprovedID != "" || r.CreateApprovedRevision != 0 {
		t.Fatalf("rejected restore left create journal behind: %+v", r)
	}
}

func TestParkedCreateJournalSnapshotRejectedWhenUnchangedFalse(t *testing.T) {
	row := &store.IntakeRow{}
	r := parkedJournalRecord()

	r.captureProposal()
	r.ApprovedID, r.ApprovedRevision = "", 0
	r.Revision++
	r.SpecRevision++
	r.Status, r.Pending = statusCollecting, ""

	if resolveDiscussionScope(&r, row, false) {
		t.Fatal("changed discussion must not restore the parked approval")
	}
	if hasCreateJournal(r) || r.CreateMarker != "" || r.CreateApprovedID != "" || r.CreateApprovedRevision != 0 {
		t.Fatalf("denied restore left create journal behind: %+v", r)
	}
}

func TestParkedCreateJournalSnapshotRestoresPausedClarification(t *testing.T) {
	row := &store.IntakeRow{}
	r := record{
		Session: Session{
			Status:        statusPaused,
			Revision:      7,
			ScopeRevision: 4,
			SpecRevision:  5,
			Origin:        &Origin{Requester: "requester-1"},
		},
		Branch:  "main",
		Pending: pendingDiscussion,
	}

	r.captureProposal()
	if r.Proposal.empty() {
		t.Fatal("paused clarification was not parked")
	}
	if r.ApprovedID != "" || r.ApprovedRevision != 0 {
		t.Fatalf("capturing paused clarification wrote authorization: %q/%d", r.ApprovedID, r.ApprovedRevision)
	}

	// Simulate the follow-up turn.
	r.Revision++
	r.SpecRevision++
	r.UnanalyzedInputs++
	r.Status, r.Pending = statusCollecting, ""
	r.ApprovedID, r.ApprovedRevision = "", 0

	if !resolveDiscussionScope(&r, row, true) {
		t.Fatal("unchanged paused clarification should restore")
	}
	if r.Status != statusPaused || r.Pending != pendingDiscussion {
		t.Fatalf("restored state = %s/%s, want %s/%s", r.Status, r.Pending, statusPaused, pendingDiscussion)
	}
	if r.ApprovedID != "" || r.ApprovedRevision != 0 {
		t.Fatalf("restoring paused clarification wrote authorization: %q/%d", r.ApprovedID, r.ApprovedRevision)
	}
	if hasCreateJournal(r) || r.CreateMarker != "" {
		t.Fatalf("restoring paused clarification wrote a create journal: %+v", r)
	}
	if row.NextAt != 0 {
		t.Fatalf("paused clarification queued work: NextAt=%d", row.NextAt)
	}
}

func TestParkedCreateJournalSnapshotPausedClarificationKeepsExistingProposal(t *testing.T) {
	existing := proposalSnapshot{
		Requester:      "requester-1",
		Status:         statusAwaitingConfirmation,
		Pending:        pendingSummary,
		DeliveryID:     "delivery-1",
		OfferAt:        111,
		Revision:       2,
		ScopeRevision:  4,
		SpecRevision:   5,
		Branch:         "main",
		ExplicitBranch: false,
	}
	r := record{
		Session: Session{
			Status:        statusPaused,
			Revision:      7,
			ScopeRevision: 4,
			SpecRevision:  5,
			Origin:        &Origin{Requester: "requester-1"},
		},
		Pending:  pendingDiscussion,
		Proposal: existing,
	}

	r.captureProposal()
	if r.Proposal != existing {
		t.Fatalf("paused clarification overwrote existing proposal: %+v, want %+v", r.Proposal, existing)
	}
}

func TestParkedCreateJournalSnapshotDoesNotCaptureOrdinaryProcessing(t *testing.T) {
	r := record{
		Session: Session{
			Status:        statusProcessing,
			Revision:      7,
			ScopeRevision: 4,
			SpecRevision:  5,
			Origin:        &Origin{Requester: "requester-1"},
		},
		Pending: pendingDiscussion,
	}

	r.captureProposal()
	if !r.Proposal.empty() {
		t.Fatalf("ordinary processing discussion was captured as a restorable proposal: %+v", r.Proposal)
	}
}
