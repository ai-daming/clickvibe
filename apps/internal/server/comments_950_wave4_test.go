package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #950 round 4: a host write that lands but loses its response leaves
// the delivered answer on the thread while the live question is still
// attached (the Team has not polled yet). The same request reconciles
// idempotently, and a second request with a different request ID — from
// either the Act or the Comment entry — must never write a second answer.
func TestCommentLostReceiptThenActFreeTextReusesAndDoesNotDuplicate(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h

	h.failNext = true
	first := p.Comment{Role: "user", Text: "方案 B", RequestID: "req-a", QuestionID: "q1"}
	if err := s.Comment(ctx, pr.Name, id, first); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("lost write receipt must be unknown, got %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("delivered comment must remain on the thread: %+v", f.comments[id])
	}
	if got := f.comments[id][1]; got.RequestID != "req-a" || got.QuestionID != "q1" || got.Text != "方案 B" {
		t.Fatalf("delivered answer identity changed: %+v", got)
	}
	// Team has not polled: the server-side question is still attached.
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("unconfirmed write must keep the question live: %+v", it)
	}

	// A different request ID for the same question and same answer reuses
	// the delivered answer: no second write, and the exact question settles.
	wait := "q1"
	second := p.Action{Project: pr.Name, Issue: id, Action: "reply", Text: "方案 B",
		RequestID: "req-b", Source: "feishu", ExpectedWaitID: &wait}
	if err := s.Act(ctx, second); err != nil {
		t.Fatalf("same answer with a new request ID must reconcile: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("new request ID duplicated the delivered answer: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("reconciled answer must settle q1: %+v", it)
	}

	// The original request still replays idempotently afterwards.
	if err := s.Comment(ctx, pr.Name, id, first); err != nil {
		t.Fatalf("original request replay must stay idempotent: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("original replay wrote again: %+v", f.comments[id])
	}
}

func TestActFreeTextLostReceiptThenCommentConflictDoesNotWrite(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "q1",
		Text: "用哪个方案？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h

	h.failNext = true
	wait := "q1"
	first := p.Action{Project: pr.Name, Issue: id, Action: "reply", Text: "用 B",
		RequestID: "req-a", Source: "feishu", ExpectedWaitID: &wait}
	if err := s.Act(ctx, first); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("lost free-text reply receipt must be unknown, got %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("delivered free-text answer must be on the thread: %+v", f.comments[id])
	}
	if got := f.comments[id][1]; got.RequestID != "req-a" || got.QuestionID != "q1" {
		t.Fatalf("free-text answer must persist its verified question: %+v", got)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("server-side question is still armed before reconciliation: %+v", it)
	}

	// Another entry with a new request ID and a different answer conflicts
	// without writing; the confirmed delivered answer (A) stays the outcome
	// and its exact question settles.
	other := p.Comment{Role: "user", Text: "用 A", RequestID: "req-b", QuestionID: "q1"}
	err := s.Comment(ctx, pr.Name, id, other)
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("different answer must conflict, got %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("conflicting answer must not write: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("confirmed answer must settle its exact question: %+v", it)
	}

	if err := s.Act(ctx, first); err != nil {
		t.Fatalf("original free-text request replay must stay idempotent: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("original free-text replay wrote again: %+v", f.comments[id])
	}
}

func TestFreeTextBoundReplaySettlesPersistedQuestionNotReplacement(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "q1",
		Text: "第一问？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h

	h.failNext = true
	wait := "q1"
	a := p.Action{Project: pr.Name, Issue: id, Action: "reply", Text: "用 B",
		RequestID: "req-a", Source: "web", ExpectedWaitID: &wait}
	if err := s.Act(ctx, a); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("lost receipt must be unknown, got %v", err)
	}
	if len(f.comments[id]) != 2 || f.comments[id][1].QuestionID != "q1" {
		t.Fatalf("delivered answer binding: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("question must still be live before replay: %+v", it)
	}

	// Same-ID replay now settles the persisted verified question q1 even
	// though the free-text request itself carries no QuestionID field.
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("same-ID free-text replay must succeed: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("replay must not write again: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("same-ID replay must settle persisted q1: %+v", it)
	}

	// A later question replaces q1; replaying the old free-text request is
	// idempotent and never clears the replacement.
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "q2",
		Text: "第二问？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("replay after replacement must stay idempotent: %v", err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" {
		t.Fatalf("old replay must keep the new question: %+v", it)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("replay after replacement wrote: %+v", f.comments[id])
	}
}

func TestActOptionLostReceiptThenCommentSameAnswerReuses(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h

	h.failNext = true
	first := optionAction(pr, id, "q1", "方案 B", "req-a")
	if err := s.Act(ctx, first); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("lost option receipt must be unknown, got %v", err)
	}
	if len(f.comments[id]) != 2 || f.comments[id][1].QuestionID != "q1" {
		t.Fatalf("delivered option answer: %+v", f.comments[id])
	}
	// A different request ID through Comment with the same answer reuses it.
	if err := s.Comment(ctx, pr.Name, id,
		p.Comment{Role: "user", Text: "方案 B", RequestID: "req-b", QuestionID: "q1"}); err != nil {
		t.Fatalf("same answer via Comment must reconcile: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("Comment duplicated the option answer: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("reused answer must clear q1: %+v", it)
	}
}

// A bound request (explicit QuestionID or expected_wait_id matching the live
// Team question) must never be claimed as already delivered by an earlier
// unbound plain comment with the same request ID and words: it conflicts
// without writing and leaves the question waiting.
func TestBoundRequestNotClaimedByPlainComment(t *testing.T) {
	setupQ := func(t *testing.T) (*Server, *fixture, p.Project, p.Job) {
		t.Helper()
		s, f, pr, j := currentQuestionTestSetup(t)
		askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
		if err := s.Comment(t.Context(), pr.Name, j.Issue.ID,
			p.Comment{Role: "user", Text: "方案 B", RequestID: "dup"}); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 2 || f.comments[j.Issue.ID][1].QuestionID != "" {
			t.Fatalf("historical plain comment setup: %+v", f.comments[j.Issue.ID])
		}
		return s, f, pr, j
	}
	checkWaiting := func(t *testing.T, s *Server, f *fixture, pr p.Project, id string) {
		t.Helper()
		if len(f.comments[id]) != 2 {
			t.Fatalf("conflicting bound request wrote: %+v", f.comments[id])
		}
		if it, _ := s.Item(t.Context(), pr.Name, id); it.QuestionID != "q1" {
			t.Fatalf("plain comment must not settle the question: %+v", it)
		}
	}

	t.Run("Comment direct answer", func(t *testing.T) {
		s, f, pr, j := setupQ(t)
		err := s.Comment(t.Context(), pr.Name, j.Issue.ID,
			p.Comment{Role: "user", Text: "方案 B", RequestID: "dup", QuestionID: "q1"})
		if !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("bound Comment must conflict with the plain comment ID, got %v", err)
		}
		checkWaiting(t, s, f, pr, j.Issue.ID)
	})

	t.Run("Act option answer", func(t *testing.T) {
		s, f, pr, j := setupQ(t)
		err := s.Act(t.Context(), optionAction(pr, j.Issue.ID, "q1", "方案 B", "dup"))
		if !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("bound option reply must conflict with the plain comment ID, got %v", err)
		}
		checkWaiting(t, s, f, pr, j.Issue.ID)
	})

	t.Run("Act free-text expected wait", func(t *testing.T) {
		s, f, pr, j := setupQ(t)
		wait := "q1"
		err := s.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID,
			Action: "reply", Text: "方案 B", RequestID: "dup", Source: "feishu",
			ExpectedWaitID: &wait})
		if !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("bound free-text reply must conflict with the plain comment ID, got %v", err)
		}
		checkWaiting(t, s, f, pr, j.Issue.ID)
	})
}

// failWriteHost fails the next host comment write before anything is
// persisted, while comment reads still succeed: the shape of a write that
// definitely did not land on the remote.
type failWriteHost struct {
	*fixture
	failNext bool
	err      error
}

func (h *failWriteHost) Comment(ctx context.Context, id string, c p.Comment) error {
	if h.failNext {
		h.failNext = false
		return h.err
	}
	return h.fixture.Comment(ctx, id, c)
}

// A write command that did not land and a failed fact read are reported as
// recognizable, sanitized unknown outcomes with zero writes and the question
// still live. The retry reconciles against the thread facts: an absent
// comment is written once, a delivered one is reused.
func TestAnswerFailureReportingAndRetry(t *testing.T) {
	t.Run("Comment write not landed", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
		h := &failWriteHost{fixture: f, failNext: true, err: errors.New("write failed secret=abc123")}
		s.hosts[pr.Name] = h
		req := p.Comment{Role: "user", Text: "方案 B", RequestID: "req-a", QuestionID: "q1"}
		err := s.Comment(ctx, pr.Name, j.Issue.ID, req)
		if !errors.Is(err, p.ErrReplyUnknown) || errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("not-landed write must be unknown, not conflict: %v", err)
		}
		if !strings.Contains(err.Error(), "评论写入结果未确认") || strings.Contains(err.Error(), "abc123") {
			t.Fatalf("not-landed write message must be bounded and name pending verification: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("not-landed write must not add a comment: %+v", f.comments[j.Issue.ID])
		}
		if it, _ := s.Item(ctx, pr.Name, j.Issue.ID); it.QuestionID != "q1" {
			t.Fatalf("not-landed write must keep q1 live: %+v", it)
		}
		if err := s.Comment(ctx, pr.Name, j.Issue.ID, req); err != nil {
			t.Fatalf("retry after facts confirm absence must deliver: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 2 {
			t.Fatalf("retry must write exactly once: %+v", f.comments[j.Issue.ID])
		}
		if it, _ := s.Item(ctx, pr.Name, j.Issue.ID); it.QuestionID != "" {
			t.Fatalf("confirmed retry must settle q1: %+v", it)
		}
	})

	t.Run("Act bound free-text write not landed", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "q1",
			Text: "用哪个方案？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		h := &failWriteHost{fixture: f, failNext: true, err: errors.New("write failed secret=abc123")}
		s.hosts[pr.Name] = h
		wait := "q1"
		req := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "用 B",
			RequestID: "req-a", Source: "feishu", ExpectedWaitID: &wait}
		err := s.Act(ctx, req)
		if !errors.Is(err, p.ErrReplyUnknown) || errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("not-landed bound free-text write must be unknown: %v", err)
		}
		if !strings.Contains(err.Error(), "评论写入结果未确认") || strings.Contains(err.Error(), "abc123") {
			t.Fatalf("not-landed bound free-text message must be sanitized: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("not-landed bound free-text wrote: %+v", f.comments[j.Issue.ID])
		}
		if it, _ := s.Item(ctx, pr.Name, j.Issue.ID); it.QuestionID != "q1" {
			t.Fatalf("not-landed bound free-text must keep q1: %+v", it)
		}
		if err := s.Act(ctx, req); err != nil {
			t.Fatalf("retry after facts confirm absence must deliver: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 2 || f.comments[j.Issue.ID][1].QuestionID != "q1" {
			t.Fatalf("confirmed retry must write once with verified question: %+v", f.comments[j.Issue.ID])
		}
		if it, _ := s.Item(ctx, pr.Name, j.Issue.ID); it.QuestionID != "" {
			t.Fatalf("confirmed retry must settle q1: %+v", it)
		}
	})

	t.Run("thread read failure Act and Comment", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		id := j.Issue.ID
		askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
		f.commentErr = errors.New("read comments failed secret=xyz789")
		actErr := s.Act(ctx, optionAction(pr, id, "q1", "方案 B", "req-act"))
		if !errors.Is(actErr, p.ErrReplyUnknown) || !strings.Contains(actErr.Error(), "读取工单评论核对答复身份失败") || strings.Contains(actErr.Error(), "xyz789") {
			t.Fatalf("Act read failure must be sanitized unknown: %v", actErr)
		}
		commentErr := s.Comment(ctx, pr.Name, id,
			p.Comment{Role: "user", Text: "方案 B", RequestID: "req-cmt", QuestionID: "q1"})
		if !errors.Is(commentErr, p.ErrReplyUnknown) || !strings.Contains(commentErr.Error(), "读取工单评论核对答复身份失败") || strings.Contains(commentErr.Error(), "xyz789") {
			t.Fatalf("Comment read failure must be sanitized unknown: %v", commentErr)
		}
		if len(f.comments[id]) != 1 {
			t.Fatalf("read failures must write nothing: %+v", f.comments[id])
		}
		if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
			t.Fatalf("read failures must keep q1: %+v", it)
		}
		f.commentErr = nil
		if err := s.Comment(ctx, pr.Name, id,
			p.Comment{Role: "user", Text: "方案 B", RequestID: "req-cmt", QuestionID: "q1"}); err != nil {
			t.Fatalf("retry after read recovery must deliver: %v", err)
		}
		if len(f.comments[id]) != 2 {
			t.Fatalf("recovered retry must write once: %+v", f.comments[id])
		}
		if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
			t.Fatalf("recovered retry must settle q1: %+v", it)
		}
	})
}

// Concurrent answers with different request IDs to the same question stay
// serialized under the issue lock: once the first lands and settles the
// question, the queued second one writes nothing.
func TestConcurrentDifferentAnswerRequestsWriteOnce(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "q1",
		Text: "用哪个方案？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	f.gateIssue = id
	f.commentGate = make(chan struct{})
	f.commentEntered = make(chan struct{})
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- s.Comment(ctx, pr.Name, id,
			p.Comment{Role: "user", Text: "用 B", RequestID: "req-a", QuestionID: "q1"})
	}()
	select {
	case <-f.commentEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("first answer never reached the host write")
	}
	wait := "q1"
	secondErr := make(chan error, 1)
	go func() {
		secondErr <- s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reply",
			Text: "用 A", RequestID: "req-b", Source: "feishu", ExpectedWaitID: &wait})
	}()
	waitFor(t, "concurrent second answer queued on the issue lock", func() bool {
		return s.keyLocks.refs(lockKey{project: pr.Name, kind: lockKindIssue, id: id}) == 2
	})
	close(f.commentGate)
	if err := <-firstErr; err != nil {
		t.Fatalf("first answer failed: %v", err)
	}
	if err := <-secondErr; err == nil {
		t.Fatal("queued different answer must not succeed after q1 settled")
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("concurrent different answers wrote more than once: %+v", f.comments[id])
	}
	if got := f.comments[id][1]; got.RequestID != "req-a" || got.QuestionID != "q1" {
		t.Fatalf("delivered answer identity: %+v", got)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("settled question state: %+v", it)
	}
}

// A direct Comment answer delivered with a lost receipt and a following Act
// option reply with a new request ID: the same choice reuses the delivered
// answer, a different choice conflicts without writing, and the exact
// question settles either way because the delivered answer is confirmed.
func TestLostCommentThenActOptionNewRequest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		conflict bool
	}{
		{name: "same choice reuses", text: "方案 B", conflict: false},
		{name: "different choice conflicts", text: "方案 A", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, pr, j := currentQuestionTestSetup(t)
			ctx := t.Context()
			id := j.Issue.ID
			askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
			h := &writeThenFailHost{fixture: f}
			s.hosts[pr.Name] = h
			h.failNext = true
			if err := s.Comment(ctx, pr.Name, id,
				p.Comment{Role: "user", Text: "方案 B", RequestID: "req-comment", QuestionID: "q1"}); !errors.Is(err, p.ErrReplyUnknown) {
				t.Fatalf("lost Comment receipt must be unknown: %v", err)
			}
			second := optionAction(pr, id, "q1", tc.text, "req-option")
			err := s.Act(ctx, second)
			if tc.conflict {
				if !errors.Is(err, p.ErrReplyConflict) {
					t.Fatalf("different option choice must conflict, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("same option choice must reuse the delivered answer: %v", err)
			}
			if len(f.comments[id]) != 2 {
				t.Fatalf("new option request wrote a second answer: %+v", f.comments[id])
			}
			if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
				t.Fatalf("confirmed delivered answer must settle q1: %+v", it)
			}
		})
	}
}
