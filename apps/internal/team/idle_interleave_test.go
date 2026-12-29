package team

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regression tests for #867: an empty cv_inbox round must not clear the
// Lead's idle-wait streak. Only real progress — a dispatch, a member
// result, fresh input — may reset it, otherwise alternating empty inbox
// polls between cv_wait calls loops the Lead forever with no waitable
// object (#783 evidence). The consecutive-waits protection itself stays:
// TestIdleWaitSpinBreakerAbortsOnThirdConsecutiveWait and
// TestIdleWaitCounterResetsOnAssign in idle_wait_test.go pin the
// consecutive path and the genuine reset path.

// idleWaitsCountsAcrossEmptyInboxQueries: with no active workers and no
// pending messages, an empty cv_inbox turn between cv_wait calls adds no
// progress, so the streak survives it and the third idle cv_wait fires the
// existing protection — the run stops with a failure naming cv_wait and
// the absent workers, and the never-reached finish instruction is not
// executed.
func TestIdleWaitsCountAcrossEmptyInboxQueries(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-interleave-abort"
	j.Digest = "d-idle-interleave-abort"

	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_inbox","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_inbox","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"should never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	_, err := Run(context.Background(), j, models, dir, sink)
	if err == nil {
		t.Fatal("empty cv_inbox rounds must not reset the idle-wait streak: the third idle cv_wait must abort")
	}
	if !strings.Contains(err.Error(), "cv_wait") || !strings.Contains(err.Error(), "no active workers") || !strings.Contains(err.Error(), "no new input") {
		t.Fatalf("unexpected stop cause: %v", err)
	}
	// wait, inbox, wait, inbox, wait: the model must not be started again
	// after the aborting turn, and the scripted finish must never run.
	if n := invocations(t, bin, "lead"); n != 5 {
		t.Fatalf("expected the abort to land on lead turn 5, got %d lead turns", n)
	}
	notes := 0
	for _, ev := range sink.events {
		if ev.Kind == "note" && ev.To == "lead" && strings.Contains(ev.Text, "No workers are currently running") {
			notes++
		}
	}
	if notes != 2 {
		t.Fatalf("expected 2 guidance notes before the abort, got %d", notes)
	}
	// The reason stays checkable in the execution record: one failure line
	// for the lead carrying the idle-wait cause.
	if !sink.hasEvent("failure", "cv_wait") || !sink.hasEvent("failure", "no active workers") || !sink.hasEvent("failure", "no new input") {
		t.Fatalf("the failure record must carry the idle-wait cause, kinds=%v", sink.kinds())
	}
}

// TestGenuineWorkAfterIdleWaitsProceeds: idle waits and empty inbox polls
// stand in the record when the Lead finds real work — the dispatch is
// processed, the worker result integrates, and the run finishes normally.
// Prior fruitless rounds must never mis-stop a run that has moved on.
func TestGenuineWorkAfterIdleWaitsProceeds(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-then-real-work"
	j.Digest = "d-idle-then-real-work"

	worker := fakeModelIn(t, bin, "w1", "", []string{
		`{"name":"cv_done","arguments":{"summary":"worker finished"}}`,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_inbox","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"completed after real work"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("a real dispatch after idle waits and empty inbox polls must proceed, got error: %v", err)
	}
	if res.Status != "no_changes" {
		t.Fatalf("expected no_changes after the real work, got %+v", res)
	}
	if n := invocations(t, bin, "lead"); n != 6 {
		t.Fatalf("expected 6 lead turns, got %d", n)
	}
	if n := invocations(t, bin, "w1"); n != 1 {
		t.Fatalf("expected the assigned worker to run once, got %d", n)
	}
}

// TestFreshUserCommentAfterIdleWaitsResetsStreak: two fruitless cv_wait
// calls stand in the record when a fresh user comment is delivered through
// the comment channel before the next wait. absorbComments digests it at
// the start of the turn: the streak resets and the Lead sees the comment in
// that turn's prompt, so the following wait is idle number one, not three.
// The run finishes normally with no abort and no third guidance note.
// The comment is injected deterministically on the third channel read (one
// read per Lead turn), so no sleeps or timing assumptions are involved.
func TestFreshUserCommentAfterIdleWaitsResetsStreak(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-comment-reset"
	j.Digest = "d-idle-comment-reset"

	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // third Lead turn: the user's comment reaches the channel
			sink.comments = append(sink.comments, protocol.Comment{
				ID: "user-1", Role: "user", Text: "new direction from the human",
			})
		}
	}}
	leadPre := `if [ "$n" = 3 ]; then grep -q 'new direction from the human' "$d.in-$n.md" || exit 13; fi`
	lead := fakeModelIn(t, bin, "lead", leadPre, []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"finished after user input"}}`,
	})
	models := protocol.Models{
		Lead:           lead,
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("a fresh user comment before the next wait must reset the idle streak, got error: %v", err)
	}
	if res.Status != "no_changes" {
		t.Fatalf("expected no_changes after the delivered comment, got %+v", res)
	}
	if len(sink.comments) != 1 {
		t.Fatalf("expected the injected user comment to be delivered once, got %+v", sink.comments)
	}
	// wait, wait, wait(comment resets here), wait, finish: five Lead turns.
	// Without the delivered comment the third wait would be idle number
	// three and abort, so a passing run proves both delivery and reset.
	if n := invocations(t, bin, "lead"); n != 5 {
		t.Fatalf("expected 5 lead turns, got %d", n)
	}
	notes := 0
	for _, ev := range sink.events {
		if ev.Kind == "note" && ev.To == "lead" && strings.Contains(ev.Text, "No workers are currently running") {
			notes++
		}
	}
	if notes != 4 {
		t.Fatalf("expected 4 fruitless-wait notes (turns 1, 2, 3 and 4; the comment reset the streak before turn 3), got %d", notes)
	}
}

// TestIdleWaitsStillCountAfterGenuineWork: a genuine reset clears the
// streak earned before it, but fruitless cv_wait calls after the real work
// accumulate again — the protection applies to the new no-progress streak
// with the same bound. assign waits for the first worker result before it
// returns, so the three waits that follow are deterministically idle.
func TestIdleWaitsStillCountAfterGenuineWork(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-after-work"
	j.Digest = "d-idle-after-work"

	worker := fakeModelIn(t, bin, "w1", "", []string{
		`{"name":"cv_done","arguments":{"summary":"worker finished"}}`,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"should never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	_, err := Run(context.Background(), j, models, dir, sink)
	if err == nil {
		t.Fatal("a genuine reset must not license an endless fruitless wait streak afterwards")
	}
	if !strings.Contains(err.Error(), "cv_wait") || !strings.Contains(err.Error(), "no active workers") {
		t.Fatalf("unexpected stop cause: %v", err)
	}
	// assign, wait, wait, wait: the abort lands on the third fruitless
	// wait after the dispatch was processed.
	if n := invocations(t, bin, "lead"); n != 4 {
		t.Fatalf("expected the abort to land on lead turn 4, got %d lead turns", n)
	}
	notes := 0
	for _, ev := range sink.events {
		if ev.Kind == "note" && ev.To == "lead" && strings.Contains(ev.Text, "No workers are currently running") {
			notes++
		}
	}
	if notes != 2 {
		t.Fatalf("expected 2 guidance notes before the abort, got %d", notes)
	}
}

func TestIdleLeadStatusOnlyDoesNotSpin(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/status-only"
	j.Digest = "status-only"
	lead := fakeModelIn(t, bin, "lead", "", []string{"", "", "", `{"name":"cv_no_changes","arguments":{"summary":"must not reach"}}`})
	sink := &memSink{repo: repo}
	_, err := Run(t.Context(), j, protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "idle loop") || invocations(t, bin, "lead") != maxIdleWaits || sink.hasEvent("asked", "") {
		t.Fatalf("unbounded status turns or a human question: %v %v", err, sink.kinds())
	}
}
