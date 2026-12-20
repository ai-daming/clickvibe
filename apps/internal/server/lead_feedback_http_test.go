package server

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestLeadHTTPFeedbackBoundToClaim(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	srv := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer srv.Close()
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "keep the previous implementation"}
	if err = s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	fb := node.NewClient(srv.URL, "key", j.Claim, t.TempDir())
	if msg, e := fb.Feedback(ctx); e != nil || !strings.Contains(msg, a.Text) {
		t.Fatal(e, msg)
	}
	if other, err := s.Claim(ctx); err != nil || other.Claim != "" {
		t.Fatal(other, err)
	}
	a.Action = "pause"
	if err = s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if msg, e := fb.Feedback(ctx); !errors.Is(e, node.ErrRevoked) || msg != "" {
		t.Fatal(e, msg)
	}
}

func TestLeadLaterReplyOverridesStaleStop(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "preserve fields"}
	if err = s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	prior, err := s.feedback(ctx, j.Claim)
	if err != nil {
		t.Fatal(err)
	}
	a.Text = "use a green icon"
	if err = s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	r := p.Result{Status: "needs_input", Summary: "which icon?", FeedbackDigest: p.FeedbackDigest(prior)}
	if err = s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || !strings.Contains(next.Feedback, a.Text) || !strings.Contains(next.Feedback, prior) {
		t.Fatal(next, err)
	}
}

func TestLeadReplyStillReopensWaitingForInput(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	if err = s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "which icon?"}); err != nil {
		t.Fatal(err)
	}
	if waiting, err := s.Claim(ctx); err != nil || waiting.Claim != "" {
		t.Fatal(err, waiting)
	}
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "use a green icon"}
	if err = s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || !strings.Contains(next.Feedback, a.Text) {
		t.Fatal(next, err)
	}
}
