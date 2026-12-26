package server

import (
	"errors"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #950 wave 2: a free-text explicit reply whose expected_wait_id
// matched the running Team's actual question records that verified
// QuestionID on the delivered host comment, and the shared postComment
// guard releases exactly that question — the same path a direct
// Comment.QuestionID answer takes. The host thread therefore carries the
// auditable answer target, and both explicit-answer entries share one
// dedup: a retry whose response was lost reads the thread facts first and
// never writes twice, conflicts, or misreports a delivered answer as stale.
func TestFreeTextReplyWritesVerifiedQuestionID(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q1", Role: "lead",
		Text: "用哪个方案？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	comments := func() []p.Comment { return f.comments[j.Issue.ID] }

	// The bound free-text reply writes the verified live question identity
	// onto its user comment and clears exactly that question.
	bound := "q1"
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "用 B", RequestID: "r2", ExpectedWaitID: &bound}); err != nil {
		t.Fatal(err)
	}
	cs := comments()
	if len(cs) != 2 {
		t.Fatalf("comments = %d, want 2: %+v", len(cs), cs)
	}
	if cs[1].QuestionID != "q1" || cs[1].RequestID != "r2" || cs[1].Role != "user" {
		t.Fatalf("delivered comment must carry the verified question: %+v", cs[1])
	}
	if it, err := s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.QuestionID != "" {
		t.Fatalf("bound reply must clear its question: %v %+v", err, it)
	}

	// A retry of the same request whose response was lost: the thread facts
	// show the delivered answer, so the replay is idempotent success — no
	// second write, no conflict, despite the stored server-derived
	// QuestionID and the unbound retry.
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "用 B", RequestID: "r2", ExpectedWaitID: &bound, Source: "web"}); err != nil {
		t.Fatalf("lost-response retry must reconcile against the thread: %v", err)
	}
	if len(comments()) != 2 {
		t.Fatalf("retry must not write a second comment: %+v", comments())
	}
}

// A free-text reply bound to a hold's result wait identity (no running
// Team question) stays unbound: it records no QuestionID and releases no
// lease question through this path.
func TestFreeTextReplyHoldWaitStaysUnbound(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	// Park the issue on a needs_input result hold with a verified wait ID.
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Hold = "needs_input"
	d.Detail = string(p.ResultNeedsInput) + ": 等待选型"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	wait := proposalWaitID(&d)
	if wait == "" {
		t.Skip("fixture exposes no result wait identity")
	}
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "先按 A 做", RequestID: "r-hold", ExpectedWaitID: &wait}); err != nil {
		t.Fatal(err)
	}
	cs := f.comments[j.Issue.ID]
	if len(cs) == 0 {
		t.Fatal("reply must land as a comment")
	}
	last := cs[len(cs)-1]
	if last.RequestID != "r-hold" || last.QuestionID != "" {
		t.Fatalf("hold-bound reply must stay unbound: %+v", last)
	}
}

// The direct Comment.QuestionID entry shares the Act entry's dedup: a
// retry whose response was lost reads the thread first (idempotent
// success, no second write), the same request ID bound to different
// content conflicts, and an unreadable thread keeps the outcome unknown
// without writing anything.
func TestCommentAnswerReplaySharesDedup(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q1", Role: "lead",
		Text: "选哪个？", NeedsInput: true, Options: []string{"A", "B"}}); err != nil {
		t.Fatal(err)
	}
	ans := p.Comment{Role: "user", Text: "B", RequestID: "ans-1", QuestionID: "q1"}
	if err := s.Comment(ctx, pr.Name, j.Issue.ID, ans); err != nil {
		t.Fatal(err)
	}
	if len(f.comments[j.Issue.ID]) != 2 {
		t.Fatalf("comments = %d, want 2", len(f.comments[j.Issue.ID]))
	}

	// Lost response: the retry reconciles as done, no second write.
	if err := s.Comment(ctx, pr.Name, j.Issue.ID, ans); err != nil {
		t.Fatalf("lost-response retry must be idempotent: %v", err)
	}
	if len(f.comments[j.Issue.ID]) != 2 {
		t.Fatalf("retry must not write twice: %+v", f.comments[j.Issue.ID])
	}

	// The same request ID bound to different content conflicts, mirroring
	// webReplyReplay, and never writes.
	err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "A", RequestID: "ans-1", QuestionID: "q1"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("conflicting content must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[j.Issue.ID]) != 2 {
		t.Fatalf("conflict must not write: %+v", f.comments[j.Issue.ID])
	}

	// An unreadable thread keeps the outcome unknown: nothing written, and
	// the caller is told to reconcile first instead of retrying blindly.
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q2", Role: "lead",
		Text: "下一个？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	f.commentErr = errors.New("boom")
	err = s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "B", RequestID: "ans-2", QuestionID: "q2"})
	if !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("unreadable thread must be ErrReplyUnknown, got %v", err)
	}
	f.commentErr = nil
	if len(f.comments[j.Issue.ID]) != 3 {
		t.Fatalf("unknown outcome must not write: %+v", f.comments[j.Issue.ID])
	}
}
