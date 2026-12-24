package team

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func timeoutCauseFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	if useSandboxStandinIfNestedDenied(t) {
		useProcessStartFixtureIfDenied(t)
		return launchFixture(t)
	}
	return parallelFixture(t)
}

// The hard timeout must explain itself: a member round that hits its bound
// names the timeout and the terminated process group — never a bare
// "signal: killed" — even when the subprocess ignores SIGTERM, and the
// whole group is really gone afterwards.

// TestRoundTimeoutReportsCauseAndKillsGroup: the worker's model process
// ignores SIGTERM and hangs far beyond the 2s round timeout. The run ends
// promptly, the failure that reaches the Lead names the timeout and the
// process group, and the recorded group is dead.
func TestRoundTimeoutReportsCauseAndKillsGroup(t *testing.T) {
	repo, bin, dir := timeoutCauseFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/timeout-cause"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"stuck","task":"hang"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stopping here"}}`,
	})
	worker := fakeModelIn(t, bin, "stuck", `trap '' TERM; sleep 30`, []string{
		`{"name":"cv_done","arguments":{"summary":"never"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 2}
	start := time.Now()
	_, err := Run(context.Background(), j, models, dir, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the run must stop cleanly after the failure (the sink's designed cancel): %v", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("a hung subprocess must not wait out anything near its own runtime, took %v", elapsed)
	}
	if !sink.hasEvent("note", "timed out after") || !sink.hasEvent("note", "process group") {
		t.Fatalf("the timeout cause must name the bound and the terminated process group: %v", sink.kinds())
	}
	data, rerr := os.ReadFile(filepath.Join(dir, p.SessionsFile))
	if rerr != nil {
		t.Fatalf("the member session group must be recorded: %v", rerr)
	}
	records := p.ParseSessionRecords(data)
	if len(records) == 0 {
		t.Fatal("expected recorded session groups")
	}
	for _, rec := range records {
		if rec.Started == "" {
			t.Fatalf("session group %d was recorded without its start marker", rec.Pgid)
		}
		if probeTestGroup(t, rec.Pgid) == nil {
			st, err := p.ProcessStart(rec.Pgid)
			if err != nil && probeTestGroup(t, rec.Pgid) == nil {
				t.Fatalf("the process group %d is still present with unreadable identity: %v", rec.Pgid, err)
			}
			if err == nil && st == rec.Started {
				t.Fatalf("the timed-out process group %d must be terminated", rec.Pgid)
			}
		}
	}
}

// TestWatchdogSparesStreamingMember: the watchdog observes the member's
// continuous stdout, not only its tool calls. A model process that streams
// output for well past the no-progress bound and then completes its work is
// never killed.
func TestWatchdogSparesStreamingMember(t *testing.T) {
	repo, bin, dir := timeoutCauseFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/watchdog-stream"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"builder","task":"stream work"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "builder", `i=0
while [ $i -lt 30 ]; do echo "building step $i"; sleep 0.1; i=$((i+1)); done
echo x > s.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"streamed to the end"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f s.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 40, NoProgressSeconds: 2}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("a streaming member is working and must finish its round, got %q (%s)", res.Status, res.Summary)
	}
	if got := countEvents(sink, "failure", "watchdog"); got != 0 {
		t.Fatalf("continuous output must spare the member, watchdog failures=%d", got)
	}
	if !sink.hasEvent("done", "streamed to the end") {
		t.Fatalf("the member's own delivery must survive: %v", sink.kinds())
	}
}
