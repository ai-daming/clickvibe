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

// Comments returns the comments recorded so far. readErr (when set) is
// returned from the readErrFrom-th read on — a typed transient marker or
// a plain failure; if readCanceled is set the channel has gone away and
// every read fails with context.Canceled.
func (s *memSink) Comments(_ context.Context) ([]p.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readCalls++
	if s.readErr != nil && s.readCalls >= max(s.readErrFrom, 1) {
		return nil, s.readErr
	}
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
	turns    int // number of successful Comments reads
	err      error
	asked    bool
	replied  bool
	question string // request ID of the Lead's question the human answers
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
		// The human explicitly answers the exact Lead question before the
		// next poll; its persisted QuestionID binds it to that question.
		s.replied = true
		s.comments = append(s.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "keep both changes", QuestionID: s.question})
	}
	return append([]p.Comment(nil), s.comments...), nil
}

func (s *feedbackSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.ID = "c-lead-1"
	s.asked = true
	if c.NeedsInput {
		s.question = c.RequestID
	}
	s.comments = append(s.comments, c)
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
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/with-feedback"
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 2 ]; then test "$(grep -c '\[user pm\] keep both changes' "$d.in-$n.md")" = 1 || exit 13; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"first","task":"make initial change"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"Which edits remain?"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"more","task":"implement addition and keep both changes"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `if [ "$n" = 2 ]; then grep -q 'keep both changes' "$d.in-2.md" || exit 14; grep -q 'Feedback:' "$d.in-2.md" && exit 16; fi
echo yes > "$n.txt"`, []string{
		`{"name":"cv_done","arguments":{"summary":"first"}}`,
		`{"name":"cv_done","arguments":{"summary":"more"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f 1.txt && test -f 2.txt && grep -q 'keep both changes' "$d.in-1.md" || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"both present"}}`,
	})
	sink := &feedbackSink{memSink: &memSink{repo: repo}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, e := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, sink)
	// The lead asked exactly one question with its own words, role and request ID.
	if len(sink.proposals) != 0 {
		t.Fatal("plain question proposed an edit", sink.proposals)
	}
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
	if !sink.hasEvent("answered", "") || !sink.hasEvent("asked", "needs_input: Which edits remain?") {
		t.Fatal("question not logged", sink.kinds())
	}
}

func TestRunStopsAtFirstSinkFailure(t *testing.T) {
	t.Parallel()
	repo := initRepoIn(t, t.TempDir())
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	const ask = `{"name":"cv_needs_input","arguments":{"summary":"Which edits remain?"}}`
	cases := []struct {
		phase, action, want string
		sink                memSink
	}{
		{"log", ask, "sink closed", memSink{failOn: 1}},
		{"feedback", ask, "feedback unavailable", memSink{}},
		{"question", ask, "post comment", memSink{onComment: func(p.Comment) error { return errors.New("write rejected token=tok_secret") }}},
		{"proposal", `{"name":"cv_needs_input","arguments":{"summary":"改验收","proposed_body":"new body"}}`, "propose body", memSink{proposeErr: true}},
		{"plan", `{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}],"spec":"the plan"}}`, "record spec", memSink{specErr: true}},
	}
	for i := range cases {
		tc := &cases[i]
		j.Branch = "clickvibe/" + tc.phase
		s := &tc.sink
		s.repo = repo
		var sink p.Sink = s
		if tc.phase == "feedback" {
			sink = &feedbackSink{memSink: s, err: errors.New(tc.want)}
		}
		bin, dir := newFixtureDir(t)
		lead := fakeModelIn(t, bin, tc.phase, "", []string{tc.action, ask})
		result, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: []string{"false"}, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), "tok_secret") || tc.phase == "plan" && !strings.Contains(err.Error(), "team lead phase") {
			t.Fatalf("%s: wrong failure: %v", tc.phase, err)
		}
		if result.Status != "" || result.Head != "" || hasPublish(s) || len(s.comments)+len(s.proposals)+len(s.specs) != 0 {
			t.Fatalf("%s: continued after failure: %+v %v", tc.phase, result, s.kinds())
		}
		wantTurns := 1
		if tc.phase == "feedback" || tc.phase == "log" {
			wantTurns = 0
		}
		if n := modelTurns(s, "lead"); n != wantTurns || s.hasEvent("model_in", "Agent: dev") {
			t.Fatalf("%s: lead ran %d times, want %d, events %v", tc.phase, n, wantTurns, s.kinds())
		}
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

// TestAwaitReply: under synctest the poll loop runs on virtual time. Only a
// newly observed user comment persisted with QuestionID == question wakes the
// wait; an explicit answer already on the channel returns on the first read
// with no polling at all. Ordinary comments, own/assistant comments, stale
// answers for another question, read failures and cancellation never count
// as an answer.
func TestAwaitReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// An explicit answer already present for this exact question: the
		// first read suffices.
		sink := &pollSink{memSink: memSink{repo: "r"}}
		sink.comments = []p.Comment{{ID: "u1", Role: "user", Text: "already there", QuestionID: "q-live"}}
		tm := &team{sink: sink, seen: map[string]string{}, inbox: map[string][]msg{}}
		if woken, err := tm.awaitReply(t.Context(), "q-live"); err != nil || woken != "reply" {
			t.Fatalf("explicit existing answer: woken=%q err=%v", woken, err)
		}
		if sink.reads != 1 {
			t.Fatal("waited despite an existing explicit reply", sink.reads)
		}
		// No matching explicit answer: own question, assistant comments, an
		// ordinary supplement and a stale answer for another question must
		// not wake it; the exact question's bound answer does.
		sink2 := &pollSink{memSink: memSink{repo: "r"}, fail: 4}
		tm2 := &team{sink: sink2, seen: map[string]string{}, inbox: map[string][]msg{}}
		done := make(chan string, 1)
		errs := make(chan error, 1)
		go func() {
			woken, err := tm2.awaitReply(context.Background(), "q-live")
			done <- woken
			errs <- err
		}()
		time.Sleep(commentPoll / 2)
		sink2.mu.Lock()
		sink2.comments = append(sink2.comments,
			p.Comment{ID: "q1", Role: "lead", Text: "?", RequestID: "q-live", NeedsInput: true, Options: []string{"方案 A", "方案 B"}},
			p.Comment{ID: "a1", Role: "assistant", Text: "thinking"},
			p.Comment{ID: "u-plain", Role: "user", Text: "另外请支持 HEIC 图片"},
			p.Comment{ID: "u-stale", Role: "user", Text: "方案 A", QuestionID: "q-old"})
		sink2.mu.Unlock()
		time.Sleep(6 * commentPoll)
		select {
		case woken := <-done:
			t.Fatalf("non-matching comment triggered wake: %q", woken)
		default:
		}
		sink2.mu.Lock()
		sink2.comments = append(sink2.comments, p.Comment{ID: "u1", Role: "user", Text: "方案 B", QuestionID: "q-live"})
		sink2.mu.Unlock()
		if woken := <-done; woken != "reply" {
			t.Fatalf("woken = %q, want reply", woken)
		}
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if len(tm2.inbox["lead"]) != 1 {
			t.Fatal("expected exactly one sanitized note", tm2.inbox["lead"])
		}
		for _, m := range tm2.inbox["lead"] {
			if strings.Contains(m.Text, "tok_secret") {
				t.Fatal("note leaks raw error", m.Text)
			}
		}
		// Cancellation returns at once and never reports an answer.
		gone := &memSink{repo: "r", readCanceled: true}
		if woken, err := (&team{sink: gone}).awaitReply(t.Context(), "q-live"); woken != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled channel must return immediately: woken=%q err=%v", woken, err)
		}
	})
}
