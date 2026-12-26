package team

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitSink keeps the comment channel open across a needs_input question (the
// bare memSink cancels reads after a posted comment), so a test can inject
// the human reply on a real clock.
type waitSink struct {
	*memSink
	reply func()
}

func (s *waitSink) Comments(ctx context.Context) ([]p.Comment, error) {
	s.mu.Lock()
	if s.reply != nil {
		s.reply()
	}
	s.mu.Unlock()
	return s.memSink.Comments(ctx)
}

func (s *waitSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onComment != nil {
		if err := s.onComment(c); err != nil {
			return err
		}
	}
	s.comments = append(s.comments, c)
	return nil
}

// The active-work budget must bound every kind of in-flight work, not only
// the loop boundary: a model session, a worker turn or a project check that
// is still running when the budget runs out is interrupted (its whole
// process group terminated), and the run ends as a needs_input stop whose
// summary reaches the still-writable parent context. An external revoke —
// the parent context being cancelled — keeps its own cancellation semantics.

// TestBudgetInterruptsLongMemberCall: with max_run_seconds = 2, a worker
// whose model session runs far beyond the budget is interrupted mid-flight
// instead of running to its own end: the run returns within the round
// timeout, the stop summary names the budget, no further Lead turn starts,
// and the interrupted session's process group is gone.
func TestBudgetInterruptsLongMemberCall(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/halt-interrupt"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"slow","task":"build forever"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "slow", `sleep 30`, []string{
		`{"name":"cv_done","arguments":{"summary":"never reaches this"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `exit 15`, nil)
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, MaxRunSeconds: 2}
	start := time.Now()
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("the budget must interrupt the 30s session in-flight, took %v", elapsed)
	}
	if res.Status != "needs_input" {
		t.Fatalf("an exhausted budget must pause the job, got %q (%s)", res.Status, res.Summary)
	}
	if !strings.Contains(res.Summary, "时长") || !strings.Contains(res.Summary, "上限") {
		t.Fatalf("budget stop summary must state the budget, got %q", res.Summary)
	}
	// The stop line itself reached the execution log through the still-
	// writable parent context: an interrupted budget stop is a pause, not a
	// failed run, and its halt event is queryable.
	if !sink.hasEvent("halt", "时长") {
		t.Fatalf("the budget halt must be recorded as a queryable stop line: %v", sink.kinds())
	}
	if got := modelTurns(sink, "lead"); got != 1 {
		t.Fatalf("the budget must stop the job before the next Lead turn, lead turns=%d", got)
	}
	// The interrupted session's whole process group must be gone.
	data, rerr := os.ReadFile(filepath.Join(dir, p.SessionsFile))
	if rerr != nil {
		t.Fatalf("the interrupted session group must be recorded: %v", rerr)
	}
	for _, rec := range p.ParseSessionRecords(data) {
		if probeTestGroup(t, rec.Pgid) == nil {
			if st, e := p.ProcessStart(rec.Pgid); e == nil && st == rec.Started {
				t.Fatalf("the interrupted session group %d must be terminated", rec.Pgid)
			}
		}
	}
}

// TestBudgetExcludesRealHumanWait: the budget measures active work on a
// real clock. The time the job waits for the human's answer does not
// consume it, so after a real 3s wait the remaining budget still carries
// the run into its next turn — with the wait wrongly counted (a defer that
// reads the clock at entry instead of at return), the run would halt right
// after the answer instead of asking the next question.
func TestBudgetExcludesRealHumanWait(t *testing.T) {
	repo, bin, dir := waitFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/halt-wait"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"how should we proceed?"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"second question"}}`,
	})
	sink := &waitSink{memSink: &memSink{repo: repo}}
	var askedAt time.Time
	answered := false
	questions := 0
	questionID := ""
	sink.onComment = func(c p.Comment) error {
		if c.NeedsInput {
			askedAt = time.Now()
			questions++
			questionID = c.RequestID
		}
		return nil
	}
	sink.reply = func() {
		// After the second posted question the channel goes away, ending the
		// run deterministically (the reply was already injected once).
		if questions >= 2 {
			sink.readCanceled = true
			return
		}
		if askedAt.IsZero() || answered || time.Since(askedAt) < 3*time.Second {
			return
		}
		answered = true
		sink.comments = append(sink.comments, p.Comment{ID: "u1", Role: "user", Author: "pm", Text: "proceed as planned", QuestionID: questionID})
	}
	models := p.Models{Lead: lead, TimeoutSeconds: 30, MaxRunSeconds: 2}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := Run(ctx, j, models, dir, sink, withCommentPollForTest(100*time.Millisecond))
	// The run must continue past the wait into the next turn, and stop at
	// the sink's designed cancel after the second question.
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the run must continue past the wait into the next turn (stopping at the sink's designed cancel): %v", err)
	}
	sink.mu.Lock()
	posted := 0
	for _, c := range sink.comments {
		if c.NeedsInput {
			posted++
		}
	}
	sink.mu.Unlock()
	if posted != 2 {
		t.Fatalf("the remaining budget after the real wait must carry the next turn: questions posted=%d", posted)
	}
	if !answered {
		t.Fatal("the test must have injected the human reply after the real wait")
	}
}
