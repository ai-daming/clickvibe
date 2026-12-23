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
	repo, bin, dir := parallelFixture(t)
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
	if !strings.Contains(err.Error(), "cv_wait") || !strings.Contains(err.Error(), "no active workers") {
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
	if !sink.hasEvent("failure", "cv_wait") || !sink.hasEvent("failure", "no active workers") {
		t.Fatalf("the failure record must carry the idle-wait cause, kinds=%v", sink.kinds())
	}
}

// TestGenuineWorkAfterIdleWaitsProceeds: idle waits and empty inbox polls
// stand in the record when the Lead finds real work — the dispatch is
// processed, the worker result integrates, and the run finishes normally.
// Prior fruitless rounds must never mis-stop a run that has moved on.
func TestGenuineWorkAfterIdleWaitsProceeds(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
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

// TestIdleWaitsStillCountAfterGenuineWork: a genuine reset clears the
// streak earned before it, but fruitless cv_wait calls after the real work
// accumulate again — the protection applies to the new no-progress streak
// with the same bound.
func TestIdleWaitsStillCountAfterGenuineWork(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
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
