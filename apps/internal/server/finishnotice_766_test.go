package server

// The asynchronous completion-notice clear (#766): clearFinishNotice runs
// under the issue-keyed lock instead of the legacy exclusive project lock,
// so another issue's writes in the same project proceed while one notice
// settles. The clear keeps the identifier comparison that makes a late
// callback from an older round harmless: it clears only the exact notice
// id it observed, a canceled or expired context leaves the owed identifier
// armed, and the pending marker always releases.

import (
	"context"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// persistFinishNotice writes a terminal decision owing the given notice id.
func persistFinishNotice(t *testing.T, s *Server, pr p.Project, issue, notice string) decision {
	t.Helper()
	ctx := t.Context()
	d := decision{Hold: "closed", FinishNotice: notice}
	if err := d.save(ctx, pr, issue); err != nil {
		t.Fatal(err)
	}
	return d
}

func pendingMarked(s *Server, key string) bool {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	return s.finishPending[key]
}

func markPending(s *Server, key string) func() {
	s.finishMu.Lock()
	if s.finishPending == nil {
		s.finishPending = map[string]bool{}
	}
	s.finishPending[key] = true
	s.finishMu.Unlock()
	return func() {
		s.finishMu.Lock()
		delete(s.finishPending, key)
		s.finishMu.Unlock()
	}
}

// A late callback from an older round must not clear the newer notice a
// later round armed: the clear compares the persisted identifier and keeps
// any other value, and the pending marker still releases.
func TestClearFinishNoticeKeepsNewerNotice(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	issue := "notice-rounds"
	newer := hash(pr.Name+"/"+issue, "finish-2")
	persistFinishNotice(t, s, pr, issue, newer)
	unmark := markPending(s, pr.Name+"/"+issue)

	s.clearFinishNotice(t.Context(), pr.Name, issue, hash(pr.Name+"/"+issue, "finish-1"), pr.Name+"/"+issue, unmark)

	d := readDecisionOr(t, t.Context(), pr, issue)
	if d.FinishNotice != newer {
		t.Fatalf("a stale callback must never clear a newer notice: %+v", d)
	}
	if pendingMarked(s, pr.Name+"/"+issue) {
		t.Fatal("the pending marker must release even when nothing cleared")
	}
}

// The clear takes the issue-keyed lock: while a notice for one issue is
// settling, a different issue of the same project locks and writes
// independently — the legacy exclusive project barrier is gone.
func TestClearFinishNoticeLocksPerIssue(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	issue := "notice-locked"
	notice := hash(pr.Name+"/"+issue, "finish")
	persistFinishNotice(t, s, pr, issue, notice)
	unmark := markPending(s, pr.Name+"/"+issue)

	key := pr.Name + "/" + issue
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.clearFinishNotice(ctx, pr.Name, issue, notice, key, unmark)
	}()

	// Wait until the clear holds or waits on this issue's keyed lock.
	issueKey := lockKey{project: pr.Name, kind: lockKindIssue, id: issue}
	deadline := time.Now().Add(5 * time.Second)
	for s.keyLocks.refs(issueKey) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("clearFinishNotice never reached the issue-keyed lock")
		}
		time.Sleep(time.Millisecond)
	}
	// Another issue's keyed lock proceeds while the clear pins this one.
	otherUnlock, err := s.lockIssue(t.Context(), pr.Name, "notice-other")
	if err != nil {
		t.Fatal(err)
	}
	otherUnlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("clearFinishNotice never finished")
	}
	if pendingMarked(s, key) {
		t.Fatal("the pending marker must release after the clear")
	}
	if d := readDecisionOr(t, t.Context(), pr, issue); d.FinishNotice != "" {
		t.Fatalf("the matching notice settles the persisted identifier: %+v", d)
	}
}

// A canceled context leaves the owed identifier armed for the next replay,
// releases the pending marker, and never writes a half-cleared record.
func TestClearFinishNoticeCancelsWithoutWrite(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	issue := "notice-cancel"
	notice := hash(pr.Name+"/"+issue, "finish")
	persistFinishNotice(t, s, pr, issue, notice)
	unmark := markPending(s, pr.Name+"/"+issue)
	key := pr.Name + "/" + issue

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.clearFinishNotice(ctx, pr.Name, issue, notice, key, unmark)

	if d := readDecisionOr(t, t.Context(), pr, issue); d.FinishNotice != notice {
		t.Fatalf("a canceled clear must leave the notice owed: %+v", d)
	}
	if pendingMarked(s, key) {
		t.Fatal("the pending marker must release on cancellation")
	}
}
