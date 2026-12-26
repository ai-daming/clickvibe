package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A stale wait identity on a Web reply is a locally decidable conflict: the
// Server answers the reply-guard sentinel so transports map it to 409
// (refresh and re-decide) and never to a 503 unknown outcome — nothing was
// written. A non-web caller keeps the plain refusal, and the direct
// comment entry (the talk issue branch's note path) carries the same
// sentinel, so the connector can distinguish a stale note from a write
// whose outcome is unknown.
func TestStaleWaitRefusalCarriesReplyConflictSentinel(t *testing.T) {
	t.Parallel()
	t.Run("web reply: stale identity is a conflict sentinel", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("ask-old")})
		if !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("a stale web reply must map to ErrReplyConflict (409): %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 0 {
			t.Fatalf("nothing may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("non-web reply keeps the plain refusal", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "feishu", ExpectedWaitID: wsp("ask-old")})
		if err == nil || errors.Is(err, p.ErrReplyConflict) || !strings.Contains(err.Error(), "待答复") {
			t.Fatalf("a non-web caller must keep the plain refusal unchanged: %v", err)
		}
	})
	t.Run("current identity still processes exactly the live instance", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "部署到哪个环境？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "生产",
			Source: "web", ExpectedWaitID: wsp("ask-1"), RequestID: "web-r1"}); err != nil {
			t.Fatalf("the exact current identity must be accepted: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 2 { // the lead question + the answer
			t.Fatalf("the live question's answer must land: %+v", f.comments[j.Issue.ID])
		}
		// A later retry of the same request reconciles as done, never
		// writes again, and a replaced identity never clears the new round.
	})
	t.Run("note path: stale wait identity is a conflict sentinel", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "部署到哪个环境？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		stale := "ask-0"
		err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "留言", RequestID: "note-1", ExpectedWaitID: &stale})
		if !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("a stale note must map to ErrReplyConflict (409): %v", err)
		}
		unknown := "note-2"
		err = s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "留言2", RequestID: unknown, ExpectedWaitID: wsp("ask-1")})
		if err != nil {
			t.Fatalf("the exact current identity must let a note through: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 2 { // lead question + 留言2 only
			t.Fatalf("only the matching note may be written: %+v", f.comments[j.Issue.ID])
		}
	})
}
