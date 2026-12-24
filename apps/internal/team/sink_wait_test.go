package team

// The auto-wait chain for the Team's own project-state reads. A Sink read
// of the issue, the comment channel or the project base that carries the
// typed transient marker — the Server's own signal on the node client —
// ends the run with the same auto-wait result a model-command outage
// fires: no further model call starts, every wait loop exits at once, and
// the run returns Status "wait" with the real, bounded, sanitized cause.
// A plain (non-typed) read failure keeps its existing semantics: notes,
// refusals and failures, never an auto-wait.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sinkTransientErr is the typed transient failure a node client read
// carries: the marker the wait decision keys on, never the wording.
type sinkTransientErr struct{ msg string }

func (e *sinkTransientErr) Error() string   { return e.msg }
func (e *sinkTransientErr) Transient() bool { return true }

// plainSinkErr is a read failure without the marker: whatever it says, it
// keeps the pre-existing failure semantics.
type plainSinkErr struct{ msg string }

func (e *plainSinkErr) Error() string { return e.msg }

const sinkCause = "comments: HTTP 503: upstream read unavailable"

// slowWorkerModel builds a worker CLI that streams progress for minutes —
// the member watchdog counts streaming output as activity, so only the
// run's own cancellation stops it — and writes its done marker only when
// it survives to the end.
// sinkWaitRunOptions shrinks only the retry backoff and comment poll for
// these runs: they still take the real bounded retry path and exhaust it
// before the typed auto-wait signal, without spending seconds per case.
func sinkWaitRunOptions() []RunOption {
	return []RunOption{
		fastReadRetry(2),
		withCommentPollForTest(20 * time.Millisecond),
	}
}

func slowWorkerModel(t *testing.T, bin, name string) []string {
	t.Helper()
	return slowReviewerModel(t, bin, name)
}

func assertWaitResult(t *testing.T, res protocol.Result, err error, sink *memSink) {
	t.Helper()
	if err != nil {
		t.Fatalf("the run must end with the auto-wait result, not a failure: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the transient sink read converts to the auto-wait result: %+v", res)
	}
	if !strings.Contains(res.Summary, "503") {
		t.Fatalf("the wait summary carries the real bounded cause: %q", res.Summary)
	}
	if strings.Contains(res.Summary, "claim-1") {
		t.Fatalf("the wait state never leaks the claim: %q", res.Summary)
	}
	if !sink.hasEvent("wait", "503") {
		t.Fatalf("the wait is recorded in the execution log: %v", sink.kinds())
	}
}

// The loop-top issue read (observeIssue) that fails with the typed marker
// ends the run before any model call.
func TestSinkIssueReadTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-issue"
	j.Digest = "issue-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"must never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	sink.issueErr = &sinkTransientErr{msg: sinkCause}
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if n := invocations(t, bin, "lead"); n != 0 {
		t.Fatalf("no model call may start after the failed read: %d", n)
	}
}

// A typed issue-read failure at the review gate stops the review before it
// starts: no reviewer is invited over an unreadable issue version.
func TestSinkReviewGateTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-gate"
	j.Digest = "gate-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"summary":"review it"}}`,
	})
	sink := &memSink{repo: repo}
	sink.issueErr = &sinkTransientErr{msg: sinkCause}
	sink.issueErrFrom = 2 // the loop-top read succeeds; the gate's read fails
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("only the deciding Lead turn runs: %d", n)
	}
}

// A typed comment-channel failure at the loop top (absorbComments) ends
// the run before any model call.
func TestSinkCommentsReadTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-comments"
	j.Digest = "comments-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"must never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	sink.readErr = &sinkTransientErr{msg: sinkCause}
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if n := invocations(t, bin, "lead"); n != 0 {
		t.Fatalf("no model call may start after the failed read: %d", n)
	}
}

// A typed project-base read failure inside the integration
// (integrateResults) stops the integration instead of noting it and
// carrying on.
func TestSinkBaseReadTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-base"
	j.Digest = "base-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"summary":"review it"}}`,
	})
	sink := &memSink{repo: repo}
	sink.readBase = func() (string, error) { return "", &sinkTransientErr{msg: sinkCause} }
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("only the deciding Lead turn runs: %d", n)
	}
}

// A typed comment-channel failure while the run waits for a human answer
// (awaitReply) ends the wait at once instead of retrying forever.
func TestSinkAwaitReplyTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-reply"
	j.Digest = "reply-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"which variant do you want?"}}`,
	})
	sink := &memSink{repo: repo}
	sink.readErr = &sinkTransientErr{msg: sinkCause}
	sink.readErrFrom = 2 // the loop-top read succeeds; the human wait's read fails
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	started := time.Now()
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("the wait for a human answer ended within the bound, not after %s", elapsed)
	}
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("the question was asked once: %d", n)
	}
}

// A typed comment-channel failure while workers run (waitWorkers) stops
// the wait and the run at once: the slow co-worker is cancelled, never
// waited out. The failing read is injected deterministically — the loop-top
// read (read 1) succeeds, the first read inside the worker wait (read 2)
// carries the typed marker — so the test never races the worker's start
// with a sleep.
func TestSinkWaitWorkersTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-workers"
	j.Digest = "workers-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"implement"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
	})
	worker := slowWorkerModel(t, bin, "worker")
	sink := &memSink{repo: repo}
	sink.readErr = &sinkTransientErr{msg: sinkCause}
	sink.readErrFrom = 2 // the loop-top read succeeds; the worker wait's read fails
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: []string{"true"}, TimeoutSeconds: 120}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	started := time.Now()
	res, err := Run(ctx, j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if elapsed := time.Since(started); elapsed > 45*time.Second {
		t.Fatalf("the worker wait ended within the bound, not after %s", elapsed)
	}
	if _, statErr := os.Stat(filepath.Join(bin, "worker.slow-done")); statErr == nil {
		t.Fatal("the slow co-worker was left running to a natural finish; it must be cancelled")
	}
}

// A typed comment-channel failure on the no_changes gate (humanUpdated)
// stops the report instead of failing the run.
func TestSinkNoChangesHumanUpdatedTransientAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-nochanges"
	j.Digest = "nochanges-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
	})
	sink := &memSink{repo: repo}
	sink.readErr = &sinkTransientErr{msg: sinkCause}
	sink.readErrFrom = 2 // the loop-top read succeeds; the report gate's read fails
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	assertWaitResult(t, res, err, sink)
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("only the deciding Lead turn runs: %d", n)
	}
}

// A plain read failure keeps its existing semantics: the loop-top issue
// read is noted and the turn proceeds, and the canceled channel after the
// question still fails the run the old way — never an auto-wait.
func TestSinkPlainReadFailureKeepsSemantics(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-plain"
	j.Digest = "plain-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"which variant?"}}`,
	})
	sink := &memSink{repo: repo}
	sink.issueErr = &plainSinkErr{msg: "plain upstream failure"}
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, sinkWaitRunOptions()...)
	if res.Status == "wait" {
		t.Fatalf("a plain read failure never converts to an auto-wait: %+v", res)
	}
	if err == nil {
		t.Fatalf("the plain failure keeps its failing semantics: %+v", res)
	}
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("the noted read lets the turn proceed: %d", n)
	}
}
