package team

// #793: the wait summary distinguishes the eligible retry schedule from a
// promised execution — it states that the due check re-examines admission
// instead of unconditionally promising an automatic re-claim, and keeps
// the real cause.

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestWaitSummarySchedulesCheckNotExecution(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-admission"
	j.Digest = "admission-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"must never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	sink.issueErr = &sinkTransientErr{msg: sinkCause}
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, fastReadRetry(2))
	if err != nil {
		t.Fatalf("the run must end with the auto-wait result, not a failure: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the transient sink read converts to the auto-wait result: %+v", res)
	}
	assertWaitResult(t, res, err, sink)
	if !strings.Contains(res.Summary, "重新检查") || !strings.Contains(res.Summary, "若届时仍符合领取条件将自动继续") {
		t.Fatalf("the summary schedules the check, not the execution: %q", res.Summary)
	}
	if strings.Contains(res.Summary, "自动重新领取并继续") {
		t.Fatalf("the summary never promises the re-claim unconditionally: %q", res.Summary)
	}
	if !strings.Contains(res.Summary, sinkCause) {
		t.Fatalf("the summary keeps the real cause: %q", res.Summary)
	}
}
