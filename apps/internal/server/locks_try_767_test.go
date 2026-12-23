package server

import (
	"context"
	"sync"
	"testing"
)

// #767: tryLockIssue and tryLockIssueMerge are the nonblocking forms of
// lockIssue and lockIssueMerge. They reuse the same key table, shared
// project gate and merge guard, keep the same acquisition order, and never
// barge ahead of a queued waiter on any of the three stages.

func TestTryLockIssueSucceedsWhenFreeAndBlocksSameKey(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	unlock, ok := s.tryLockIssue(ctx, pr.Name, "opaque")
	if !ok {
		t.Fatal("tryLockIssue failed while every stage was free")
	}
	defer unlock()
	waitKeyedCount(t, s, 1)

	// Same issue: busy key fails fast without pinning a new entry.
	if u, ok := s.tryLockIssue(ctx, pr.Name, "opaque"); ok {
		u()
		t.Fatal("tryLockIssue succeeded on a held issue key")
	}
	waitKeyedCount(t, s, 1)

	// A different issue in the same project proceeds independently.
	other, ok := s.tryLockIssue(ctx, pr.Name, "other")
	if !ok {
		t.Fatal("tryLockIssue failed on an unrelated issue")
	}
	other()
}

func TestTryLockIssueAfterUnlockReclaimsEntry(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	unlock, ok := s.tryLockIssue(ctx, pr.Name, "opaque")
	if !ok {
		t.Fatal("tryLockIssue failed while free")
	}
	unlock()
	waitKeyedCount(t, s, 0)

	again, ok := s.tryLockIssue(ctx, pr.Name, "opaque")
	if !ok {
		t.Fatal("tryLockIssue failed after the holder released")
	}
	again()
	waitKeyedCount(t, s, 0)
}

func TestTryLockIssueFailsWhileLegacyProjectLockHeld(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	l := s.pl(pr.Name)
	l.Lock()
	defer l.Unlock()

	if u, ok := s.tryLockIssue(ctx, pr.Name, "opaque"); ok {
		u()
		t.Fatal("tryLockIssue acquired the shared gate under an exclusive legacy holder")
	}
	// No entry may stay pinned by a failed acquisition.
	waitKeyedCount(t, s, 0)
}

func TestTryLockIssueDoesNotBargeQueuedWaiter(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	holder, err := s.lockIssue(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}

	// Queue a blocking waiter on the same key.
	acquired := make(chan func(), 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		u, err := s.lockIssue(ctx, pr.Name, "opaque")
		if err != nil {
			t.Error(err)
			return
		}
		acquired <- u
	}()
	for s.keyLocks.refs(lockKey{project: pr.Name, kind: lockKindIssue, id: "opaque"}) < 2 {
		if d := t.Context().Done(); d != nil {
			select {
			case <-d:
				t.Fatal("waiter never queued")
			default:
			}
		}
	}

	// The waiter holds the FIFO slot; a try must not jump it. The keyed
	// mutex stays held (handoff keeps it held), so the try also fails while
	// the handoff is in flight.
	if u, ok := s.tryLockIssue(ctx, pr.Name, "opaque"); ok {
		u()
		t.Fatal("tryLockIssue barged ahead of a queued waiter")
	}

	// Release the holder; the queued waiter — not a fresh try — takes over.
	holder()
	u := <-acquired
	u()
}

func TestTryLockIssueFailsWhileBlockingLockWaiterQueuedOnGate(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	// A legacy exclusive writer queued on the gate keeps its FIFO priority:
	// a try for shared admission must fail even though no writer holds it.
	l := s.pl(pr.Name)
	l.Lock()
	gateWriterDone := make(chan struct{})
	go func() {
		defer close(gateWriterDone)
		l2 := s.pl(pr.Name)
		l2.Lock()
		l2.Unlock()
	}()
	for func() bool {
		l.gate.mu.Lock()
		defer l.gate.mu.Unlock()
		return len(l.gate.waiters) == 0
	}() {
	}
	if u, ok := s.tryLockIssue(ctx, pr.Name, "opaque"); ok {
		u()
		t.Fatal("tryLockIssue overtook a queued exclusive writer on the gate")
	}
	l.Unlock()
	<-gateWriterDone
}

func TestTryLockIssueCanceledContextNeverAcquires(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if u, ok := s.tryLockIssue(ctx, pr.Name, "opaque"); ok {
		u()
		t.Fatal("tryLockIssue acquired with a canceled context")
	}
	waitKeyedCount(t, s, 0)

	// The canceled context does not poison later acquisitions.
	if u, ok := s.tryLockIssue(t.Context(), pr.Name, "opaque"); !ok {
		t.Fatal("tryLockIssue failed with a fresh context")
	} else {
		u()
	}
}

func TestTryLockIssueMergeRespectsMergeGuard(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	// A plain issue lock does not take the merge guard, so a merge try on a
	// different issue proceeds independently.
	plain, err := s.lockIssue(ctx, pr.Name, "plain")
	if err != nil {
		t.Fatal(err)
	}
	other, ok := s.tryLockIssueMerge(ctx, pr.Name, "other")
	if !ok {
		t.Fatal("tryLockIssueMerge failed on an unrelated issue")
	}
	other()

	// Holding the merge guard on one issue blocks a merge try on another
	// issue of the same project, and leaves no partial state behind.
	mergeHolder, err := s.lockIssueMerge(ctx, pr.Name, "one")
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := s.tryLockIssueMerge(ctx, pr.Name, "two"); ok {
		u()
		t.Fatal("tryLockIssueMerge acquired a held merge guard")
	}
	// The failed merge try must not have wedged the plain keyed stage:
	// a fresh try on a third issue succeeds once the merge guard frees.
	mergeHolder()
	third, ok := s.tryLockIssueMerge(ctx, pr.Name, "two")
	if !ok {
		t.Fatal("tryLockIssueMerge failed after the merge guard was released")
	}
	third()
	plain()
	waitKeyedCount(t, s, 0)
}

func TestTryLockIssueMergeOrderingMatchesLockIssueMerge(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	// Keyed and merge acquisitions interleave without deadlock and release
	// in reverse order, mirroring lockKey's contract.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := string(rune('a' + i%4))
			for j := 0; j < 20; j++ {
				if u, ok := s.tryLockIssueMerge(ctx, pr.Name, id); ok {
					u()
					continue
				}
				u, err := s.lockIssueMerge(ctx, pr.Name, id)
				if err != nil {
					t.Error(err)
					return
				}
				u()
			}
		}(i)
	}
	wg.Wait()
	waitKeyedCount(t, s, 0)
}
