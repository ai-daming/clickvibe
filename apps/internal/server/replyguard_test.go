package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A Web reply whose response was lost replays with the same request ID: the
// delivered comment is verified on the real thread and the replay succeeds
// idempotently without writing again and without clearing a new round's
// question. The audit keeps one accepted record.
func TestWebReplyReplaySameRequestIsIdempotent(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "请补一个回归测试",
		RequestID: "req-web-1", Source: "web", Actor: "web:basic:alice", ExpectedStatus: "needs_input"}
	// First attempt lands while the issue sits in a needs_input hold.
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "等待补充输入"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	if len(cs) != 1 || cs[0].Role != "user" || cs[0].RequestID != "req-web-1" {
		t.Fatalf("first reply must write once: %+v", cs)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" {
		t.Fatalf("hold must be released: %+v", d.Hold)
	}
	// A new round asks again before the lost response is retried: the replay
	// must keep this new question untouched.
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Issue.ID != j.Issue.ID {
		t.Fatalf("reclaim: %+v %v", next, err)
	}
	if err := s.started(next.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, next.Claim, p.Comment{Role: "lead", RequestID: "ask-new", Text: "新的一问", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	checkQuestion := func() {
		t.Helper()
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Status != "running" || it.QuestionID != "ask-new" || s.owner(pr.Name, j.Issue.ID) != next.Claim {
			t.Fatalf("live question: %+v %v", it, err)
		}
	}
	checkQuestion()
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("replay must succeed idempotently: %v", err)
	}
	checkQuestion()
	cs, _ = f.Comments(ctx, j.Issue.ID)
	if len(cs) != 2 {
		t.Fatalf("replay must not write again: %+v", cs)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Wait != nil {
		t.Fatalf("replay must not clear the new round: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "reply")
	if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "accepted" ||
		es[0].Audit.RequestID != "req-web-1" {
		t.Fatalf("replayed audit must stay one accepted record: %+v", es)
	}
}

// The same request ID bound to different content is a conflict, never a
// silent write; a reply comment present while the hold it answered is still
// set means the original action never finished, so the retry conflicts too.
func TestWebReplyReplayConflictsOnMismatchedTextOrUnfinishedHold(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "方案 A",
		RequestID: "req-web-2", Source: "web", Actor: "web:basic:alice"}
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := a
	b.Text = "其实方案 B"
	if err := s.Act(ctx, b); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("same ID with other text must conflict: %v", err)
	}
	// The request ID is taken by a non-human comment: the identity is
	// already bound, so a reply with it must conflict instead of writing.
	if err := f.Comment(ctx, j.Issue.ID, p.Comment{Role: "lead", RequestID: "req-web-3", Text: "恢复执行"}); err != nil {
		t.Fatal(err)
	}
	lead := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "恢复执行",
		RequestID: "req-web-3", Source: "web"}
	if err := s.Act(ctx, lead); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("same ID on a lead comment must conflict: %v", err)
	}
	// Comment landed but the issue still waits; whether the hold belongs to
	// the original reply or a newer round cannot be asserted, so the retry
	// conflicts instead of writing again.
	if err := f.Comment(ctx, j.Issue.ID, p.Comment{Role: "user", RequestID: "req-web-4", Text: "恢复执行"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	d.Hold, d.Detail = "needs_input", "等待补充输入"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	c := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "恢复执行",
		RequestID: "req-web-4", Source: "web", ExpectedStatus: "needs_input"}
	if err := s.Act(ctx, c); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("waiting issue must conflict: %v", err)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	if len(cs) != 3 {
		t.Fatalf("conflicting replays must not write: %+v", cs)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "reply")
	if len(es) != 4 {
		t.Fatalf("each attempt keeps its audit record: %+v", es)
	}
}

// When the comment thread cannot be read the retry outcome is unknown: the
// caller learns a recognizable 503-class error with a sanitized cause and
// nothing is written.
func TestWebReplyReplayUnknownOnReadFailure(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	readErr := errors.New("comment thread read lost: secret=abc123")
	f.commentErr = readErr
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "第一次",
		RequestID: "req-web-4", Source: "web", Actor: "web:basic:alice"}
	err := s.Act(ctx, a)
	if !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("read failure must be recognizable unknown: %v", err)
	}
	if strings.Contains(err.Error(), "abc123") {
		t.Fatalf("cause must be sanitized: %v", err)
	}
	f.commentErr = nil
	if cs, _ := f.Comments(ctx, j.Issue.ID); len(cs) != 0 {
		t.Fatalf("unknown outcome must not write: %+v", cs)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "reply")
	if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "failed" {
		t.Fatalf("failed attempt must be audited: %+v", es)
	}
	// The recovered retry then goes through the ordinary path.
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if cs, _ := f.Comments(ctx, j.Issue.ID); len(cs) != 1 {
		t.Fatalf("retry after recovery must write once: %+v", cs)
	}
}

// A stale expected status on a Web reply is a state conflict the console
// resolves by refreshing, not a generic refusal.
func TestWebReplyStaleExpectedStatusConflicts(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "继续",
		RequestID: "req-web-5", Source: "web", ExpectedStatus: "needs_input"}
	if err := s.Act(ctx, a); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("stale expected status must conflict: %v", err)
	}
	if cs, _ := f.Comments(ctx, j.Issue.ID); len(cs) != 0 {
		t.Fatalf("stale replay must not write: %+v", cs)
	}
	// Non-web replies keep the existing refusal wording.
	b := a
	b.Source = ""
	if err := s.Act(ctx, b); err == nil || errors.Is(err, p.ErrReplyConflict) ||
		!strings.Contains(err.Error(), "工单状态已变化") {
		t.Fatalf("non-web reply keeps existing behavior: %v", err)
	}
}
