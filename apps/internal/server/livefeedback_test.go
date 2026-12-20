package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestLiveFeedbackRevokedClaimCannotRead(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"pause", "cancel"} {
		t.Run(action, func(t *testing.T) {
			s, _, pr, _ := setup(t, false)
			ctx := t.Context()
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatal(err, j)
			}
			if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: action}); err != nil {
				t.Fatal(err)
			}
			if fb, err := s.feedback(ctx, j.Claim); !errors.Is(err, ErrStale) || fb != "" {
				t.Fatal(err, fb)
			}
		})
	}
}

func TestLiveFeedbackRequiresAcknowledgementBeforeMerge(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "use another approach"}
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.records != 0 || f.closes != 0 {
		t.Fatal(f)
	}
	second, err := s.Claim(ctx)
	if err != nil || second.Claim == "" {
		t.Fatal(err, second)
	}
	if !strings.Contains(second.Feedback, a.Text) || second.Head != r.Head {
		t.Fatal(second)
	}
	// Acknowledgement must include feedback that arrives during this claim too.
	a.Text = "preserve existing dates"
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	fb, err := s.feedback(ctx, second.Claim)
	if err != nil || !strings.Contains(fb, a.Text) {
		t.Fatal(err, fb)
	}
	r.FeedbackDigest = p.FeedbackDigest(fb)
	if err := s.Finish(ctx, second.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.records != 1 || f.closes != 1 {
		t.Fatal(f)
	}
}
