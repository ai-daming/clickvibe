package server

import (
	"context"
	"errors"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type checkError string

func (e checkError) CIState() string { return string(e) }
func (e checkError) Error() string   { return "checks: " + string(e) }

type gated struct {
	*fixture
	state string
	lost  bool
}

func (g *gated) Merge(ctx context.Context, pr p.PR) error {
	if g.state != "" {
		return checkError(g.state)
	}
	return g.fixture.Merge(ctx, pr)
}
func (g *gated) RecordReview(ctx context.Context, pr p.PR, r p.Review) error {
	_ = g.fixture.RecordReview(ctx, pr, r)
	if g.lost {
		return errors.New("lost receipt")
	}
	return nil
}
func (g *gated) ReviewRecorded(context.Context, p.PR, p.Review) (bool, error) {
	return g.records > 0, nil
}
func TestHostedCheckRetryIsNotASecondAttempt(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts["demo"] = gate
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal("bypassed hosted checks")
	}
	if j, e := s.Claim(t.Context()); e != nil || j.Claim != "" {
		t.Fatal(e, j)
	}
	gate.state = ""
	// The pending wait armed its next automatic retry; the simulated clock
	// moves to it. Nothing else changes.
	real := s.now
	s.now = func() time.Time { return real().Add(time.Minute) }
	if j, e := s.Claim(t.Context()); e != nil || j.Claim != "" {
		t.Fatal(e, j)
	}
	if f.merges != 1 || f.records != 1 || !f.issues[0].Closed {
		t.Fatal(f)
	}
}

func TestApprovalCardFollowsDeferredChecks(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{"", "failed"} {
		t.Run("checks_"+verdict, func(t *testing.T) {
			s, f, pr, root := setup(t, true)
			gate := &gated{fixture: f, state: "pending"}
			s.hosts[pr.Name] = gate
			ctx := t.Context()
			j, r := ready(t, s)
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatal(err)
			}
			a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "original-card"}
			if err := s.Act(ctx, a); err != nil {
				t.Fatal(err)
			}
			it, err := s.Item(ctx, pr.Name, j.Issue.ID)
			if err != nil || it.Status != "blocked" || it.PR.Merged {
				t.Fatal(err, it)
			}
			// The requester must not have to press approve again, even after a restart.
			s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: gate}, true)
			if err != nil {
				t.Fatal(err)
			}
			messages := make(chan p.Comment, 3)
			s.OnIssueMessage(func(it p.Item, c p.Comment) {
				if it.Issue.ID != j.Issue.ID || it.PR.Merged != (verdict == "") || it.Status == "blocked" {
					t.Errorf("wrong receipt: %+v", it)
				}
				messages <- c
			})
			bump := func(d time.Duration) {
				real := s.now
				s.now = func() time.Time { return real().Add(d) }
			}
			for i, state := range []string{"pending", verdict} {
				gate.state = state
				if i > 0 {
					// The CI-pending wait armed its next automatic retry; the
					// simulated clock moves to it. Nothing else changes.
					bump(time.Minute)
				}
				if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
					t.Fatal(err, job)
				}
			}
			c := nextNotice(t, messages)
			if c.Role != "server" || c.ID != a.RequestID || (verdict == "") != (f.merges == 1 && f.closes == 1) {
				t.Fatal(c, f)
			}
		})
	}
}
func TestReadBackReviewLostReceipt(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	s.hosts["demo"] = &gated{fixture: f, lost: true}
	j, r := ready(t, s)
	_ = s.Finish(t.Context(), j.Claim, r)
	_, _ = s.Claim(t.Context())
	if f.merges != 1 || f.records != 1 {
		t.Fatal(f)
	}
}
func TestPartialKeepsIssueOpenAndNextBranchDistinct(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	if err := s.Act(ctx, p.Action{Action: "partial", Text: "manual check pending", Issue: "opaque", Project: "demo"}); err != nil {
		t.Fatal(err)
	}
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatal(f)
	}
	if err := s.Act(ctx, p.Action{Action: "resume", Issue: "opaque", Project: "demo"}); err != nil {
		t.Fatal(err)
	}
	f.pr = p.PR{}
	j2, e := s.Claim(ctx)
	if e != nil || j2.Claim == "" || j2.Branch == j.Branch {
		t.Fatal(j2, e)
	}
}
func TestCurrentLeaseSurvivesServerRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, dir := setup(t, false)
	j, _ := ready(t, s)
	second, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if v, e := second.Claim(t.Context()); e != nil || v.Claim != "" {
		t.Fatal(e, v)
	}
	if owner, e := second.current(j.Claim, true); e != nil || owner.Issue.ID != j.Issue.ID {
		t.Fatal(e, owner)
	}
}
