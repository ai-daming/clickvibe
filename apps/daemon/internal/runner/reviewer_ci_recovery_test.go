package runner

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func TestReviewerCIHandoffResumesAfterTerminalLogWrite(t *testing.T) {
	ctx := t.Context()
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, &fakeDetachable{})
	const summary = "merge: ci checks not green: compile (FAILURE)"
	writer, err := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Trace(ctx, runlog.Entry{Type: "result", Detail: map[string]any{
		"status": "failed", "summary": summary, "session_id": run.SessionID,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := runlog.Tail(engine.LogRoot, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	writer, err = runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := engine.finishCIRouteRun(ctx, writer, run, summary); err != nil {
		t.Fatal(err)
	}
	after, err := runlog.Tail(engine.LogRoot, run, 1)
	if err != nil || after.NextOffset != before.NextOffset {
		t.Fatalf("the terminal log record was written again: before=%d after=%d err=%v", before.NextOffset, after.NextOffset, err)
	}
	finished, err := engine.Store.Run(ctx, task.ID, run.ID)
	if err != nil || finished.Status != "failed" || finished.Summary != summary || finished.FinishedAt == nil {
		t.Fatalf("terminal run was not settled: %+v (%v)", finished, err)
	}
}
