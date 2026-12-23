package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func waitKeyedCount(t *testing.T, s *Server, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.keyLocks.count() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("keyed lock entries = %d, want %d", s.keyLocks.count(), want)
}

func TestKeyedLocksCancellationReclamationAndDistinctKeys(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	issueUnlock, err := s.lockIssue(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	// A different issue in the same project, and a request with the same
	// visible id in a different key namespace, both acquire independently.
	otherUnlock, err := s.lockIssue(ctx, pr.Name, "other")
	if err != nil {
		t.Fatal(err)
	}
	requestUnlock, err := s.lockRequest(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}

	waitCtx, cancel := context.WithCancel(ctx)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		unlock, err := s.lockIssue(waitCtx, pr.Name, "opaque")
		if unlock != nil {
			unlock()
		}
		done <- err
	}()
	<-started
	select {
	case err := <-done:
		t.Fatalf("same-key waiter acquired while the key was held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return")
	}
	waitKeyedCount(t, s, 3) // holder + two unrelated keys, canceled waiter reclaimed

	// A later same-key acquisition still joins the same held mutex and waits
	// until that holder releases; cancellation/reclamation never split the key.
	check := make(chan error, 1)
	go func() {
		unlock, err := s.lockIssue(ctx, pr.Name, "opaque")
		if err == nil {
			unlock()
		}
		check <- err
	}()
	select {
	case err := <-check:
		t.Fatalf("same key split across two mutexes after cancellation: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	issueUnlock()
	select {
	case err := <-check:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("same-key acquisition never followed the released holder")
	}
	otherUnlock()
	requestUnlock()
	waitKeyedCount(t, s, 0)
}

func TestKeyedLocksSameKeyNeverConcurrentUnderContention(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	const workers = 24
	var active, maxActive atomic.Int32
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			unlock, err := s.lockIssue(context.Background(), pr.Name, "opaque")
			if err != nil {
				errs <- err
				return
			}
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			active.Add(-1)
			unlock()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("%d holders entered the same key at once", maxActive.Load())
	}
	waitKeyedCount(t, s, 0)
}

func TestKeyedLocksCancellationDuringLegacyExclusion(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	lk := s.pl(pr.Name)
	lk.Lock()

	acquires := []struct {
		name string
		call func(context.Context) (func(), error)
	}{
		{"issue", func(ctx context.Context) (func(), error) { return s.lockIssue(ctx, pr.Name, "opaque") }},
		{"request", func(ctx context.Context) (func(), error) { return s.lockRequest(ctx, pr.Name, "req-1") }},
	}
	for _, tc := range acquires {
		t.Run(tc.name, func(t *testing.T) {
			waitCtx, cancel := context.WithCancel(t.Context())
			started := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				close(started)
				unlock, err := tc.call(waitCtx)
				if unlock != nil {
					unlock()
				}
				done <- err
			}()
			<-started
			select {
			case err := <-done:
				t.Fatalf("%s lock passed a held legacy project lock: %v", tc.name, err)
			case <-time.After(50 * time.Millisecond):
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled %s waiter returned %v", tc.name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("canceled waiter did not return")
			}
		})
	}
	// The waiting key entries and their shared attempts are all reclaimed
	// even though the legacy holder is still held.
	waitKeyedCount(t, s, 0)

	lk.Unlock()
	unlock, err := s.lockIssue(t.Context(), pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	// A new issue writer excludes both legacy TryLock and a blocking legacy
	// Lock until it releases.
	if lk.TryLock() {
		lk.Unlock()
		t.Fatal("legacy TryLock passed a held issue lock")
	}
	acquired := make(chan struct{})
	go func() {
		lk.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		lk.Unlock()
		t.Fatal("legacy Lock passed a held issue lock")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	select {
	case <-acquired:
		lk.Unlock()
	case <-time.After(2 * time.Second):
		t.Fatal("legacy Lock never acquired after the issue lock released")
	}
	waitKeyedCount(t, s, 0)
}

func TestKeyedLocksExcludeMaintenanceAndEnrollment(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"issue", "request"} {
		t.Run(kind, func(t *testing.T) {
			s, _, pr, _ := setup(t, false)
			ctx := t.Context()
			var unlock func()
			var err error
			if kind == "issue" {
				unlock, err = s.lockIssue(ctx, pr.Name, "opaque")
			} else {
				unlock, err = s.lockRequest(ctx, pr.Name, "req-1")
			}
			if err != nil {
				t.Fatal(err)
			}
			report := s.maintainGitProject(ctx, pr.Name, 3)
			if report.ConsecutiveFailures != 4 || !strings.Contains(report.Reason, "project busy") {
				t.Fatalf("maintenance did not skip the busy project: %+v", report)
			}
			enrolled := make(chan error, 1)
			go func() { enrolled <- s.Enroll(ctx) }()
			select {
			case err := <-enrolled:
				t.Fatalf("enrollment ran while a %s lock was held: %v", kind, err)
			case <-time.After(50 * time.Millisecond):
			}
			unlock()
			select {
			case err := <-enrolled:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("enrollment never proceeded after the keyed lock released")
			}
			waitKeyedCount(t, s, 0)
		})
	}
}

func TestKeyedLocksSameIssueAcrossProjectsIndependent(t *testing.T) {
	t.Parallel()
	mk := func(name string) (p.Project, *fixture) {
		pr := p.Project{Name: name, Kind: "local", Path: testRepo(t), Base: "main"}
		return pr, &fixture{issues: []p.Issue{{ID: "1", Title: "work"}}, base: seed.base}
	}
	pa, fa := mk("alpha")
	pb, fb := mk("beta")
	s, err := New(t.TempDir(), []p.Project{pa, pb}, map[string]p.Host{"alpha": fa, "beta": fb}, true)
	if err != nil {
		t.Fatal(err)
	}
	ucl, err := s.lockIssue(t.Context(), pa.Name, "1")
	if err != nil {
		t.Fatal(err)
	}
	// The same issue number in another project is a different key and
	// acquires immediately while alpha's key is held.
	ucr, err := s.lockIssue(t.Context(), pb.Name, "1")
	if err != nil {
		ucl()
		t.Fatal(err)
	}
	ucr()
	ucl()
	waitKeyedCount(t, s, 0)
}

func TestLockedIssueMergeCancellationReleasesIssueKey(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	lk := s.pl(pr.Name)
	if err := lk.lockMerge(ctx); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		unlock, err := s.lockIssueMerge(waitCtx, pr.Name, "opaque")
		if unlock != nil {
			unlock()
		}
		done <- err
	}()
	// Wait until the waiter is parked on the merge guard while holding the
	// issue key; cancellation must release that partial acquisition.
	waitKeyedCount(t, s, 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled merge waiter returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled merge waiter did not return")
	}
	waitKeyedCount(t, s, 0)
	unlock, err := s.lockIssue(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatalf("issue key stayed held after failed merge acquisition: %v", err)
	}
	unlock()
	lk.unlockMerge()
	waitKeyedCount(t, s, 0)
}

func TestMigratedIssueWriteEntriesWaitCancelAndLeaveNoLateWrite(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)

	unlock, err := s.lockIssue(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	calls := []struct {
		name string
		call func(context.Context) error
	}{
		{"locked/recordSpec", func(c context.Context) error { return s.recordSpec(c, j.Claim, j.Digest, "plan") }},
		{"locked/leadComment", func(c context.Context) error {
			return s.leadComment(c, j.Claim, p.Comment{Role: "lead", Text: "note", RequestID: "req-1"})
		}},
		{"Act", func(c context.Context) error {
			return s.Act(c, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause"})
		}},
		{"Finish", func(c context.Context) error {
			return s.Finish(c, j.Claim, p.Result{Status: "failed", Summary: "canceled"})
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			waitCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
			defer cancel()
			err := tc.call(waitCtx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s returned %v while the issue lock was held, want deadline exceeded", tc.name, err)
			}
		})
	}
	// No canceled entry performed a late host or decision write, and every
	// aborted key acquisition was reclaimed while the holder remains.
	if f.merges != 0 || f.closes != 0 || len(f.comments[j.Issue.ID]) != 0 || f.publishedIssue.ID != "" {
		t.Fatalf("a canceled entry wrote to the host: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec != "" || d.Hold != "" || d.Delivery != nil || len(d.Rounds) != 0 || d.Proposal != nil {
		t.Fatalf("a canceled entry wrote a decision: %+v", d)
	}
	waitKeyedCount(t, s, 1) // only the explicit holder remains

	unlock()
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan"); err != nil {
		t.Fatalf("entry did not proceed after the holder released: %v", err)
	}
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Spec != "plan" {
		t.Fatalf("post-release write missing: %+v %v", d, err)
	}
	waitKeyedCount(t, s, 0)
}
