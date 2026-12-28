package server

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestPolicyRefreshWhileWaiting(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts["demo"] = gate
	j, r := ready(t, s)
	if e := s.Finish(t.Context(), j.Claim, r); e != nil {
		t.Fatal(e)
	}
	gate.state = ""
	pr.Manual = true
	changed, e := New(root, []p.Project{pr}, map[string]p.Host{"demo": gate}, true)
	if e != nil {
		t.Fatal(e)
	}
	// The pending wait's first retry backs off a positive interval like
	// every wait; the restarted clock moves to it.
	real := s.now
	changed.now = func() time.Time { return real().Add(waitBackoff(1, "checks") + time.Minute) }
	if got, e := changed.Claim(t.Context()); e != nil || got.Claim != "" || f.merges != 0 {
		t.Fatal(e, got, f.merges)
	}
	items, e := changed.Items(t.Context(), "demo")
	if e != nil || items[0].Status != "available" || items[0].Progress.NeedsAction || items[0].Detail != deliveryRulesChanged {
		t.Fatal(e, items)
	}
}
func TestFailedChecksReturnToLeadAfterRework(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gate := &gated{fixture: f, state: "failed"}
	s.hosts["demo"] = gate
	j, r := ready(t, s)
	if e := s.Finish(t.Context(), j.Claim, r); e != nil {
		t.Fatal(e)
	}
	next, e := s.Claim(t.Context())
	if e != nil || next.Claim == "" || next.Head != r.Head || !strings.Contains(next.Feedback, "failed") {
		t.Fatal(e, next)
	}
	// The same check can still fail after a new commit. Let Lead decide how to proceed.
	newHead := gitTest(t, next.Project.Path, "commit-tree", gitTest(t, next.Project.Path, "rev-parse", "HEAD^{tree}"), "-p", r.Head, "-m", "rework")
	gitTest(t, next.Project.Path, "update-ref", "refs/heads/"+j.Branch, newHead)
	r.Review.Head = newHead
	r.Head = newHead
	if e := s.Finish(t.Context(), next.Claim, r); e != nil {
		t.Fatal(e)
	}
	if attempt, e := s.Claim(t.Context()); e != nil || attempt.Claim == "" || attempt.Head != newHead || !strings.Contains(attempt.Feedback, "failed") || f.merges != 0 || f.closes != 0 {
		t.Fatal(attempt, e)
	}
}
func TestLocalPauseBeforeMergeDoesNotLoseApproval(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, true)
	j, r := ready(t, s)
	if e := s.Finish(t.Context(), j.Claim, r); e != nil {
		t.Fatal(e)
	}
	if e := s.Act(t.Context(), p.Action{Action: "pause", Project: "demo", Issue: j.Issue.ID}); e != nil {
		t.Fatal(e)
	}
	if e := s.Act(t.Context(), p.Action{Action: "resume", Project: "demo", Issue: j.Issue.ID}); e != nil {
		t.Fatal(e)
	}
	if attempt, e := s.Claim(t.Context()); e != nil || attempt.Claim != "" || f.merges != 0 {
		t.Fatal("must go back to approval", attempt, e)
	}
	if e := s.Act(t.Context(), p.Action{Action: "approve", Project: "demo", Issue: j.Issue.ID, Head: r.Head}); e != nil || f.merges != 1 {
		t.Fatal(e, f.merges)
	}
}
