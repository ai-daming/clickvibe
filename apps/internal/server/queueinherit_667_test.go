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
		Source: "feishu", Actor: "feishu:u123", RequestID: "om-1", MessageID: "om-1"}); err != nil {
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
		d.Delivery.Approval.Head != r.Head || d.Delivery.Approval.RequestID != "om-1" {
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
	slot := &laneSlot{Head: origin, Review: p.Review{Base: other, Head: origin},
		Approval: &approvalTrace{Head: origin, Base: other,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-origin"}}
	inherited, why := queueApprovalNeed(ctx, pr, slot, other, synthHead, originDelta, synthDelta)
	if inherited != nil || !strings.Contains(why, "受保护路径差异与原批准候选不一致") {
		t.Fatalf("a changed protected diff must refuse the inheritance: %v %q", inherited, why)
	}
	// The identical patch inherits: the scoped entries match byte for byte.
	inherited, why = queueApprovalNeed(ctx, pr, slot, other, origin, originDelta, originDelta)
	if inherited == nil || inherited.Head != origin || why != "" {
		t.Fatalf("an identical protected diff must inherit: %v %q", inherited, why)
	}
	// A protected change that disappeared from the synthesized diff is still
	// a changed protected-path diff: the approved origin touched a protected
	// path while the synthesized head touches none, so inheritance refuses
	// and a fresh human approval is required.
	empty, err := rawTreeDelta(ctx, pr, other, other)
	if err != nil {
		t.Fatal(err)
	}
	inherited, why = queueApprovalNeed(ctx, pr, slot, other, other, originDelta, empty)
	if inherited != nil || !strings.Contains(why, "受保护路径差异与原批准候选不一致") {
		t.Fatalf("a disappeared protected change must refuse the inheritance: %v %q", inherited, why)
	}
	// A legacy/unapproved record missing the original approval metadata also
	// fails closed when the carried candidate was protected — it must not
	// auto-authorize just because the synthesized diff no longer hits a
	// protected path.
	legacy := &laneSlot{Head: origin, Review: p.Review{Base: other}}
	inherited, why = queueApprovalNeed(ctx, pr, legacy, other, other, originDelta, empty)
	if inherited != nil || !strings.Contains(why, "未携带人工批准凭据") {
		t.Fatalf("a legacy protected record must fail closed: %v %q", inherited, why)
	}
	// A synthesized candidate is never auto-authorized merely because no
	// human gate covers it: even a genuinely unprotected legacy record goes
	// to a fresh human approval per the #667 invariant (the ordinary
	// non-synthesized auto-policy flow is unaffected).
	unprotected := &laneSlot{Head: other, Review: p.Review{Base: other, Head: other}}
	inherited, why = queueApprovalNeed(ctx, pr, unprotected, other, other, empty, empty)
	if inherited != nil || !strings.Contains(why, "未携带人工批准凭据") {
		t.Fatalf("an unprotected legacy synthesized candidate still fails closed: %v %q", inherited, why)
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

// Credential validation follows the real channel entries: Web approvals
// carry a basic/bearer/sid identity, a non-empty request id and no platform
// message id; Feishu card approvals carry the open_id actor and use the
// same platform message id as both request and message correlation. Any
// other shape cannot be treated as human approval evidence.
func TestApprovalTraceCredentialsMatchChannelContracts667(t *testing.T) {
	valid := []approvalTrace{
		{Source: "web", Actor: "web:basic:alice", RequestID: "req-1"},
		{Source: "web", Actor: "web:bearer:0123456789ab", RequestID: "web-0123456789abcdef0123456789abcdef"},
		{Source: "web", Actor: "web:sid:" + strings.Repeat("ab", 24), RequestID: "req-sid"},
		{Source: "feishu", Actor: "feishu:ou_alice", RequestID: "om_card_1", MessageID: "om_card_1"},
	}
	for i := range valid {
		if !validApprovalTraceCredentials(&valid[i]) {
			t.Fatalf("valid channel credentials rejected: %+v", valid[i])
		}
	}
	invalid := []approvalTrace{
		{},
		{Source: "web", Actor: "web:basic:alice", RequestID: ""},
		{Source: "web", Actor: "web:basic:", RequestID: "req-1"},
		{Source: "web", Actor: "web:basic:a:b", RequestID: "req-1"},
		{Source: "web", Actor: "web:bearer:0123456789AB", RequestID: "req-1"},
		{Source: "web", Actor: "web:bearer:0123456789a", RequestID: "req-1"},
		{Source: "web", Actor: "web:sid:" + strings.Repeat("ab", 23), RequestID: "req-1"},
		{Source: "web", Actor: "web:sid:" + strings.Repeat("zz", 24), RequestID: "req-1"},
		{Source: "web", Actor: "web:basic:alice", RequestID: "req-1", MessageID: "om_x"},
		{Source: "web", Actor: "feishu:ou_alice", RequestID: "req-1"},
		{Source: "web", Actor: "admin", RequestID: "req-1"},
		{Source: "feishu", Actor: "ou_alice", RequestID: "om_1", MessageID: "om_1"},
		{Source: "feishu", Actor: "feishu:", RequestID: "om_1", MessageID: "om_1"},
		{Source: "feishu", Actor: "feishu:ou_alice", RequestID: "om_1", MessageID: "om_2"},
		{Source: "feishu", Actor: "feishu:ou_alice", RequestID: "", MessageID: ""},
		{Source: "feishu", Actor: "feishu:ou_alice", RequestID: "om/1", MessageID: "om/1"},
		{Source: "feishu", Actor: "feishu:ou_alice", RequestID: "om_1 ", MessageID: "om_1 "},
		{Source: "server", Actor: "server", RequestID: "req-1"},
	}
	for i := range invalid {
		if validApprovalTraceCredentials(&invalid[i]) {
			t.Fatalf("invalid channel credentials accepted: %+v", invalid[i])
		}
	}
}

// A protected target branch is a branch-wide manual gate: even when every
// changed file sits outside protected_paths (so both scoped deltas are
// empty), inheritance must compare the whole tree delta and refuse any
// business change beyond the approved candidate.
func TestQueueProtectedTargetBranchComparesWholeDelta667(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	pr.Manual = false
	pr.ProtectedBranches = []string{pr.Base}
	pr.ProtectedPaths = []string{"secure/**"}
	ctx := t.Context()
	base := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	resetIndex(t, pr.Path)
	candidateFile(t, pr, "outside-origin.txt", "origin")
	originTree := gitTest(t, pr.Path, "write-tree")
	origin := gitTest(t, pr.Path, "commit-tree", originTree, "-p", base, "-m", "approved origin")
	resetIndex(t, pr.Path)
	candidateFile(t, pr, "outside-synth.txt", "synth")
	synthTree := gitTest(t, pr.Path, "write-tree")
	synthHead := gitTest(t, pr.Path, "commit-tree", synthTree, "-p", base, "-m", "changed synth")
	resetIndex(t, pr.Path)
	originDelta, err := rawTreeDelta(ctx, pr, base, origin)
	if err != nil {
		t.Fatal(err)
	}
	synthDelta, err := rawTreeDelta(ctx, pr, base, synthHead)
	if err != nil {
		t.Fatal(err)
	}
	// Sanity: the scoped deltas are both empty without protected-path hits,
	// so only the branch-wide comparison can catch the changed business diff.
	if originScoped, err := scopedTreeDelta(pr, originDelta); err != nil || originScoped != "" {
		t.Fatalf("origin unexpectedly hits a protected path: %q %v", originScoped, err)
	}
	if synthScoped, err := scopedTreeDelta(pr, synthDelta); err != nil || synthScoped != "" {
		t.Fatalf("synth unexpectedly hits a protected path: %q %v", synthScoped, err)
	}
	slot := &laneSlot{Head: origin, Review: p.Review{Base: base, Head: origin},
		Approval: &approvalTrace{Head: origin, Base: base,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-branch"}}
	inherited, why := queueApprovalNeed(ctx, pr, slot, base, synthHead, originDelta, synthDelta)
	if inherited != nil || !strings.Contains(why, "人工门禁下业务改动与原批准候选不一致") {
		t.Fatalf("a changed whole delta on a protected branch must refuse inheritance: %v %q", inherited, why)
	}
	inherited, why = queueApprovalNeed(ctx, pr, slot, base, origin, originDelta, originDelta)
	if inherited == nil || inherited.Head != origin || why != "" {
		t.Fatalf("an identical whole delta on a protected branch must inherit: %v %q", inherited, why)
	}
}

// A malformed protected-path pattern must propagate as a fail-closed
// refusal with the bounded cause, never be swallowed as an empty scoped
// delta that auto-authorizes.
func TestQueueInvalidProtectedPatternFailsClosed667(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	pr.Manual = false
	pr.ProtectedPaths = []string{"[bad"}
	ctx := t.Context()
	base := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	slot := &laneSlot{Head: base, Review: p.Review{Base: base, Head: base},
		Approval: &approvalTrace{Head: base, Base: base,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-bad"}}
	inherited, why := queueApprovalNeed(ctx, pr, slot, base, base, "", "")
	if inherited != nil || !strings.Contains(why, "受保护路径核验失败") ||
		!strings.Contains(why, "syntax error") {
		t.Fatalf("a malformed protected pattern must fail closed with its cause: %v %q", inherited, why)
	}
	if _, err := scopedTreeDelta(pr, ""); err == nil || !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("scoped comparison must propagate a malformed pattern without paths: %v", err)
	}
	// The same fail-closed rule covers a malformed protected-branch pattern.
	pr.ProtectedPaths = nil
	pr.ProtectedBranches = []string{"[bad"}
	inherited, why = queueApprovalNeed(ctx, pr, slot, base, base, "", "")
	if inherited != nil || !strings.Contains(why, "受保护路径核验失败") ||
		!strings.Contains(why, "syntax error") {
		t.Fatalf("a malformed protected-branch pattern must fail closed with its cause: %v %q", inherited, why)
	}
}

// The focused origin-diff failure path: ancestry between the approved origin
// and the carried candidate is verified successfully by git, and only the
// subsequent origin diff fails. The failure must fail closed, keep a bounded
// redacted cause, and never auto-authorize.
func TestQueueOriginDiffFailureAfterAncestryFailsClosed667(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	pr.Manual = true
	ctx := t.Context()
	base := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	resetIndex(t, pr.Path)
	candidateFile(t, pr, "one.txt", "one")
	tree := gitTest(t, pr.Path, "write-tree")
	origin := gitTest(t, pr.Path, "commit-tree", tree, "-p", base, "-m", "approved origin")
	carried := gitTest(t, pr.Path, "commit-tree", tree, "-p", origin, "-m", "carried child")
	resetIndex(t, pr.Path)
	const leakyBase = "ghp_secretBASE_for_queue_origin_diff_667"
	slot := &laneSlot{Head: carried, Review: p.Review{Base: leakyBase, Head: origin},
		Approval: &approvalTrace{Head: origin, Base: leakyBase,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-origin"}}
	// Prove the ancestry step itself succeeds in git before the diff fails.
	if ok, err := isAncestorSHA(ctx, pr, origin, carried); err != nil || !ok {
		t.Fatalf("ancestry verification must succeed before the diff: %v %v", ok, err)
	}
	inherited, why := queueApprovalNeed(ctx, pr, slot, base, carried, "", "")
	if inherited != nil || !strings.Contains(why, "原批准候选的差异不可读") {
		t.Fatalf("a failed origin diff must fail closed: %v %q", inherited, why)
	}
	if strings.Contains(why, "ghp_secret") || !strings.Contains(why, "[redacted]") {
		t.Fatalf("the origin-diff failure cause must be redacted: %q", why)
	}
	if len([]rune(why)) > 450 || strings.ContainsAny(why, "\r\n") {
		t.Fatalf("the origin-diff failure cause must be bounded and single-line: len=%d %q", len([]rune(why)), why)
	}
}

// A tampered approval credential fails closed with a candidate-bound,
// bounded refusal audit; the refusal record persists across a Server
// restart and the exact synthesized head still requires a fresh approval.
func TestQueueInvalidApprovalCredentialsPersistRefusalAudit667(t *testing.T) {
	s, f, pr, root := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-bad-cred"}); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Lane == nil || d.Lane.Approval == nil {
		t.Fatalf("the parked candidate must carry its approval trace: %+v", d.Lane)
	}
	d.Lane.Approval.Actor = "admin" // outside every authenticated channel identity
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("invalid approval credentials must not auto-merge: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized ||
		d.Delivery.PR.Head != syn || d.Delivery.Approval != nil {
		t.Fatalf("the invalid-credential synthesis must wait for fresh approval: %+v", d)
	}
	check := func(es []p.Event) {
		t.Helper()
		var found *p.Event
		for i := range es {
			if es[i].To == "queue/noted" && strings.Contains(es[i].Text, "不沿用原批准") &&
				strings.Contains(es[i].Text, "凭据不符合渠道契约") {
				found = &es[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("the credential refusal audit is missing: %+v", es)
		}
		if found.Candidate != syn {
			t.Fatalf("the refusal audit must bind the synthesized candidate %s: %+v", syn, found)
		}
		if len([]rune(found.Text)) > 401 || strings.ContainsAny(found.Text, "\r\n") {
			t.Fatalf("the refusal audit must be bounded and single-line: len=%d %q", len([]rune(found.Text)), found.Text)
		}
		if found.Audit == nil || found.Audit.Outcome != attemptNoted || len([]rune(found.Audit.Effect)) > 400 {
			t.Fatalf("the refusal audit payload must stay bounded: %+v", found.Audit)
		}
	}
	check(deliveryAuditEvents(t, s, pr, "opaque"))
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	check(deliveryAuditEvents(t, s2, pr, "opaque"))
}

// The inheritance audit names the true human origin, the approval
// credentials, the exact synthesized candidate and the protected-path
// no-difference verdict; it is candidate-bound and survives a Server restart
// through the ordinary delivery audit query.
func TestQueueInheritanceAuditPersistsAcrossRestart667(t *testing.T) {
	s, f, pr, root := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-audit-inherit"}); err != nil {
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
	if f.merges != 1 {
		t.Fatalf("the inherited approval must merge: %+v", f)
	}
	check := func(es []p.Event) {
		t.Helper()
		var found *p.Event
		for i := range es {
			if es[i].To == "queue/noted" && strings.Contains(es[i].Text, "沿用原人工批准") {
				found = &es[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("the inheritance audit is missing: %+v", es)
		}
		for _, want := range []string{r.Head, r.Review.Base, syn, vj.Base, "web", "web:basic:alice",
			"req-audit-inherit", "受保护路径差异与原候选一致"} {
			if !strings.Contains(found.Text, want) {
				t.Fatalf("the inheritance audit lost %q: %q", want, found.Text)
			}
		}
		if found.Candidate != syn || found.Audit == nil || found.Audit.Outcome != attemptNoted {
			t.Fatalf("the inheritance audit must bind the synthesis and outcome: %+v", found)
		}
		if len([]rune(found.Text)) > 401 || strings.ContainsAny(found.Text, "\r\n") {
			t.Fatalf("the inheritance audit must be bounded and single-line: len=%d %q", len([]rune(found.Text)), found.Text)
		}
	}
	check(deliveryAuditEvents(t, s, pr, "opaque"))
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	check(deliveryAuditEvents(t, s2, pr, "opaque"))
}

// A protected target branch gates the whole candidate: an approved candidate
// on a protected branch re-synthesized cleanly on an advanced baseline
// inherits the approval and merges without a second click.
func TestQueueProtectedTargetBranchInheritsCleanResynthesis667(t *testing.T) {
	s, f, pr, root := setup(t, false)
	pr.Manual = false
	pr.ProtectedBranches = []string{pr.Base}
	var err error
	if s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("a protected-branch candidate must wait for approval: %+v", f)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-branch-e2e"}); err != nil {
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
		t.Fatalf("the clean protected-branch synthesis must inherit and merge: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Delivery == nil || !d.Delivery.Authorized || d.Delivery.Approval == nil ||
		d.Delivery.Approval.Head != r.Head || d.Delivery.PR.Head != syn {
		t.Fatalf("the inherited delivery must keep the original trace on the synthesis: %+v", d.Delivery)
	}
}

// A synthesized queue candidate is never auto-authorized merely because no
// human gate covers it: with the neither-side-gated exception removed, a
// legacy/never-approved slot on an unprotected non-manual project parks for
// a fresh human approval after the mechanical re-verification. The ordinary
// non-synthesized auto-policy flow is unaffected.
func TestQueueSynthesizedUnapprovedUnprotectedNeedsFreshApproval667(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	// Fail closed: no auto-merge without an approval trace.
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("an unapproved synthesized candidate must not auto-merge: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != syn || d.Delivery.Approval != nil {
		t.Fatalf("the synthesized candidate must wait for a fresh approval: %+v %+v", d.Hold, d.Delivery)
	}
	// The fresh approval of the exact synthesis completes the delivery.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the fresh approval must merge the synthesized head: %+v", f)
	}
}

// A fresh human approval binds the exact synthesized head on its own
// synthesis baseline. When the target advances again before that approval
// can merge and the queue re-synthesizes the identical patch purely
// mechanically, the carried fresh approval is inherited — the derivation
// chain check accepts the trace bound to the carried synthesis itself,
// independently of the original model-review baseline, and the audit keeps
// the whole derivation. A trace bound to some other synthesis commit, or
// to the synthesis head with a baseline it was not approved on, still
// fails closed.
func TestQueueFreshApprovalOfSynthesisInheritsOnFurtherAdvance(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	// Two forced publish-time reparks: the inherited syntheses below must
	// each re-park on a further advance and still inherit the same fresh
	// approval, twice past the immediately prior synthesis binding.
	h := &reparkHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-origin"}); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	// Break the carried trace's provability so the first synthesis cannot
	// inherit the original approval and must earn a fresh one: exactly the
	// human decision this regression then carries forward.
	d := readDecisionOr(t, ctx, pr, "opaque")
	d.Lane.Approval.Head = "0123456789abcdef0123456789abcdef01234567"
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	syn1 := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn1)); err != nil {
		t.Fatal(err)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Hold != "approval" || d.Delivery.PR.Head != syn1 {
		t.Fatalf("the unprovable origin must leave the synthesis at the approval hold: %+v", d)
	}
	// The target moves again before the human decides, and the fresh
	// approval parks the carried synthesis for a further mechanical
	// re-verification, carrying the trace bound to the synthesis on its own
	// baseline.
	syn1Base := vj.Base
	advance(t, f, pr, "base0", "00")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn1,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-synth"}); err != nil {
		t.Fatalf("approving a candidate whose baseline moved must park it in the merge queue: %v", err)
	}
	// From here on the target always "moves" at publish time: every
	// inherited synthesis re-parks for one more pure advance. Two forced
	// reparks cover syn2 and syn3; syn4 publishes and merges.
	h.reparkN = 2
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "queue" || d.Lane == nil || d.Lane.Approval == nil ||
		d.Lane.Approval.Head != syn1 || d.Lane.Approval.Base != syn1Base {
		t.Fatalf("the approved synthesis must re-park with its own trace: %+v", d)
	}
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil || vj2.Head != syn1 || vj2.Base == syn1Base {
		t.Fatalf("the carried synthesis re-verifies on the moved tip: %+v %v", vj2, err)
	}
	syn2 := synth(t, pr, vj2.Base, syn1, j.Branch)
	if err := s.Finish(ctx, vj2.Claim, verifyResult(r, syn2)); err != nil {
		t.Fatal(err)
	}
	// The pure re-synthesis inherits the carried fresh approval: no second
	// human click — and the forced repark moves the target again, so the
	// next turn re-synthesizes once more past the immediately prior
	// synthesis binding.
	if f.merges != 0 {
		t.Fatalf("the forced repark must not merge yet: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "queue" || d.Lane == nil || d.Lane.Head != syn2 {
		t.Fatalf("the inherited synthesis must re-park for the further advance: %+v", d)
	}
	// The repark left the fixture PR record standing on the carried head;
	// the re-parked synthesis re-publishes it on the moved tip.
	advance(t, f, pr, "base0", "000")
	f.pr = p.PR{}
	vj3, err := s.Claim(ctx)
	if err != nil || vj3.Queue == nil || vj3.Head != syn2 || vj3.Base == vj2.Base {
		t.Fatalf("the second inherited synthesis re-verifies on the moved tip: %+v %v", vj3, err)
	}
	syn3 := synth(t, pr, vj3.Base, syn2, j.Branch)
	if err := s.Finish(ctx, vj3.Claim, verifyResult(r, syn3)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("the second forced repark must not merge yet: %+v", f)
	}
	advance(t, f, pr, "base0", "0000")
	f.pr = p.PR{}
	vj4, err := s.Claim(ctx)
	if err != nil || vj4.Queue == nil || vj4.Head != syn3 {
		t.Fatalf("the third inherited synthesis re-verifies on the moved tip: %+v %v", vj4, err)
	}
	syn4 := synth(t, pr, vj4.Base, syn3, j.Branch)
	if err := s.Finish(ctx, vj4.Claim, verifyResult(r, syn4)); err != nil {
		t.Fatal(err)
	}
	// Every pure re-synthesis after the fresh approval inherits that one
	// approval — through repeated advances, never re-asking the human.
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the final re-synthesis must inherit the carried fresh approval and merge: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if !d.Delivery.Authorized || d.Delivery.PR.Head != syn4 || d.Delivery.Approval == nil ||
		d.Delivery.Approval.Head != syn1 || d.Delivery.Approval.Base != syn1Base ||
		d.Delivery.Approval.RequestID != "req-synth" {
		t.Fatalf("the inherited trace must keep the exact approved synthesis binding: %+v", d.Delivery)
	}
	// The recorded model review is immutable: every inheritance leaves the
	// original review — its head, its baseline, its judgment — byte for
	// byte intact; no queue turn may rebind it to a synthesis baseline.
	if d.Delivery.Review.Head != r.Review.Head || d.Delivery.Review.Base != r.Review.Base ||
		d.Delivery.Review.Decision != r.Review.Decision || d.Delivery.Review.Message != r.Review.Message ||
		d.Delivery.Review.Digest != r.Review.Digest {
		t.Fatalf("the queue turn must never rewrite the recorded review: got %+v want %+v", d.Delivery.Review, r.Review)
	}
	// The derivation keeps the model-review origin distinct from the
	// carried approval provenance: the origin names the reviewed candidate,
	// the approval binding names the commit the human approved.
	if d.Delivery.Queue == nil || d.Delivery.Queue.Synth != syn4 || d.Delivery.Queue.Origin != r.Head ||
		d.Delivery.Queue.ApprovalHead != syn1 || d.Delivery.Queue.ApprovalBase != syn1Base {
		t.Fatalf("the derivation must keep origin and approval provenance distinct: %+v", d.Delivery.Queue)
	}
	// Every inheritance audit names the same single human approval — the
	// exact synthesized head and credentials — with the candidate it merged.
	inherited := map[string]bool{}
	for _, e := range deliveryAuditEvents(t, s, pr, "opaque") {
		if e.To == "queue/noted" && strings.Contains(e.Text, "沿用原人工批准") {
			inherited[e.Candidate] = true
			for _, want := range []string{syn1, syn1Base, "req-synth", "web:basic:alice", "免二次审批"} {
				if !strings.Contains(e.Text, want) {
					t.Fatalf("the inheritance audit for %s lost %q: %q", e.Candidate, want, e.Text)
				}
			}
		}
	}
	for _, syn := range []string{syn2, syn3, syn4} {
		if !inherited[syn] {
			t.Fatalf("the inheritance audit is missing the synthesized candidate %s: %+v", syn, inherited)
		}
	}
}
