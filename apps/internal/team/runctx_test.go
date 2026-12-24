package team

// The run's context discipline: every active path — model sessions, worker
// waits, reviews, integrations — lives under the derived budget context;
// the budget watcher never outlives the run; a fired breaker delivers its
// stop line through the still-writable parent context; and an external
// revoke — the parent context being cancelled — keeps its own cancellation
// semantics and is never converted into a hard stop.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// moveHead commits one more change on the repo's main branch and returns
// the new head SHA.
func moveHead(t *testing.T, repo string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "more.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run("add", ".")
	run("commit", "-qm", "more")
	return headSHA(t, repo)
}

// waitForEvent polls the sink until an event of the given kind lands.
func waitForEvent(t *testing.T, sink *memSink, kind string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if sink.hasEvent(kind, "") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("event %q never reached the sink: %v", kind, sink.kinds())
}

// TestStaleBranchEarlyReturnJoinsBudgetWatcher: the budget watcher starts
// before the run's first git inspection, so an early validation failure —
// a stale branch — must cancel and join it before returning. A leaked
// watcher would keep polling a run that no longer exists.
func TestStaleBranchEarlyReturnJoinsBudgetWatcher(t *testing.T) {
	repo, bin, dir := serialFixture(t)
	base := headSHA(t, repo)
	stale := moveHead(t, repo)
	j := baseJob(repo)
	j.Base = base
	j.Branch = "clickvibe/stale"
	if err := exec.Command("git", "-C", repo, "update-ref", "refs/heads/clickvibe/stale", stale).Run(); err != nil {
		t.Fatal(err)
	}
	lead := fakeModelIn(t, bin, "lead", "", nil)
	models := p.Models{Lead: lead, TimeoutSeconds: 30}
	// Sample the quietest count over a short window: other goroutines of
	// concurrently running tests may come and go, but a leaked watcher
	// stays for good.
	settle := func() int {
		best := runtime.NumGoroutine()
		for i := 0; i < 10; i++ {
			time.Sleep(20 * time.Millisecond)
			if n := runtime.NumGoroutine(); n < best {
				best = n
			}
		}
		return best
	}
	before := settle()
	_, err := Run(context.Background(), j, models, dir, &memSink{repo: repo})
	if err == nil || !strings.Contains(err.Error(), "stale branch") {
		t.Fatalf("a stale branch must refuse to run: %v", err)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the budget watcher leaked: %d goroutines before the run, %d still up after", before, runtime.NumGoroutine())
}

// TestExternalRevokeNeverManufacturesHalt: cancelling the parent context —
// a revoke — ends the run with its own cancellation error, and the run
// never converts it into the hard-stop needs_input: the structured stop
// summary is reserved for the run's own breakers.
func TestExternalRevokeNeverManufacturesHalt(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/revoke"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"slow","task":"build forever"}]}}`,
	})
	worker := fakeModelIn(t, bin, "slow", `sleep 30`, []string{
		`{"name":"cv_done","arguments":{"summary":"never"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		res p.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := Run(ctx, j, models, dir, sink)
		done <- outcome{res, err}
	}()
	waitForEvent(t, sink, "assign")
	cancel()
	var out outcome
	select {
	case out = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a revoked run must end promptly")
	}
	if out.err == nil {
		t.Fatal("a revoked run must fail, not deliver")
	}
	if out.res.Status == "needs_input" || sink.hasEvent("halt", "") {
		t.Fatalf("a revoke must never manufacture a hard stop: %q %v", out.res.Status, sink.kinds())
	}
}

// TestBudgetTimerArmsForUnusedBudget: the budget watcher arms a timer for
// exactly the unused budget — no polling gap — so a 100ms budget cancels
// right at its expiry, a pause (a human wait) holds the timer past the
// whole bound — nothing fires while no active work runs — and the resume
// re-arms for the remainder, which then fires.
func TestBudgetTimerArmsForUnusedBudget(t *testing.T) {
	t.Parallel()
	startWatcher := func(limit time.Duration) (*team, context.CancelFunc, chan struct{}) {
		t.Helper()
		tm := &team{guard: guard{maxRun: limit}}
		tm.budget.start = time.Now()
		tm.budget.wake = make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go tm.watchBudget(ctx, cancel, done)
		return tm, cancel, done
	}
	// Phase 1: active work only — the timer fires at the expiry itself.
	_, cancel, done := startWatcher(100 * time.Millisecond)
	defer cancel()
	start := time.Now()
	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 350*time.Millisecond {
			t.Fatalf("the budget timer must fire at the expiry, not a poll interval later: %v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the budget timer never fired")
	}
	// Phase 2: a paused clock is not active work — a wait longer than the
	// whole bound must not fire, and the resume re-arms for the remainder.
	tm2, cancel2, done2 := startWatcher(150 * time.Millisecond)
	defer cancel2()
	tm2.budget.pause(time.Now())
	time.Sleep(400 * time.Millisecond)
	select {
	case <-done2:
		t.Fatal("a paused budget must not fire: a human wait is not active work")
	default:
	}
	tm2.budget.resume(time.Now())
	start = time.Now()
	select {
	case <-done2:
		if elapsed := time.Since(start); elapsed > 450*time.Millisecond {
			t.Fatalf("the resume must re-arm for the remaining budget: %v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the resumed budget timer never fired")
	}
}

// TestIntegrateLeavesNoWorktreeRegistration: after a run that integrated
// and delivered worker commits, the project repo holds no integrate scratch
// worktree registration and the claim directory holds no integrate
// directory — the registration never outlives the run.
func TestIntegrateLeavesNoWorktreeRegistration(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/integrate-clean"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("the run must deliver, got %q (%s)", res.Status, res.Summary)
	}
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "/integrate-") {
		t.Fatalf("no integrate registration may survive the run: %s", out)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "integrate-") {
			t.Fatalf("no integrate scratch worktree may survive the run: %s", e.Name())
		}
	}
}
