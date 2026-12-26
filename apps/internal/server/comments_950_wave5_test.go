package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// persistedAskDecision stores a needs_input hold whose verified wait
// identity survives the Team that asked it: the stored fact is bound to the
// hold by the "<kind>: <detail>" Detail line, exactly as finish writes it.
func persistedAskDecision(detail string) decision {
	return decision{
		Hold:               "needs_input",
		Detail:             string(p.ResultNeedsInput) + ": " + detail,
		Result:             &p.ResultFact{Kind: p.ResultNeedsInput, Detail: detail, WaitID: "ask-p"},
		ResultQuestionWait: true,
	}
}

// A needs_input wait that outlived its Team stays a persisted fact: a direct
// Comment.question_id write refuses with guidance toward the existing
// expected_wait_id Act reply and writes nothing, while retries and
// reconciliation of already delivered answers still report the original
// result through the same entry.
func TestDirectCommentQuestionNeedsTeamExitZeroWrite(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	if f.comments == nil {
		f.comments = map[string][]p.Comment{}
	}
	// The Team asked and exited: the ask comment is on the thread, no claim
	// is running, and the hold keeps the verified persisted ask.
	f.comments[id] = append(f.comments[id],
		p.Comment{RequestID: "ask-p", Role: "lead", Text: "选哪个？", NeedsInput: true, Options: []string{"A", "B"}})
	d := persistedAskDecision("选哪个？")
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}

	// A new direct Comment.question_id write is refused with guidance and
	// zero writes: the persisted wait is completed through the Act reply
	// bound by expected_wait_id, not through this entry.
	err := s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "B", RequestID: "ans-1", QuestionID: "ask-p"})
	if err == nil || !strings.Contains(err.Error(), "expected_wait_id") {
		t.Fatalf("persisted ask must guide to the expected_wait_id reply, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("refusal must not write: %+v", f.comments[id])
	}

	// A retry of a request whose write already landed still reports the
	// original result: idempotent success, no second write, no guidance
	// error — even though no Team is running anymore.
	f.comments[id] = append(f.comments[id],
		p.Comment{Role: "user", Text: "B", RequestID: "ans-0", QuestionID: "ask-p"})
	if err := s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "B", RequestID: "ans-1", QuestionID: "ask-p"}); err != nil {
		t.Fatalf("reconciliation against the delivered answer must succeed: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("reconciliation must not write: %+v", f.comments[id])
	}

	// The same request ID that already landed replays idempotently too.
	if err := s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "B", RequestID: "ans-0", QuestionID: "ask-p"}); err != nil {
		t.Fatalf("same-request replay must stay idempotent: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("same-request replay must not write: %+v", f.comments[id])
	}

	// A different answer to the persisted ask still conflicts without a
	// write: the delivered answer stays the outcome.
	err = s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "A", RequestID: "ans-2", QuestionID: "ask-p"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("conflicting persisted answer must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("conflict must not write: %+v", f.comments[id])
	}
}

// A blank-text reply is refused locally before any host read: the write it
// could retry can never have happened, so an unreadable thread must not
// turn a locally decidable refusal into ErrReplyUnknown — on the Act entry
// and on the direct Comment.question_id entry alike.
func TestBlankTextReplyRefusedBeforeHostRead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q1", Role: "lead",
		Text: "选哪个？", NeedsInput: true, Options: []string{"A", "B"}}); err != nil {
		t.Fatal(err)
	}
	// Any host read would fail loudly; the refusal must not need one.
	f.commentErr = errors.New("boom")

	err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reply",
		Source: "web", RequestID: "r-blank", Text: "   "})
	if err == nil || !strings.Contains(err.Error(), "human decision requires text") {
		t.Fatalf("blank Act reply must be refused locally, got %v", err)
	}
	err = s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "", RequestID: "c-blank", QuestionID: "q1"})
	if err == nil || !strings.Contains(err.Error(), "empty issue comment") {
		t.Fatalf("blank Comment answer must be refused locally, got %v", err)
	}
	f.commentErr = nil
	if n := len(f.comments[id]); n != 1 {
		t.Fatalf("blank refusals must not write: %d comments %+v", n, f.comments[id])
	}
}

// A replay of the same request ID bound to a contradictory explicit
// question — or to an expected_wait_id naming another question — conflicts
// before any question is cleared, so a live replacement question stays
// armed on both explicit-answer entries.
func TestReplayContradictoryBindingConflictsBeforeClearing(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q1", Role: "lead",
		Text: "选哪个？", NeedsInput: true, Options: []string{"A", "B"}}); err != nil {
		t.Fatal(err)
	}
	ans := p.Comment{Role: "user", Text: "B", RequestID: "ans-1", QuestionID: "q1"}
	if err := s.Comment(ctx, pr.Name, id, ans); err != nil {
		t.Fatal(err)
	}
	// A replacement question is now the live one.
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q2", Role: "lead",
		Text: "那这个呢？", NeedsInput: true, Options: []string{"C", "D"}}); err != nil {
		t.Fatal(err)
	}

	// Comment entry: retrying ans-1 as an answer to q2 conflicts and must
	// not clear the live q2.
	err := s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "B", RequestID: "ans-1", QuestionID: "q2"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("contradictory comment replay must conflict, got %v", err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" {
		t.Fatalf("live replacement question must stay armed: %+v", it)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("contradictory replay must not write: %+v", f.comments[id])
	}

	// Act entry: the same contradiction with an explicit question_id.
	err = s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reply",
		Source: "web", RequestID: "ans-1", Text: "B", QuestionID: "q2"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("contradictory Act replay must conflict, got %v", err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" {
		t.Fatalf("live replacement question must stay armed after Act replay: %+v", it)
	}

	// Act entry: the same contradiction via expected_wait_id naming the
	// replacement question.
	w2 := "q2"
	err = s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reply",
		Source: "web", RequestID: "ans-1", Text: "B", ExpectedWaitID: &w2})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("contradictory wait-bound replay must conflict, got %v", err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" {
		t.Fatalf("live replacement question must stay armed after wait-bound replay: %+v", it)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("contradictory replays must not write: %+v", f.comments[id])
	}
}
