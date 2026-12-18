package server

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestRecoveredCandidateCanReplacePriorReviewedVersion(t *testing.T) {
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
	if _, e := s.Claim(t.Context()); e != nil {
		t.Fatal(e)
	}
	next, e := s.Claim(t.Context())
	if e != nil || next.Claim == "" || next.Head != r.Head || next.Base != f.base || f.merges != 0 {
		t.Fatal(e, next)
	}
}
