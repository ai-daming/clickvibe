package team

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Comments returns the comments recorded so far. If readCanceled is set the
// channel has gone away and every read fails with context.Canceled.
func (s *memSink) Comments(_ context.Context) ([]p.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readCanceled {
		return nil, context.Canceled
	}
	if s.onRead != nil {
		s.reads++
		s.onRead(s.reads) // inject under lock, before the copy is taken
	}
	return append([]p.Comment(nil), s.comments...), nil
}

// Comment records a posted comment. By default the next read then fails with
// context.Canceled, so old exit-style cases stop instead of hanging.
func (s *memSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onComment != nil {
		if err := s.onComment(c); err != nil {
			return err
		}
	}
	s.comments = append(s.comments, c)
	s.readCanceled = true
	return nil
}

// feedbackSink simulates a human on the comment channel. The first read
// sees no comments; after the Lead's first question the human's reply is
// injected before the next read, so the same Run continues with the reply.
type feedbackSink struct {
	*memSink
	turns   int // number of successful Comments reads
	err     error
	cancel  bool // if set, reads fail with context.Canceled after the Lead asks
	asked   bool
	replied bool
}

func (s *feedbackSink) Comments(_ context.Context) ([]p.Comment, error) {
	if s.err != nil {
		return nil, s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readCanceled {
		return nil, context.Canceled
	}
	s.turns++
	if s.asked && !s.replied {
		// The human answers the Lead's question before the next poll.
		s.replied = true
		s.comments = append(s.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "keep both changes"})
	}
	return append([]p.Comment(nil), s.comments...), nil
}

func (s *feedbackSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.ID = "c-lead-1"
	s.asked = true
	s.comments = append(s.comments, c)
	if s.cancel {
		s.readCanceled = true
	}
	return nil
}

// assertAsked checks the common "stopped right after asking" contract: the
// run stops with context canceled, delivers nothing, and the only comment on
// the channel is the Lead's question with its own words and a request ID.
func assertAsked(t *testing.T, sink *memSink, r p.Result, err error, text string) {
	t.Helper()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation after posting the question: %v %+v", err, r)
	}
	if r.Status != "" || r.Head != "" || sink.hasEvent("publish", "") {
		t.Fatalf("run must stop without delivering: %+v %v", r, sink.kinds())
	}
	if len(sink.comments) != 1 {
		t.Fatal("expected exactly the posted question", sink.comments)
	}
	q := sink.comments[0]
	if q.Text != text || q.Role != "lead" || q.RequestID == "" {
		t.Fatal("bad question", q)
	}
}

func TestLeadSeesAdditionAfterWorkerReturns(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/with-feedback"
	lead := fakeModel(t, dir, "lead", `if [ "$n" -gt 2 ]; then test "$(grep -c '\[user pm\] keep both changes' "$d.in-$n.md")" = 1 || exit 13; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"first","task":"make initial change"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"Which edits remain?"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"more","task":"implement addition and keep both changes"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 2 ]; then grep -q 'keep both changes' "$d.in-2.md" || exit 14; grep -q 'Feedback:' "$d.in-2.md" && exit 16; fi
echo yes > "$n.txt"`, []string{
		`{"name":"cv_done","arguments":{"summary":"first"}}`,
		`{"name":"cv_done","arguments":{"summary":"more"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f 1.txt && test -f 2.txt && grep -q 'keep both changes' "$d.in-1.md" || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"both present"}}`,
	})
	sink := &feedbackSink{memSink: &memSink{repo: repo}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, e := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, sink)
	// The lead asked exactly one question with its own words, role and request ID.
	if len(sink.comments) != 2 {
		t.Fatal("expected the lead question and the human reply", sink.comments)
	}
	q := sink.comments[0]
	if q.Text != "Which edits remain?" || q.Role != "lead" || q.RequestID == "" || q.ID != "c-lead-1" || !q.NeedsInput {
		t.Fatal("bad question", q)
	}
	// The question is not mistaken for a human reply and the reply is in the
	// transcript the run acknowledged.
	if e != nil || r.Status != "ready" || r.FeedbackDigest != p.FeedbackDigest(p.Transcript(sink.comments)) || !strings.Contains(r.Evidence, "first") || !strings.Contains(r.Evidence, "more") {
		t.Fatal(e, r, sink.turns)
	}
	if !sink.hasEvent("answered", "") || !sink.hasEvent("decision", "needs_input: Which edits remain?") {
		t.Fatal("question not logged", sink.kinds())
	}
}

func TestLeadFeedbackReadFailureStopsBeforeModel(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/read-failure"
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"should not run"}}`})
	sink := &feedbackSink{memSink: &memSink{repo: repo}, err: errors.New("feedback unavailable")}
	_, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, sink)
	if e == nil || !strings.Contains(e.Error(), "feedback unavailable") || sink.hasEvent("model_in", "Agent: lead") {
		t.Fatal(e, sink.kinds())
	}
}

// TestLeadQuestionThenReadFailureStops: cv_needs_input posts the question,
// but the next read of the channel fails — the run stops without a result
// instead of looping, and the asked question is preserved in the sink.
func TestLeadQuestionThenReadFailureStops(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ask-failure"
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_needs_input","arguments":{"summary":"Which edits remain?"}}`})
	sink := &feedbackSink{memSink: &memSink{repo: repo}, cancel: true}
	r, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, sink)
	assertAsked(t, sink.memSink, r, e, "Which edits remain?")
}

// TestFreshUserCommentBlocksPublish: while the reviewer approves, a brand-new
// human comment arrives. The candidate is not published (no stale ref after
// publication); control returns to the Lead, whose next cv_review publishes.
func TestFreshUserCommentBlocksPublish(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/comment-gate"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok again"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		// The third read is the publish gate: a human comment just landed.
		if n == 3 { // called with sink.mu already held by memSink.Comments
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-9", Role: "user", Author: "pm", Text: "please also update the docs"})
		}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, e := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, sink)
	if e != nil || r.Status != "ready" || r.Head == "" {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("note", "New human comments arrived during review") || !sink.hasEvent("note", "not published") {
		t.Fatal("publish gate did not return control to the lead", sink.kinds())
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "reviewer: ok again") {
		t.Fatal("expected exactly one publish, from the second review", sink.kinds(), r.Evidence)
	}
}

// pollSink is a minimal channel for the awaitReply/humanUpdated unit tests.
type pollSink struct {
	memSink
	fail  int // the first N reads fail transiently
	reads int
}

func (s *pollSink) Comments(_ context.Context) ([]p.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.reads <= s.fail {
		return nil, errors.New("flaky channel reset token=tok_secret")
	}
	return append([]p.Comment(nil), s.comments...), nil
}

// TestHumanUpdatedDetectsNewAndEdited: absorbComments digests what the
// Lead has read; the gate then reacts only to a same-ID edit or a new user
// comment, never to the Lead's own or assistant comments, and the transcript
// it refreshed stays current for delivery.
func TestHumanUpdatedDetectsNewAndEdited(t *testing.T) {
	sink := &pollSink{memSink: memSink{repo: "r"}}
	sink.comments = []p.Comment{{ID: "u1", Role: "user", Text: "v1"}}
	tm := &team{sink: sink, seen: map[string]string{}, inbox: map[string][]msg{}}
	ctx := t.Context()
	// The Lead turn digests u1: it is read now.
	if err := tm.absorbComments(ctx); err != nil {
		t.Fatal(err)
	}
	if fresh, err := tm.humanUpdated(ctx); err != nil || fresh {
		t.Fatal("digested comment reported fresh", fresh, err)
	}
	sink.mu.Lock()
	sink.comments[0].Text = "v2" // native same-ID edit
	sink.mu.Unlock()
	if fresh, err := tm.humanUpdated(ctx); err != nil || !fresh {
		t.Fatal("edited comment not reported fresh", fresh, err)
	}
	if tm.seen["u1"] != "v1" {
		t.Fatal("the gate consumed an unread edit", tm.seen)
	}
	// Absorbing consumes the edit without mistaking it for new input.
	if err := tm.absorbComments(ctx); err != nil {
		t.Fatal(err)
	}
	if fresh, err := tm.humanUpdated(ctx); err != nil || fresh {
		t.Fatal("digested edit reported fresh", fresh, err)
	}
	sink.mu.Lock()
	sink.comments = append(sink.comments, p.Comment{ID: "u2", Role: "user", Text: "more"})
	sink.mu.Unlock()
	if err := tm.absorbComments(ctx); err != nil {
		t.Fatal(err)
	}
	if fresh, err := tm.humanUpdated(ctx); err != nil || fresh {
		t.Fatal("digested comments reported fresh", fresh, err)
	}
	sink.mu.Lock()
	sink.comments = append(sink.comments,
		p.Comment{ID: "q1", Role: "lead", Text: "?"}, p.Comment{ID: "a1", Role: "assistant", Text: "hi"})
	sink.mu.Unlock()
	// Lead and assistant comments never wake the gate, and the transcript
	// the team acknowledges includes them (own speech at delivery).
	if fresh, err := tm.humanUpdated(ctx); err != nil || fresh {
		t.Fatal("digested comments reported fresh", fresh, err)
	}
	if tm.job.Feedback != p.Transcript(sink.comments) {
		t.Fatal("transcript stale at delivery", tm.job.Feedback)
	}
}

// TestAwaitReply: under synctest the poll loop runs on virtual time. Only a
// user comment wakes the wait; a reply already on the channel returns on the
// first read with no polling at all.
func TestAwaitReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A reply posted before the question: the first read suffices.
		sink := &pollSink{memSink: memSink{repo: "r"}}
		sink.comments = []p.Comment{{ID: "u1", Role: "user", Text: "already there"}}
		tm := &team{sink: sink, seen: map[string]string{}, inbox: map[string][]msg{}}
		if _, err := tm.awaitReply(t.Context()); err != nil {
			t.Fatal(err)
		}
		if sink.reads != 1 {
			t.Fatal("waited despite an existing reply", sink.reads)
		}
		// No reply: own question and assistant comments must not wake it;
		// the user's answer does.
		sink2 := &pollSink{memSink: memSink{repo: "r"}}
		tm2 := &team{sink: sink2, seen: map[string]string{}, inbox: map[string][]msg{}}
		done := make(chan error, 1)
		go func() { _, err := tm2.awaitReply(context.Background()); done <- err }()
		time.Sleep(commentPoll / 2)
		sink2.mu.Lock()
		sink2.comments = append(sink2.comments, p.Comment{ID: "q1", Role: "lead", Text: "?"}, p.Comment{ID: "a1", Role: "assistant", Text: "thinking"})
		sink2.mu.Unlock()
		time.Sleep(3 * commentPoll)
		select {
		case err := <-done:
			t.Fatalf("non-user message triggered wake: %v", err)
		default:
		}
		sink2.mu.Lock()
		sink2.comments = append(sink2.comments, p.Comment{ID: "u1", Role: "user", Text: "answer"})
		sink2.mu.Unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// TestAwaitReplyReadFailures: consecutive transient read failures produce
// exactly one sanitized note and the wait keeps going; once the channel
// recovers and a user answer is readable, the wait ends successfully. A
// read canceled by the channel going away returns immediately.
func TestAwaitReplyReadFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &pollSink{memSink: memSink{repo: "r"}, fail: 4}
		tm := &team{sink: sink, seen: map[string]string{}, inbox: map[string][]msg{}}
		done := make(chan error, 1)
		go func() { _, err := tm.awaitReply(context.Background()); done <- err }()
		time.Sleep(5 * commentPoll) // virtual time spans the failing reads
		sink.mu.Lock()
		sink.comments = append(sink.comments, p.Comment{ID: "u1", Role: "user", Text: "answer"})
		sink.mu.Unlock()
		if err := <-done; err != nil {
			t.Fatal("read errors recovered, human answer must end the wait", err)
		}
		if len(tm.inbox["lead"]) != 1 {
			t.Fatal("expected exactly one sanitized note", tm.inbox["lead"])
		}
		for _, m := range tm.inbox["lead"] {
			if strings.Contains(m.Text, "tok_secret") {
				t.Fatal("note leaks raw error", m.Text)
			}
		}
		gone := &memSink{repo: "r", readCanceled: true}
		if _, err := (&team{sink: gone}).awaitReply(t.Context()); !errors.Is(err, context.Canceled) {
			t.Fatal("canceled channel must return immediately", err)
		}
	})
}

// TestLeadAskWriteFailureStops: when posting the question fails, the run
// stops with a sanitized diagnostic and delivers nothing.
func TestLeadAskWriteFailureStops(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ask-write-failure"
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_needs_input","arguments":{"summary":"Which edits remain?"}}`})
	sink := &memSink{repo: repo, onComment: func(p.Comment) error { return errors.New("write rejected token=tok_secret") }}
	_, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, sink)
	if e == nil || !strings.Contains(e.Error(), "post comment") || strings.Contains(e.Error(), "tok_secret") {
		t.Fatal(e)
	}
	if sink.hasEvent("publish", "") || sink.hasEvent("model_in", "second") {
		t.Fatal("run must stop without delivering after the failed write", sink.kinds())
	}
}

// TestFreshCommentBlocksNoChanges: a user comment that lands just before the
// Lead exits with cv_no_changes sends control back to the Lead; once the
// comment is digested, the same cv_no_changes exits.
func TestFreshCommentBlocksNoChanges(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/nochanges-gate"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"handled the request"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 2 { // the cv_no_changes exit gate: a fresh request just landed
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "please also fix the typo"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, sink)
	if e != nil || r.Status != "no_changes" || !strings.Contains(r.Summary, "handled the request") {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("note", "handle them before reporting no changes") {
		t.Fatal("fresh comment did not return control to the lead", sink.kinds())
	}
	if len(sink.comments) != 1 {
		t.Fatal("expected the single user comment", sink.comments)
	}
}
