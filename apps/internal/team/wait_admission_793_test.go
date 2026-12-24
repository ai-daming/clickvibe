package team

// #870: the Team reports the read failure and recorded progress. The Server
// determines the schedule and rechecks eligibility (#793).

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProjectReadWaitReportsFactsBeforeScheduling(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-admission"
	j.Digest = "admission-wait-digest"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"must never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	const cause = "issue: HTTP 503: upstream read unavailable"
	sink.issueErr = &sinkTransientErr{msg: strings.Repeat("padding ", 100) + "\n" +
		j.Claim + " Authorization: Bearer opaque-read-credential " + cause}
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink, fastReadRetry(2))
	if err != nil {
		t.Fatalf("the run must end with the auto-wait result, not a failure: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the transient sink read converts to the auto-wait result: %+v", res)
	}
	if res.Wait == nil || res.Wait.Stage != protocol.WaitStageProjectStateRead {
		t.Errorf("project read wait must report its stage: %+v", res.Wait)
	} else {
		reason := res.Wait.Reason
		if !strings.HasSuffix(reason, cause) || len([]rune(reason)) > 401 || strings.ContainsAny(reason, "\r\n") {
			t.Errorf("want bounded, single-line wait reason ending with the upstream failure: %q", reason)
		}
		for _, secret := range []string{j.Claim, "opaque-read-credential"} {
			if strings.Contains(reason, secret) {
				t.Errorf("wait reason leaked a credential: %q", reason)
			}
		}
	}
	if !res.RetryAt.IsZero() {
		t.Errorf("a project read failure has no provider retry hint: %v", res.RetryAt)
	}
	for _, want := range []string{"项目外部状态", cause, "执行记录", "不会保留"} {
		if !strings.Contains(res.Summary, want) || !sink.hasEvent("wait", want) {
			t.Errorf("summary and wait log must keep %q: %q", want, res.Summary)
		}
	}
	for _, unexpected := range []string{"自动", "退避", "重新检查", "人工介入", "恢复时间"} {
		if strings.Contains(res.Summary, unexpected) || sink.hasEvent("wait", unexpected) {
			t.Errorf("summary or wait log reported a scheduling decision (%q): %q", unexpected, res.Summary)
		}
	}
	for _, secret := range []string{j.Claim, "opaque-read-credential"} {
		if strings.Contains(res.Summary, secret) || sink.hasEvent("wait", secret) {
			t.Errorf("summary or wait log leaked a credential")
		}
	}
}
