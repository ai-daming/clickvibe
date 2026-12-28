package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// transientGetHost marks the fixture's read failures transient, the way
// real hosts classify network failures.
type transientGetHost struct {
	*fixture
}

func (h *transientGetHost) Get(ctx context.Context, id string) (p.Issue, error) {
	i, err := h.fixture.Get(ctx, id)
	if err != nil {
		return i, transientRead{err}
	}
	return i, nil
}

type transientRead struct{ error }

func (transientRead) Transient() bool { return true }
func (e transientRead) Unwrap() error { return e.error }

// #971: while a body proposal is pending, the claim sweep — fresh claims and
// expired-lease takeover alike — must not dispatch a new team for the same
// issue. The ordinary reply and the proposal decision stay independent, and
// other eligible work keeps claiming.

func TestClaim971ProposalBlocksFreshClaimOtherWorkProceeds(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	// A second eligible issue, enrolled after the first, so the sweep has
	// somewhere legitimate to go.
	later := time.Now().UTC().Add(time.Minute)
	f.issues = append(f.issues, p.Issue{ID: "other", Title: "work", Body: "goal", CreatedAt: later})
	// A live proposal on the first issue: base matches the platform version.
	injectProposal(t, s, pr, "opaque", digest(f.issues[0]), "new body", "")

	j, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j.Claim == "" || j.Issue.ID != "other" {
		t.Fatalf("pending proposal must not dispatch its issue, next eligible work must claim: %+v %v", j, err)
	}
	// No wait was armed and the proposal still decides the issue.
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait != nil || d.Proposal == nil {
		t.Fatalf("blocked claim must stay silent: wait %+v proposal %+v", d.Wait, d.Proposal)
	}

	// After the proposal is rejected, the original version governs and the
	// issue claims again.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "reject_body", Digest: d.Proposal.ID, RequestID: "web-rej-971"}); err != nil {
		t.Fatal(err)
	}
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" || j2.Issue.ID != "opaque" {
		t.Fatalf("issue must reclaim after rejection: %+v %v", j2, err)
	}
	// The resumed job carries the original body and its digest.
	if j2.Issue.Body != f.issues[0].Body || j2.Digest != digest(f.issues[0]) {
		t.Fatalf("rejected proposal must resume on the original version: body %q digest %q", j2.Issue.Body, j2.Digest)
	}
}

func TestClaim971ExpiredLeaseTakeoverStopsLooping(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	var noticesMu sync.Mutex
	notices := 0
	s.OnIssueMessage(func(_ p.Item, _ p.Comment) {
		noticesMu.Lock()
		notices++
		noticesMu.Unlock()
	})
	j, r := ready(t, s)
	// The Lead proposes; an ordinary reply ends the question but leaves the
	// proposal undecided (#951).
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "收到，稍后决定"}); err != nil {
		t.Fatal(err)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil {
		t.Fatal("proposal must survive the ordinary reply")
	}
	// Reproduce #951: the ready candidate is refused at delivery while the
	// proposal is undecided, before any merge.
	err := s.Finish(ctx, j.Claim, r)
	if err == nil || !strings.Contains(err.Error(), "正文修改提案") {
		t.Fatalf("pending proposal must block delivery: %v", err)
	}
	if f.merges != 0 {
		t.Fatalf("blocked delivery must not merge: %d", f.merges)
	}
	// Let the lease expire.
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Minute)
	s.leases.Unlock()

	noticeCount := func() int {
		noticesMu.Lock()
		defer noticesMu.Unlock()
		return notices
	}
	before := noticeCount()
	le := len(leaseFiles(t, root))
	for i := 0; i < 3; i++ {
		job, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if job.Claim != "" {
			t.Fatalf("expired takeover must not redispatch the issue under a pending proposal (scan %d): %+v", i, job)
		}
	}
	if after := noticeCount(); after != before {
		t.Fatalf("expired scans must not raise notices: %d -> %d", before, after)
	}
	if got := len(leaseFiles(t, root)); got != le {
		t.Fatalf("blocked scans must not churn leases: %d -> %d", le, got)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil || d.Proposal == nil {
		t.Fatalf("expired scan must stay silent: wait %+v proposal %+v", d.Wait, d.Proposal)
	}

	// Rejecting restores the original version; the issue is handed out again
	// through the expired tier.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: d.Proposal.ID, RequestID: "web-rej-971b"}); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim == "" || job.Issue.ID != j.Issue.ID {
		t.Fatalf("issue must resume after rejection: %+v %v", job, err)
	}
}

func TestClaim971AdoptResumesOnNewBody(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "adopted body")
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Minute)
	s.leases.Unlock()
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatalf("pending proposal must block the takeover: %+v %v", job, err)
	}
	id := openProposalID(t, s, pr, j.Issue.ID)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "adopt_body", Digest: id, RequestID: "web-adopt-971"}); err != nil {
		t.Fatal(err)
	}
	if f.issues[0].Body != "adopted body" {
		t.Fatalf("adopt must apply the new body: %q", f.issues[0].Body)
	}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim == "" || job.Issue.ID != j.Issue.ID {
		t.Fatalf("issue must resume on the new body: %+v %v", job, err)
	}
	// The resumed job carries the adopted body and its digest.
	if job.Issue.Body != f.issues[0].Body || job.Digest != digest(f.issues[0]) {
		t.Fatalf("adoption must resume on the new version: body %q digest %q", job.Issue.Body, job.Digest)
	}
}

func TestClaim971ApplyingAndStaleProposals(t *testing.T) {
	t.Parallel()
	t.Run("applying blocks", func(t *testing.T) {
		t.Parallel()
		s, f, pr, _ := setup(t, false)
		later := time.Now().UTC().Add(time.Minute)
		f.issues = append(f.issues, p.Issue{ID: "other", Title: "work", Body: "goal", CreatedAt: later})
		// Unverified write outcome: the status keeps the gate closed even
		// though the base still matches.
		injectProposal(t, s, pr, "opaque", digest(f.issues[0]), "new body", "applying")
		job, err := s.Claim(t.Context())
		if err != nil || job.Claim == "" || job.Issue.ID != "other" {
			t.Fatalf("applying proposal must block its issue: %+v %v", job, err)
		}
	})
	t.Run("stale proposal does not block", func(t *testing.T) {
		t.Parallel()
		s, f, pr, _ := setup(t, false)
		// An external edit moves the platform body on; the proposal is bound
		// to the dead earlier version and cannot decide the current basis.
		injectProposal(t, s, pr, "opaque", digest(f.issues[0]), "new body", "")
		f.issues[0].Body = "externally edited"
		job, err := s.Claim(t.Context())
		if err != nil || job.Claim == "" || job.Issue.ID != "opaque" {
			t.Fatalf("stale proposal must not block the current version: %+v %v", job, err)
		}
		// The dispatch carries the externally edited version, not the proposal.
		if job.Issue.Body != "externally edited" || job.Digest != digest(f.issues[0]) {
			t.Fatalf("stale proposal must not leak its body: body %q digest %q", job.Issue.Body, job.Digest)
		}
	})
}

func TestClaim971ReadFailureKeepsProposalPending(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	propID := injectProposal(t, s, pr, "opaque", digest(f.issues[0]), "new body", "")
	// A transient read failure: the claim waits, it never decides the
	// proposal from an unreadable version.
	f.failGet = 1
	fh := &transientGetHost{fixture: f}
	orig := s.hosts[pr.Name]
	s.hosts[pr.Name] = fh
	if _, err := s.Claim(ctx); err != nil {
		t.Fatalf("a failed read must wait, not fail the scan: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Proposal == nil {
		t.Fatal("an unreadable version must never count as the proposal being resolved")
	}
	if d.Wait == nil {
		t.Fatal("the failed claim read must arm its transient wait")
	}
	// #1006/F2: the real Server.Item projection overlaps the armed claim
	// wait with the independent pending proposal; the console must retain
	// the proposal's decision entry while the wait itself adds no manual item.
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatalf("Item must read the armed wait with the pending proposal: %v", err)
	}
	if it.Status != "blocked" || it.WaitKind != "claim" {
		t.Fatalf("armed claim wait projection: status=%q wait_kind=%q", it.Status, it.WaitKind)
	}
	if it.Proposal == nil || it.Proposal.ID != propID {
		t.Fatalf("Item must carry the same pending proposal token %q: %+v", propID, it.Proposal)
	}
	f.failGet = 0
	s.hosts[pr.Name] = orig
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("recovered read must keep the pending proposal blocking: %+v %v", job, err)
	}
}

func TestClaim971RestartStillRecognizesProposal(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	later := time.Now().UTC().Add(time.Minute)
	f.issues = append(f.issues, p.Issue{ID: "other", Title: "work", Body: "goal", CreatedAt: later})
	injectProposal(t, s, pr, "opaque", digest(f.issues[0]), "new body", "")
	// A fresh Server over the same root: the proposal lives in the record.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s2.indexMu.Lock()
		s2.dropLogIndexLocked()
		s2.indexMu.Unlock()
	})
	job, err := s2.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if job.Claim == "" || job.Issue.ID != "other" {
		t.Fatalf("restart must still recognize the pending proposal: %+v %v", job, err)
	}
}
