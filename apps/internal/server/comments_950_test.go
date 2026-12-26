package server

import (
	"errors"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #950: a plain user comment is a supplement, never an implicit
// answer. The live Lead question and its published options survive any
// ordinary comment; only a reply bound to the exact live question — an
// option answer carrying its question ID, or a free-text reply verified
// against the waiting instance — ends that one question.
func TestPlainCommentKeepsLiveQuestion(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	ask := func(qid string, options bool) error {
		c := p.Comment{RequestID: qid, Role: "lead", Text: "选哪个模型？", NeedsInput: true}
		if options {
			c.Options = []string{"方案 A", "方案 B"}
		}
		return s.leadComment(ctx, j.Claim, c)
	}
	if err := ask("q-heic", true); err != nil {
		t.Fatal(err)
	}
	live := func(want string) {
		t.Helper()
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.QuestionID != want {
			t.Fatalf("live question = %q, want %q (%v)", it.QuestionID, want, err)
		}
	}
	live("q-heic")

	// A forwarded format feedback (HEIC support) is a supplement: it only
	// adds its comment, the todo and its options stay valid.
	feedback := p.Comment{Role: "user", Text: "另外请支持 HEIC 图片", RequestID: "sup-1"}
	if err := s.Comment(ctx, pr.Name, j.Issue.ID, feedback); err != nil {
		t.Fatal(err)
	}
	if len(f.comments[j.Issue.ID]) != 2 {
		t.Fatalf("supplement must land as its own comment: %+v", f.comments[j.Issue.ID])
	}
	live("q-heic")

	// A write failure never clears the todo, and a retry writes exactly one
	// more comment with no second effect.
	f.commentErr = errors.New("failed to send")
	if err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "补充截图", RequestID: "sup-2"}); err == nil {
		t.Fatal("comment write must fail")
	}
	live("q-heic")
	f.commentErr = nil
	if err := s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "补充截图", RequestID: "sup-2"}); err != nil {
		t.Fatal(err)
	}
	live("q-heic")

	// The explicit option answer B clears exactly that one question.
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "方案 B", RequestID: "ans-b", QuestionID: "q-heic"}); err != nil {
		t.Fatal(err)
	}
	live("")

	// A new question replaces the old one; the old question's reply must
	// never clear the new question, and a duplicate of the answered reply
	// has no second effect.
	if err := ask("q-next", true); err != nil {
		t.Fatal(err)
	}
	live("q-next")
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "方案 B", RequestID: "ans-b", QuestionID: "q-heic"}); err != nil {
		t.Fatal(err)
	}
	live("q-next")
}

// A free-text reply is an answer only when it binds the actual live wait
// (#950): the web/Feishu reply paths carry expected_wait_id, and only the
// matching question is released. An unbound free-text reply stays a
// supplement and the Team's answered event decides when the todo ends.
func TestFreeTextReplyClearsOnlyBoundQuestion(t *testing.T) {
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
	// An unbound reply (CLI/API without wait binding) never clears.
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "用 B", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.QuestionID != "q1" {
		t.Fatalf("unbound reply must keep the question: %v %+v", err, it)
	}
	// A stale wait identity refuses before any effect.
	stale := "q0"
	err = s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "用 B", RequestID: "r2", ExpectedWaitID: &stale})
	if err == nil {
		t.Fatal("stale wait identity must refuse the reply")
	}
	// The bound reply clears exactly the live question.
	bound := "q1"
	if err = s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID,
		Text: "用 B", RequestID: "r2", ExpectedWaitID: &bound}); err != nil {
		t.Fatal(err)
	}
	if it, err = s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.QuestionID != "" {
		t.Fatalf("bound reply must clear its question: %v %+v", err, it)
	}
	_ = f
}

// A comment carrying question_id (#950) is a direct answer to that exact
// question: the Comment entry binds it to the verifiable live question
// before any write, and only the matching question is released afterwards.
// A stale question refuses without any write, so a late answer can never
// clear a replacement question, and a failed write never clears the todo.
func TestCommentQuestionIDAnswersExactLiveQuestion(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	ask := func(qid string) error {
		return s.leadComment(ctx, j.Claim, p.Comment{RequestID: qid, Role: "lead",
			Text: "选哪个模型？", NeedsInput: true, Options: []string{"方案 A", "方案 B"}})
	}
	if err := ask("q-old"); err != nil {
		t.Fatal(err)
	}
	live := func(want string, wantComments int) {
		t.Helper()
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.QuestionID != want {
			t.Fatalf("live question = %q, want %q (%v)", it.QuestionID, want, err)
		}
		if len(f.comments[j.Issue.ID]) != wantComments {
			t.Fatalf("comments = %d, want %d", len(f.comments[j.Issue.ID]), wantComments)
		}
	}
	live("q-old", 1)

	// A stale question ID refuses before any write and keeps the todo.
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "late", QuestionID: "q-stale"}); err == nil {
		t.Fatal("stale question_id must refuse the comment")
	}
	live("q-old", 1)

	// A write failure never clears the todo.
	f.commentErr = errors.New("failed to send")
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "ans-b", QuestionID: "q-old"}); err == nil {
		t.Fatal("comment write must fail")
	}
	f.commentErr = nil
	live("q-old", 1)

	// The bound answer clears exactly its question, once.
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "ans-b", QuestionID: "q-old"}); err != nil {
		t.Fatal(err)
	}
	live("", 2)

	// A retry of the answered reply with the same request ID reconciles
	// against the delivered comment first (#950): the answer already landed
	// and its question is gone, so it is idempotent success with no second
	// write. A fresh request ID against the answered question still refuses.
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "ans-b", QuestionID: "q-old"}); err != nil {
		t.Fatal(err)
	}
	live("", 2)
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "ans-again", QuestionID: "q-old"}); err == nil {
		t.Fatal("fresh answer against an answered question must refuse")
	}
	live("", 2)

	// A new question replaces the old one; the old reply still cannot clear it.
	if err := ask("q-new"); err != nil {
		t.Fatal(err)
	}
	live("q-new", 3)
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "ans-old", QuestionID: "q-old"}); err == nil {
		t.Fatal("old question_id must refuse after replacement")
	}
	live("q-new", 3)
	if err := s.Comment(ctx, pr.Name, j.Issue.ID,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "ans-new", QuestionID: "q-new"}); err != nil {
		t.Fatal(err)
	}
	live("", 4)
}
