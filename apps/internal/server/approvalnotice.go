package server

// The shared approval-notice contract for #783. The Server-side dispatcher
// and the Feishu connector implement against these three anchors; this file
// holds only the contract, no dispatch or card logic.

// approvalNoticeID derives the stable notification identifier of the
// approval notice owed for one exact candidate. It binds the identifier to
// the candidate's head: the same (project, issue, head) always derives the
// same identifier across reconciliation passes, synchronous and asynchronous
// paths and process restarts, while a changed candidate derives a different
// one and invalidates the previously owed notice. Receivers dedupe on the
// identifier, so an at-least-once replay never doubles the approval card or
// the @ round.
func approvalNoticeID(project, issue, head string) string {
	return hash(project+"/"+issue, "approval:"+head)
}

// armApprovalNotice arms the owed approval notice on a decision that has
// just been persisted as Hold "approval" with Pending "": it returns the
// identifier to announce and records it on the decision for the caller to
// save. A decision that already carries the same identifier is left
// untouched, so repeated reconciliations arm nothing new; a legacy record
// resting in approval is armed only by a live transition that binds a
// candidate head — an upgrade alone never owes a notice.
// approvalNoticeOwed reports whether a decision still owes the approval
// notice under an identifier that strictly belongs to the candidate the
// record carries right now: the identifier must be exactly the one derived
// from the current (project, issue, head) — an identifier left over from an
// earlier candidate head, or any foreign value, owns no notice and is never
// replayed. The caller verifies the candidate's external facts first, so a
// stale identifier for a changed or externally merged candidate is judged
// on facts, not reminded.
func approvalNoticeOwed(d *decision, project, issue string) bool {
	return d.Hold == "approval" && d.Delivery != nil && d.Delivery.Pending == "" &&
		d.ApprovalNotice != "" && d.ApprovalNotice == approvalNoticeID(project, issue, d.Delivery.PR.Head)
}

func armApprovalNotice(d *decision, project, issue, head string) string {
	if d.ApprovalNotice == approvalNoticeID(project, issue, head) {
		return d.ApprovalNotice
	}
	d.ApprovalNotice = approvalNoticeID(project, issue, head)
	return d.ApprovalNotice
}
