package server

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Queue dispatch under #767's split locks: queueTurn is self-locking. The
// lane is snapshotted outside any lock, the head's issue authority is taken
// nonblockingly, a busy head yields the turn instead of being bypassed, and
// the head position is re-read under the authority before any recheck.

// TestQueueTurnSelfLocksAndDispatches proves the turn dispatches the head's
// re-verification with no outer lock held: the issue authority is acquired
// inside queueTurn, and the persisted slot names the dispatched claim.
func TestQueueTurnSelfLocksAndDispatches(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	j, err := s.queueTurn(t.Context(), pr, false, false)
	if err != nil || j.Claim == "" || j.Queue == nil || j.Issue.ID != "opaque" {
		t.Fatalf("self-locked turn must dispatch the head verify job: %+v %v", j, err)
	}
	slot := laneOf(t, pr, "opaque")
	if slot == nil || slot.Stage != laneVerify || slot.Claim != j.Claim {
		t.Fatalf("dispatched claim must be persisted under authority: %+v", slot)
	}
	l, err := s.currentLease(j.Claim, false)
	if err != nil || l.Job.Issue.ID != "opaque" || l.Started {
		t.Fatalf("dispatch must admit exactly one live lease: %v %+v", err, l)
	}
}

// TestQueueTurnBusyHeadYieldsButWorkProgresses proves a busy head is never
// bypassed — the lane yields its turn — while ordinary work of another
// project still claims and dispatches during the same window.
func TestQueueTurnBusyHeadYieldsButWorkProgresses(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	bproj := p.Project{Name: "other", Kind: "local", Path: testRepo(t), Base: "main"}
	bf := &fixture{issues: []p.Issue{}, base: seed.base}
	aproj := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	af := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	s, err := New(t.TempDir(), []p.Project{aproj, bproj},
		map[string]p.Host{"demo": af, "other": bf}, true)
	if err != nil {
		t.Fatal(err)
	}
	parkOne(t, s, af, aproj)

	// Another writer now holds the head issue — a Finish or a delivery.
	unlock, ok := s.tryLockIssueMerge(context.Background(), "demo", "opaque")
	if !ok {
		t.Fatal("head must be free to lock")
	}

	// While the head is busy, the ordinary work of the other project still
	// claims: the busy lane neither blocks the claim loop nor leaks a job.
	bf.issues = append(bf.issues, p.Issue{ID: "plain", Title: "plain", Body: "goal"})
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" || j.Issue.ID != "plain" || j.Queue != nil {
		t.Fatalf("ordinary work must progress while a queue head is busy: %+v %v", j, err)
	}
	if slot := laneOf(t, aproj, "opaque"); slot == nil || slot.Claim != "" || slot.Stage != laneWait {
		t.Fatalf("busy head must not be dispatched: %+v", slot)
	}
	unlock()

	// With the head free again, its own turn dispatches — in lane order,
	// with no later candidate ever overtaking it.
	vj, err := s.queueTurn(t.Context(), aproj, false, false)
	if err != nil || vj.Claim == "" || vj.Issue.ID != "opaque" || vj.Queue == nil {
		t.Fatalf("freed head must dispatch next: %+v %v", vj, err)
	}
}

// TestQueueTurnConcurrentTurnsDispatchOnce races concurrent self-locked
// turns on one parked head: at most one verify job is dispatched, the
// persisted slot names exactly that claim, and the lease table holds it.
func TestQueueTurnConcurrentTurnsDispatchOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	ctx := t.Context()
	const racers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var dispatched []p.Job
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, err := s.queueTurn(ctx, pr, false, false)
			if err != nil {
				t.Errorf("concurrent turn: %v", err)
				return
			}
			if j.Claim != "" {
				mu.Lock()
				dispatched = append(dispatched, j)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(dispatched) != 1 {
		t.Fatalf("exactly one turn may dispatch the head, got %d", len(dispatched))
	}
	slot := laneOf(t, pr, "opaque")
	if slot == nil || slot.Stage != laneVerify || slot.Claim != dispatched[0].Claim {
		t.Fatalf("persisted slot must name the single dispatched claim: %+v", slot)
	}
	if key := s.issueLeaseKey(pr.Name, "opaque"); key != dispatched[0].Claim {
		t.Fatalf("lease table must hold the dispatched claim: %q", key)
	}
}

// TestQueueReclaimVsCancelHandoff races an interrupted re-verification's
// reclaim against a cancellation rollback of the same dead claim. Both run
// under the head issue's authority; whichever loses must detect the other's
// outcome: no double failure charge, no ghost lease, no resurrected claim.
func TestQueueReclaimVsCancelHandoff(t *testing.T) {
	t.Parallel()
	// Prepare the parked decision through Claim and Finish once. Each race
	// gets a private repository, host, server root, and verification lease.
	template, host, project, _ := setup(t, false)
	parkOne(t, template, host, project)
	for round := 0; round < 20; round++ {
		repo := t.TempDir()
		if err := os.CopyFS(repo, os.DirFS(project.Path)); err != nil {
			t.Fatal(err)
		}
		s, f, pr, _ := setupRepo(t, repo, false)
		f.base = host.base
		ctx := t.Context()
		d := readDecisionOr(t, ctx, pr, "opaque")
		if d.Lane == nil || d.Lane.Stage != laneWait {
			t.Fatalf("round %d: missing parked template position: %+v", round, d.Lane)
		}
		// The persisted policy also identifies the repository path.
		d.Lane.Policy = policy(pr)
		if err := d.save(ctx, pr, "opaque"); err != nil {
			t.Fatal(err)
		}
		vj, err := s.queueTurn(t.Context(), pr, false, false)
		if err != nil || vj.Claim == "" {
			t.Fatalf("dispatch: %+v %v", vj, err)
		}
		// The Runner died without a result: the lease expires untouched.
		live := s.now
		s.now = func() time.Time { return live().Add(2 * time.Hour) }
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = s.queueTurn(ctx, pr, false, false) }()
		go func() { defer wg.Done(); _ = s.discardClaim(vj) }()
		wg.Wait()

		slot := laneOf(t, pr, "opaque")
		if slot == nil {
			t.Fatalf("round %d: the parked position must survive the handoff", round)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		if d.Drifts > 1 {
			t.Fatalf("round %d: at most one interruption may be charged, got %d", round, d.Drifts)
		}
		switch slot.Claim {
		case "":
			// Reclaimed or cancelled: the slot waits for a fresh dispatch
			// and no lease may remain for the issue.
			if key := s.issueLeaseKey(pr.Name, "opaque"); key != "" {
				t.Fatalf("round %d: ghost lease %q after the handoff", round, key)
			}
			if slot.Stage != laneWait {
				t.Fatalf("round %d: slot must wait for a fresh dispatch: %+v", round, slot)
			}
		default:
			// The reclaim raced ahead to a fresh dispatch: its claim is the
			// only lease, and the discarded claim is gone.
			if key := s.issueLeaseKey(pr.Name, "opaque"); key != slot.Claim {
				t.Fatalf("round %d: lease %q must match the slot claim %q", round, key, slot.Claim)
			}
		}
	}
}

// TestQueueTurnYieldsDuringFinish proves a Finish's merge-guarded acceptance
// excludes the dispatch: the turn tries the head's authority nonblockingly,
// finds it busy and yields without waiting under any lock.
func TestQueueTurnYieldsDuringFinish(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	unlock, ok := s.tryLockIssueMerge(context.Background(), pr.Name, "opaque")
	if !ok {
		t.Fatal("head must be free to lock")
	}
	defer unlock()
	j, err := s.queueTurn(t.Context(), pr, false, false)
	if err != nil || j.Claim != "" {
		t.Fatalf("turn must yield while Finish holds the head: %+v %v", j, err)
	}
	if key := s.issueLeaseKey(pr.Name, "opaque"); key != "" {
		t.Fatalf("no lease may be admitted during Finish: %q", key)
	}
}
