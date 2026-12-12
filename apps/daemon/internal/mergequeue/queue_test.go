package mergequeue

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func hexHead(s string) string { return fmt.Sprintf("%x", sha1.Sum([]byte(s))) }

type queueTestGit struct {
	Git
	mu             sync.Mutex
	tip            string
	parents        map[string]string
	failHeads      map[string]bool
	prepareErr     error
	badCandidates  map[string]bool
	lostResponse   bool
	lostReadback   bool
	publishCalls   int
	largestPublish int

	inspectCalls        int
	lastInspectOpts     InspectOptions
	failInspectOnCancel bool

	lastPrepareOpts PrepareOptions
}

// gateProbeGit observes the caller context around the write gate without
// adding shared hook state to the base fixture.
type gateProbeGit struct {
	*queueTestGit
	onPublish func(context.Context)
	onInspect func(context.Context)
}

func (g *gateProbeGit) Publish(ctx context.Context, remote, branch string, candidate *Candidate) error {
	if g.onPublish != nil {
		g.onPublish(ctx)
	}
	return g.queueTestGit.Publish(ctx, remote, branch, candidate)
}

func (g *gateProbeGit) Inspect(ctx context.Context, remote, branch, head string, opts ...InspectOptions) (string, bool, error) {
	if g.onInspect != nil {
		g.onInspect(ctx)
	}
	return g.queueTestGit.Inspect(ctx, remote, branch, head, opts...)
}

func (g *queueTestGit) Prepare(_ context.Context, _, _, base string, changes []GitChange, opts ...PrepareOptions) (*Candidate, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastPrepareOpts = PrepareOptions{}
	if len(opts) > 0 {
		g.lastPrepareOpts = opts[0]
	}
	if g.prepareErr != nil {
		return nil, g.prepareErr
	}
	if base != g.tip {
		return nil, ErrBaseMoved
	}
	head := base
	for _, change := range changes {
		next := hexHead(head + change.Head)
		g.parents[next] = head
		g.badCandidates[next] = g.badCandidates[head] || g.failHeads[change.Head]
		head = next
	}
	return &Candidate{Base: base, Head: head}, nil
}

func (g *queueTestGit) Check(_ context.Context, candidate *Candidate, _ string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.badCandidates[candidate.Head] {
		return ErrCheckFailed
	}
	return nil
}

func (g *queueTestGit) Verify(context.Context, string, []GitChange) error { return nil }

func (g *queueTestGit) resetCandidate(context.Context, *Candidate) error { return nil }

func (g *queueTestGit) Publish(_ context.Context, _, _ string, candidate *Candidate) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if candidate.Base != g.tip {
		return ErrBaseMoved
	}
	count := 0
	for node := candidate.Head; node != candidate.Base; node = g.parents[node] {
		if node == "" {
			return errors.New("test publish would rewrite target history")
		}
		count++
	}
	g.tip = candidate.Head
	g.publishCalls++
	g.largestPublish = max(g.largestPublish, count)
	if g.lostResponse {
		g.lostResponse = false
		return ErrPublishUnknown
	}
	return nil
}

func (g *queueTestGit) Inspect(ctx context.Context, _, _ string, head string, opts ...InspectOptions) (string, bool, error) {
	g.mu.Lock()
	g.inspectCalls++
	g.lastInspectOpts = InspectOptions{}
	if len(opts) > 0 {
		g.lastInspectOpts = opts[0]
	}
	g.mu.Unlock()
	if g.failInspectOnCancel && ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lostReadback && head != "" {
		g.lostReadback = false
		return "", false, errors.New("temporary Git read failure")
	}
	for p := g.tip; p != ""; p = g.parents[p] {
		if p == head {
			return g.tip, true, nil
		}
	}
	return g.tip, false, nil
}

func testQueue(t *testing.T) (*Queue, *queueTestGit, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "queue.db")
	db, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	git := &queueTestGit{
		tip: hexHead("base"), parents: make(map[string]string), failHeads: make(map[string]bool),
		badCandidates: make(map[string]bool),
	}
	return &Queue{store: db, git: git, checkSlots: make(chan struct{}, 4)}, git, path
}

func testRequest(i int) Request {
	task := fmt.Sprintf("task-%04d", i)
	return Request{
		Lane: "repo:main", Remote: "/repository", Branch: "main", TaskID: task,
		Ref: "refs/heads/" + task, Head: hexHead(task), CheckCommand: "test",
		BatchSize: 20, ParallelChecks: 3,
	}
}

func TestSubmitCancelsInFlightRefValidation(t *testing.T) {
	q, _, _ := testQueue(t)
	q.git = Git{}
	shim := t.TempDir()
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(`#!/bin/sh
for ref do :; done
if [ "$1" != check-ref-format ]; then exit 128; fi
if [ "$ref" = "$CLICKVIBE_TEST_BLOCK_REF" ]; then
    : > "$CLICKVIBE_TEST_REF_STARTED"
    exec sleep 30
fi
`), 0700); err != nil {
		t.Fatal(err)
	}
	req := testRequest(0)
	for _, tc := range []struct{ name, ref, phase string }{
		{"target", "refs/heads/" + req.Branch, "validate target branch"},
		{"source", req.Ref, "validate source ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := filepath.Join(t.TempDir(), "started")
			t.Setenv("CLICKVIBE_TEST_BLOCK_REF", tc.ref)
			t.Setenv("CLICKVIBE_TEST_REF_STARTED", started)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := q.Submit(ctx, req)
				done <- err
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("Submit returned before %s validation started: %v", tc.name, err)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("%s validation did not start: %v", tc.name, ctx.Err())
				}
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalidChange) || !strings.Contains(err.Error(), tc.phase) {
					t.Fatalf("expected cancellation during %s, got %v", tc.phase, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("Submit did not cancel %s validation", tc.name)
			}
		})
	}
}

func TestSubmitInvalidRefClassification(t *testing.T) {
	q, _, _ := testQueue(t)
	q.git = Git{}
	req := testRequest(0)
	badTarget, badSource := req, req
	badTarget.Branch = "bad..target"
	badSource.Ref = "refs/heads/bad..source"
	if _, err := q.Submit(t.Context(), badTarget); err == nil || errors.Is(err, ErrInvalidChange) || !strings.Contains(err.Error(), "validate target branch: git check-ref-format") {
		t.Fatalf("expected a target ref validation error, got %v", err)
	}
	if _, err := q.Submit(t.Context(), badSource); !errors.Is(err, ErrInvalidChange) || !strings.Contains(err.Error(), "invalid source ref") {
		t.Fatalf("expected an invalid source ref error, got %v", err)
	}
	if _, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected no entry for invalid refs, got %v", err)
	}
}

func insertQueueRequests(t *testing.T, q *Queue, total int) {
	t.Helper()
	for i := range total {
		req := testRequest(i)
		_, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
			Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head,
		})
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
}

func TestMergeQueueThousandChangesProgressPastFailedChecks(t *testing.T) {
	q, git, _ := testQueue(t)

	const total = 1000
	insertQueueRequests(t, q, total)
	for _, failed := range []int{0, 129, 599} {
		git.failHeads[testRequest(failed).Head] = true
	}
	final := testRequest(total - 1)
	if _, err := q.Submit(t.Context(), final); err != nil {
		t.Fatal(err)
	}
	entries, err := q.store.MergeQueueEntries(t.Context(), final.Lane, "merged", 0)
	if err != nil || len(entries) != total-3 {
		t.Fatalf("merged %d entries, expected %d: %v", len(entries), total-3, err)
	}
	for _, failed := range []int{0, 129, 599} {
		if _, err := q.Submit(t.Context(), testRequest(failed)); !errors.Is(err, ErrNeedsRepair) {
			t.Fatalf("repair status for change %d: %v", failed, err)
		}
	}
	if git.largestPublish < 2 {
		t.Fatalf("queue did not publish batches")
	}
}

func TestMergeQueueRecoversAcknowledgementLossWithoutRepublish(t *testing.T) {
	q, git, path := testQueue(t)
	git.lostResponse, git.lostReadback = true, true
	req := testRequest(1)
	if _, err := q.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected uncertain publish: %v", err)
	}
	if err := q.store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := &Queue{store: db, git: git, checkSlots: make(chan struct{}, 1)}
	result, err := restarted.Submit(t.Context(), req)
	if err != nil || result.Candidate != git.tip || git.publishCalls != 1 {
		t.Fatalf("result=%+v err=%v publishCalls=%d tip=%s", result, err, git.publishCalls, git.tip)
	}
}

func TestMergeQueueRecoversCrashAfterRecordingIntentBeforePublish(t *testing.T) {
	q, git, _ := testQueue(t)
	req := testRequest(0)
	insertQueueRequests(t, q, 1)
	entry, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	head := hexHead(git.tip + req.Head)
	if err := q.store.SetMergeQueueState(t.Context(), []store.MergeQueueEntry{entry}, "queued", "publishing", git.tip, head, ""); err != nil {
		t.Fatal(err)
	}
	result, err := q.Submit(t.Context(), req)
	if err != nil || result.Candidate != head || git.publishCalls != 1 {
		t.Fatalf("result=%+v err=%v publishCalls=%d head=%s", result, err, git.publishCalls, head)
	}
}

func TestMergeQueueBareGitCombinesIndependentChangesPastConflict(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "source")
	queueFixtureGit(t, root, "init", "--bare", origin)
	queueFixtureGit(t, root, "init", "-b", "dev", work)
	queueFixtureGit(t, work, "config", "user.name", "Queue Test")
	queueFixtureGit(t, work, "config", "user.email", "queue@example.invalid")
	queueFixtureGit(t, work, "commit", "--allow-empty", "-m", "base")
	queueFixtureGit(t, work, "push", origin, "dev")
	base := queueFixtureGit(t, work, "rev-parse", "HEAD")
	db, err := store.Open(filepath.Join(root, "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queue := New(db, Git{Root: filepath.Join(root, "candidates")}, 2)
	var requests []Request
	for i, file := range []string{"one", "two", "one", "three", "orphan", "four"} {
		req := testRequest(i)
		req.Remote, req.Branch = origin, "dev"
		req.CheckCommand, req.BatchSize, req.ParallelChecks = "test ! -f blocked", 2, 2
		if file == "orphan" {
			queueFixtureGit(t, work, "checkout", "--orphan", req.TaskID)
		} else {
			queueFixtureGit(t, work, "checkout", "-b", req.TaskID, base)
		}
		if err := os.WriteFile(filepath.Join(work, file), []byte(req.TaskID+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		queueFixtureGit(t, work, "add", file)
		queueFixtureGit(t, work, "commit", "-m", req.TaskID)
		queueFixtureGit(t, work, "push", origin, req.TaskID)
		req.Head = queueFixtureGit(t, work, "rev-parse", "HEAD")
		if _, err := db.EnqueueMerge(t.Context(), store.MergeQueueEntry{
			Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head,
		}); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, req)
	}
	result, err := queue.Submit(t.Context(), requests[5])
	if err != nil {
		t.Fatal(err)
	}
	tip := queueFixtureGit(t, origin, "rev-parse", "refs/heads/dev")
	if tip != result.Candidate {
		t.Fatalf("reported candidate %s, actual dev %s", result.Candidate, tip)
	}
	for _, i := range []int{0, 1, 3, 5} {
		queueFixtureGit(t, origin, "merge-base", "--is-ancestor", requests[i].Head, tip)
	}
	if _, err := queue.Submit(t.Context(), requests[2]); !errors.Is(err, ErrNeedsRepair) {
		t.Fatalf("expected conflict to be returned for repair: %v", err)
	}
	if _, err := queue.Submit(t.Context(), requests[4]); !errors.Is(err, ErrNeedsRepair) || !strings.Contains(err.Error(), "no common Git ancestor") {
		t.Fatalf("expected unrelated history to be returned for repair: %v", err)
	}

	first, err := db.MergeQueueEntry(t.Context(), requests[0].Lane, requests[0].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.MergeQueueEntry(t.Context(), requests[1].Lane, requests[1].TaskID)
	if err != nil || first.Candidate != second.Candidate {
		t.Fatalf("first two changes did not share a published batch: first=%+v second=%+v err=%v", first, second, err)
	}
}

func queueFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestMergeQueuePrunedChangeLandsAfterSameHeadIsAuthorized(t *testing.T) {
	q, git, path := testQueue(t)
	ctx := t.Context()
	first, next := testRequest(0), testRequest(1)
	now := time.Now()
	if _, err := q.store.GetOrStartCursor(ctx, "local/project", now); err != nil {
		t.Fatal(err)
	}
	if err := q.store.CommitDiscovery(ctx, "local/project", now, []store.Task{{
		Repo: "local/project", IssueKey: "local/project#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := q.store.Claim(ctx, 1, []string{"local/project"})
	if err != nil || !ok {
		t.Fatalf("claim: %t, %v", ok, err)
	}
	first.TaskID, first.Managed = task.ID, true
	if _, err := q.store.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State, task.ReviewedSHA = store.Merging, first.Head
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entry, err := q.store.EnqueueMerge(ctx, store.MergeQueueEntry{
		Lane: first.Lane, TaskID: first.TaskID, Ref: first.Ref, Head: first.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.UpdateTask(ctx, task.ID, store.Merging, func(task *store.Task) error {
		task.State, task.ResumeState = store.Queued, store.Running
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Submit(ctx, next); err != nil {
		t.Fatalf("another submission must pass the unauthorized entry: %v", err)
	}
	pruned, err := q.store.MergeQueueEntry(ctx, first.Lane, first.TaskID)
	if err != nil || pruned.State != store.MergeRepair {
		t.Fatalf("expected pruned entry: %+v, %v", pruned, err)
	}
	if err := q.store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	q = &Queue{store: db, git: git, checkSlots: make(chan struct{}, 1)}

	if _, err := q.store.UpdateTask(ctx, task.ID, store.Queued, func(task *store.Task) error {
		task.State = store.Merging
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result, err := q.Submit(ctx, first)
	if err != nil || result.Candidate != git.tip {
		t.Fatalf("same approved head must land after reauthorization: %+v, %v", result, err)
	}
	merged, err := q.store.MergeQueueEntry(ctx, first.Lane, first.TaskID)
	if err != nil || merged.State != store.MergeMerged || merged.Head != first.Head || merged.Seq <= entry.Seq {
		t.Fatalf("expected a new delivery of the same reviewed head: %+v, %v", merged, err)
	}
}

func TestMergeQueueLanesProgressIndependentlyWhileTargetDeleted(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "source")
	queueFixtureGit(t, root, "init", "--bare", origin)
	queueFixtureGit(t, root, "init", "-b", "dev", work)
	queueFixtureGit(t, work, "config", "user.name", "Queue Test")
	queueFixtureGit(t, work, "config", "user.email", "queue@example.invalid")
	queueFixtureGit(t, work, "commit", "--allow-empty", "-m", "base")
	base := queueFixtureGit(t, work, "rev-parse", "HEAD")
	queueFixtureGit(t, work, "branch", "main")
	queueFixtureGit(t, work, "push", "-q", origin, "dev", "main")
	db, err := store.Open(filepath.Join(root, "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queue := New(db, Git{Root: filepath.Join(root, "candidates")}, 2)

	pushTask := func(i int, target string) Request {
		req := testRequest(i)
		req.Remote, req.Branch = origin, target
		req.Lane = Lane("local/project", target, origin)
		req.CheckCommand, req.BatchSize, req.ParallelChecks = "test ! -f blocked", 2, 2
		queueFixtureGit(t, work, "checkout", "-q", "-b", req.TaskID, base)
		if err := os.WriteFile(filepath.Join(work, req.TaskID), []byte(req.TaskID+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		queueFixtureGit(t, work, "add", ".")
		queueFixtureGit(t, work, "commit", "-q", "-m", req.TaskID)
		queueFixtureGit(t, work, "push", "-q", origin, req.TaskID)
		req.Head = queueFixtureGit(t, work, "rev-parse", "HEAD")
		if _, err := db.EnqueueMerge(t.Context(), store.MergeQueueEntry{
			Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head,
		}); err != nil {
			t.Fatal(err)
		}
		return req
	}
	isAncestor := func(ref, head string) bool {
		cmd := exec.CommandContext(t.Context(), "git", "merge-base", "--is-ancestor", head, ref)
		cmd.Dir = origin
		return cmd.Run() == nil
	}

	devReq, mainReq := pushTask(0, "dev"), pushTask(1, "main")
	// The dev target is deleted externally after both changes were admitted.
	queueFixtureGit(t, origin, "update-ref", "-d", "refs/heads/dev")

	if _, err := queue.Submit(t.Context(), devReq); !errors.Is(err, ErrTargetMissing) {
		t.Fatalf("deleted target must fail with ErrTargetMissing: %v", err)
	} else if strings.Contains(err.Error(), "\n") {
		t.Fatalf("target diagnostics must stay bounded and single-line: %q", err.Error())
	}
	entry, err := db.MergeQueueEntry(t.Context(), devReq.Lane, devReq.TaskID)
	if err != nil || entry.State != store.MergeQueued {
		t.Fatalf("deleted target must preserve the queued entry: %+v, %v", entry, err)
	}
	if out := queueFixtureGit(t, root, "ls-remote", origin, "refs/heads/dev"); out != "" {
		t.Fatalf("missing target must not be replayed or recreated: %q", out)
	}

	// The intact lane on the same remote still publishes, restricted to its
	// own entry: no cross-target batching, no writes into the deleted lane.
	result, err := queue.Submit(t.Context(), mainReq)
	if err != nil {
		t.Fatalf("intact lane must progress while the sibling target is deleted: %v", err)
	}
	if tip := queueFixtureGit(t, origin, "rev-parse", "refs/heads/main"); tip != result.Candidate {
		t.Fatalf("main candidate %s, actual tip %s", result.Candidate, tip)
	}
	if merged, err := db.MergeQueueEntries(t.Context(), mainReq.Lane, store.MergeMerged, 0); err != nil ||
		len(merged) != 1 || merged[0].Head != mainReq.Head {
		t.Fatalf("intact lane must merge exactly its own entry: %+v, %v", merged, err)
	}
	if out := queueFixtureGit(t, root, "ls-remote", origin, "refs/heads/dev"); out != "" {
		t.Fatalf("sibling lane must not recreate the deleted target: %q", out)
	}
	if isAncestor("refs/heads/main", devReq.Head) {
		t.Fatal("cross-target batching leaked the deleted-lane change into main")
	}

	// Once the target returns, the preserved entry lands without any replay
	// of the sibling lane's work.
	queueFixtureGit(t, origin, "update-ref", "refs/heads/dev", base)
	result, err = queue.Submit(t.Context(), devReq)
	if err != nil {
		t.Fatalf("preserved entry must land after the target returns: %v", err)
	}
	if tip := queueFixtureGit(t, origin, "rev-parse", "refs/heads/dev"); tip != result.Candidate {
		t.Fatalf("dev candidate %s, actual tip %s", result.Candidate, tip)
	}
	if !isAncestor("refs/heads/dev", devReq.Head) || isAncestor("refs/heads/dev", mainReq.Head) {
		t.Fatal("dev lane must contain exactly its own change")
	}
	if merged, err := db.MergeQueueEntries(t.Context(), devReq.Lane, store.MergeMerged, 0); err != nil || len(merged) != 1 {
		t.Fatalf("dev lane must settle exactly its own entry: %+v, %v", merged, err)
	}
}

func TestMergeQueuePreservesEntriesAfterTemporaryFetchFailure(t *testing.T) {
	q, git, _ := testQueue(t)
	req := testRequest(0)
	temporary := errors.New("temporary remote fetch timeout")
	git.prepareErr = temporary
	if _, err := q.Submit(t.Context(), req); !errors.Is(err, temporary) {
		t.Fatalf("prepare error was lost: %v", err)
	}
	entry, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeQueued {
		t.Fatalf("temporary failure should preserve the entry: %+v, %v", entry, err)
	}
	git.prepareErr = nil
	if _, err := q.Submit(t.Context(), req); err != nil {
		t.Fatalf("valid delivery should resume after the remote recovers: %v", err)
	}
}

func TestManagedQueueChecksIssueContractBeforeFirstPublish(t *testing.T) {
	q, git, _ := testQueue(t)
	req := testRequest(1)
	entry := store.MergeQueueEntry{Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true}
	blocked := errors.New("fixture issue contract changed since review")
	var checked string
	q.BeforeManagedPublish = func(_ context.Context, received store.MergeQueueEntry) error {
		checked = received.TaskID
		return blocked
	}
	candidate, err := git.Prepare(t.Context(), req.Remote, req.Branch, git.tip, changesOf([]store.MergeQueueEntry{entry}))
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	err = q.publish(t.Context(), req, []store.MergeQueueEntry{entry}, candidate, true, req.CheckCommand)
	if !errors.Is(err, blocked) || checked != entry.TaskID || git.publishCalls != 0 {
		t.Fatalf("before publish: checked=%q writes=%d err=%v", checked, git.publishCalls, err)
	}
}

func TestManagedQueueRechecksEvidenceBeforeReplayingPublish(t *testing.T) {
	q, git, _ := testQueue(t)
	req := testRequest(1)
	entry := store.MergeQueueEntry{Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head,
		Managed: true, State: store.MergePublishing}
	candidate, err := git.Prepare(t.Context(), req.Remote, req.Branch, git.tip, changesOf([]store.MergeQueueEntry{entry}))
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	var calls int
	q.BeforeManagedPublish = func(_ context.Context, proof store.MergeQueueEntry) error {
		calls++
		if proof.Base != candidate.Base || proof.State != store.MergePublishing {
			t.Fatalf("incorrect replay proof: %+v", proof)
		}
		return errors.New("frozen contract changed")
	}
	err = q.publish(t.Context(), req, []store.MergeQueueEntry{entry}, candidate, false, req.CheckCommand)
	if !errors.Is(err, ErrPublishUnknown) || calls != 1 || git.publishCalls != 0 {
		t.Fatalf("replay calls=%d writes=%d error=%v", calls, git.publishCalls, err)
	}
}

const (
	proxyFixtureUser     = "cv-review-user"
	proxyFixturePassword = "cv-review-password"
	proxyFixtureHost     = "dependency.invalid"
)

func startSOCKS5AuthFixture(t *testing.T, ready *atomic.Bool, requests *atomic.Int32, dependencyAddr string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		var handlers sync.WaitGroup
		defer close(done)
		defer handlers.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Go(func() {
				serveSOCKS5Auth(conn, ready, requests, dependencyAddr)
			})
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return listener.Addr().String()
}

// serveSOCKS5Auth handles the SOCKS5 greeting, the fixture's RFC 1929
// credentials, and a CONNECT to the TLS server for dependency.invalid:443.
func serveSOCKS5Auth(conn net.Conn, ready *atomic.Bool, requests *atomic.Int32, dependencyAddr string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting[0] != 5 {
		return
	}
	methods := make([]byte, greeting[1])
	if _, err := io.ReadFull(conn, methods); err != nil || !slices.Contains(methods, byte(2)) {
		return
	}
	if _, err := conn.Write([]byte{5, 2}); err != nil {
		return
	}

	auth := append([]byte{1, byte(len(proxyFixtureUser))}, proxyFixtureUser...)
	auth = append(auth, byte(len(proxyFixturePassword)))
	auth = append(auth, proxyFixturePassword...)
	gotAuth := make([]byte, len(auth))
	if _, err := io.ReadFull(conn, gotAuth); err != nil || !bytes.Equal(gotAuth, auth) {
		return
	}
	requests.Add(1)
	if !ready.Load() {
		_, _ = conn.Write([]byte{1, 1})
		return
	}
	if _, err := conn.Write([]byte{1, 0}); err != nil {
		return
	}

	// CONNECT with a domain name (address type 3) and port 443.
	connect := append([]byte{5, 1, 0, 3, byte(len(proxyFixtureHost))}, proxyFixtureHost...)
	connect = append(connect, 0x01, 0xbb)
	gotConnect := make([]byte, len(connect))
	if _, err := io.ReadFull(conn, gotConnect); err != nil || !bytes.Equal(gotConnect, connect) {
		return
	}
	upstream, err := net.DialTimeout("tcp", dependencyAddr, time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()
	if _, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	relayTunnel(conn, conn, upstream)
}

// relayTunnel copies between an established proxy client and the upstream
// service with bounded deadlines, closing both ends once either direction
// drains. clientIn may differ from client when the proxy handed back a
// buffered reader (HTTP CONNECT hijack).
func relayTunnel(client net.Conn, clientIn io.Reader, upstream net.Conn) {
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	_ = upstream.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(upstream, clientIn)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	<-done
}

func TestMergeQueueProxy407RecoversOriginalDelivery(t *testing.T) {
	t.Run("http-407-quiet-prefix", func(t *testing.T) {
		testMergeQueueProxyRecovery(t, proxyRecoveryOptions{scheme: "http", cleanPrefix: true})
	})
	t.Run("http-407-after-oversized-build-output", func(t *testing.T) {
		testMergeQueueProxyRecovery(t, proxyRecoveryOptions{scheme: "http",
			buildOutput: `awk 'BEGIN { for (i=0; i<400; i++) print "integration check preparing dependency cache and build configuration" }'`})
	})
	t.Run("http-407-without-final-newline", func(t *testing.T) {
		testMergeQueueProxyRecovery(t, proxyRecoveryOptions{scheme: "http", stripNewline: true})
	})
	t.Run("socks5h-auth-rejected-then-accepted", func(t *testing.T) {
		testMergeQueueProxyRecovery(t, proxyRecoveryOptions{scheme: "socks5h"})
	})
}

// TestMergeQueueAmbiguousConnectTimeoutRoutesToRepair pins the material
// classification decision for a generic curl connect timeout under a
// configured proxy: curl 8.5.0 and 8.18.0 emit the identical route-blind
// record for a bypassed direct stall and a hung proxy CONNECT, and the
// check runner cannot observe which route the child took, so without route
// evidence the change takes the recoverable repair route instead of the
// proxy pause. The reviewed delivery is preserved for repair, the target
// never moves, and an explicit resubmission once the same proxy recovers
// lands through the working tunnel. Before this contract changed, this
// scenario kept the change queued for resume (a previously accepted
// recovery path).
//
// Older curl releases (verified with 7.88.1 and 8.7.1) name the hung proxy
// hop in the record itself. That record is route evidence, so those
// releases take the documented pause route through the same tunnel-failure
// table, and the same fixture then asserts the queued delivery landing
// through the recovered proxy on explicit resubmission. Each dialect pins
// exactly one route; a route without its record, or a record without its
// route, fails the test.
func TestMergeQueueAmbiguousConnectTimeoutRoutesToRepair(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skipf("real proxy timeout fixture requires curl: %v", err)
	}
	testMergeQueueProxyRecovery(t, proxyRecoveryOptions{scheme: "http", curl: curl})
}

// TestMergeQueueProxyGatewayTimeoutPreservesDelivery exercises a real curl
// CONNECT whose tunnel reports a recoverable proxy-side 504: the record
// names the proxy hop, so the reviewed delivery stays queued and lands
// through the recovered tunnel on explicit resubmission. The check runs
// without curl's --fail flag on purpose: with --fail the same failure
// degrades to the unattributed "The requested URL returned error: 504",
// which keeps the ordinary repair route. The record itself is identical on
// every curl release; only the process exit code differs (exit 7 on curl
// 8.5.0 and 8.18.0, exit 56 on 7.88.1 and 8.7.1), so both framings are
// accepted and anything else fails.
func TestMergeQueueProxyGatewayTimeoutPreservesDelivery(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skipf("real proxy gateway timeout fixture requires curl: %v", err)
	}
	testMergeQueueProxyRecovery(t, proxyRecoveryOptions{scheme: "http", curl: curl, gatewayTimeout: true})
}

// checkGenericCurlTimeoutText is the bare timeout text that genuine curl
// emits identically for a bypassed direct stall, a hung proxy CONNECT, and a
// proxy endpoint connect timeout (verified with curl 8.5.0 and 8.18.0). The
// route-blind repair pair below pins that this text alone never pauses the
// queue; only route-attributed diagnostics do.
const checkGenericCurlTimeoutText = "curl: (28) Connection timed out after "

// checkSSLConnectionTimeoutText is the same route-blind repair-route record
// in the spelling older curl releases print when the connect deadline ends a
// stalled TLS handshake (verified with curl 7.88.1 and 8.7.1; curl 8.5.0
// and 8.18.0 print the generic text above instead). It names no route
// either.
const checkSSLConnectionTimeoutText = "curl: (28) SSL connection timeout"

// checkProxyConnectAbortedText is the record those same older curl releases
// print for a hung proxy CONNECT. Unlike the generic timeout text it names
// the proxy hop, so it is route evidence and takes the pause route through
// the same tunnel-failure table the newer spellings use.
const checkProxyConnectAbortedText = "Proxy CONNECT aborted due to timeout"

// containsAnyFraming reports whether s carries any of the accepted cause
// framings verbatim.
func containsAnyFraming(s string, framings []string) bool {
	for _, framing := range framings {
		if strings.Contains(s, framing) {
			return true
		}
	}
	return false
}

// TestMergeQueueDirectOriginTimeoutRoutesToRepair matches the reviewer's
// route-control fixture with the local curl: the configured proxy endpoint
// is a distinct loopback listener that receives nothing, while a stall
// listener (which accepts TCP and never speaks TLS) receives the actual
// connection through Proxy.ApplyEnv's guaranteed loopback bypass. The
// generic curl (28) timeout carries no route evidence, so the reviewed
// delivery takes the ordinary repair route and the target never moves.
// Curl releases before 8.8 print the same route-blind record for a
// connect-deadline-ended TLS stall as "curl: (28) SSL connection timeout"
// (verified with 7.88.1 and 8.7.1; curl 8.5.0 and 8.18.0 print the generic
// text); both spellings pin the repair route, and any other record fails
// the test.
func TestMergeQueueDirectOriginTimeoutRoutesToRepair(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skipf("bypassed direct timeout fixture requires curl: %v", err)
	}
	git, remote, seed := newFixture(t)
	q, _, _ := testQueue(t)

	// The direct origin accepts TCP handshakes and stalls; the configured
	// proxy endpoint stays empty. Accept counts are the route evidence.
	stall, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stall.Close() })
	var stallAccepts, proxyAccepts atomic.Int32
	go func() {
		for {
			conn, err := stall.Accept()
			if err != nil {
				return
			}
			stallAccepts.Add(1)
			// Hold the connection open: an early close would reset the TLS
			// handshake instead of stalling it.
			_ = conn
		}
	}()
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	go func() {
		for {
			conn, err := proxy.Accept()
			if err != nil {
				return
			}
			proxyAccepts.Add(1)
			_ = conn
		}
	}()
	credentials := proxyFixtureUser + ":" + proxyFixturePassword + "@"
	git.Proxy = config.Proxy{URL: "http://" + credentials + proxy.Addr().String()}
	q.git = *git

	reviewed := testRequest(0)
	reviewed.Head = pushChange(t, seed, reviewed.TaskID, "independently-reviewed.txt")
	reviewed.Remote, reviewed.Branch = remote, "dev"
	reviewed.CheckCommand = strconv.Quote(curl) + " -q -fkSs --connect-timeout 0.2 --max-time 2 https://" + stall.Addr().String() + "/"
	initialTip := sh(t, remote, "rev-parse", "refs/heads/dev")
	_, err = q.Submit(t.Context(), reviewed)
	if !errors.Is(err, ErrNeedsRepair) ||
		!containsAnyFraming(err.Error(), []string{checkGenericCurlTimeoutText, checkSSLConnectionTimeoutText}) ||
		!strings.Contains(err.Error(), "exited with status 28") ||
		strings.Contains(err.Error(), proxyFixtureUser) || strings.Contains(err.Error(), proxyFixturePassword) ||
		strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("expected the bypassed direct timeout on the repair route with a redacted cause, got %v", err)
	}
	// The accept counter is raised by a goroutine that may run after the
	// kernel completed the connection, so wait for it instead of sleeping.
	for deadline := time.Now().Add(10 * time.Second); stallAccepts.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if stallAccepts.Load() < 1 {
		t.Fatal("the direct endpoint received no TCP connection")
	}
	if proxyAccepts.Load() != 0 {
		t.Fatalf("the bypassed proxy received %d connections, want zero", proxyAccepts.Load())
	}
	entry, err := q.store.MergeQueueEntry(t.Context(), reviewed.Lane, reviewed.TaskID)
	if err != nil || entry.State != store.MergeRepair || entry.Head != reviewed.Head || entry.Candidate != "" {
		t.Fatalf("direct timeout did not preserve the reviewed delivery for repair: %+v, %v", entry, err)
	}
	if tip := sh(t, remote, "rev-parse", "refs/heads/dev"); tip != initialTip {
		t.Fatalf("direct timeout moved target from %s to %s", initialTip, tip)
	}
	t.Logf("direct=%s accepted=%d proxy=%s accepted=%d state=repair target=%s",
		stall.Addr(), stallAccepts.Load(), proxy.Addr(), proxyAccepts.Load(), initialTip)
}

func TestMergeQueueProxyConnectionRefusedRecoversOriginalDelivery(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skipf("real proxy refusal fixture requires curl: %v", err)
	}
	version, err := exec.CommandContext(t.Context(), curl, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	testMergeQueueProxyRecovery(t, proxyRecoveryOptions{
		scheme: "http", curl: curl, refuseConnection: true,
		requireViaRefusal: bytes.HasPrefix(version, []byte("curl 8.18.")),
	})
}

// TestMergeQueueGitProxyRefusalRecoversOriginalDelivery exercises Check
// running git ls-remote against the local bare repo through the same
// loopback endpoint: Git 2.53 (libcurl 8.18) reports a genuine proxy
// refusal with exit 128 wrapped in a fatal diagnostic, and the original
// reviewed delivery must stay queued until the same endpoint recovers.
// The strict via-refusal spelling is required only when libcurl 8.18.x
// is detected; other toolchains are not version-checked here.
func TestMergeQueueGitProxyRefusalRecoversOriginalDelivery(t *testing.T) {
	version, err := exec.CommandContext(t.Context(), "git", "version", "--build-options").Output()
	if err != nil {
		t.Skipf("real git refusal fixture requires git build options: %v", err)
	}
	libcurl818 := bytes.Contains(version, []byte("libcurl: 8.18."))
	testMergeQueueProxyRecovery(t, proxyRecoveryOptions{
		scheme: "http", gitCheck: true, refuseConnection: true,
		requireViaRefusal: libcurl818,
	})
}

type proxyRecoveryOptions struct {
	scheme            string
	buildOutput       string
	cleanPrefix       bool
	stripNewline      bool
	curl              string
	gitCheck          bool
	refuseConnection  bool
	gatewayTimeout    bool
	requireViaRefusal bool
}

func testMergeQueueProxyRecovery(t *testing.T, opts proxyRecoveryOptions) {
	t.Helper()
	git, remote, seed := newFixture(t)
	q, _, _ := testQueue(t)
	first, reviewed := testRequest(0), testRequest(1)
	if opts.cleanPrefix {
		first.Head = pushChange(t, seed, first.TaskID, "first.txt")
	}
	reviewed.Head = pushChange(t, seed, reviewed.TaskID, "independently-reviewed.txt")
	sh(t, remote, "update-server-info")
	dependency := httptest.NewTLSServer(http.FileServer(http.Dir(remote)))
	t.Cleanup(dependency.Close)

	var ready atomic.Bool
	var requests atomic.Int32
	var proxyURL, proxyAddr string
	var refusedProxy *httptest.Server
	expectedCause := "CONNECT tunnel failed, response 407"
	expectedExit := "exit status 128"
	credentials := proxyFixtureUser + ":" + proxyFixturePassword + "@"
	if opts.scheme == "socks5h" {
		expectedCause = "User was rejected by the SOCKS5 server (1 1)."
		proxyURL = "socks5h://" + credentials +
			startSOCKS5AuthFixture(t, &ready, &requests, dependency.Listener.Addr().String())
	} else {
		release := make(chan struct{})
		proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect || r.Host != proxyFixtureHost+":443" {
				http.Error(w, "unexpected proxy request", http.StatusBadRequest)
				return
			}
			requests.Add(1)
			if !ready.Load() {
				if opts.gatewayTimeout {
					// Recoverable proxy-side gateway timeout: the tunnel response
					// names the proxy hop, so the failure stays route-attributed.
					time.Sleep(200 * time.Millisecond)
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				}
				if opts.curl != "" {
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				w.Header().Set("Proxy-Authenticate", `Basic realm="review-fixture"`)
				w.WriteHeader(http.StatusProxyAuthRequired)
				return
			}
			upstream, err := net.DialTimeout("tcp", dependency.Listener.Addr().String(), time.Second)
			if err != nil {
				http.Error(w, "test TLS server unavailable", http.StatusBadGateway)
				return
			}
			defer upstream.Close()
			client, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack CONNECT: %v", err)
				return
			}
			defer client.Close()
			_ = client.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
				return
			}
			if err := rw.Flush(); err != nil {
				return
			}
			relayTunnel(client, rw, upstream)
		}))
		t.Cleanup(proxy.Close)
		t.Cleanup(func() { close(release) })
		proxyAddr = proxy.Listener.Addr().String()
		proxyURL = "http://" + credentials + proxyAddr
		if opts.refuseConnection {
			refusedProxy = proxy
			if err := proxy.Listener.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			proxy.Start()
		}
	}
	git.Proxy = config.Proxy{URL: proxyURL}
	q.git = *git
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	checkLog := filepath.Join(t.TempDir(), "checks")
	t.Setenv("REVIEW_CHECK_LOG", checkLog)

	// The quiet variant queues a clean prefix first: only the later
	// cumulative prefix needs the dependency, so the first prefix can
	// land while the second pauses on the rejecting proxy.
	if opts.cleanPrefix {
		if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
			Lane: first.Lane, TaskID: first.TaskID, Ref: first.Ref, Head: first.Head,
		}); err != nil {
			t.Fatal(err)
		}
	}
	reviewed.Remote, reviewed.Branch = remote, "dev"
	reviewed.BatchSize, reviewed.ParallelChecks = 1, 2
	dependencyCheck := `git -c http.sslVerify=false ls-remote https://dependency.invalid/`
	var legacyCause string
	if opts.gatewayTimeout {
		// Without --fail a failed CONNECT keeps the proxy-attributed
		// diagnostic; with --fail it degrades to the unattributed
		// application error, which the classifier table covers instead.
		dependencyCheck = strconv.Quote(opts.curl) + " -q -ksS --connect-timeout 1 --max-time 5 https://" + proxyFixtureHost + "/"
		expectedCause = "CONNECT tunnel failed, response 504"
		expectedExit = "exit status 7"
	} else if opts.curl != "" {
		dependencyCheck = strconv.Quote(opts.curl) + " -q -fkSs --connect-timeout 1 --max-time 5 https://" + proxyFixtureHost + "/"
		expectedCause = checkGenericCurlTimeoutText
		expectedExit = "status 28"
	}
	if opts.refuseConnection {
		host, port, err := net.SplitHostPort(proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		expectedCause = "Failed to connect to " + proxyFixtureHost + " port 443 via " + host + " after "
		if !opts.requireViaRefusal {
			// Without a detected libcurl 8.18.x the strict via-refusal spelling
			// is not required (this is not an <8.18 version check). A
			// recognized direct-endpoint refusal keeps only its detail, in
			// every real refusal tail: "Could not connect to server",
			// "Couldn't connect to server" and "Connection refused".
			legacyCause = "Failed to connect to " + host + " port " + port + " "
		}
		if opts.curl != "" {
			expectedExit = "exit status 7"
		}
	}
	// The record a failed CONNECT tunnel leaves is identical on every curl
	// release and names the proxy hop; only the exit code differs (verified
	// exit 7 on curl 8.5.0 and 8.18.0, exit 56 on 7.88.1 and 8.7.1). Both
	// framings name the same recoverable proxy answer.
	expectedExits := []string{expectedExit}
	if opts.gatewayTimeout {
		expectedExits = append(expectedExits, "exit status 56")
	}
	if opts.stripNewline {
		dependencyCheck = `output=$(` + dependencyCheck + ` 2>&1)
		status=$?
		printf '%s' "$output" >&2
		exit "$status"`
	}
	reviewed.CheckCommand = `if test -f independently-reviewed.txt; then
		printf 'check\n' >> "$REVIEW_CHECK_LOG" || exit
		` + opts.buildOutput + `
		` + dependencyCheck + `
	fi`
	initialTip := sh(t, remote, "rev-parse", "refs/heads/dev")
	_, err := q.Submit(t.Context(), reviewed)
	ambiguous := opts.curl != "" && !opts.refuseConnection && !opts.gatewayTimeout
	// The two documented dialects for a hung proxy CONNECT decide the route:
	// the route-blind generic text takes the repair route, the
	// proxy-attributed record takes the queued pause. The record that
	// appeared pins which assertions below must hold.
	proxyAborted := ambiguous && err != nil && strings.Contains(err.Error(), checkProxyConnectAbortedText)
	repairRoute := ambiguous && !proxyAborted
	if repairRoute {
		if !errors.Is(err, ErrNeedsRepair) ||
			!strings.Contains(err.Error(), expectedCause) || !strings.Contains(err.Error(), expectedExit) ||
			strings.Contains(err.Error(), "cv-review-") || strings.ContainsAny(err.Error(), "\r\n") {
			t.Fatalf("expected the ambiguous connect timeout on the repair route with a redacted cause, got %v (%d requests)", err, requests.Load())
		}
	} else if ambiguous {
		if !errors.Is(err, errCheckProxy) || errors.Is(err, ErrNeedsRepair) ||
			!strings.Contains(err.Error(), checkProxyConnectAbortedText) || !strings.Contains(err.Error(), expectedExit) ||
			strings.Contains(err.Error(), "cv-review-") || strings.ContainsAny(err.Error(), "\r\n") {
			t.Fatalf("expected the proxy-attributed connect timeout on the queued pause route with a redacted cause, got %v (%d requests)", err, requests.Load())
		}
	} else if !errors.Is(err, errCheckProxy) || errors.Is(err, ErrNeedsRepair) ||
		!(strings.Contains(err.Error(), expectedCause) || legacyCause != "" && strings.Contains(err.Error(), legacyCause)) ||
		!containsAnyFraming(err.Error(), expectedExits) ||
		strings.Contains(err.Error(), "cv-review-") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("expected %s proxy failure with a redacted cause, got %v (%d requests)", opts.scheme, err, requests.Load())
	}
	switch {
	case opts.refuseConnection:
		if requests.Load() != 0 {
			t.Fatalf("closed loopback proxy received %d CONNECTs", requests.Load())
		}
		t.Logf("proxy=%s reviewed=%s target=%s paused cause=%v", proxyAddr, reviewed.Head, initialTip, err)
	case opts.curl != "":
		if requests.Load() != 1 {
			t.Fatalf("check sent %d CONNECTs, want one", requests.Load())
		}
	default:
		if requests.Load() == 0 {
			t.Fatal("check did not reach the proxy")
		}
	}
	if checks, err := os.ReadFile(checkLog); err != nil || string(checks) != "check\n" {
		t.Fatalf("proxy failure reran the logical check: %q, %v", checks, err)
	}
	paused, err := q.store.MergeQueueEntry(t.Context(), reviewed.Lane, reviewed.TaskID)
	wantPausedState := store.MergeQueued
	if repairRoute {
		wantPausedState = store.MergeRepair
	}
	if err != nil || paused.State != wantPausedState || paused.Head != reviewed.Head ||
		paused.Ref != reviewed.Ref || paused.Candidate != "" {
		t.Fatalf("original delivery was disturbed: %+v, %v", paused, err)
	}
	tip := sh(t, remote, "rev-parse", "refs/heads/dev")
	if opts.cleanPrefix {
		sh(t, remote, "merge-base", "--is-ancestor", first.Head, tip)
		if files := sh(t, remote, "ls-tree", "-r", "--name-only", tip); strings.Contains(files, "independently-reviewed.txt") {
			t.Fatal("the failed prefix reached the target")
		}
	} else if tip != initialTip {
		t.Fatalf("proxy failure moved target from %s to %s", initialTip, tip)
	}
	if repairRoute {
		// Repair is terminal for the exact reviewed head: an explicit
		// resubmission replays the stored repair without rerunning the
		// check (the check is never probed or retried), and the reviewed
		// delivery stays preserved for the ordinary repair workflow. The
		// gateway-timeout variant below keeps the queued pause whose
		// resubmission lands through the recovered proxy.
		if _, err := q.Submit(t.Context(), reviewed); !errors.Is(err, ErrNeedsRepair) ||
			!strings.Contains(err.Error(), expectedCause) || requests.Load() != 1 {
			t.Fatalf("repair replay reran the check or lost the cause: %v (%d requests)", err, requests.Load())
		}
		t.Logf("proxy=%s reviewed=%s target=%s terminal repair replayed without rerun",
			proxyAddr, reviewed.Head, initialTip)
		return
	}

	// Turn the same loopback proxy healthy and explicitly resubmit the
	// original request: the preserved head must land as an ancestor of
	// the target through the working tunnel.
	ready.Store(true)
	if refusedProxy != nil {
		listener, err := net.Listen("tcp", proxyAddr)
		if err != nil {
			t.Fatalf("reopen proxy on %s: %v", proxyAddr, err)
		}
		refusedProxy.Listener = listener
		refusedProxy.Start()
		if tip := sh(t, remote, "rev-parse", "refs/heads/dev"); tip != initialTip {
			t.Fatalf("target changed before resubmit: %s to %s", initialTip, tip)
		}
	}
	failedRequests := requests.Load()
	result, err := q.Submit(t.Context(), reviewed)
	if err != nil || requests.Load() <= failedRequests || result.Candidate != sh(t, remote, "rev-parse", "refs/heads/dev") {
		t.Fatalf("original Submit did not land through the working proxy: %+v, %v", result, err)
	}
	if opts.curl != "" && requests.Load() != failedRequests+1 {
		t.Fatalf("recovered curl check sent %d CONNECTs, want one", requests.Load()-failedRequests)
	}
	sh(t, remote, "merge-base", "--is-ancestor", reviewed.Head, result.Candidate)
	if opts.refuseConnection {
		t.Logf("proxy=%s reviewed=%s landed target=%s", proxyAddr, reviewed.Head, result.Candidate)
	}
	if checks, err := os.ReadFile(checkLog); err != nil || string(checks) != "check\ncheck\n" {
		t.Fatalf("expected one check per explicit submission: %q, %v", checks, err)
	}

	if !opts.cleanPrefix && !opts.gitCheck && opts.curl == "" {
		return
	}
	failing := reviewed
	failing.TaskID = "ordinary-check-failure"
	failing.Ref = "refs/heads/" + failing.TaskID
	sh(t, seed, "fetch", "origin", "dev")
	failing.Head = pushChange(t, seed, failing.TaskID, "broken.txt")
	failing.CheckCommand = `printf '%s\n' 'application test expected 200, got 407'; exit 1`
	if _, err := q.Submit(t.Context(), failing); !errors.Is(err, ErrNeedsRepair) || !strings.Contains(err.Error(), "expected 200, got 407") {
		t.Fatalf("ordinary candidate failure lost its repair route: %v", err)
	}
	failed, err := q.store.MergeQueueEntry(t.Context(), failing.Lane, failing.TaskID)
	if err != nil || failed.State != store.MergeRepair || sh(t, remote, "rev-parse", "refs/heads/dev") != result.Candidate {
		t.Fatalf("ordinary candidate failure modified the target or skipped repair: %+v, %v", failed, err)
	}
}

// seedParkedQueueTask commits one discovery row and moves it through the
// durable states the queue contract observes. readyFor marks the task
// parked at ready_to_merge on the exact reviewed head: it holds its lane
// row while an approval decision is pending, without authorizing work.
func seedParkedQueueTask(t *testing.T, q *Queue, i int) (Request, store.Task) {
	t.Helper()
	repo := "local/project"
	req := testRequest(i)
	now := time.Now()
	if _, err := q.store.GetOrStartCursor(t.Context(), repo, now); err != nil {
		t.Fatal(err)
	}
	if err := q.store.CommitDiscovery(t.Context(), repo, now, []store.Task{{
		Repo: repo, IssueKey: repo + "#" + strconv.Itoa(i+1), IssueNumber: i + 1,
		State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := q.store.Claim(t.Context(), 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim task %d: %t, %v", i, ok, err)
	}
	req.TaskID, req.Managed = task.ID, true
	if _, err := q.store.UpdateTask(t.Context(), task.ID, store.Running, func(task *store.Task) error {
		task.State, task.ReviewedSHA = store.Merging, req.Head
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return req, task
}

func setQueueTaskState(t *testing.T, q *Queue, id, from string, apply func(*store.Task)) {
	t.Helper()
	if _, err := q.store.UpdateTask(t.Context(), id, from, func(task *store.Task) error {
		apply(task)
		return nil
	}); err != nil {
		t.Fatalf("update task %s: %v", id, err)
	}
}

func TestSubmitHoldsParkedApprovalEntryAndResumesAfterApproval(t *testing.T) {
	q, git, _ := testQueue(t)
	req, task := seedParkedQueueTask(t, q, 0)
	entry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The publish gate routes the task to its ready-to-merge attention on
	// the exact reviewed head before any claim: the row stays parked.
	setQueueTaskState(t, q, task.ID, store.Merging, func(task *store.Task) {
		task.State = store.ReadyToMerge
	})

	// A bounded context proves the parked submitter stops cleanly instead
	// of spinning on an ineligible entry.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := q.Submit(ctx, req); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("parked submitter must stop with the approval requirement: %v", err)
	}
	if git.publishCalls != 0 || git.tip != hexHead("base") {
		t.Fatalf("parked entry must not publish: calls=%d tip=%s", git.publishCalls, git.tip)
	}
	held, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || held.State != store.MergeQueued || held.Seq != entry.Seq ||
		held.Head != req.Head || held.Reason != "" || !held.Managed {
		t.Fatalf("parked row must keep its identity untouched: %+v vs %+v, %v", held, entry, err)
	}

	// The human approval re-arms the same reviewed head (approve_merge:
	// queued with resume_state merging and the exact approval), and the
	// parked row resumes delivery in place, landing exactly once.
	setQueueTaskState(t, q, task.ID, store.ReadyToMerge, func(task *store.Task) {
		task.State, task.ResumeState = store.Queued, store.Merging
		task.ApprovedSHA = task.ReviewedSHA
	})
	result, err := q.Submit(t.Context(), req)
	if err != nil || result.Candidate != git.tip {
		t.Fatalf("approval must resume the held row: %+v, %v", result, err)
	}
	merged, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || merged.State != store.MergeMerged || merged.Seq != entry.Seq ||
		merged.Head != req.Head || merged.Candidate == "" {
		t.Fatalf("settled row must keep the original sequence and proof: %+v vs %+v, %v", merged, entry, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("the same reviewed head must land exactly once: %d", git.publishCalls)
	}
}

func TestSubmitParkedEntryDoesNotBlockEligibleLaneWork(t *testing.T) {
	q, git, _ := testQueue(t)
	// A window of one proves a parked head cannot consume the lane's
	// eligible capacity: the followers still advance in seq order.
	windowOfOne := func(req Request) Request {
		req.BatchSize, req.ParallelChecks = 1, 1
		return req
	}
	// Parked entry first in the lane; an eligible managed candidate and an
	// unmanaged candidate queue behind it.
	parked, parkedTask := seedParkedQueueTask(t, q, 0)
	parked = windowOfOne(parked)
	parkedEntry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: parked.Lane, TaskID: parked.TaskID, Ref: parked.Ref, Head: parked.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	setQueueTaskState(t, q, parkedTask.ID, store.Merging, func(task *store.Task) {
		task.State = store.ReadyToMerge
	})

	eligible, _ := seedParkedQueueTask(t, q, 1)
	eligible = windowOfOne(eligible)
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: eligible.Lane, TaskID: eligible.TaskID, Ref: eligible.Ref, Head: eligible.Head, Managed: true,
	}); err != nil {
		t.Fatal(err)
	}
	free := windowOfOne(testRequest(2))
	free.Managed = false
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: free.Lane, TaskID: free.TaskID, Ref: free.Ref, Head: free.Head,
	}); err != nil {
		t.Fatal(err)
	}

	// Both followers advance past the parked head of the lane.
	result, err := q.Submit(t.Context(), eligible)
	if err != nil || result.Candidate != git.tip {
		t.Fatalf("eligible managed candidate must land: %+v, %v", result, err)
	}
	if result, err = q.Submit(t.Context(), free); err != nil || result.Candidate != git.tip {
		t.Fatalf("unmanaged candidate must land behind the parked entry: %+v, %v", result, err)
	}
	if git.publishCalls != 2 {
		t.Fatalf("each follower must publish exactly once: %d", git.publishCalls)
	}

	// The parked entry held its row and sequence without authorizing work.
	held, err := q.store.MergeQueueEntry(t.Context(), parked.Lane, parked.TaskID)
	if err != nil || held.State != store.MergeQueued || held.Seq != parkedEntry.Seq ||
		held.Head != parked.Head || held.Reason != "" || !held.Managed {
		t.Fatalf("parked row must survive unrelated deliveries: %+v vs %+v, %v", held, parkedEntry, err)
	}
	heldTask, err := q.store.Task(t.Context(), parked.TaskID)
	if err != nil || heldTask.State != store.ReadyToMerge || heldTask.ReviewedSHA != parked.Head {
		t.Fatalf("parked task must stay on its exact reviewed head: %+v, %v", heldTask, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := q.Submit(ctx, parked); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("parked submitter must still stop with the approval requirement: %v", err)
	}
}

type publishGateKey struct{}

func TestMergeQueueInspectForwardsRequestSettingsAndParentContext(t *testing.T) {
	q, git, _ := testQueue(t)
	req := testRequest(0)
	req.Repo = "ai-daming/clickvibe"
	req.FetchTimeout = 7 * time.Minute
	insertQueueRequests(t, q, 1)
	probe := &gateProbeGit{queueTestGit: git}
	var sawCanceled atomic.Bool
	probe.onInspect = func(ctx context.Context) { sawCanceled.Store(ctx.Err() != nil) }
	q.git = probe
	if _, err := q.Submit(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if git.lastInspectOpts != (InspectOptions{Repo: req.Repo, FetchTimeout: req.FetchTimeout}) {
		t.Fatalf("inspect options not forwarded: %+v", git.lastInspectOpts)
	}
	if sawCanceled.Load() {
		t.Fatal("inspect saw a cancelled context on a healthy caller context")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	sawCanceled.Store(false)
	if _, _, err := q.inspect(canceled, req, ""); err != nil {
		t.Fatalf("inspect should run, not fail, on a cancelled parent: %v", err)
	}
	if !sawCanceled.Load() {
		t.Fatal("inspect context was shielded from parent cancellation; a hidden cutoff remains")
	}
}

func TestMergeQueuePublishGateReleasesBeforePostWriteInspect(t *testing.T) {
	q, git, _ := testQueue(t)
	var gateOpens, gateCloses atomic.Int32
	q.BeginPublish = func(ctx context.Context) (context.Context, func(), error) {
		gateOpens.Add(1)
		return context.WithValue(ctx, publishGateKey{}, true), func() { gateCloses.Add(1) }, nil
	}
	var gateHeldDuringPublish, gateHeldDuringInspect atomic.Bool
	probe := &gateProbeGit{queueTestGit: git}
	probe.onPublish = func(ctx context.Context) {
		gateHeldDuringPublish.Store(ctx.Value(publishGateKey{}) == nil)
	}
	probe.onInspect = func(context.Context) {
		gateHeldDuringInspect.Store(gateOpens.Load() != gateCloses.Load())
	}
	q.git = probe
	req := testRequest(0)
	if _, err := q.Submit(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if gateHeldDuringPublish.Load() {
		t.Fatal("write phase ran outside the publish gate")
	}
	if gateHeldDuringInspect.Load() || gateOpens.Load() != 1 || gateCloses.Load() != 1 {
		t.Fatalf("gate accounting: opens=%d closes=%d heldDuringInspect=%v", gateOpens.Load(), gateCloses.Load(), gateHeldDuringInspect.Load())
	}
}

func TestMergeQueuePublishGateReleasesOnValidationFailure(t *testing.T) {
	q, git, _ := testQueue(t)
	var gateOpens, gateCloses atomic.Int32
	q.BeginPublish = func(ctx context.Context) (context.Context, func(), error) {
		gateOpens.Add(1)
		return ctx, func() { gateCloses.Add(1) }, nil
	}
	q.BeforeManagedPublish = func(context.Context, store.MergeQueueEntry) error {
		return ErrBaseMoved
	}
	entry := store.MergeQueueEntry{Lane: "repo:main", TaskID: "task-0000", Managed: true}
	req := testRequest(0)
	candidate := &Candidate{Base: git.tip, Head: hexHead("unpublished")}
	if err := q.publish(t.Context(), req, []store.MergeQueueEntry{entry}, candidate, true, req.CheckCommand); !errors.Is(err, ErrBaseMoved) {
		t.Fatalf("expected the validation failure to surface directly: %v", err)
	}
	if git.inspectCalls != 0 {
		t.Fatalf("validation failure must not reach the post-write inspect: %d calls", git.inspectCalls)
	}
	if git.publishCalls != 0 {
		t.Fatalf("validation failure must not reach the remote write: %d publishes", git.publishCalls)
	}
	if gateOpens.Load() != 1 || gateCloses.Load() != 1 {
		t.Fatalf("gate leaked across validation failure: opens=%d closes=%d", gateOpens.Load(), gateCloses.Load())
	}
}

func TestMergeQueueCancelledPostWriteReadResumesWithoutRepublish(t *testing.T) {
	q, git, path := testQueue(t)
	git.lostResponse = true
	git.failInspectOnCancel = true
	parent, cancel := context.WithCancel(t.Context())
	probe := &gateProbeGit{queueTestGit: git}
	var probeInspects atomic.Int32
	probe.onInspect = func(context.Context) {
		// Cancel only on the post-write readback, not the earlier base inspect.
		if probeInspects.Add(1) == 2 {
			cancel()
		}
	}
	q.git = probe
	req := testRequest(0)
	if _, err := q.Submit(parent, req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected uncertain publish: %v", err)
	}
	entry, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergePublishing {
		t.Fatalf("journal must stay publishing after a cancelled readback: %+v, %v", entry, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("expected exactly one publish attempt, got %d", git.publishCalls)
	}
	cancel()
	if err := q.store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resumed := &Queue{store: db, git: probe, checkSlots: make(chan struct{}, 1)}
	result, err := resumed.Submit(t.Context(), req)
	if err != nil || result.Candidate != git.tip || git.publishCalls != 1 {
		t.Fatalf("resume result=%+v err=%v publishCalls=%d", result, err, git.publishCalls)
	}
	entry, err = db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeMerged {
		t.Fatalf("resume did not settle the journal: %+v, %v", entry, err)
	}
}
