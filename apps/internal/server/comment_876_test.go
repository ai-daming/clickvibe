package server

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A user comment carrying expected_wait_id (the web talk path reaches
// Server.Comment as an issue comment) is bound to the waiting instance the
// caller saw (#876), with the same refusal semantics as the Action guard:
// nil keeps legacy behavior, a replaced or unverifiable identity refuses
// before any external write.
func TestCommentRefusesStaleWaitIdentity(t *testing.T) {
	t.Parallel()
	t.Run("replaced id on a proposal wait", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.started(j.Claim); err != nil {
			t.Fatal(err)
		}
		propose(t, s, j.Claim, j.Digest, "work", "new body")
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
		d.Hold = "needs_input"
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		err = s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "answer",
			ExpectedWaitID: wsp("ask-2")})
		if err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("a replaced identity must refuse the comment: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 0 {
			t.Fatalf("no comment may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
		// The exact current identity passes and the comment lands.
		if err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "answer",
			ExpectedWaitID: wsp("ask-1")}); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("the bound comment must post exactly once: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("stale id on a questionless failure", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "answer",
			ExpectedWaitID: wsp("ask-old")})
		if err == nil || !strings.Contains(err.Error(), "待答复") {
			t.Fatalf("an unverifiable identity must refuse the comment: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 0 {
			t.Fatalf("no comment may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("explicit empty expectation with a live question refuses", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "部署到哪个环境？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "answer",
			ExpectedWaitID: wsp("")})
		if err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("an explicit no-wait expectation must refuse while a question waits: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("only the ask itself may be present, no user comment on refusal: %+v", f.comments[j.Issue.ID])
		}
		// The matching identity lets the answer through.
		if err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "answer",
			ExpectedWaitID: wsp("ask-1")}); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 2 {
			t.Fatalf("the bound answer must land: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("nil expectation keeps existing behavior", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "部署到哪个环境？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "answer"}); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 2 {
			t.Fatalf("a legacy caller must keep working: %+v", f.comments[j.Issue.ID])
		}
	})
}
