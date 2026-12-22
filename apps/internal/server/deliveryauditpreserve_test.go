package server

// The delivery audit rides the shared #706 preservation: when the
// authoritative archive cannot confirm a delivery audit write, the
// canonical fact is durably kept and exposed as a bounded gap, and a
// later recovery — across a restart if needed — supplements exactly that
// fact into the archive. Recovery replays only audit records: it never
// merges, closes or otherwise repeats an external delivery write.

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDeliveryAuditWriteFailurePreservedRecoveredOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	issue := p.Issue{ID: "auditpreserve"}
	blocker := s.logdir(pr.Name, issue.ID)
	blockArchiveDir(t, blocker)
	d := &decision{Delivery: &delivery{PR: p.PR{Head: "head-1"}, Review: p.Review{Round: 2}}}

	// An open attempt and an unknown receipt are both written while the
	// archive cannot confirm either; the delivery chain itself performs
	// no external write here, and none of the two facts is lost.
	s.auditOpen(pr, issue, d, "merge", "合入 PR pr_1（head head-1），回执待核对")
	s.auditWriteUnconfirmed(pr, issue, d, "merge", "丢失回执")
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("audit preservation must never write externally: %+v", f)
	}

	st := s.AuditPreservationStatus(ctx)
	if st.Complete || st.Pending != 2 || len(st.Gaps) != 2 {
		t.Fatalf("status = %+v, want two preserved delivery facts", st)
	}
	seen := map[string]string{}
	for _, g := range st.Gaps {
		if g.Scope != pr.Name+"#"+issue.ID || g.EventID == "" || g.PreservedAt == "" || g.Reason == "" {
			t.Fatalf("gap identity incomplete: %+v", g)
		}
		if strings.Contains(g.Reason, root) || len([]rune(g.Reason)) > auditGapReasonMax {
			t.Fatalf("gap reason not bounded/redacted: %q", g.Reason)
		}
		seen[g.EventID] = g.Reason
	}

	// A restarted Server still sees both facts as readable gaps.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := s2.AuditPreservationStatus(ctx); st.Pending != 2 || len(st.Gaps) != 2 {
		t.Fatalf("restart lost preserved delivery facts: %+v", st)
	}
	// While the archive stays unavailable, recovery keeps the facts and
	// never repeats anything external.
	if st := s2.RecoverAuditPreservation(ctx); st.Pending != 2 {
		t.Fatalf("blocked recovery changed pending: %+v", st)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("recovery wrote externally: %+v", f)
	}

	// Restoring the archive lets recovery supplement exactly the two
	// facts, in the issue's ordinary event history.
	unblockArchiveDir(t, blocker)
	if st := s2.RecoverAuditPreservation(ctx); !st.Complete || st.Pending != 0 || len(st.Gaps) != 0 {
		t.Fatalf("recovery left gaps: %+v", st)
	}
	if ents, err := os.ReadDir(s2.auditSpoolDir()); err != nil || len(ents) != 0 {
		t.Fatalf("recovered spool not emptied: %v %v", ents, err)
	}
	es := deliveryAuditEvents(t, s2, pr, issue.ID)
	if len(es) != 2 {
		t.Fatalf("recovered delivery audit = %d records, want 2: %+v", len(es), es)
	}
	openRec, unconfRec := findAudit(es, "merge/attempt"), findAudit(es, "merge/unconfirmed")
	if openRec == nil || unconfRec == nil {
		t.Fatalf("recovered records lost their outcomes: %+v", es)
	}
	if _, ok := seen[openRec.ID]; !ok {
		t.Fatalf("recovered attempt %s is not the preserved fact %v", openRec.ID, seen)
	}
	if _, ok := seen[unconfRec.ID]; !ok {
		t.Fatalf("recovered unconfirmed %s is not the preserved fact %v", unconfRec.ID, seen)
	}
	for _, e := range es {
		if e.Candidate != "head-1" || e.ReviewRound != 2 || e.Audit == nil {
			t.Fatalf("recovered record lost its binding: %+v", e)
		}
	}
	// The attempt and its unknown receipt tie to the same external write.
	if openRec.Audit.RequestID == "" || openRec.Audit.RequestID != unconfRec.Audit.RequestID {
		t.Fatalf("attempt and unconfirmed do not share the request identity: %q / %q",
			openRec.Audit.RequestID, unconfRec.Audit.RequestID)
	}

	// Re-deriving the same facts after recovery dedupes; a further
	// recovery round is a no-op; still no external write.
	s2.auditOpen(pr, issue, d, "merge", "合入 PR pr_1（head head-1），回执待核对")
	s2.auditWriteUnconfirmed(pr, issue, d, "merge", "丢失回执")
	if st := s2.RecoverAuditPreservation(ctx); !st.Complete || st.Pending != 0 {
		t.Fatalf("replay after recovery left pending: %+v", st)
	}
	if es = deliveryAuditEvents(t, s2, pr, issue.ID); len(es) != 2 {
		t.Fatalf("replay duplicated records: %+v", es)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("replay wrote externally: %+v", f)
	}
}

func TestDeliveryAuditCleanChainLeavesNoSpool(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the delivery writes once: merges=%d closes=%d", f.merges, f.closes)
	}
	st := s.AuditPreservationStatus(ctx)
	if !st.Complete || st.Pending != 0 || len(st.Gaps) != 0 {
		t.Fatalf("a clean delivery chain must leave no audit gap: %+v", st)
	}
	if ents, err := os.ReadDir(s.auditSpoolDir()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if err == nil && len(ents) != 0 {
		t.Fatalf("clean chain left spool entries: %v", ents)
	}
}

// A complete delivery whose audit archive is temporarily unwritable still
// completes its business transition exactly once. Every audit fact —
// including both the write attempts and the final receipts — is durably
// preserved, survives a Server restart, and is supplemented once the
// archive is writable again. Recovery writes only audit records: the
// external merge and close never repeat.
func TestDeliveryAuditArchiveOutageKeepsBusinessAndRecoversChainOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	issue := j.Issue.ID
	blocker := s.logdir(pr.Name, issue)
	blockArchiveDir(t, blocker)

	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("delivery must not fail because its audit archive is unwritable: %v", err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("business external writes = merges %d closes %d, want 1/1", f.merges, f.closes)
	}
	d := readDecisionOr(t, ctx, pr, issue)
	if d.Hold != "closed" || d.Delivery == nil || d.Delivery.Pending != "" || !d.Delivery.PR.Merged {
		t.Fatalf("business state not complete despite audit outage: %+v", d)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Complete || st.Pending == 0 || len(st.Gaps) == 0 {
		t.Fatalf("audit outage must be explicitly visible as gaps: %+v", st)
	}
	pending := st.Pending
	preserved := map[string]bool{}
	for _, g := range st.Gaps {
		if g.Scope != pr.Name+"#"+issue || g.EventID == "" || g.PreservedAt == "" || g.Reason == "" {
			t.Fatalf("gap identity incomplete: %+v", g)
		}
		if len([]rune(g.Reason)) > auditGapReasonMax {
			t.Fatalf("gap reason not bounded: %q", g.Reason)
		}
		preserved[g.EventID] = true
	}
	if len(preserved) != pending {
		t.Fatalf("gap listing lost preserved facts: %d gaps, %d pending", len(preserved), pending)
	}

	// A restarted Server keeps the business fact and the preserved audit
	// gaps; startup recovery cannot archive them while still blocked and
	// never repeats an external write.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := s2.AuditPreservationStatus(ctx); st.Complete || st.Pending != pending || len(st.Gaps) != len(preserved) {
		t.Fatalf("restart lost preserved delivery facts: %+v", st)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("restart/recovery repeated external writes: merges %d closes %d", f.merges, f.closes)
	}
	if d2 := readDecisionOr(t, ctx, pr, issue); d2.Hold != "closed" || d2.Delivery == nil || d2.Delivery.Pending != "" {
		t.Fatalf("restart lost the business completion: %+v", d2)
	}

	// Restoring the archive supplements exactly the preserved facts.
	unblockArchiveDir(t, blocker)
	if st := s2.RecoverAuditPreservation(ctx); !st.Complete || st.Pending != 0 || len(st.Gaps) != 0 {
		t.Fatalf("recovery left audit gaps: %+v", st)
	}
	es := deliveryAuditEvents(t, s2, pr, issue)
	for _, stage := range []string{"publish/attempt", "publish/confirmed", "review/attempt", "review/confirmed",
		"merge/attempt", "merge/confirmed", "close/attempt", "close/confirmed", "deliver/confirmed"} {
		if n := countAudit(es, stage); n != 1 {
			t.Fatalf("recovered stage %s recorded %d times, want exactly 1: %+v", stage, n, es)
		}
	}
	for _, e := range es {
		if !preserved[e.ID] {
			t.Fatalf("recovered event %s is not one of the preserved fact IDs: %+v", e.ID, preserved)
		}
		if e.Candidate != r.Head || e.ReviewRound != r.Review.Round || e.Audit == nil || e.Audit.RequestID == "" {
			t.Fatalf("recovered record lost its binding: %+v", e)
		}
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("audit recovery repeated external writes: merges %d closes %d", f.merges, f.closes)
	}
	// Further recovery rounds are no-ops: no duplicate audit record and no
	// external write.
	if st := s2.RecoverAuditPreservation(ctx); !st.Complete || st.Pending != 0 {
		t.Fatalf("repeat recovery changed state: %+v", st)
	}
	if es2 := deliveryAuditEvents(t, s2, pr, issue); len(es2) != len(es) {
		t.Fatalf("repeat recovery duplicated audit records: %d -> %d", len(es), len(es2))
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("repeat recovery repeated external writes: merges %d closes %d", f.merges, f.closes)
	}
}

// A lost merge receipt is an unknown business result, distinct from both
// the delivery being complete and the audit being archived: the pending
// receipt stays, the attempt and unconfirmed audit facts survive an audit
// archive outage and a restart, and the later reconciliation confirms the
// platform's real result by reading — supplementing only the audit facts,
// merging and closing exactly once.
func TestDeliveryAuditUnknownMergeOutcomeSurvivesRestartAndReconcilesOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	issue := j.Issue.ID
	blocker := s.logdir(pr.Name, issue)
	blockArchiveDir(t, blocker)
	f.loseAck = true              // the merge lands but its receipt is lost
	f.failLookupOnceMerged = true // and the confirming lookup fails once

	if err := s.Finish(ctx, j.Claim, r); err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("the unresolved merge must return its cause: %v", err)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("external writes after unknown receipt = merges %d closes %d, want 1/0", f.merges, f.closes)
	}
	d := readDecisionOr(t, ctx, pr, issue)
	if d.Hold != "needs_input" || d.Delivery == nil || d.Delivery.Pending != "merge" || d.Delivery.PR.Merged {
		t.Fatalf("business state must stay explicitly pending on the unknown merge: %+v", d)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Complete || st.Pending < 2 || len(st.Gaps) == 0 {
		t.Fatalf("attempt and unknown receipt must both be preserved as visible gaps: %+v", st)
	}
	pending := st.Pending

	// Restart while the archive is still blocked: the pending business
	// state and both preserved audit facts survive, with no external retry.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := s2.AuditPreservationStatus(ctx); st.Complete || st.Pending != pending {
		t.Fatalf("restart lost preserved unknown-receipt facts: %+v", st)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("restart retried an unknown external merge: merges %d closes %d", f.merges, f.closes)
	}
	d2 := readDecisionOr(t, ctx, pr, issue)
	if d2.Hold != "needs_input" || d2.Delivery == nil || d2.Delivery.Pending != "merge" {
		t.Fatalf("restart lost the pending merge receipt: %+v", d2)
	}

	// Restoring the archive supplements the attempt and unknown facts; the
	// business result is still unknown, so no confirmed receipt exists yet.
	unblockArchiveDir(t, blocker)
	if st := s2.RecoverAuditPreservation(ctx); !st.Complete || st.Pending != 0 {
		t.Fatalf("recovery left audit gaps: %+v", st)
	}
	es := deliveryAuditEvents(t, s2, pr, issue)
	if countAudit(es, "merge/attempt") != 1 || countAudit(es, "merge/unconfirmed") != 1 {
		t.Fatalf("recovered attempt/unknown facts = %+v", es)
	}
	if countAudit(es, "merge/confirmed") != 0 || countAudit(es, "deliver/confirmed") != 0 {
		t.Fatalf("an unknown result must not read as confirmed: %+v", es)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("audit recovery performed an external write: merges %d closes %d", f.merges, f.closes)
	}

	// The human resumes: recovery reads the platform's merged truth, never
	// merges again, closes once, and records the confirmed final receipts.
	a := p.Action{Project: pr.Name, Issue: issue, Action: "resume",
		Source: "web", Actor: "web:basic:alice", RequestID: "req-resume-unknown-merge"}
	if err := s2.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("reconciliation must read, not repeat writes: merges %d closes %d", f.merges, f.closes)
	}
	if d3 := readDecisionOr(t, ctx, pr, issue); d3.Hold != "closed" || d3.Delivery == nil || d3.Delivery.Pending != "" {
		t.Fatalf("reconciled business state not complete: %+v", d3)
	}
	es = deliveryAuditEvents(t, s2, pr, issue)
	for _, stage := range []string{"merge/attempt", "merge/unconfirmed", "merge/confirmed",
		"close/attempt", "close/confirmed", "deliver/confirmed"} {
		if n := countAudit(es, stage); n != 1 {
			t.Fatalf("reconciled stage %s recorded %d times, want exactly 1: %+v", stage, n, es)
		}
	}
	for _, e := range es {
		if e.Candidate != r.Head || e.ReviewRound != r.Review.Round || e.Audit == nil {
			t.Fatalf("reconciled record lost its binding: %+v", e)
		}
	}
	// The attempt and both the unknown and confirmed receipts share the
	// request identity of the one external merge.
	attempt := findAudit(es, "merge/attempt")
	unknown := findAudit(es, "merge/unconfirmed")
	confirmed := findAudit(es, "merge/confirmed")
	if attempt.Audit.RequestID == "" || attempt.Audit.RequestID != unknown.Audit.RequestID ||
		attempt.Audit.RequestID != confirmed.Audit.RequestID {
		t.Fatalf("merge receipts do not share request identity: %q / %q / %q",
			attempt.Audit.RequestID, unknown.Audit.RequestID, confirmed.Audit.RequestID)
	}
	if st := s2.RecoverAuditPreservation(ctx); !st.Complete || st.Pending != 0 {
		t.Fatalf("post-reconciliation recovery left gaps: %+v", st)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("post-reconciliation recovery repeated external writes: merges %d closes %d", f.merges, f.closes)
	}
}
