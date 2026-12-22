package server

import (
	"context"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRecoveredCandidateCanReplacePriorReviewedVersion(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	j, r := ready(t, s)
	if e := s.Finish(t.Context(), j.Claim, r); e != nil {
		t.Fatal(e)
	}
	request := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "update it"}
	if e := s.Act(t.Context(), request); e != nil {
		t.Fatal(e)
	}
	// A worker updated its local branch, but died before sending the result.
	r.Head = gitTest(t, pr.Path, "commit-tree", gitTest(t, pr.Path, "rev-parse", "HEAD^{tree}"), "-p", r.Head, "-m", "new")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, r.Head)
	r.Review.Head = r.Head
	second, err := s.Claim(t.Context())
	if err != nil || second.Head != r.Head {
		t.Fatal(err, second)
	}
	if err = s.Finish(t.Context(), second.Claim, r); err != nil || f.pr.Head != r.Head {
		t.Fatal(err, f.pr)
	}
}
func TestCancelledCannotBeReopenedByReply(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	a := p.Action{Project: pr.Name, Issue: "opaque", Action: "cancel"}
	if e := s.Act(t.Context(), a); e != nil {
		t.Fatal(e)
	}
	a.Action = "reply"
	a.Text = "old delayed message"
	if e := s.Act(t.Context(), a); e == nil {
		t.Fatal("revived cancelled issue")
	}
	if j, e := s.Claim(t.Context()); e != nil || j.Claim != "" {
		t.Fatal(j, e)
	}
}
func TestBaselineAdvanceQueuesNewReview(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts["demo"] = gate
	j, r := ready(t, s)
	if e := s.Finish(t.Context(), j.Claim, r); e != nil {
		t.Fatal(e)
	}
	f.base = gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "new base")
	f.base = gitTest(t, pr.Path, "rev-parse", "HEAD")
	gate.state = ""
	// The pending wait's first retry backs off a positive interval; the
	// simulated clock moves to it.
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	if _, e := s.Claim(t.Context()); e != nil {
		t.Fatal(e)
	}
	next, e := s.Claim(t.Context())
	if e != nil || next.Claim == "" || next.Head != r.Head || next.Base != f.base || f.merges != 0 {
		t.Fatal(e, next)
	}
}

func TestFinishUsesReviewedBranchTip(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"updated", "stale review", "missing upstream", "changed again"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			j, r := ready(t, s)
			gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "upstream")
			f.base = gitTest(t, pr.Path, "rev-parse", "HEAD")
			if scenario != "missing upstream" {
				r.Head = gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", r.Head, "-p", f.base, "-m", "integrate")
				gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, r.Head)
				r.Review.Head = r.Head
			}
			if scenario != "stale review" {
				r.Review.Base = f.base
			}
			if scenario == "changed again" {
				gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "after review")
				f.base = gitTest(t, pr.Path, "rev-parse", "HEAD")
			}
			err := s.Finish(t.Context(), j.Claim, r)
			if scenario == "updated" {
				if err != nil || f.merges != 1 || f.pr.Base != f.base || f.pr.Head != r.Head {
					t.Fatal(err, f.pr, f.merges)
				}
				return
			}
			if f.pr.ID != "" || f.merges != 0 {
				t.Fatal("published stale or unreviewed result", err, f.pr)
			}
			if scenario == "missing upstream" {
				if err == nil {
					t.Fatal("candidate does not contain its reviewed base")
				}
				return
			}
			if err != nil {
				t.Fatal("target moved during review, should continue with saved work", err)
			}
			next, err := s.Claim(t.Context())
			if err != nil || next.Claim == "" || next.Head != r.Head || next.Base != f.base {
				t.Fatal("did not hand saved work and latest branch back to Lead", next, err)
			}
		})
	}
}

type advancingHost struct {
	*fixture
	atPublish bool
	next      string
}

func (h advancingHost) Publish(ctx context.Context, i p.Issue, branch, head, base, summary string) (p.PR, error) {
	if h.atPublish {
		h.base = h.next
		return p.PR{}, p.ErrBaseChanged
	}
	return h.fixture.Publish(ctx, i, branch, head, base, summary)
}

func (h advancingHost) Merge(context.Context, p.PR) error {
	h.base = h.next
	return p.ErrBaseChanged
}

func TestAdvanceJustBeforeWriteKeepsWork(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"publish", "merge"} {
		t.Run(phase, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			j, r := ready(t, s)
			gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "parallel work")
			s.hosts[pr.Name] = advancingHost{f, phase == "publish", gitTest(t, pr.Path, "rev-parse", "HEAD")}
			if err := s.Finish(t.Context(), j.Claim, r); err != nil {
				t.Fatal(err)
			}
			next, err := s.Claim(t.Context())
			if err != nil || next.Claim == "" || next.Head != r.Head || next.Base != f.base || f.closes != 0 || f.merges != 0 {
				t.Fatal("expected saved candidate on updated branch", err, next, f)
			}
		})
	}
}

// A manual approval of a candidate whose target advanced parks it in the
// merge queue for a mechanical re-verification (#664): a normal accepted
// outcome, and the next claim is that re-verification on the moved branch.
func TestManualApprovalAfterAdvanceEntersMergeQueue664(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "advance")
	f.base = gitTest(t, pr.Path, "rev-parse", "HEAD")
	if err := s.Act(t.Context(), p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatalf("approving into the merge queue must succeed: %v", err)
	}
	next, err := s.Claim(t.Context())
	if err != nil || next.Head != r.Head || next.Base != f.base || f.merges != 0 || f.closes != 0 {
		t.Fatal(err, next, f)
	}
}
