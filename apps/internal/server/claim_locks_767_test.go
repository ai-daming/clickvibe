package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #767: the claim sweep runs without the broad project lock. Scans
// read decision snapshots, busy candidates are skipped under their own
// keyed issue locks, and only the final admission takes the candidate's
// lock again with a revalidated record — so one project's slow or busy
// issue never blocks the rest of the pool, and competing claims, expired
// renewals and cancellations leave at most one valid lease behind.

func leaseFiles(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "leases"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func waitEntered(t *testing.T, h *gatingHost, id string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if h.entered(id) > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("Get(%s) was never entered", id)
}

// A candidate parked in a Host read holds only its own issue lock: a
// second claim of the same project skips it whole and hands out the next
// ordinary issue before the first claim is released.
func TestClaimSkipsBusyCandidateSameProject(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{
		{ID: "first", Title: "work"},
		{ID: "second", Title: "work"},
	}
	h := &gatingHost{Host: f}
	s.hosts[pr.Name] = h
	h.blockGet("first")

	type result struct {
		job p.Job
		err error
	}
	first := make(chan result, 1)
	go func() {
		j, err := s.Claim(context.Background())
		first <- result{j, err}
	}()
	waitEntered(t, h, "first")

	second, err := s.Claim(t.Context())
	if err != nil || second.Issue.ID != "second" || second.Claim == "" {
		t.Fatalf("busy first blocked the next ordinary claim: %+v %v", second, err)
	}
	h.releaseGet("first")
	got := <-first
	if got.err != nil || got.job.Issue.ID != "first" || got.job.Claim == "" {
		t.Fatalf("first claim: %+v %v", got.job, got.err)
	}
	if got.job.Claim == second.Claim {
		t.Fatal("one claim token handed out twice")
	}
	if len(s.active) != 2 || len(leaseFiles(t, root)) != 2 {
		t.Fatalf("leases %d files %d", len(s.active), len(leaseFiles(t, root)))
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
}

// The same skip must work across projects: a project parked in a claim
// never delays another project's scheduling.
func TestClaimSkipsBusyCandidateOtherProject(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	p1 := p.Project{Name: "one", Kind: "local", Path: d, Base: "main"}
	p2 := p.Project{Name: "two", Kind: "local", Path: d, Base: "main"}
	f := &fixture{base: seed.base}
	s, err := New(t.TempDir(), []p.Project{p1, p2}, map[string]p.Host{"one": f, "two": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	f1 := &fixture{issues: []p.Issue{{ID: "a1", Title: "work"}}, base: seed.base}
	f2 := &fixture{issues: []p.Issue{{ID: "b1", Title: "work"}}, base: seed.base}
	h1 := &gatingHost{Host: f1}
	s.hosts["one"], s.hosts["two"] = h1, f2
	h1.blockGet("a1")

	done := make(chan p.Job, 1)
	go func() {
		j, _ := s.Claim(context.Background())
		done <- j
	}()
	waitEntered(t, h1, "a1")
	start := time.Now()
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "b1" || j.Project.Name != "two" {
		t.Fatalf("busy project one blocked project two: %+v %v", j, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("project two waited too long")
	}
	h1.releaseGet("a1")
	if other := <-done; other.Issue.ID != "a1" {
		t.Fatalf("project one claim: %+v", other)
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
}

// Concurrent claims of one issue produce exactly one valid lease, whichever
// goroutine wins each stage; the loser returns no job and leaves no ghost
// permission behind.
func TestClaimRacesSingleLease(t *testing.T) {
	t.Parallel()
	for round := 0; round < 8; round++ {
		s, _, _, root := setup(t, false)
		ctx := context.Background()
		var wg sync.WaitGroup
		jobs := make(chan p.Job, 2)
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				j, err := s.Claim(ctx)
				if err != nil {
					t.Errorf("round %d claim: %v", round, err)
					return
				}
				if j.Claim != "" {
					jobs <- j
				}
			}()
			if g == 0 && round%2 == 0 {
				time.Sleep(2 * time.Millisecond)
			}
		}
		wg.Wait()
		close(jobs)
		var handed []string
		for j := range jobs {
			handed = append(handed, j.Claim)
		}
		if len(handed) != 1 {
			t.Fatalf("round %d handed out %d claims for one issue: %v", round, len(handed), handed)
		}
		if len(s.active) != 1 || len(leaseFiles(t, root)) != 1 {
			t.Fatalf("round %d leases %d files %d", round, len(s.active), len(leaseFiles(t, root)))
		}
		for key := range s.active {
			if key != handed[0] {
				t.Fatalf("round %d lease %s does not match job %s", round, key, handed[0])
			}
		}
	}
}

// Expired renewal and preemption keep exactly one valid lease in both race
// orders: a renewed lease keeps the issue out of the normal tier, and a
// preempted lease cannot be revived by the old Runner's tick — not even
// after a restart.
func TestTickRenewalVersusPreemption(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(j, err)
	}
	oldKey := j.Claim
	advanceClock(t, s, ttl+time.Minute)

	// Order one: the old Runner renews first. The renewed lease is valid,
	// so the normal tier is not empty-but-expired — the issue must not be
	// re-dispatched to a second claim.
	if err := s.tick(ctx, oldKey, runnerIdentity{id: "r1", name: "r1"}); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if again, err := s.Claim(ctx); err != nil || again.Claim != "" {
		t.Fatalf("valid lease was preempted: %+v %v", again, err)
	}
	if s.issueLeaseKey(j.Project.Name, j.Issue.ID) != oldKey {
		t.Fatal("renewal lost ownership")
	}

	// Order two: the claim preempts the expired lease. The old Runner's
	// tick is stale at once, and the replaced lease cannot revive — not
	// even from a Server restarted over the same root.
	advanceClock(t, s, ttl+time.Minute)
	again, err := s.Claim(ctx)
	if err != nil || again.Claim == "" || again.Issue.ID != j.Issue.ID {
		t.Fatalf("expired lease was not replaced: %+v %v", again, err)
	}
	if s.issueLeaseKey(j.Project.Name, j.Issue.ID) != again.Claim || s.issueLeaseKey(j.Project.Name, j.Issue.ID) == oldKey {
		t.Fatal("replacement did not take ownership")
	}
	if files := leaseFiles(t, root); len(files) != 1 || files[0] != again.Claim+".json" {
		t.Fatalf("lease files %v after replacement", files)
	}
	if err := s.tick(ctx, oldKey, runnerIdentity{id: "r1", name: "r1"}); !errors.Is(err, ErrStale) {
		t.Fatalf("preempted tick: %v", err)
	}
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.tick(ctx, oldKey, runnerIdentity{id: "r1", name: "r1"}); !errors.Is(err, ErrStale) {
		t.Fatalf("preempted tick revived after restart: %v", err)
	}
	if err := s2.tick(ctx, again.Claim, runnerIdentity{id: "r1", name: "r1"}); err != nil {
		t.Fatalf("successor tick: %v", err)
	}
}

// Concurrent expired renewal and preemption converge on at most one valid
// lease: either the renewal wins and the claim skips the issue, or the
// claim wins and the renewal is stale. Both orders occur in the loop.
func TestTickAndClaimRace(t *testing.T) {
	t.Parallel()
	for round := 0; round < 6; round++ {
		s, _, _, root := setup(t, false)
		ctx := context.Background()
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatal(j, err)
		}
		oldKey := j.Claim
		advanceClock(t, s, ttl+time.Minute)
		var wg sync.WaitGroup
		var tickErr error
		var renewed bool
		wg.Add(1)
		go func() {
			defer wg.Done()
			tickErr = s.tick(ctx, oldKey, runnerIdentity{id: "r1", name: "r1"})
			renewed = tickErr == nil
		}()
		next, claimErr := s.Claim(ctx)
		if claimErr != nil {
			t.Fatalf("round %d claim: %v", round, claimErr)
		}
		wg.Wait()
		files := leaseFiles(t, root)
		switch {
		case renewed && next.Claim != "":
			t.Fatalf("round %d: renewal and re-dispatch coexist (%d files)", round, len(files))
		case renewed && (len(files) != 1 || s.issueLeaseKey(j.Project.Name, j.Issue.ID) != oldKey):
			t.Fatalf("round %d: renewed lease lost the table: %v %v", round, files, s.active)
		case !renewed && !errors.Is(tickErr, ErrStale):
			t.Fatalf("round %d: tick failed with %v", round, tickErr)
		case !renewed && (len(files) != 1 || s.issueLeaseKey(j.Project.Name, j.Issue.ID) != next.Claim):
			t.Fatalf("round %d: replacement did not own the issue: %v %v", round, files, s.active)
		}
		if len(s.active) > 1 {
			t.Fatalf("round %d: %d active leases", round, len(s.active))
		}
	}
}

// Normal-before-expired: an expired lease never outranks a claimable
// normal candidate in the same sweep, and is only taken in the fallback
// pass once the normal tier is exhausted.
func TestNormalPriorityOverExpired(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	f.issues = []p.Issue{{ID: "stale", Title: "work"}, {ID: "fresh", Title: "work"}}
	ctx := t.Context()
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != "stale" {
		t.Fatal(j, err)
	}
	advanceClock(t, s, ttl+time.Minute)
	j, err := s.Claim(ctx)
	if err != nil || j.Issue.ID != "fresh" {
		t.Fatalf("expired lease outranked the normal tier: %+v %v", j, err)
	}
	// Normal tier exhausted; the expired lease is renewed-by-replacement
	// only in the fallback pass.
	next, err := s.Claim(ctx)
	if err != nil || next.Issue.ID != "stale" {
		t.Fatalf("fallback pass missed the expired lease: %+v %v", next, err)
	}
}

// The claim-scoped cancellation rollback removes exactly the cancelled
// dispatch's own un-started lease: no ghost permission, no change to the
// decision record, and no effect on another claim's ownership.
func TestDiscardClaimScopedRollback(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{{ID: "first", Title: "work"}, {ID: "second", Title: "work"}}
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "first" {
		t.Fatal(j, err)
	}
	other, err := s.Claim(ctx)
	if err != nil || other.Claim == "" || other.Issue.ID != "second" {
		t.Fatal(other, err)
	}
	if err := s.discardClaim(j); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if s.issueLeaseKey(pr.Name, "first") != "" {
		t.Fatal("cancelled claim kept its lease")
	}
	if s.issueLeaseKey(pr.Name, "second") != other.Claim {
		t.Fatal("rollback revoked another claim's ownership")
	}
	if files := leaseFiles(t, root); len(files) != 1 || files[0] != other.Claim+".json" {
		t.Fatalf("lease files %v after rollback", files)
	}
	if d := readDecisionOr(t, ctx, pr, "first"); d.Hold != "" || d.Wait != nil {
		t.Fatalf("rollback touched the decision: %+v", d)
	}
	// A lease the Runner already started is never rolled back.
	s.leases.Lock()
	s.active[other.Claim].Started = true
	s.leases.Unlock()
	if err := s.discardClaim(other); err != nil {
		t.Fatalf("started rollback: %v", err)
	}
	if s.issueLeaseKey(pr.Name, "second") != other.Claim {
		t.Fatal("a started lease was discarded")
	}
	// A duplicate rollback of the same cancelled claim is a no-op.
	if err := s.discardClaim(j); err != nil {
		t.Fatalf("duplicate rollback: %v", err)
	}
	if files := leaseFiles(t, root); len(files) != 1 {
		t.Fatalf("lease files %v after duplicate rollback", files)
	}
}

// A claim whose context is cancelled before any dispatch hands out no job
// and leaves no lease behind, and the next claim proceeds normally.
func TestCancelledClaimHandsOutNothing(t *testing.T) {
	t.Parallel()
	s, _, _, root := setup(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	j, err := s.Claim(ctx)
	if err == nil || j.Claim != "" {
		t.Fatalf("cancelled claim: %+v %v", j, err)
	}
	if n := len(s.active); n != 0 || len(leaseFiles(t, root)) != 0 {
		t.Fatalf("leases %d files %d", n, len(leaseFiles(t, root)))
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
	again, err := s.Claim(t.Context())
	if err != nil || again.Claim == "" || again.Issue.ID != "opaque" {
		t.Fatalf("claim after cancelled attempt: %+v %v", again, err)
	}

}

// lostGetHost fails every Get with a typed transient: the recovery passes
// must arm the persisted backoff, never degrade into a human question.
type lostGetHost struct{ *fixture }

func (h *lostGetHost) Get(context.Context, string) (p.Issue, error) {
	return p.Issue{}, transientLost{}
}

type transientLost struct{}

func (transientLost) Error() string   { return "read lost" }
func (transientLost) Transient() bool { return true }

// A receipt that stopped applying between the scan snapshot and the keyed
// lock — its record was rewritten, the receipt advanced or moved — is
// skipped whole: the reloaded record decides, and a no-longer-applicable
// receipt is never dereferenced or waited on.
func TestReconcileReceiptsSkipsInapplicableReceipt(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &lostGetHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Delivery: &delivery{Issue: "opaque", Pending: "publish"}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	records, err := scanDecisions(ctx, pr, "test")
	if err != nil {
		t.Fatal(err)
	}
	// The receipt advanced before the lock was won: the record no longer
	// carries a pending delivery.
	d = readDecisionOr(t, ctx, pr, "opaque")
	d.Delivery = nil
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileReceipts(ctx, pr, records, map[string]bool{}); err != nil {
		t.Fatalf("inapplicable receipt reconciled: %v", err)
	}
	after := readDecisionOr(t, ctx, pr, "opaque")
	if after.Delivery != nil || after.Wait != nil {
		t.Fatalf("the stale receipt was dereferenced or waited on: %+v", after)
	}
}

// The lane head is re-read under the keyed lock before it resolves: a
// snapshot that only chose the lock never resolves a position that was
// resolved, moved or held before the authority was won.
func TestResolveHeadRevalidatesUnderAuthority(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &gatingHost{Host: f}
	s.hosts[pr.Name] = h
	f.issues = []p.Issue{{ID: "opaque", Title: "work", Closed: true}}
	f.pr = p.PR{ID: "pr", Merged: true, Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	ctx := t.Context()
	d := decision{Lane: &laneSlot{Stage: laneWait, Issue: "opaque"},
		Delivery: &delivery{Issue: "opaque", Pending: "close",
			PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	lane, err := s.laneScan(ctx, pr)
	if err != nil || len(lane) != 1 {
		t.Fatal(lane, err)
	}
	head := lane[0]

	// The position resolved before the lock was won: no lane position, no
	// resolution, and the head's host read never runs.
	clear := readDecisionOr(t, ctx, pr, "opaque")
	clear.Lane, clear.Delivery = nil, nil
	if err := clear.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.resolveHead(ctx, pr, head); ok || err != nil {
		t.Fatalf("cleared position resolved: %v %v", ok, err)
	}
	if h.entered("opaque") != 0 {
		t.Fatal("a cleared position was reconciled against the host")
	}

	// The position moved to another issue before the lock was won.
	moved := readDecisionOr(t, ctx, pr, "opaque")
	moved.Lane = &laneSlot{Stage: laneWait, Issue: "other"}
	moved.Delivery = &delivery{Issue: "other", Pending: "publish"}
	if err := moved.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.resolveHead(ctx, pr, head); ok || err != nil {
		t.Fatalf("moved position resolved: %v %v", ok, err)
	}
	if h.entered("opaque") != 0 {
		t.Fatal("a moved position was reconciled against the host")
	}

	// The live position still resolves: the read runs under the lock.
	live := readDecisionOr(t, ctx, pr, "opaque")
	live.Lane = &laneSlot{Stage: laneWait, Issue: "opaque"}
	live.Delivery = &delivery{Issue: "opaque", Pending: "publish"}
	if err := live.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ok, err := s.resolveHead(ctx, pr, head)
	if !ok || err != nil {
		t.Fatalf("live position did not resolve: %v %v", ok, err)
	}
	if h.entered("opaque") == 0 {
		t.Fatal("the live head never reached the host")
	}
}

// The expired path's final admission stays protected: admission runs
// under the authority the dispatch still holds, re-reads the record, and
// admits only against the exact retained lease key still expired — a
// tick renewal, a human revocation, a decision edit or a replacement
// claim can never be resurrected by a renewal prepared against a stale
// snapshot.
func TestAdmitPreparedExpiredAuthority(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(j, err)
	}
	key := j.Claim
	rev := readDecisionOr(t, ctx, pr, j.Issue.ID).revision
	admit := func(job p.Job, r, expired string) error {
		unlock, err := s.lockIssue(ctx, pr.Name, job.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		return s.admitPrepared(ctx, job, r, expired, "")
	}

	// A lease the tick renewed keeps its Runner: the re-admission loses.
	advanceClock(t, s, ttl+time.Minute)
	if err := s.tick(ctx, key, runnerIdentity{id: "r1", name: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := admit(j, rev, key); !errors.Is(err, errClaimLost) {
		t.Fatalf("renewed lease was re-admitted: %v", err)
	}
	if s.issueLeaseKey(pr.Name, j.Issue.ID) != key || len(leaseFiles(t, root)) != 1 {
		t.Fatalf("renewal lost the table: %v %v", s.active, leaseFiles(t, root))
	}

	// A lease a human revoked is gone: the re-admission creates nothing.
	advanceClock(t, s, ttl+time.Minute)
	if err := s.dropLease(key); err != nil {
		t.Fatal(err)
	}
	if err := admit(j, rev, key); !errors.Is(err, errClaimLost) {
		t.Fatalf("revoked lease was resurrected: %v", err)
	}
	if len(s.active) != 0 || len(leaseFiles(t, root)) != 0 {
		t.Fatalf("revoked lease left a lease behind: %v %v", s.active, leaseFiles(t, root))
	}

	// A replaced key is refused: only the exact retained lease re-admits.
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(next, err)
	}
	rev = readDecisionOr(t, ctx, pr, next.Issue.ID).revision
	advanceClock(t, s, ttl+time.Minute)
	replacement, err := s.Claim(ctx)
	if err != nil || replacement.Claim == "" || replacement.Claim == next.Claim {
		t.Fatalf("expired lease was not replaced: %+v %v", replacement, err)
	}
	if err := admit(next, rev, next.Claim); !errors.Is(err, errClaimLost) {
		t.Fatalf("stale retained key was re-admitted: %v", err)
	}

	// The exact retained key, still expired with an unchanged record,
	// re-admits under its own authority.
	advanceClock(t, s, ttl+time.Minute)
	revNow := readDecisionOr(t, ctx, pr, replacement.Issue.ID).revision
	if err := admit(replacement, revNow, replacement.Claim); err != nil {
		t.Fatalf("valid expired renewal refused: %v", err)
	}
	if s.issueLeaseKey(pr.Name, replacement.Issue.ID) != replacement.Claim || len(leaseFiles(t, root)) != 1 {
		t.Fatalf("re-admission disturbed ownership: %v %v", s.active, leaseFiles(t, root))
	}

	// A decision edited between selection and admission refuses the
	// renewal: the revision no longer matches what selection judged.
	edited := readDecisionOr(t, ctx, pr, replacement.Issue.ID)
	edited.Hold = "paused"
	edited.Detail = "human hold"
	if err := edited.save(ctx, pr, replacement.Issue.ID); err != nil {
		t.Fatal(err)
	}
	advanceClock(t, s, ttl+time.Minute)
	if err := admit(replacement, revNow, replacement.Claim); !errors.Is(err, errClaimLost) {
		t.Fatalf("edited record was re-admitted: %v", err)
	}
	if files := leaseFiles(t, root); len(files) != 1 || files[0] != replacement.Claim+".json" {
		t.Fatalf("an edited record disturbed the lease table: %v", files)
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
}

// The ordinary tier never replaces a lease at admission — not even an
// expired one a competing claim left behind. An ordinary admission
// requires the issue to still be lease-free, and a lost ordinary
// candidate creates nothing.
func TestAdmitPreparedOrdinaryTierRefusesAnyLease(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	// A prepared ordinary candidate and its decision record, both without
	// any lease yet.
	j := p.Job{Claim: "prepared", Project: pr, Issue: p.Issue{ID: "plain", Title: "work"}, Spec: "work"}
	d := decision{Spec: "work"}
	if err := d.save(ctx, pr, "plain"); err != nil {
		t.Fatal(err)
	}
	rev := readDecisionOr(t, ctx, pr, "plain").revision

	// A competing claim's lease that expired before the ordinary admission
	// is never replaced in the ordinary tier.
	competitor := p.Job{Claim: "competitor", Project: pr, Issue: j.Issue, Spec: "work"}
	expired := &lease{Job: competitor, ClaimedAt: s.now().Add(-2 * ttl), Until: s.now().Add(-time.Minute)}
	if err := s.persist(expired); err != nil {
		t.Fatal(err)
	}
	s.leases.Lock()
	s.active[competitor.Claim] = expired
	s.leases.Unlock()
	unlock, err := s.lockIssue(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.admitPrepared(ctx, j, rev, "", ""); !errors.Is(err, errClaimLost) {
		unlock()
		t.Fatalf("ordinary admission replaced an expired lease: %v", err)
	}
	unlock()
	if s.issueLeaseKey(pr.Name, j.Issue.ID) != competitor.Claim {
		t.Fatalf("competitor lease disturbed: %v", s.active)
	}
	files := leaseFiles(t, root)
	if len(files) != 1 || files[0] != competitor.Claim+".json" {
		t.Fatalf("ordinary admission left a second lease: %v", files)
	}

	// With the issue lease-free again, the ordinary admission admits.
	// Dropping the expired competitor lease settles that round's run time
	// (#677) — an authorized decision write — so the prepared candidate's
	// revision must be re-read from the record the settlement saved.
	if err := s.dropLease(competitor.Claim); err != nil {
		t.Fatal(err)
	}
	rev = readDecisionOr(t, ctx, pr, j.Issue.ID).revision
	unlock, err = s.lockIssue(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.admitPrepared(ctx, j, rev, "", ""); err != nil {
		unlock()
		t.Fatalf("lease-free ordinary admission refused: %v", err)
	}
	unlock()
	if s.issueLeaseKey(pr.Name, j.Issue.ID) != j.Claim || len(leaseFiles(t, root)) != 1 {
		t.Fatalf("ordinary admission disturbed ownership: %v %v", s.active, leaseFiles(t, root))
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
}

// A candidate whose final admission lost — its record was rewritten
// while the dispatch held the authority — drops locally and the scan
// still hands out the next ordinary issue in the same pass. One lost
// candidate never ends the scan or starves the pool into the expired
// tier.
func TestClaimScanContinuesAfterLostAdmission(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{
		{ID: "first", Title: "work"},
		{ID: "second", Title: "work"},
	}
	h := &gatingHost{Host: f}
	s.hosts[pr.Name] = h
	h.blockGet("first")
	ctx := t.Context()
	type claimResult struct {
		job p.Job
		err error
	}
	done := make(chan claimResult, 1)
	go func() {
		j, err := s.Claim(ctx)
		done <- claimResult{j, err}
	}()
	waitEntered(t, h, "first")
	// The record is rewritten between the dispatch's snapshot and its
	// final admission, both under the same continuous authority hold.
	d := readDecisionOr(t, ctx, pr, "first")
	d.Detail = "edited under the dispatch"
	if err := d.save(ctx, pr, "first"); err != nil {
		t.Fatal(err)
	}
	h.releaseGet("first")
	got := <-done
	if got.err != nil || got.job.Claim == "" {
		t.Fatalf("a lost admission ended the scan: %+v %v", got.job, got.err)
	}
	if got.job.Issue.ID != "second" {
		t.Fatalf("the next ordinary issue was not handed out: %+v", got.job)
	}
	if len(s.active) != 1 || len(leaseFiles(t, root)) != 1 {
		t.Fatalf("the lost candidate left a lease: %v %v", s.active, leaseFiles(t, root))
	}
	if s.issueLeaseKey(pr.Name, "second") != got.job.Claim {
		t.Fatalf("ownership mismatch: %v", s.active)
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
}

// cleanIneligibleLeases revalidates the exact key and its expiry under the
// issue's authority before dropping: a snapshot that predates a successful
// tick never drops a renewed lease, and an already revoked lease creates
// nothing.
func TestCleanIneligibleLeasesRevalidatesUnderAuthority(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(j, err)
	}
	paused := readDecisionOr(t, ctx, pr, j.Issue.ID)
	paused.Hold = "paused"
	if err := paused.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}

	// The snapshot predates the renewal: the renewed lease survives. The
	// decision is held, so the heartbeat renews directly under the claim's
	// own writer — exactly what a successful tick's write step does.
	advanceClock(t, s, ttl+time.Minute)
	parked := s.expiredLeases(pr.Name)
	if parked[j.Issue.ID] != j.Claim {
		t.Fatalf("expired snapshot: %v", parked)
	}
	unlockLease := s.lockLeaseWrite(j.Claim)
	l, ok := s.leaseSnapshot(j.Claim)
	if !ok {
		unlockLease()
		t.Fatal("claimed lease vanished before the direct renewal")
	}
	err = s.renewLease(&l, runnerIdentity{id: "r1", name: "r1"})
	unlockLease()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cleanIneligibleLeases(ctx, pr, parked); err != nil {
		t.Fatal(err)
	}
	if s.issueLeaseKey(pr.Name, j.Issue.ID) != j.Claim || len(leaseFiles(t, root)) != 1 {
		t.Fatalf("a renewed lease was dropped: %v %v", s.active, leaseFiles(t, root))
	}

	// Still expired, the ineligible lease drops under the same authority.
	advanceClock(t, s, ttl+time.Minute)
	parked = s.expiredLeases(pr.Name)
	if err := s.cleanIneligibleLeases(ctx, pr, parked); err != nil {
		t.Fatal(err)
	}
	if len(s.active) != 0 || len(leaseFiles(t, root)) != 0 || len(parked) != 0 {
		t.Fatalf("ineligible lease survived: %v %v %v", s.active, leaseFiles(t, root), parked)
	}

	// An already revoked lease is skipped: nothing is resurrected.
	advanceClock(t, s, ttl+time.Minute)
	parked = s.expiredLeases(pr.Name)
	if len(parked) != 0 {
		t.Fatalf("expired snapshot after drop: %v", parked)
	}
	s.leases.Lock()
	s.active[j.Claim] = &lease{Job: p.Job{Claim: j.Claim, Project: p.Project{Name: pr.Name}, Issue: p.Issue{ID: j.Issue.ID}}, Until: s.now().Add(-time.Minute)}
	s.leases.Unlock()
	parked = s.expiredLeases(pr.Name)
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanIneligibleLeases(ctx, pr, parked); err != nil {
		t.Fatal(err)
	}
	if len(s.active) != 0 || len(leaseFiles(t, root)) != 0 {
		t.Fatalf("revoked lease resurrected: %v %v", s.active, leaseFiles(t, root))
	}
	if s.keyLocks.count() != 0 {
		t.Fatalf("issue locks leaked: %d", s.keyLocks.count())
	}
}
