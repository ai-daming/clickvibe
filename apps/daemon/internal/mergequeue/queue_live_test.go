package mergequeue

// Live hot-settings behavior: shared node and per-Lane check capacity, live
// batch size at the next group formation, command current at check
// admission, stale check revalidation at the exact publish candidate SHA,
// the hot settings guard around publish admission, and pending-intent
// recovery under live settings.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// liveSettingsStub serves mutable hot settings for queue repos.
type liveSettingsStub struct {
	mu    sync.Mutex
	node  int
	repos map[string]*config.GitMergeQueue
}

func (s *liveSettingsStub) current(repo string) (int, *config.GitMergeQueue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node, s.repos[repo]
}

func (s *liveSettingsStub) set(node int, repo string, settings *config.GitMergeQueue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.node = node
	if repo != "" {
		s.repos[repo] = settings
	}
}

// liveTestGit adds admission observation and staged release control on top
// of the fake git. Checks block on tokens (when wired) so tests can stage
// capacity changes while checks are running.
type liveTestGit struct {
	*queueTestGit
	mu         sync.Mutex
	commands   []string
	running    int
	maxRun     int
	tokens     chan struct{}
	publishes  [][2]string // recorded {base, head} per publish call
	gate       chan struct{}
	skipWrites int // first N publish calls skip the real write and report unknown
}

func (g *liveTestGit) Check(ctx context.Context, candidate *Candidate, command string) error {
	g.mu.Lock()
	g.commands = append(g.commands, command)
	g.running++
	if g.running > g.maxRun {
		g.maxRun = g.running
	}
	tokens := g.tokens
	g.mu.Unlock()
	if tokens != nil {
		select {
		case <-tokens:
		case <-ctx.Done():
			g.mu.Lock()
			g.running--
			g.mu.Unlock()
			return ctx.Err()
		}
	}
	err := g.queueTestGit.Check(ctx, candidate, command)
	g.mu.Lock()
	g.running--
	g.mu.Unlock()
	return err
}

func (g *liveTestGit) Publish(ctx context.Context, remote, branch string, candidate *Candidate) error {
	g.mu.Lock()
	var skip bool
	var gate chan struct{}
	if g.skipWrites > 0 {
		skip = true
		g.skipWrites--
	}
	if g.gate != nil {
		gate = g.gate
	}
	g.publishes = append(g.publishes, [2]string{candidate.Base, candidate.Head})
	g.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if skip {
		return ErrPublishUnknown
	}
	return g.queueTestGit.Publish(ctx, remote, branch, candidate)
}

func (g *liveTestGit) checkCommands() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.commands...)
}

func (g *liveTestGit) concurrent() (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running, g.maxRun
}

func (g *liveTestGit) recordedPublishes() [][2]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([][2]string(nil), g.publishes...)
}

// liveRequest builds an unmanaged request whose lane derives to repo.
func liveRequest(repo, branch string, i int) Request {
	task := fmt.Sprintf("task-%04d", i)
	return Request{
		Lane: Lane(repo, branch, "/remote"), Remote: "/remote", Branch: branch,
		TaskID: task, Ref: "refs/heads/" + task, Head: hexHead(task),
		CheckCommand: "cmd-1", BatchSize: 4, ParallelChecks: 4,
	}
}

// insertLiveRequests pre-enqueues total identities matching liveRequest.
func insertLiveRequests(t *testing.T, q *Queue, req Request, total int) {
	t.Helper()
	for i := range total {
		task := fmt.Sprintf("task-%04d", i)
		if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
			Lane: req.Lane, TaskID: task, Ref: "refs/heads/" + task, Head: hexHead(task),
		}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s within %s", what, timeout)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestLiveCheckNodeCapSharedAcrossRepos(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 1, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd", BatchSize: 4, ParallelChecks: 4},
		"beta/project":  {CheckCommand: "cmd", BatchSize: 4, ParallelChecks: 4},
	}}
	q.CurrentSettings = stub.current
	obs.mu.Lock()
	obs.tokens = make(chan struct{})
	obs.mu.Unlock()

	reqA, reqB := liveRequest("alpha/project", "main", 0), liveRequest("beta/project", "main", 1)
	done := make(chan error, 2)
	for _, req := range []Request{reqA, reqB} {
		go func(req Request) {
			_, err := q.Submit(t.Context(), req)
			done <- err
		}(req)
	}
	// Only one of the two repos may check while the shared node cap is 1.
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 1
	}, "first check to start")
	time.Sleep(100 * time.Millisecond)
	if running, maxRun := obs.concurrent(); running != 1 || maxRun != 1 {
		t.Fatalf("two repos must share one node slot, running=%d max=%d", running, maxRun)
	}
	obs.mu.Lock()
	close(obs.tokens)
	obs.mu.Unlock()
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("submits did not finish")
		}
	}
	if _, maxRun := obs.concurrent(); maxRun != 1 {
		t.Fatalf("node cap violated across repos: max=%d", maxRun)
	}
}

func TestLiveCheckPerLaneCapForBranchesOfOneRepo(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 4, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd", BatchSize: 1, ParallelChecks: 1},
	}}
	q.CurrentSettings = stub.current
	obs.mu.Lock()
	obs.tokens = make(chan struct{})
	obs.mu.Unlock()

	// Two branches of one repo each hold one lane slot concurrently; the
	// node has free slots but no lane may exceed its own cap.
	reqMain, reqDev := liveRequest("alpha/project", "main", 0), liveRequest("alpha/project", "dev", 1)
	insertLiveRequests(t, q, reqMain, 2)
	reqDevEntry := store.MergeQueueEntry{
		Lane: reqDev.Lane, TaskID: reqDev.TaskID, Ref: reqDev.Ref, Head: reqDev.Head,
	}
	if _, err := q.store.EnqueueMerge(t.Context(), reqDevEntry); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for _, req := range []Request{reqMain, reqDev} {
		go func(req Request) {
			_, err := q.Submit(t.Context(), req)
			done <- err
		}(req)
	}
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 2
	}, "both lanes to check concurrently")
	time.Sleep(100 * time.Millisecond)
	if running, maxRun := obs.concurrent(); running != 2 || maxRun != 2 {
		t.Fatalf("lane caps must bound concurrency, running=%d max=%d", running, maxRun)
	}
	obs.mu.Lock()
	close(obs.tokens)
	obs.mu.Unlock()
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("submits did not finish")
		}
	}
	if _, maxRun := obs.concurrent(); maxRun != 2 {
		t.Fatalf("expected per-lane cap of 1 with two lanes, max=%d", maxRun)
	}
}

func TestLiveCheckRaiseWakesSpeculativeWaiters(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 1, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd", BatchSize: 1, ParallelChecks: 3},
	}}
	q.CurrentSettings = stub.current
	obs.mu.Lock()
	obs.tokens = make(chan struct{})
	obs.mu.Unlock()

	// Three entries form three speculative groups; the node cap admits one,
	// and every raise must wake the waiting demand without any release.
	req := liveRequest("alpha/project", "main", 0)
	req.BatchSize, req.ParallelChecks = 1, 3
	insertLiveRequests(t, q, req, 3)
	done := make(chan error, 1)
	go func() {
		_, err := q.Submit(t.Context(), req)
		done <- err
	}()
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 1
	}, "first check to start")

	stub.set(2, "", nil)
	q.NotifySettingsChanged()
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 2
	}, "raise to wake a speculative waiter")

	stub.set(3, "", nil)
	q.NotifySettingsChanged()
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 3
	}, "second raise to wake the remaining waiter")

	obs.mu.Lock()
	close(obs.tokens)
	obs.mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submit did not finish")
	}
	if _, maxRun := obs.concurrent(); maxRun != 3 {
		t.Fatalf("all three checks must have run: max=%d", maxRun)
	}
	if got := len(obs.checkCommands()); got != 3 {
		t.Fatalf("expected 3 admitted checks, got %d", got)
	}
}

func TestLiveCheckLowerDrainsThenAdmitsBelowBothCaps(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 2, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd", BatchSize: 1, ParallelChecks: 3},
	}}
	q.CurrentSettings = stub.current
	obs.mu.Lock()
	tokens := make(chan struct{}, 3)
	obs.tokens = tokens
	obs.mu.Unlock()

	req := liveRequest("alpha/project", "main", 0)
	req.BatchSize, req.ParallelChecks = 1, 3
	insertLiveRequests(t, q, req, 3)
	done := make(chan error, 1)
	go func() {
		_, err := q.Submit(t.Context(), req)
		done <- err
	}()
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 2
	}, "two checks to start under node cap 2")

	stub.set(1, "", nil)
	q.NotifySettingsChanged()
	// The third check must stay blocked while either running check keeps
	// the drained total at the lowered cap, even after the wake.
	time.Sleep(150 * time.Millisecond)
	if running, _ := obs.concurrent(); running != 2 || len(obs.checkCommands()) != 2 {
		t.Fatalf("lowered cap must not admit before draining: running=%d commands=%d",
			running, len(obs.checkCommands()))
	}
	tokens <- struct{}{} // one check finishes; total drops to 1: still not below cap 1
	time.Sleep(150 * time.Millisecond)
	if running, _ := obs.concurrent(); running != 1 || len(obs.checkCommands()) != 2 {
		t.Fatalf("cap 1 admits only below one running check: running=%d commands=%d",
			running, len(obs.checkCommands()))
	}
	tokens <- struct{}{} // second finishes; total 0: below cap, admit the waiter
	waitFor(t, 2*time.Second, func() bool {
		_, maxRun := obs.concurrent()
		return maxRun == 2 && len(obs.checkCommands()) == 3
	}, "drained waiter to be admitted below both caps")
	tokens <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submit did not finish")
	}
}

func TestLiveBatchSizeAtNextGroupFormation(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 4, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd", BatchSize: 2, ParallelChecks: 2},
	}}
	q.CurrentSettings = stub.current

	req := liveRequest("alpha/project", "main", 0)
	insertLiveRequests(t, q, req, 6)
	// First advance forms its groups with the then-current batch size 2.
	if _, err := q.Submit(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if published := obs.recordedPublishes(); len(published) != 2 {
		t.Fatalf("first advance must form two groups of two: %v", published)
	}
	// The next groups take the batch size current at their formation: an
	// unmerged submitter drives the next advance after the size change.
	stub.set(4, "alpha/project", &config.GitMergeQueue{
		CheckCommand: "cmd", BatchSize: 1, ParallelChecks: 2,
	})
	if _, err := q.Submit(t.Context(), liveRequest("alpha/project", "main", 5)); err != nil {
		t.Fatal(err)
	}
	if published := obs.recordedPublishes(); len(published) != 4 {
		t.Fatalf("next groups must form with the live size 1: %v", published)
	}
	if git.largestPublish != 2 {
		t.Fatalf("no publish may exceed the batch size in force: %d", git.largestPublish)
	}
}

func TestLiveCheckCommandCurrentAtAdmission(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 1, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd-1", BatchSize: 1, ParallelChecks: 1},
	}}
	q.CurrentSettings = stub.current
	obs.mu.Lock()
	tokens := make(chan struct{}, 2)
	obs.tokens = tokens
	obs.mu.Unlock()

	req := liveRequest("alpha/project", "main", 0)
	req.BatchSize, req.ParallelChecks = 1, 1
	insertLiveRequests(t, q, req, 2)
	done := make(chan error, 1)
	go func() {
		_, err := q.Submit(t.Context(), req)
		done <- err
	}()
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 1
	}, "first check to start")

	// Change the command while the first check runs; the waiting second
	// check must start under the command current at its admission.
	stub.set(1, "alpha/project", &config.GitMergeQueue{
		CheckCommand: "cmd-2", BatchSize: 1, ParallelChecks: 1,
	})
	tokens <- struct{}{}
	waitFor(t, 2*time.Second, func() bool {
		commands := obs.checkCommands()
		return len(commands) == 2 && commands[1] == "cmd-2"
	}, "second check to start under the current command")
	tokens <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submit did not finish")
	}
	if commands := obs.checkCommands(); !equalStrings(commands, []string{"cmd-1", "cmd-2"}) {
		t.Fatalf("commands must be read at admission: %v", commands)
	}
}

// spyGit wraps the real Git adapter with recording and controlled failures.
type spyGit struct {
	Git
	mu         sync.Mutex
	commands   []string
	checkHeads []string
	publishes  [][2]string
	// afterCheck runs after each completed Check.
	afterCheck func(command string, head string)
	// beforePublish runs before the real write; returning an error skips
	// the push and records the attempt.
	beforePublish func(candidate *Candidate, attempt int) error
}

func (g *spyGit) Check(ctx context.Context, c *Candidate, command string) error {
	err := g.Git.Check(ctx, c, command)
	g.mu.Lock()
	g.commands = append(g.commands, command)
	g.checkHeads = append(g.checkHeads, c.Head)
	after := g.afterCheck
	g.mu.Unlock()
	if after != nil {
		after(command, c.Head)
	}
	return err
}

func (g *spyGit) Publish(ctx context.Context, remote, branch string, candidate *Candidate) error {
	g.mu.Lock()
	attempt := len(g.publishes) + 1
	before := g.beforePublish
	g.mu.Unlock()
	if before != nil {
		if err := before(candidate, attempt); err != nil {
			g.mu.Lock()
			g.publishes = append(g.publishes, [2]string{candidate.Base, candidate.Head})
			g.mu.Unlock()
			return err
		}
	}
	err := g.Git.Publish(ctx, remote, branch, candidate)
	g.mu.Lock()
	g.publishes = append(g.publishes, [2]string{candidate.Base, candidate.Head})
	g.mu.Unlock()
	return err
}

func (g *spyGit) checkCommands() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.commands...)
}

func (g *spyGit) recordedPublishes() [][2]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([][2]string(nil), g.publishes...)
}

// liveGitQueue builds a queue over the real fixture remote with live settings.
func liveGitQueue(t *testing.T, mq *Git, remote string) (*Queue, *spyGit, *liveSettingsStub, Request) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	spy := &spyGit{Git: *mq}
	queue := New(db, *mq, 2)
	queue.git = spy
	stub := &liveSettingsStub{node: 2, repos: map[string]*config.GitMergeQueue{
		"local/project": {CheckCommand: "true", BatchSize: 2, ParallelChecks: 2},
	}}
	queue.CurrentSettings = stub.current
	req := testRequest(0)
	req.Remote, req.Branch = remote, "dev"
	req.Lane = Lane("local/project", "dev", remote)
	req.BatchSize, req.ParallelChecks = 2, 2
	return queue, spy, stub, req
}

func TestLiveStaleSuccessfulCheckRevalidatedAtPublishCandidate(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")

	// The check succeeds under the obsolete command; the committed command
	// changes before publish admission and must revalidate the exact
	// candidate before admitting the write.
	var flipped bool
	spy.afterCheck = func(string, string) {
		if !flipped {
			flipped = true
			stub.set(2, "local/project", &config.GitMergeQueue{
				CheckCommand: "test -f base.txt", BatchSize: 2, ParallelChecks: 2,
			})
		}
	}
	result, err := queue.Submit(t.Context(), req)
	if err != nil {
		t.Fatalf("stale successful check must revalidate and land: %v", err)
	}
	commands := spy.checkCommands()
	if !equalStrings(commands, []string{"true", "test -f base.txt"}) {
		t.Fatalf("expected revalidation under the current command: %v", commands)
	}
	if spy.checkHeads[1] != spy.checkHeads[0] || spy.checkHeads[1] != result.Candidate {
		t.Fatalf("revalidation must run on the exact publish candidate: %v vs %s",
			spy.checkHeads, result.Candidate)
	}
	if tip := sh(t, remote, "rev-parse", "refs/heads/dev"); tip != result.Candidate {
		t.Fatalf("candidate did not land: %s vs %s", tip, result.Candidate)
	}
	entry, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeMerged || entry.Candidate != result.Candidate {
		t.Fatalf("merged entry mismatch: %+v %v", entry, err)
	}
}

func TestLiveStaleSuccessfulCheckFailingUnderNewCommandRoutesRepair(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")
	before := sh(t, remote, "rev-parse", "refs/heads/dev")

	var flipped bool
	spy.afterCheck = func(string, string) {
		if !flipped {
			flipped = true
			stub.set(2, "local/project", &config.GitMergeQueue{
				CheckCommand: "test -f missing-revalidation-file", BatchSize: 2, ParallelChecks: 2,
			})
		}
	}
	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrNeedsRepair) {
		t.Fatalf("a failed revalidation must route to repair: %v", err)
	}
	if len(spy.recordedPublishes()) != 0 {
		t.Fatalf("a failed revalidation must not write: %v", spy.recordedPublishes())
	}
	if tip := sh(t, remote, "rev-parse", "refs/heads/dev"); tip != before {
		t.Fatalf("target moved during failed revalidation: %s vs %s", tip, before)
	}
	entry, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeRepair || entry.Reason == "" {
		t.Fatalf("expected a repair entry with a cause: %+v %v", entry, err)
	}
}

func TestLiveStaleFailedCheckRevalidatedBeforeRepair(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")
	stub.set(2, "local/project", &config.GitMergeQueue{
		CheckCommand: "test -f missing-original-file", BatchSize: 2, ParallelChecks: 2,
	})

	// The check fails under the obsolete command; the current command must
	// revalidate the exact candidate before any repair assignment.
	var flipped bool
	spy.afterCheck = func(string, string) {
		if !flipped {
			flipped = true
			stub.set(2, "local/project", &config.GitMergeQueue{
				CheckCommand: "true", BatchSize: 2, ParallelChecks: 2,
			})
		}
	}
	result, err := queue.Submit(t.Context(), req)
	if err != nil {
		t.Fatalf("stale failed check must revalidate and land: %v", err)
	}
	if commands := spy.checkCommands(); !equalStrings(commands, []string{
		"test -f missing-original-file", "true",
	}) {
		t.Fatalf("expected revalidation under the current command: %v", commands)
	}
	if spy.checkHeads[1] != result.Candidate {
		t.Fatalf("revalidation must run on the exact candidate: %v vs %s",
			spy.checkHeads, result.Candidate)
	}
}

func TestLiveStaleFailedCheckUnderCurrentCommandForcesRepairWithDiagnostics(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	queue.LogRoot = t.TempDir()
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")
	req.Managed = true
	task := seedManagedTasks(t, queue, "local/project", 1)[0]
	req.TaskID = task.ID
	if _, err := queue.store.UpdateTask(t.Context(), task.ID, store.Running, func(t *store.Task) error {
		t.State, t.ReviewedSHA = store.Merging, req.Head
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stub.set(2, "local/project", &config.GitMergeQueue{
		CheckCommand: "test -f missing-original-file", BatchSize: 2, ParallelChecks: 2,
	})

	// Both commands fail, but the repair must come from the command current
	// now, with its own recorded diagnostic.
	var flipped bool
	spy.afterCheck = func(string, string) {
		if !flipped {
			flipped = true
			stub.set(2, "local/project", &config.GitMergeQueue{
				CheckCommand: "sh -c 'echo missing-current-file >&2; exit 1'",
				BatchSize:    2, ParallelChecks: 2,
			})
		}
	}
	_, err := queue.Submit(t.Context(), req)
	if !errors.Is(err, ErrNeedsRepair) {
		t.Fatalf("expected repair: %v", err)
	}
	if !strings.Contains(err.Error(), "missing-current-file") {
		t.Fatalf("repair must carry the current command's cause: %v", err)
	}
	entry, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeRepair {
		t.Fatalf("expected a repair entry: %+v %v", entry, err)
	}
	if entry.DiagnosticID == "" {
		t.Fatalf("expected a recorded check diagnostic for %s", req.TaskID)
	}
	if len(spy.recordedPublishes()) != 0 {
		t.Fatalf("repair must not write: %v", spy.recordedPublishes())
	}
}

func TestPublishAdmissionGuardHoldsCommandCompareAndClaim(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 2, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd-1", BatchSize: 4, ParallelChecks: 2},
	}}
	q.CurrentSettings = stub.current

	var guardMu sync.Mutex
	guardHeld := false
	var events []string
	record := func(event string) {
		guardMu.Lock()
		held := guardHeld
		events = append(events, fmt.Sprintf("%s(guard=%t)", event, held))
		guardMu.Unlock()
	}
	q.LockHotSettings = func() func() {
		guardMu.Lock()
		guardHeld = true
		guardMu.Unlock()
		record("lock")
		return func() {
			guardMu.Lock()
			guardHeld = false
			guardMu.Unlock()
			record("unlock")
		}
	}
	obs.mu.Lock()
	tokens := make(chan struct{}, 2)
	obs.tokens = tokens
	publishGate := make(chan struct{})
	obs.gate = publishGate
	obs.mu.Unlock()

	req := liveRequest("alpha/project", "main", 0)
	done := make(chan error, 1)
	go func() {
		_, err := q.Submit(t.Context(), req)
		done <- err
	}()
	waitFor(t, 2*time.Second, func() bool {
		running, _ := obs.concurrent()
		return running == 1
	}, "check to start")
	// The check passes under cmd-1; flip so admission must revalidate
	// without the guard, then admit under the guard.
	stub.set(2, "alpha/project", &config.GitMergeQueue{
		CheckCommand: "cmd-2", BatchSize: 4, ParallelChecks: 2,
	})
	tokens <- struct{}{} // the recorded check finishes under cmd-1
	waitFor(t, 2*time.Second, func() bool {
		guardMu.Lock()
		defer guardMu.Unlock()
		return len(events) >= 2 && events[0] == "lock(guard=true)" && events[1] == "unlock(guard=false)"
	}, "first admission to be released after the mismatch")
	tokens <- struct{}{} // the unguarded revalidation under cmd-2 finishes
	waitFor(t, 2*time.Second, func() bool {
		guardMu.Lock()
		defer guardMu.Unlock()
		return len(events) >= 4 && events[2] == "lock(guard=true)" && events[3] == "unlock(guard=false)"
	}, "revalidated admission to complete under the guard")
	commands := obs.checkCommands()
	if len(commands) != 2 || commands[1] != "cmd-2" {
		t.Fatalf("expected an unguarded revalidation under cmd-2: %v", commands)
	}
	// A committed settings change must complete while the remote write is
	// pending: the guard is released before q.git.Publish.
	notifyDone := make(chan struct{})
	go func() {
		q.NotifySettingsChanged()
		close(notifyDone)
	}()
	select {
	case <-notifyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("settings change did not complete while the write was pending")
	}
	close(publishGate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submit did not finish")
	}
	guardMu.Lock()
	defer guardMu.Unlock()
	if guardHeld {
		t.Fatalf("guard must be released at the end: %v", events)
	}
	if len(events) < 4 || !strings.HasPrefix(events[len(events)-1], "unlock") {
		t.Fatalf("guard must be released before the write completes: %v", events)
	}
}

func TestPublishAdmissionSettingsChurnStaysQueuedWithoutWrite(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	// Every settings read returns a fresh command, so no comparison can
	// succeed within the bounded admission attempts.
	var mu sync.Mutex
	var reads int
	q.CurrentSettings = func(string) (int, *config.GitMergeQueue) {
		mu.Lock()
		defer mu.Unlock()
		reads++
		return 2, &config.GitMergeQueue{
			CheckCommand: fmt.Sprintf("cmd-%d", reads), BatchSize: 4, ParallelChecks: 2,
		}
	}
	req := liveRequest("alpha/project", "main", 0)
	_, err := q.Submit(t.Context(), req)
	if !errors.Is(err, errSettingsChurn) {
		t.Fatalf("expected a bounded settings-churn failure: %v", err)
	}
	if len(obs.recordedPublishes()) != 0 {
		t.Fatalf("churn must not write: %v", obs.recordedPublishes())
	}
	entry, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeQueued {
		t.Fatalf("entries must stay queued without a claim: %+v %v", entry, err)
	}
}

// seedManagedTasks creates authorized managed tasks in the queue store.
func seedManagedTasks(t *testing.T, q *Queue, repo string, count int) []store.Task {
	t.Helper()
	now := time.Now()
	if _, err := q.store.GetOrStartCursor(t.Context(), repo, now); err != nil {
		t.Fatal(err)
	}
	discovered := make([]store.Task, count)
	for i := range discovered {
		discovered[i] = store.Task{
			Repo: repo, IssueKey: fmt.Sprintf("%s#%d", repo, i+1), IssueNumber: i + 1,
			State: store.Queued, CreatedAt: now,
		}
	}
	if err := q.store.CommitDiscovery(t.Context(), repo, now, discovered, nil); err != nil {
		t.Fatal(err)
	}
	claimed := make([]store.Task, 0, count)
	for len(claimed) < count {
		// The node gate counts held tasks against the caller's capacity, so
		// every call carries the full budget.
		task, ok, err := q.store.Claim(t.Context(), count, []string{repo})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if !ok {
			t.Fatalf("claim exhausted after %d of %d tasks", len(claimed), count)
		}
		claimed = append(claimed, task)
	}
	return claimed
}

func TestSubmitTreatsPublishGateApprovalAsAdvancementConflict(t *testing.T) {
	q, git, _ := testQueue(t)
	obs := &liveTestGit{queueTestGit: git}
	q.git = obs
	stub := &liveSettingsStub{node: 2, repos: map[string]*config.GitMergeQueue{
		"repo": {CheckCommand: "cmd", BatchSize: 20, ParallelChecks: 3},
	}}
	q.CurrentSettings = stub.current

	tasks := seedManagedTasks(t, q, "local/project", 2)
	first, second := testRequest(0), testRequest(1)
	for i, task := range tasks {
		req := first
		if i == 1 {
			req = second
		}
		if _, err := q.store.UpdateTask(t.Context(), task.ID, store.Running, func(t *store.Task) error {
			t.State, t.ReviewedSHA = store.Merging, req.Head
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	first.Managed, first.TaskID = true, tasks[0].ID
	second.Managed, second.TaskID = true, tasks[1].ID
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: second.Lane, TaskID: second.TaskID, Ref: second.Ref, Head: second.Head, Managed: true,
	}); err != nil {
		t.Fatal(err)
	}

	// The publish gate routes the second entry to its ready-to-merge state
	// (emulated by deauthorizing its task row) and refuses with the
	// existing ErrApprovalRequired identity.
	var routed bool
	q.BeforeManagedPublish = func(_ context.Context, entry store.MergeQueueEntry) error {
		if entry.TaskID == tasks[1].ID && !routed {
			routed = true
			if _, err := q.store.UpdateTask(t.Context(), tasks[1].ID, store.Merging, func(t *store.Task) error {
				t.ReviewedSHA = "routed-away"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return ErrApprovalRequired
		}
		return nil
	}

	// The unrelated submitter must not fail: its own entry lands once the
	// lane advances past the routed one.
	result, err := q.Submit(t.Context(), first)
	if err != nil || result.Candidate == "" {
		t.Fatalf("unrelated submitter must progress: %+v %v", result, err)
	}
	blocked, err := q.store.MergeQueueEntry(t.Context(), second.Lane, second.TaskID)
	if err != nil || !blocked.AuthorizationRevoked() {
		t.Fatalf("routed entry must be pruned safely: %+v %v", blocked, err)
	}
	// The affected submitter's refreshed state decides its outcome.
	if _, err := q.Submit(t.Context(), second); !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("affected submitter must see its refreshed state: %v", err)
	}
}

func TestLivePendingReplayUsesCurrentCommandAndKeepsSameBaseIntent(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")

	// First attempt: the write is journaled but nothing landed.
	spy.mu.Lock()
	spy.beforePublish = func(_ *Candidate, attempt int) error {
		if attempt == 1 {
			return ErrPublishUnknown
		}
		return nil
	}
	spy.mu.Unlock()
	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected an unknown first outcome: %v", err)
	}
	entry, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergePublishing || entry.Candidate == "" {
		t.Fatalf("pending intent must be preserved: %+v %v", entry, err)
	}
	journaled, journaledBase := entry.Candidate, entry.Base

	// The committed command changes while the intent is pending; the replay
	// must rebuild and retest under the current command and repeat only the
	// same-base conditional update.
	stub.set(2, "local/project", &config.GitMergeQueue{
		CheckCommand: "test -f base.txt", BatchSize: 2, ParallelChecks: 2,
	})
	result, err := queue.Submit(t.Context(), req)
	if err != nil {
		t.Fatalf("pending replay failed: %v", err)
	}
	if result.Candidate != journaled {
		t.Fatalf("replay must keep the exact journaled candidate: %s vs %s", result.Candidate, journaled)
	}
	if commands := spy.checkCommands(); !equalStrings(commands, []string{"true", "test -f base.txt"}) {
		t.Fatalf("replay must run the current command: %v", commands)
	}
	publishes := spy.recordedPublishes()
	if len(publishes) != 2 || publishes[1][0] != journaledBase || publishes[1][1] != journaled {
		t.Fatalf("replay must repeat the same-base conditional update: %v (journal %s/%s)",
			publishes, journaledBase, journaled)
	}
	if tip := sh(t, remote, "rev-parse", "refs/heads/dev"); tip != journaled {
		t.Fatalf("candidate did not land: %s vs %s", tip, journaled)
	}
}

func TestLiveLandedIntentSettlesWithoutThePublishGate(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, _, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")
	req.Managed = true

	task := seedManagedTasks(t, queue, "local/project", 1)[0]
	req.TaskID = task.ID
	if _, err := queue.store.UpdateTask(t.Context(), task.ID, store.Running, func(t *store.Task) error {
		t.State, t.ReviewedSHA = store.Merging, req.Head
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A lost acknowledgement after a landed write keeps the intent pending.
	var landed string
	spy.mu.Lock()
	spy.beforePublish = func(candidate *Candidate, attempt int) error {
		if attempt == 1 {
			if err := spy.Git.Publish(context.Background(), remote, "dev", candidate); err != nil {
				return err
			}
			landed = candidate.Head
			// Remove the branch so the same-turn readback cannot settle.
			sh(t, remote, "update-ref", "-d", "refs/heads/dev")
			return ErrPublishUnknown
		}
		return nil
	}
	spy.mu.Unlock()
	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected an unknown first outcome: %v", err)
	}

	// The gate would refuse any new publish, but a landed intent settles
	// read-only from the authoritative read without invoking it.
	var gateCalls int
	queue.BeforeManagedPublish = func(context.Context, store.MergeQueueEntry) error {
		gateCalls++
		return errors.New("gate must not run for a settled intent")
	}
	sh(t, remote, "update-ref", "refs/heads/dev", landed)
	result, err := queue.Submit(t.Context(), req)
	if err != nil || result.Candidate == "" {
		t.Fatalf("landed intent must settle read-only: %+v %v", result, err)
	}
	if gateCalls != 0 {
		t.Fatalf("the gate must not run for a contained intent: %d", gateCalls)
	}
	if publishes := spy.recordedPublishes(); len(publishes) != 1 {
		t.Fatalf("a landed intent must not replay the write: %v", publishes)
	}
}

// TestLivePendingGateApprovalReleasesJournalAndProgressesUnrelated covers a
// publish-gate approval on a proven-not-landed pending intent: the journal
// is released so the routed entry is pruned and an unrelated entry lands.
func TestLivePendingGateApprovalReleasesJournalAndProgressesUnrelated(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, _, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")
	req.Managed = true

	task := seedManagedTasks(t, queue, "local/project", 1)[0]
	req.TaskID = task.ID
	if _, err := queue.store.UpdateTask(t.Context(), task.ID, store.Running, func(t *store.Task) error {
		t.State, t.ReviewedSHA = store.Merging, req.Head
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// First attempt: journaled, nothing landed.
	spy.mu.Lock()
	spy.beforePublish = func(_ *Candidate, attempt int) error {
		if attempt == 1 {
			return ErrPublishUnknown
		}
		return nil
	}
	spy.mu.Unlock()
	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected an unknown first outcome: %v", err)
	}

	// The gate routes the entry to its ready-to-merge state and refuses the
	// replay with ErrApprovalRequired.
	var routed bool
	queue.BeforeManagedPublish = func(_ context.Context, entry store.MergeQueueEntry) error {
		if !routed {
			routed = true
			if _, err := queue.store.UpdateTask(t.Context(), task.ID, store.Merging, func(t *store.Task) error {
				t.ReviewedSHA = "routed-away"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return ErrApprovalRequired
		}
		return nil
	}
	// An unrelated standalone entry waits behind the pending intent.
	unrelated := liveRequest("local/project", "dev", 1)
	unrelated.Ref = "refs/heads/task-b"
	unrelated.Head = pushChange(t, seed, "task-b", "b.txt")
	if _, err := queue.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: unrelated.TaskID, Ref: unrelated.Ref, Head: unrelated.Head,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("routed submitter must see its refreshed state: %v", err)
	}
	blocked, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || !blocked.AuthorizationRevoked() {
		t.Fatalf("pending intent must be released and pruned safely: %+v %v", blocked, err)
	}
	// The unrelated entry progressed without a blind replay of the routed one.
	if publishes := spy.recordedPublishes(); len(publishes) != 2 {
		t.Fatalf("only the unrelated entry may write: %v", publishes)
	}
	landed, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, unrelated.TaskID)
	if err != nil || landed.State != store.MergeMerged {
		t.Fatalf("unrelated entry must land: %+v %v", landed, err)
	}
}

// TestLivePendingHUPDuringRebuildCheckRevalidatesBeforeRepair covers a
// committed settings change that lands while the reconcile rebuild check is
// still running: the stale failure must not route to repair under the
// obsolete command but revalidate under the command current now.
func TestLivePendingHUPDuringRebuildCheckRevalidatesBeforeRepair(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")

	// First attempt: journaled under the passing command, nothing landed.
	spy.mu.Lock()
	spy.beforePublish = func(_ *Candidate, attempt int) error {
		if attempt == 1 {
			return ErrPublishUnknown
		}
		return nil
	}
	spy.mu.Unlock()
	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected an unknown first outcome: %v", err)
	}
	// The command committed after journaling now fails the rebuild check.
	stub.set(2, "local/project", &config.GitMergeQueue{
		CheckCommand: "sh -c 'echo hup-obsolete >&2; exit 1'",
		BatchSize:    2, ParallelChecks: 2,
	})
	// A HUP lands while the rebuild check runs: the check records the
	// obsolete failure and then the newer passing command commits.
	var hup bool
	spy.afterCheck = func(command string, head string) {
		if !hup && command != "true" {
			hup = true
			stub.set(2, "local/project", &config.GitMergeQueue{
				CheckCommand: "true", BatchSize: 2, ParallelChecks: 2,
			})
		}
	}
	result, err := queue.Submit(t.Context(), req)
	if err != nil {
		t.Fatalf("a HUP during the rebuild check must revalidate, not repair: %v", err)
	}
	entry, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeMerged {
		t.Fatalf("expected the intent to land: %+v %v", entry, err)
	}
	if commands := spy.checkCommands(); len(commands) != 3 || commands[len(commands)-1] != "true" {
		t.Fatalf("expected a final revalidation under the current command: %v", commands)
	}
	if spy.checkHeads[len(spy.checkHeads)-1] != result.Candidate {
		t.Fatalf("revalidation must run on the exact publish candidate: %v vs %s",
			spy.checkHeads, result.Candidate)
	}
}

func TestLivePendingChangedCheckFailsRoutesRepairWithDiagnostics(t *testing.T) {
	mq, remote, seed := newFixture(t)
	queue, spy, stub, req := liveGitQueue(t, mq, remote)
	queue.LogRoot = t.TempDir()
	req.Ref = "refs/heads/task-a"
	req.Head = pushChange(t, seed, "task-a", "a.txt")
	req.Managed = true

	task := seedManagedTasks(t, queue, "local/project", 1)[0]
	req.TaskID = task.ID
	if _, err := queue.store.UpdateTask(t.Context(), task.ID, store.Running, func(t *store.Task) error {
		t.State, t.ReviewedSHA = store.Merging, req.Head
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	spy.mu.Lock()
	spy.beforePublish = func(*Candidate, int) error { return ErrPublishUnknown }
	spy.mu.Unlock()
	if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected an unknown first outcome: %v", err)
	}
	// The committed command changes while pending; the changed check fails
	// after the verified non-landing and must route through the existing
	// repair path with diagnostics, without any write.
	stub.set(2, "local/project", &config.GitMergeQueue{
		CheckCommand: "sh -c 'echo missing-pending-file >&2; exit 1'",
		BatchSize:    2, ParallelChecks: 2,
	})
	_, err := queue.Submit(t.Context(), req)
	if !errors.Is(err, ErrNeedsRepair) {
		t.Fatalf("changed check failure must repair: %v", err)
	}
	entry, err := queue.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeRepair || entry.DiagnosticID == "" {
		t.Fatalf("expected repair with diagnostics: %+v %v", entry, err)
	}
	if publishes := spy.recordedPublishes(); len(publishes) != 1 {
		t.Fatalf("the failed replay must not write: %v", spy.recordedPublishes())
	}
}

// TestLiveCheckGateReleasesSlotWhenPrepareFailsWaitable proves the live
// check gate returns its slot when a candidate fails with an external
// failure: with one node slot, the submit that fails waitably must leave
// the gate open for the next submit, which is admitted immediately instead
// of waiting forever on a slot the failed check never released.
func TestLiveCheckGateReleasesSlotWhenPrepareFailsWaitable(t *testing.T) {
	q, git, _ := testQueue(t)
	q.CurrentSettings = (&liveSettingsStub{node: 1, repos: map[string]*config.GitMergeQueue{
		"alpha/project": {CheckCommand: "cmd", BatchSize: 1, ParallelChecks: 1},
	}}).current
	networkDown := gitexec.WithFailureClass(
		errors.New("git fetch: Failed to connect to github.com port 443 after 134567 ms: Could not connect to server"),
		gitexec.FailureWaitable)
	git.prepareErr = networkDown
	req := liveRequest("alpha/project", "main", 0)
	_, err := q.Submit(t.Context(), req)
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("submit class = (%s, %v), want the waitable network failure", class, ok)
	}
	entry, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeQueued {
		t.Fatalf("the durable entry must stay queued: %+v, %v", entry, err)
	}

	// The network recovers; the same entry resubmits. Under the one-slot
	// node cap this proves the failed check released its slot.
	git.prepareErr = nil
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := q.Submit(ctx, req); err != nil {
		t.Fatalf("the recovered resubmit must be admitted, not blocked on a leaked slot: %v", err)
	}
}
