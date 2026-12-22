package server

// Issue #667 wave 2: the queue turn's approval inheritance and its every
// fail-closed fallback. A synthesized candidate inherits the carried
// original human approval across repeated baseline advances only when the
// whole safety chain holds — trace present, trace bound to the carried
// chain, protected-path diff (or the whole diff for a globally manual
// project) identical to the true human origin, local checks green — and
// any legacy record, tampered trace, protected-diff change or failed git
// comparison falls back to a fresh human approval with a bounded redacted
// reason in the audit.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// reparkHost returns ErrBaseChanged from the first queue publish, so a
// synthesized, approval-inherited candidate parks again on a second
// baseline advance — the repeated-advance chain of #667.
type reparkHost struct {
	*fixture
	reparkN int
}

func (h *reparkHost) Publish(ctx context.Context, i p.Issue, b, head, base, summary string) (p.PR, error) {
	if h.reparkN > 0 {
		h.reparkN--
		return p.PR{}, p.ErrBaseChanged
	}
	return h.fixture.Publish(ctx, i, b, head, base, summary)
}

// The original approval survives repeated baseline advances: an approved
// candidate re-synthesized on a new baseline inherits the approval, and
// when the target advances yet again before the merge it re-parks with the
// same immutable origin trace and the second synthesis still inherits —
// the human clicks once, the trace never names a synthesis.
func TestQueueInheritsOriginalApprovalAcrossRepeatedAdvances(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	h := &reparkHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "feishu", Actor: "feishu:u123", RequestID: "req-origin", MessageID: "om-1"}); err != nil {
		t.Fatal(err)
	}
	// The first queue publish will meet the second advance and re-park.
	h.reparkN = 1
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn1 := synth(t, pr, vj.Base, r.Head, j.Branch)
	seedQueueFailures(t, pr, 0, vj.Base)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn1)); err != nil {
		t.Fatal(err)
	}
	// The first synthesis inherited the approval, then its publish saw the
	// target move again and parked for one more mechanical re-verification.
	if f.merges != 0 {
		t.Fatalf("the repark must not merge: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "queue" || d.Lane == nil {
		t.Fatalf("the inherited candidate must re-park on the second advance: %+v", d)
	}
	if d.Lane.Approval == nil || d.Lane.Approval.Head != r.Head || d.Lane.Approval.Base != r.Review.Base {
		t.Fatalf("the re-park must carry the immutable original approval trace: %+v", d.Lane.Approval)
	}
	// The second synthesis also inherits the same original approval. The
	// target truly advances again; the repark left the fixture PR record
	// standing on the old head, and the re-parked synthesis re-publishes it.
	advance(t, f, pr, "base0", "00")
	f.pr = p.PR{}
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil || vj2.Base == vj.Base {
		t.Fatal(vj2, err)
	}
	syn2 := synth(t, pr, vj2.Base, syn1, j.Branch)
	if err := s.Finish(ctx, vj2.Claim, p.Result{Status: "ready", Head: syn2, Review: r.Review,
		Summary: "合并队列重验通过", Evidence: "merge queue re-verification\nchecks passed"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the second synthesis must inherit and merge: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if !d.Delivery.Authorized || d.Delivery.PR.Head != syn2 || d.Delivery.Approval == nil ||
		d.Delivery.Approval.Head != r.Head || d.Delivery.Approval.RequestID != "req-origin" {
		t.Fatalf("the trace must still name the true human origin, never a synthesis: %+v", d.Delivery)
	}
	if d.Delivery.Queue == nil || d.Delivery.Queue.Synth != syn2 {
		t.Fatalf("the derivation must name the final synthesis: %+v", d.Delivery.Queue)
	}
}

// A legacy lane record without any approval evidence — or a park that was
// never approved — fails closed: the synthesized head waits for a fresh
// human approval with the bounded reason in the audit, and approving the
// exact synthesized head then merges.
func TestQueueLegacySlotWithoutApprovalFailsClosed(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-legacy"}); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	// Rewrite the persisted slot into a legacy record: no approval evidence.
	d := readDecisionOr(t, ctx, pr, "opaque")
	d.Lane.Approval = nil
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("a legacy record must not auto-merge: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != syn ||
		d.Delivery.Approval != nil {
		t.Fatalf("the legacy synthesis must wait for a fresh approval: %+v", d)
	}
	found := false
	for _, e := range deliveryAuditEvents(t, s, pr, "opaque") {
		if strings.Contains(e.Text, "不沿用原批准") && strings.Contains(e.Text, "未携带人工批准凭据") {
			found = true
		}
	}
	if !found {
		t.Fatal("the fail-closed reason must be recorded in the audit")
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-fresh"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the fresh approval of the exact synthesized head merges: %+v", f)
	}
}

// An approval trace that cannot be proven to bind the carried chain — here
// an unresolvable origin head, as after a history rewrite — fails closed
// with the cause in the audit, and never blocks on an internal git error:
// the round rests at the approval hold instead.
func TestQueueUnprovableApprovalTraceFailsClosed(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-trace"}); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	d.Lane.Approval = &approvalTrace{Head: "0123456789abcdef0123456789abcdef01234567",
		Base: r.Review.Base, Source: "web", Actor: "web:basic:alice", RequestID: "req-trace"}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("an unprovable trace must not auto-merge: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != syn {
		t.Fatalf("the unprovable trace must fall back to a fresh approval: %+v", d)
	}
	found := false
	for _, e := range deliveryAuditEvents(t, s, pr, "opaque") {
		if strings.Contains(e.Text, "不沿用原批准") && strings.Contains(e.Text, "派生链不符") {
			found = true
		}
	}
	if !found {
		t.Fatal("the unprovable-trace reason must be recorded in the audit")
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-fresh-2"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the fresh approval of the exact synthesized head merges: %+v", f)
	}
}

// A protected-path diff that differs from the approved origin refuses the
// inheritance even though both sides are well-formed: the judge compares
// the scoped entries byte for byte, so a changed protected file — added,
// removed or rewritten — demands a fresh human approval.
func TestQueueProtectedDiffChangeRefusesInheritance(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	pr.Manual = false
	pr.ProtectedPaths = []string{"secure/**"}
	ctx := t.Context()
	if err := os.MkdirAll(filepath.Join(pr.Path, "secure"), 0o700); err != nil {
		t.Fatal(err)
	}
	candidateFile(t, pr, "secure/secret.txt", "v1")
	other := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	tree := gitTest(t, pr.Path, "write-tree")
	origin := gitTest(t, pr.Path, "commit-tree", tree, "-p", other, "-m", "approved origin")
	candidateFile(t, pr, "secure/secret.txt", "v2")
	tree2 := gitTest(t, pr.Path, "write-tree")
	synthHead := gitTest(t, pr.Path, "commit-tree", tree2, "-p", other, "-m", "changed synth")
	resetIndex(t, pr.Path)
	originDelta, err := rawTreeDelta(ctx, pr, other, origin)
	if err != nil {
		t.Fatal(err)
	}
	synthDelta, err := rawTreeDelta(ctx, pr, other, synthHead)
	if err != nil {
		t.Fatal(err)
	}
	slot := &laneSlot{Head: origin, Review: p.Review{Base: other}, Approval: &approvalTrace{Head: origin, Base: other}}
	needs, inherited, why := queueApprovalNeed(ctx, pr, slot, other, synthHead, originDelta, synthDelta)
	if !needs || inherited != nil || !strings.Contains(why, "受保护路径差异与原批准候选不一致") {
		t.Fatalf("a changed protected diff must refuse the inheritance: %v %v %q", needs, inherited, why)
	}
	// The identical patch inherits: the scoped entries match byte for byte.
	needs, inherited, why = queueApprovalNeed(ctx, pr, slot, other, origin, originDelta, originDelta)
	if !needs || inherited == nil || inherited.Head != origin || why != "" {
		t.Fatalf("an identical protected diff must inherit: %v %v %q", needs, inherited, why)
	}
	// A candidate that later stops touching protected paths needs no
	// approval at all.
	empty, err := rawTreeDelta(ctx, pr, other, other)
	if err != nil {
		t.Fatal(err)
	}
	needs, inherited, why = queueApprovalNeed(ctx, pr, slot, other, other, originDelta, empty)
	if needs || inherited != nil || why != "" {
		t.Fatalf("an unprotected synthesized candidate needs no approval: %v %v %q", needs, inherited, why)
	}
}

// A protected-path project exercises the scoped inheritance end to end: the
// approved candidate touches a protected file, re-synthesizes on an advanced
// baseline with the same protected diff, and merges on the inherited
// approval — no second click.
func TestQueueProtectedPathProjectInheritsOnIdenticalScopedDiff(t *testing.T) {
	s, f, pr, root := setup(t, false)
	pr.Manual = false
	pr.ProtectedPaths = []string{"secure/**"}
	var err error
	if s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := os.MkdirAll(filepath.Join(pr.Path, "secure"), 0o700); err != nil {
		t.Fatal(err)
	}
	candidateFile(t, pr, "secure/one.txt", "one")
	j, r := readyFor(t, s, "opaque", "secure/one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Delivery == nil || d.Delivery.Authorized {
		t.Fatalf("a protected-path candidate must wait for approval: %+v", d.Delivery)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-scoped"}); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the identical scoped diff must inherit and merge: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if !d.Delivery.Authorized || d.Delivery.Approval == nil || d.Delivery.Approval.Head != r.Head {
		t.Fatalf("the inherited delivery must keep the original trace: %+v", d.Delivery)
	}
}

// Feedback that arrives while the approved candidate sits in the lane
// invalidates the candidate before any inheritance is judged: the round
// withdraws to the Lead, the lane position and its approval evidence go
// with it, and nothing merges (#667 condition 3 via the existing digest
// gate).
func TestQueueFeedbackDuringLaneWithdrawsApprovedCandidate(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-fb"}); err != nil {
		t.Fatal(err)
	}
	addFeedback(f, "opaque", "需求变了，请换方案")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("new human feedback must block the inheritance: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Lane != nil || (d.Handoff == nil && d.Delivery == nil) ||
		(d.Delivery != nil && d.Delivery.Authorized && d.Delivery.PR.Merged) {
		t.Fatalf("the approved candidate must withdraw to the Lead with its facts: %+v", d)
	}
}

// An edited requirement while the approved candidate sits in the lane
// withdraws the round too: no inheritance may cross a changed acceptance
// basis.
func TestQueueEditedRequirementWithdrawsApprovedCandidate(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-edit"}); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body += "\nupdated requirement"
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("an edited requirement must block the inheritance: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Lane != nil || (d.Handoff == nil && d.Delivery == nil) ||
		(d.Delivery != nil && d.Delivery.Authorized && d.Delivery.PR.Merged) {
		t.Fatalf("the approved candidate must withdraw to the Lead: %+v", d)
	}
}

// A conflict or refused synthesis returns the round to the Lead for real
// rework: the new candidate is a fresh model round with no approval
// evidence, so it must be approved again from scratch.
func TestQueueConflictReworkRequiresFreshApproval(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-conflict"}); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	// The synthesis conflicts: the queue job reports the failure.
	if err := s.Finish(ctx, vj.Claim, p.Result{Status: "failed", Summary: "merge conflict"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("a conflicted synthesis must not merge: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Delivery != nil || d.Lane != nil || d.Handoff == nil {
		t.Fatalf("the conflict must return the round to the Lead: %+v", d)
	}
	// The reworked round needs a fresh approval: the old trace is gone with
	// the lane, and the new round is a model candidate again.
	if len(d.Rounds) == 0 || d.Rounds[len(d.Rounds)-1].Decision != "approve" {
		t.Fatalf("the handoff keeps the old review for comparison only: %+v", d.Rounds)
	}
}
