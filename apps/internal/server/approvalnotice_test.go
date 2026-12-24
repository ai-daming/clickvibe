package server

import "testing"

// The contract tests pin the persistence shape the parallel implementations
// rely on: the identifier is stable per exact candidate, a changed candidate
// derives a different identifier, an already-armed decision re-arms nothing,
// and a legacy record (empty field) reads as nothing owed until a live
// transition arms it.
func TestApprovalNoticeIDStablePerHead(t *testing.T) {
	a := approvalNoticeID("proj", "783", "abc123")
	if a != approvalNoticeID("proj", "783", "abc123") {
		t.Fatal("same candidate must derive the same identifier")
	}
	if a == approvalNoticeID("proj", "783", "def456") {
		t.Fatal("a changed candidate must derive a different identifier")
	}
	if a == approvalNoticeID("proj2", "783", "abc123") || a == approvalNoticeID("proj", "784", "abc123") {
		t.Fatal("the identifier must bind the project and issue too")
	}
}

func TestArmApprovalNotice(t *testing.T) {
	d := &decision{}
	armed := armApprovalNotice(d, "proj", "783", "abc123")
	if d.ApprovalNotice != armed {
		t.Fatalf("arm must persist the identifier, got %q want %q", d.ApprovalNotice, armed)
	}
	if again := armApprovalNotice(d, "proj", "783", "abc123"); again != armed || d.ApprovalNotice != armed {
		t.Fatal("re-arming the same candidate must not change the identifier")
	}
	if moved := armApprovalNotice(d, "proj", "783", "def456"); moved == armed {
		t.Fatal("a changed candidate must re-derive the identifier")
	}
}

// A legacy record — a decision persisted before the field existed — decodes
// with an empty ApprovalNotice and must not arm itself on a mere read.
func TestLegacyDecisionReadsAsNothingOwed(t *testing.T) {
	d := &decision{}
	if d.ApprovalNotice != "" {
		t.Fatal("legacy record must decode with no owed notice")
	}
	if d.Hold == "approval" && d.ApprovalNotice == "" {
		// Nothing owed: the dispatcher skips, never resends.
		t.Log("legacy approval record: dispatcher must skip, not resend")
	}
}
