package mergequeue

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func hexHead(s string) string { return fmt.Sprintf("%x", sha1.Sum([]byte(s))) }

type queueTestGit struct {
	mu             sync.Mutex
	tip            string
	parents        map[string]string
	failHeads      map[string]bool
	badCandidates  map[string]bool
	lostResponse   bool
	lostReadback   bool
	publishCalls   int
	largestPublish int
}

func (g *queueTestGit) Prepare(_ context.Context, _, _, base string, changes []GitChange) (*Candidate, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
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

func (g *queueTestGit) Inspect(_ context.Context, _, _, head string) (string, bool, error) {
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
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()

	const total = 1000
	insertQueueRequests(t, q, total)
	for _, failed := range []int{0, 129, 599} {
		git.failHeads[testRequest(failed).Head] = true
	}
	final := testRequest(total - 1)
	if _, err := q.Submit(ctx, final); err != nil {
		t.Fatal(err)
	}
	entries, err := q.store.MergeQueueEntries(ctx, final.Lane, "merged", 0)
	if err != nil || len(entries) != total-3 {
		t.Fatalf("merged %d entries, expected %d: %v", len(entries), total-3, err)
	}
	for _, failed := range []int{0, 129, 599} {
		if _, err := q.Submit(ctx, testRequest(failed)); !errors.Is(err, ErrNeedsRepair) {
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
	for i, file := range []string{"one", "two", "one", "three", "four"} {
		req := testRequest(i)
		req.Remote, req.Branch = origin, "dev"
		req.CheckCommand, req.BatchSize, req.ParallelChecks = "test ! -f blocked", 2, 2
		queueFixtureGit(t, work, "checkout", "-b", req.TaskID, base)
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
	result, err := queue.Submit(t.Context(), requests[4])
	if err != nil {
		t.Fatal(err)
	}
	tip := queueFixtureGit(t, origin, "rev-parse", "refs/heads/dev")
	if tip != result.Candidate {
		t.Fatalf("reported candidate %s, actual dev %s", result.Candidate, tip)
	}
	for _, i := range []int{0, 1, 3, 4} {
		queueFixtureGit(t, origin, "merge-base", "--is-ancestor", requests[i].Head, tip)
	}
	if _, err := queue.Submit(t.Context(), requests[2]); !errors.Is(err, ErrNeedsRepair) {
		t.Fatalf("expected conflict to be returned for repair: %v", err)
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
