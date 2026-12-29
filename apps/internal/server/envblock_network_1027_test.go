package server

// Issue #1027, workstream A acceptance: a real network failure reaching a
// dependency source — the claim scan's lost issue read, the queue head's
// lost acceptance read, the merge gate's lost hosted-CI read — projects
// the original page's EnvBlock as network_error, never as a proved
// missing gap, and recovers through the existing backoff: the block and
// its reason disappear when the round re-drives. Every failure here is
// produced through the real entry the way production arms it — the typed
// transient marker at the fake host's own read, judged only through
// p.IsTransient at the arm sites — and every projection is read through
// the same Items/Item route the page uses. Non-network waits (a genuine
// hosted-CI pending verdict, a proved missing gap) keep their own
// rendering: no wording classifies anything.

import (
	"context"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestEnvClaimNetworkLostIssueRead proves the ordinary claim entry: a
// typed transient failure of the claim scan's dependency read arms the
// claim wait over the real Claim entry, the page projects a recoverable
// claim-stage network_error block with the bounded redacted cause and no
// re-verify offer, a genuine hosted-CI verdict never projects one, and
// the recovered scan clears the block and dispatches again.
func TestEnvClaimNetworkLostIssueRead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h, _ := envClaimWeb(t, s, false)
	ctx := t.Context()

	// Before anything fails, a claimable issue carries no block at all.
	s.hosts[pr.Name] = &waitGet{fixture: f, failNext: 1}
	if j0, err := s.Claim(ctx); err != nil || j0.Claim != "" {
		t.Fatalf("a lost claim read must dispatch nothing: %+v %v", j0, err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "claim" {
		t.Fatalf("the lost claim read must arm the claim wait: %+v", d.Wait)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	b := it.EnvBlock
	if b == nil || b.Stage != p.EnvBlockStageClaim || b.Kind != p.EnvBlockNetwork {
		t.Fatalf("the lost claim read must project a claim-stage network block, got %+v", b)
	}
	if b.Detail == "" || !b.Recoverable {
		t.Fatalf("the network block must carry the bounded cause and the automatic recovery, got %+v", b)
	}
	if b.Reverify != nil || len(b.Conditions) != 0 {
		t.Fatalf("the backoff owns the recovery: no re-verify offer, no gap conditions: %+v", b)
	}
	if b.Detail != d.Wait.Reason {
		t.Fatalf("the detail must be the armed wait's own bounded cause: %q vs %q", b.Detail, d.Wait.Reason)
	}

	// The existing backoff owns the recovery: after the wait comes due the
	// scan re-drives, the round delivers, and the page loses the block with
	// its reason.
	s.hosts[pr.Name] = f
	advanceClock(t, s, waitBackoff(1, "claim")+time.Minute)
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatalf("the due claim re-takes the issue: %+v %v", j2, err)
	}
	head := seed.head
	if j2.Base != seed.base {
		head = gitTest(t, j2.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j2.Base, "-m", "candidate")
	}
	gitTest(t, j2.Project.Path, "update-ref", "refs/heads/"+j2.Branch, head)
	if err := s.Finish(ctx, j2.Claim, p.Result{Status: "ready", Summary: "done", Head: head,
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j2.Base, Digest: j2.Digest}}); err != nil {
		t.Fatalf("the recovered round must deliver: %v", err)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Wait != nil {
		t.Fatalf("the delivered round must clear the wait: %+v", d.Wait)
	}
	if it := envClaimItem(t, h); it.EnvBlock != nil {
		t.Fatalf("a recovered issue must lose the network block, got %+v", it.EnvBlock)
	}

	// A genuine hosted-CI pending verdict is a successful read, not a
	// network fault: it never projects a network block.
	d = readDecisionOr(t, ctx, pr, "opaque")
	if err := s.armCIWait(ctx, pr, p.Issue{ID: "opaque"}, &d, "hosted CI 仍在运行"); err != nil {
		t.Fatal(err)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if it.EnvBlock != nil {
		t.Fatalf("a genuine CI verdict is not a network block, got %+v", it.EnvBlock)
	}
}

// TestEnvQueueNetworkLostAcceptanceRead proves the queue entry: a typed
// transient failure of the re-verification's acceptance read parks the
// head through the real Finish path, the page projects a queue-stage
// recoverable network_error block — distinct from the queue gap's missing
// block — and the due pass re-dispatches, clearing the block with the
// wait.
func TestEnvQueueNetworkLostAcceptanceRead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h, _ := envClaimWeb(t, s, false)
	ctx := t.Context()
	j, r := parkReworkWithStandingPR(t, s, f, pr)
	standing := f.pr
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.PriorPR != standing {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	// The acceptance read-back fails transiently before anything publishes.
	s.hosts[pr.Name] = &transientLookup{fixture: f, failNext: 1}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "queue" {
		t.Fatalf("the lost acceptance read must arm the queue wait: %+v", d.Wait)
	}
	it := envClaimItem(t, h)
	b := it.EnvBlock
	if b == nil || b.Stage != p.EnvBlockStageQueue || b.Kind != p.EnvBlockNetwork || !b.Recoverable {
		t.Fatalf("the lost acceptance read must project a recoverable queue-stage network block, got %+v", b)
	}
	if b.Reverify != nil || len(b.Conditions) != 0 {
		t.Fatalf("the backoff owns the recovery: no re-verify offer, no gap conditions: %+v", b)
	}
	// The due pass re-dispatches the synthesis: the wait and the block are
	// both gone, and the round delivers as before.
	advanceClock(t, s, waitBackoff(1, "queue")+time.Minute)
	s.hosts[pr.Name] = f
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil {
		t.Fatalf("the due pass re-dispatches the re-verification: %+v %v", vj2, err)
	}
	if err := s.Finish(ctx, vj2.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the re-verified candidate must deliver: %+v", f)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Wait != nil {
		t.Fatalf("the delivered round must clear the wait: %+v", d.Wait)
	}
	if it := envClaimItem(t, h); it.EnvBlock != nil {
		t.Fatalf("a re-dispatched round must lose the network block, got %+v", it.EnvBlock)
	}
}

// TestEnvClaimNetworkHostedGateFault proves the hosted gate's lost read:
// the checks-kind fault wait — a real hosted-CI read lost before any
// write — projects the claim-stage network block on the same page, keeps
// no false gap facts, and disappears when the recovered pass re-enters
// the gate.
func TestEnvClaimNetworkHostedGateFault(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	h.transientN = 1
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("a typed transient gate read waits instead of failing: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "checks" || !d.Wait.Fault {
		t.Fatalf("the lost gate read must arm the checks fault wait: %+v", d.Wait)
	}
	it := envClaimSelfItem(t, s, pr, j.Issue.ID)
	b := it.EnvBlock
	if b == nil || b.Stage != p.EnvBlockStageClaim || b.Kind != p.EnvBlockNetwork || !b.Recoverable {
		t.Fatalf("the gate fault must project a recoverable claim-stage network block, got %+v", b)
	}
	if b.Reverify != nil || len(b.Conditions) != 0 || len(b.Commands) != 0 {
		t.Fatalf("a read fault carries no gap facts and no re-verify offer: %+v", b)
	}
	// The recovered pass re-enters the gate: the fault and the block are
	// gone, the candidate rests at the approval hold.
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	h.verdict = ""
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait != nil || d.Hold != "approval" {
		t.Fatalf("the recovered pass must open the approval hold without the fault: %+v", d)
	}
	if it := envClaimSelfItem(t, s, pr, j.Issue.ID); it.EnvBlock != nil {
		t.Fatalf("a recovered gate must lose the network block, got %+v", it.EnvBlock)
	}
}

// envClaimSelfItem reads one issue's projected item through the Server's
// own Item route.
func envClaimSelfItem(t *testing.T, s *Server, pr p.Project, id string) p.Item {
	t.Helper()
	it, err := s.Item(context.Background(), pr.Name, id)
	if err != nil {
		t.Fatal(err)
	}
	return it
}
