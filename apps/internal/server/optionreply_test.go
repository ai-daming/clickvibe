package server

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func currentQuestionTestSetup(t *testing.T) (*Server, *fixture, p.Project, p.Job) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err := s.started(j.Claim); err != nil {
		t.Fatalf("started: %v", err)
	}
	return s, f, pr, j
}

func askOptions(t *testing.T, s *Server, j p.Job, qid, text string, options ...string) {
	t.Helper()
	if err := s.leadComment(t.Context(), j.Claim, p.Comment{
		Role: "lead", RequestID: qid, Text: text, Options: options, NeedsInput: true,
	}); err != nil {
		t.Fatalf("ask %s: %v", qid, err)
	}
}

func optionAction(pr p.Project, issueID, qid, text, reqID string) p.Action {
	return p.Action{
		Project: pr.Name, Issue: issueID, Action: "reply", Text: text,
		QuestionID: qid, RequestID: reqID, Source: "web", Actor: "web:basic:alice",
		ExpectedStatus: "running",
	}
}

// Only a Lead question carries Options and its identity stays the existing
// request ID. A plain comment cannot smuggle options or a question binding,
// while a free-form question and ordinary replies stay compatible.
func TestLeadQuestionOptionsOnlyOnQuestions(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID

	if err := s.leadComment(ctx, j.Claim, p.Comment{
		Role: "lead", RequestID: "note", Text: "普通说明", Options: []string{"A"},
	}); err == nil {
		t.Fatal("options on a non-question Lead comment must be rejected")
	}
	if len(f.comments[id]) != 0 {
		t.Fatalf("rejected comment was written: %+v", f.comments[id])
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{
		Role: "lead", RequestID: "qid", Text: "问题", NeedsInput: true, QuestionID: "extra",
	}); err == nil {
		t.Fatal("a Lead question must not accept a separate question_id field")
	}

	// Legacy free-form question: no options, normal text reply.
	if err := s.leadComment(ctx, j.Claim, p.Comment{
		Role: "lead", RequestID: "free", Text: "可以怎么做？", NeedsInput: true,
	}); err != nil {
		t.Fatal(err)
	}
	it, cs, err := s.Discussion(ctx, pr.Name, id)
	if err != nil || it.QuestionID != "free" || it.Detail != "可以怎么做？" ||
		len(cs) != 1 || cs[0].RequestID != "free" || len(cs[0].Options) != 0 {
		t.Fatalf("free question readback: item=%+v comments=%+v err=%v", it, cs, err)
	}

	options := []string{"方案 A", "方案 B"}
	askOptions(t, s, j, "q1", "选哪个？", options...)
	it, cs, err = s.Discussion(ctx, pr.Name, id)
	if err != nil || it.QuestionID != "q1" || it.Detail != "选哪个？" {
		t.Fatalf("question readback: item=%+v err=%v", it, err)
	}
	var found *p.Comment
	for i := range cs {
		if cs[i].Role == "lead" && cs[i].RequestID == "q1" {
			found = &cs[i]
		}
	}
	if found == nil || !reflect.DeepEqual(found.Options, options) || found.QuestionID != "" {
		t.Fatalf("question options not stored verbatim on the question: %+v", found)
	}

	// Plain issue comments have no options or direct-answer binding.
	if err := s.Comment(ctx, pr.Name, id, p.Comment{
		Role: "user", Text: "带选项的留言", Options: []string{"A"},
	}); err == nil {
		t.Fatal("plain comment with options must be rejected")
	}
	if err := s.Comment(ctx, pr.Name, id, p.Comment{
		Role: "user", Text: "带绑定的留言", QuestionID: "q-stale",
	}); err == nil {
		t.Fatal("comment with an unverifiable question_id must be rejected")
	}

	// A free-form reply is an answer only when it binds the actual live
	// wait (#950); an unbound reply is a supplement that never clears.
	if err := s.Act(ctx, p.Action{
		Project: pr.Name, Issue: id, Action: "reply", Text: "自由文字答复",
		RequestID: "free-reply", Source: "web", ExpectedStatus: "running",
	}); err != nil {
		t.Fatal(err)
	}
	if it, err = s.Item(ctx, pr.Name, id); err != nil || it.QuestionID != "q1" {
		t.Fatalf("unbound free reply must keep the question: %+v %v", it, err)
	}
	bound := "q1"
	if err := s.Act(ctx, p.Action{
		Project: pr.Name, Issue: id, Action: "reply", Text: "自由文字答复",
		RequestID: "free-reply-bound", Source: "web", ExpectedStatus: "running",
		ExpectedWaitID: &bound,
	}); err != nil {
		t.Fatal(err)
	}
	if it, err = s.Item(ctx, pr.Name, id); err != nil || it.QuestionID != "" || it.Status != "running" {
		t.Fatalf("bound free reply must clear the question: %+v %v", it, err)
	}
}

func TestOptionReplyMatchesCurrentQuestionAndRealOption(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")

	// A word that is not one of the published options is a conflict and
	// writes nothing; the question stays waiting.
	wrong := optionAction(pr, id, "q1", "方案 C", "req-c")
	if err := s.Act(ctx, wrong); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("non-option answer must conflict: %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("conflicting option wrote a comment: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("conflicting answer must not clear the question: %+v", it)
	}

	// The matching option is written once with its request ID and question
	// binding, and only that question is cleared.
	good := optionAction(pr, id, "q1", "方案 A", "req-a")
	if err := s.Act(ctx, good); err != nil {
		t.Fatal(err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("option answer comment count = %d: %+v", len(f.comments[id]), f.comments[id])
	}
	reply := f.comments[id][1]
	if reply.Role != "user" || reply.Text != "方案 A" || reply.RequestID != "req-a" || reply.QuestionID != "q1" || reply.Options != nil {
		t.Fatalf("option answer comment = %+v", reply)
	}
	it, err := s.Item(ctx, pr.Name, id)
	if err != nil || it.QuestionID != "" || it.Status != "running" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("option answer state: %+v owner=%q err=%v", it, s.owner(pr.Name, id), err)
	}

	// A free-form question has no real options, so a direct option reply is
	// refused while a normal text reply remains accepted.
	askOptions(t, s, j, "free", "还有什么要求？")
	free := optionAction(pr, id, "free", "随便一个词", "req-free-option")
	if err := s.Act(ctx, free); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("option answer to free-form question must conflict: %v", err)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("refused option answer wrote: %+v", f.comments[id])
	}
	bound := "free"
	if err := s.Act(ctx, p.Action{
		Project: pr.Name, Issue: id, Action: "reply", Text: "手写答复",
		RequestID: "req-free-text", Source: "web", ExpectedStatus: "running",
		ExpectedWaitID: &bound,
	}); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("free-form answer state: %+v owner=%q", it, s.owner(pr.Name, id))
	}
}

func TestOptionReplyMisuseIsRefused(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")

	for _, a := range []p.Action{
		{Project: pr.Name, Issue: id, Action: "pause", QuestionID: "q1", RequestID: "r1"},
		{Project: pr.Name, Issue: id, Action: "reply", Text: "方案 A", QuestionID: "q1"},
		{Project: pr.Name, Issue: id, Action: "reply", Text: "  ", QuestionID: "q1", RequestID: "r2"},
	} {
		if err := s.Act(ctx, a); err == nil || errors.Is(err, p.ErrReplyConflict) || errors.Is(err, p.ErrReplyUnknown) {
			t.Fatalf("misuse %+v must be rejected as invalid usage: %v", a, err)
		}
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("misuse wrote comments: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("misuse changed the question: %+v", it)
	}
}

func TestOptionReplyRejectsChangedOrAnsweredQuestion(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "第一问", "方案 A", "方案 B")
	askOptions(t, s, j, "q2", "第二问", "方案 A", "方案 B")

	old := optionAction(pr, id, "q1", "方案 A", "req-old")
	if err := s.Act(ctx, old); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("answer to a replaced question must conflict: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("stale option answer wrote: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" {
		t.Fatalf("stale answer must keep the current question: %+v", it)
	}

	if err := s.Act(ctx, optionAction(pr, id, "q2", "方案 B", "req-q2")); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("current option answer must clear q2: %+v", it)
	}
	again := optionAction(pr, id, "q2", "方案 A", "req-after")
	if err := s.Act(ctx, again); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("answer to an already answered question must conflict: %v", err)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("answered-question conflict wrote: %+v", f.comments[id])
	}
}

func TestOptionReplyReplayIsIdempotentAndKeepsNewQuestion(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "第一问", "方案 A", "方案 B")
	a := optionAction(pr, id, "q1", "方案 A", "req-a")
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("first answer must write once: %+v", f.comments[id])
	}

	askOptions(t, s, j, "q2", "第二问", "方案 A", "方案 B")
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("replay must succeed idempotently: %v", err)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("replay must not write again: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("replay must not clear the new question: %+v owner=%q", it, s.owner(pr.Name, id))
	}

	for _, mutate := range []func(*p.Action){
		func(x *p.Action) { x.Text = "方案 B" },
		func(x *p.Action) { x.QuestionID = "q2" },
	} {
		b := a
		mutate(&b)
		if err := s.Act(ctx, b); !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("same request ID with another identity/content must conflict: %+v -> %v", b, err)
		}
	}
	// Stripping the identity on a retry is not a rebind: the request ID and
	// text still name the delivered answer, whose server-verified question
	// binding stands. The replay recognizes it as done — no second write,
	// no new clearing of the live question (#950 wave 2).
	{
		b := a
		b.QuestionID = ""
		if err := s.Act(ctx, b); err != nil {
			t.Fatalf("identity-stripped retry of a delivered answer must be idempotent: %v", err)
		}
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("conflicting replay wrote: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" {
		t.Fatalf("conflicting replay changed the new question: %+v", it)
	}
}

func TestOptionReplyReadFailureIsUnknownAndDoesNotWrite(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
	f.commentErr = errors.New("comment thread read lost secret=abc123")
	a := optionAction(pr, id, "q1", "方案 A", "req-unknown")
	err := s.Act(ctx, a)
	if !errors.Is(err, p.ErrReplyUnknown) || errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("read failure must be unknown, not conflict: %v", err)
	}
	if strings.Contains(err.Error(), "abc123") {
		t.Fatalf("unknown cause was not sanitized: %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("unknown read must not write: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("unknown read must keep the question: %+v", it)
	}
	f.commentErr = nil
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("retry after recovery must succeed: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("recovered retry must write once: %+v", f.comments[id])
	}
}

// writeThenFailHost lets the host write land and then loses the response,
// the real shape of a read-back failure after a successful comment write.
type writeThenFailHost struct {
	*fixture
	failNext bool
}

func (h *writeThenFailHost) Comment(ctx context.Context, id string, c p.Comment) error {
	if h.failNext {
		h.failNext = false
		if err := h.fixture.Comment(ctx, id, c); err != nil {
			return err
		}
		return errors.New("comment write response lost")
	}
	return h.fixture.Comment(ctx, id, c)
}

func TestOptionReplyWriteUnconfirmedIsUnknownAndReconciles(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")

	h.failNext = true
	a := optionAction(pr, id, "q1", "方案 A", "req-a")
	err := s.Act(ctx, a)
	if !errors.Is(err, p.ErrReplyUnknown) || errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("unconfirmed write must be unknown: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("the delivered comment must be on the thread: %+v", f.comments[id])
	}
	if got := f.comments[id][1]; got.RequestID != "req-a" || got.QuestionID != "q1" {
		t.Fatalf("delivered option reply lost its binding: %+v", got)
	}
	// The original question is still attached because the write result was
	// never confirmed to the server.
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q1" {
		t.Fatalf("unconfirmed answer must still show the original question: %+v", it)
	}

	// Replaying the same request completes the original answer without a
	// second comment and clears exactly that question.
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("replay after unconfirmed write must succeed: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("replay wrote the answer twice: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("replay must complete the original answer: %+v owner=%q", it, s.owner(pr.Name, id))
	}
}

// After a lost write receipt, selecting the same option again creates a new
// request ID. The already delivered answer bound to the same original
// question must not produce a second comment; the original question is
// completed once and the team keeps running.
func TestOptionReplyNewRequestAfterUnconfirmedDoesNotDuplicate(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")

	h.failNext = true
	first := optionAction(pr, id, "q1", "方案 A", "req-a")
	if err := s.Act(ctx, first); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("first attempt must be unknown: %v", err)
	}
	second := optionAction(pr, id, "q1", "方案 A", "req-b")
	if err := s.Act(ctx, second); err != nil {
		t.Fatalf("same-answer retry with a new request ID must reconcile: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("new request ID duplicated the delivered answer: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("reconciled answer state: %+v owner=%q", it, s.owner(pr.Name, id))
	}
}

func TestOptionReplyNewRequestAfterUnconfirmedDifferentAnswerConflicts(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")

	h.failNext = true
	first := optionAction(pr, id, "q1", "方案 A", "req-a")
	if err := s.Act(ctx, first); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("first attempt must be unknown: %v", err)
	}
	second := optionAction(pr, id, "q1", "方案 B", "req-b")
	if err := s.Act(ctx, second); !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("a different answer to the answered question must conflict: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("conflicting second answer wrote a comment: %+v", f.comments[id])
	}
	if got := f.comments[id][1]; got.Text != "方案 A" || got.RequestID != "req-a" {
		t.Fatalf("delivered answer changed: %+v", got)
	}
	// The original answer remains the recorded outcome; its question is
	// reconciled rather than left waiting for another answer.
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("conflicting second answer left the question waiting: %+v owner=%q", it, s.owner(pr.Name, id))
	}
}

func TestOptionReplyUnconfirmedThenQuestionChangedKeepsNewQuestion(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h
	askOptions(t, s, j, "q1", "第一问", "方案 A", "方案 B")

	h.failNext = true
	first := optionAction(pr, id, "q1", "方案 A", "req-a")
	if err := s.Act(ctx, first); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("first attempt must be unknown: %v", err)
	}
	askOptions(t, s, j, "q2", "第二问", "方案 A", "方案 B")
	// The delivered answer's replay is idempotent and must not clear q2.
	if err := s.Act(ctx, first); err != nil {
		t.Fatalf("replay after question changed must succeed idempotently: %v", err)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("replay after question change wrote: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("replay must keep the new question: %+v owner=%q", it, s.owner(pr.Name, id))
	}
}

func TestOptionReplyConcurrentDuplicateWritesOnce(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
	f.gateIssue = id
	f.commentGate = make(chan struct{})
	f.commentEntered = make(chan struct{})
	a := optionAction(pr, id, "q1", "方案 A", "req-a")
	errs := make(chan error, 2)
	go func() { errs <- s.Act(ctx, a) }()
	select {
	case <-f.commentEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("option reply never reached the host write")
	}
	go func() { errs <- s.Act(ctx, a) }()
	waitFor(t, "concurrent duplicate queued on the issue lock", func() bool {
		return s.keyLocks.refs(lockKey{project: pr.Name, kind: lockKindIssue, id: id}) == 2
	})
	close(f.commentGate)
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("concurrent duplicate reply %d: %v", i, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent duplicate reply did not finish")
		}
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("concurrent duplicate wrote more than once: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("concurrent duplicate state: %+v owner=%q", it, s.owner(pr.Name, id))
	}
}

func TestOptionReplyBeforeNewQuestionDoesNotClearIt(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	askOptions(t, s, j, "q1", "第一问", "方案 A", "方案 B")
	f.gateIssue = id
	f.commentGate = make(chan struct{})
	f.commentEntered = make(chan struct{})
	replyErr := make(chan error, 1)
	go func() {
		replyErr <- s.Act(ctx, optionAction(pr, id, "q1", "方案 A", "req-a"))
	}()
	select {
	case <-f.commentEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("option reply never reached the host write")
	}
	askErr := make(chan error, 1)
	go func() {
		askErr <- s.leadComment(ctx, j.Claim, p.Comment{
			Role: "lead", RequestID: "q2", Text: "第二问", NeedsInput: true, Options: []string{"方案 A", "方案 B"},
		})
	}()
	waitFor(t, "new question queued behind the answer", func() bool {
		return s.keyLocks.refs(lockKey{project: pr.Name, kind: lockKindIssue, id: id}) == 2
	})
	close(f.commentGate)
	select {
	case err := <-replyErr:
		if err != nil {
			t.Fatalf("option reply failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("option reply did not finish")
	}
	select {
	case err := <-askErr:
		if err != nil {
			t.Fatalf("new question after answer failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new question did not finish")
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "q2" || s.owner(pr.Name, id) != j.Claim {
		t.Fatalf("old answer cleared the new question: %+v owner=%q", it, s.owner(pr.Name, id))
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("concurrent sequence comment count: %+v", f.comments[id])
	}
}

func TestOptionReplyUnconfirmedThenAlreadyAnsweredReplayIsIdempotent(t *testing.T) {
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	h := &writeThenFailHost{fixture: f}
	s.hosts[pr.Name] = h
	askOptions(t, s, j, "q1", "选哪个？", "方案 A", "方案 B")
	h.failNext = true
	a := optionAction(pr, id, "q1", "方案 A", "req-a")
	if err := s.Act(ctx, a); !errors.Is(err, p.ErrReplyUnknown) {
		t.Fatalf("first attempt must be unknown: %v", err)
	}
	// The Lead's answered receipt clears the original question; a late
	// replay must stay idempotent without writing or clearing anything else.
	if err := s.Log(ctx, j.Claim, p.Event{ID: "answered-q1", Agent: "lead", Role: "lead", Kind: "answered", To: "q1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, a); err != nil {
		t.Fatalf("replay after already answered must succeed: %v", err)
	}
	if len(f.comments[id]) != 2 {
		t.Fatalf("replay after answered wrote again: %+v", f.comments[id])
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("replay after answered changed state: %+v", it)
	}
}
