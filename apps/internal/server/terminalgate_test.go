package server

// The shared two-phase terminal gate (#768): the exact cycle, the latest
// decision and the lease are validated under the issue's keyed authority
// on both sides of one bounded, lock-free host read, so a stale closed or
// open host result, a mid-round cycle change, a re-claim, a failed mark
// or decision read or a busy issue can never let an archive, cleanup or
// legacy-import round clear, stamp or reclaim against a newer local fact.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// terminalGateHost wraps the test fixture and holds every host read at a gate, so
// a test can change durable state while the bounded host read is in
// flight — exactly the interleaving the two-phase contract guards.
type terminalGateHost struct {
	*fixture
	// onlyID, when non-empty, parks just that issue's reads; every other
	// issue's Get passes straight through.
	onlyID  string
	gate    chan struct{}
	entered atomic.Int64
	gateLoc sync.Mutex
	opened  bool
}

func newTerminalGateHost(f *fixture) *terminalGateHost {
	return &terminalGateHost{fixture: f, gate: make(chan struct{})}
}

// releaseGate unblocks the next (or current) gated host read.
func (h *terminalGateHost) releaseGate() {
	h.gateLoc.Lock()
	defer h.gateLoc.Unlock()
	if !h.opened {
		h.opened = true
		close(h.gate)
	}
}

func (h *terminalGateHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if h.onlyID != "" && id != h.onlyID {
		return h.fixture.Get(ctx, id)
	}
	h.entered.Add(1)
	<-h.gate
	return h.fixture.Get(ctx, id)
}

// gateSetup finishes one issue so a real terminal mark and a closed,
// merged decision exist, and swaps the project's host for the gated one.
func gateSetup(t *testing.T, s *Server, f *fixture) (*terminalGateHost, p.Job, endMark) {
	t.Helper()
	j, _ := finishIssue(t, s, f)
	m, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || m.EndedAt.IsZero() {
		t.Fatal("finished issue carries no timed end mark")
	}
	gh := newTerminalGateHost(f)
	s.hosts["demo"] = gh
	return gh, j, m
}

// endGateVerify runs confirmIssueTerminal in a second goroutine with a
// timed mark, waits until its host read is parked at the gate (the gated
// host counts its own entries before blocking), lets the test mutate
// durable state, then releases the gate and returns the verdict.
func endGateVerify(t *testing.T, s *Server, gh *terminalGateHost, j p.Job, m endMark, mutate func()) terminalGateResult {
	t.Helper()
	done := make(chan terminalGateResult, 1)
	go func() {
		done <- s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("host read never reached the gate")
	}
	if mutate != nil {
		mutate()
	}
	gh.releaseGate()
	return <-done
}

func TestTerminalGateConfirm(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f) // gate stays closed; this test must never reach the host

	gh.releaseGate() // not an interleaving test; the host read must pass

	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalConfirmed || !res.HostClosed || res.Err != nil {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	if res.Unlock != nil {
		t.Fatal("unheld confirm must not carry an unlock")
	}
	if !res.Mark.EndedAt.Equal(m.EndedAt) || !res.Decision.Delivery.PR.Merged {
		t.Fatalf("result does not carry the validated pass state: %+v", res)
	}
}

func TestTerminalGateHoldKeepsIssueAuthority(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	gh.releaseGate() // not an interleaving test; the host read must pass

	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{Hold: true})
	if res.Verdict != terminalConfirmed || res.Unlock == nil {
		t.Fatalf("verdict %s unlock nil=%v", res.Verdict, res.Unlock == nil)
	}
	// The authority is still held: a competing claim admission cannot
	// take the issue lock while the caller reclaims.
	if _, ok := s.tryLockIssue(context.Background(), "demo", j.Issue.ID); ok {
		res.Unlock()
		t.Fatal("held authority did not exclude a competing issue lock")
	}
	res.Unlock()
	unlock, ok := s.tryLockIssue(context.Background(), "demo", j.Issue.ID)
	if !ok {
		t.Fatal("unlock did not release the issue authority")
	}
	unlock()
}

func TestTerminalGateReopenBetweenPhases(t *testing.T) {
	t.Parallel()
	s, f, _, root := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	// The host reports the issue reopened while its local mark and
	// decision still read closed: the stale closed result must not act —
	// the mark is withdrawn under the held authority, data retained.
	f.issues[0].Closed = false
	res := endGateVerify(t, s, gh, j, m, nil)
	_ = root
	if res.Verdict != terminalReopened {
		t.Fatalf("verdict %s", res.Verdict)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
		t.Fatal("reopened issue kept its end mark")
	}
}

func TestTerminalGateCycleChangedDuringHostRead(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	// A re-delivery opens a new cycle while the host read is parked: the
	// stale result from the old cycle must not confirm the old mark.
	res := endGateVerify(t, s, gh, j, m, func() {
		s.markIssueEnd("demo", j.Issue.ID, m.EndedAt.Add(time.Minute))
	})
	if res.Verdict != terminalMarkChanged {
		t.Fatalf("verdict %s", res.Verdict)
	}
	// The new cycle's mark survives untouched.
	cur, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || !cur.EndedAt.Equal(m.EndedAt.Add(time.Minute)) {
		t.Fatalf("cycle mark disturbed: %+v ok=%v", cur, ok)
	}
}

func TestTerminalGateClaimDuringHostRead(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	// A claim arrives while the host read is parked: the stale closed
	// result must never confirm over live ownership.
	res := endGateVerify(t, s, gh, j, m, func() {
		s.leases.Lock()
		s.active["gate-claim"] = &lease{Job: p.Job{Claim: "gate-claim",
			Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: j.Issue.ID}},
			Until: s.now().Add(time.Hour)}
		s.leases.Unlock()
	})
	if res.Verdict != terminalActiveLease {
		t.Fatalf("verdict %s", res.Verdict)
	}
	// The mark is untouched: the lease, not a stale result, decides.
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); !ok {
		t.Fatal("end mark withdrawn by a stale result over a live claim")
	}
	// And once the claim completes and releases during the host read, the
	// latest durable authority — no lease — confirms: a transiently held
	// lease is judged against the state phase two actually reads.
	s.leases.Lock()
	delete(s.active, "gate-claim")
	s.leases.Unlock()
	gh2 := newTerminalGateHost(f)
	s.hosts["demo"] = gh2
	res2 := endGateVerify(t, s, gh2, j, m, nil)
	if res2.Verdict != terminalConfirmed {
		t.Fatalf("post-release verdict %s err %v", res2.Verdict, res2.Err)
	}
}

func TestTerminalGateLeaseBlocksBeforeHostRead(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	s.leases.Lock()
	s.active["gate-claim"] = &lease{Job: p.Job{Claim: "gate-claim",
		Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: j.Issue.ID}},
		Until: s.now().Add(-time.Minute)} // expired but retained still blocks
	s.leases.Unlock()
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalActiveLease {
		t.Fatalf("verdict %s", res.Verdict)
	}
	if gh.entered.Load() != 0 {
		t.Fatal("active lease must end the round before any host read")
	}
}

func TestTerminalGateHostErrorKeepsEverything(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	gh.releaseGate() // not an interleaving test; the host read must pass

	f.failGet = 1
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalHostError || res.Err == nil {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); !ok {
		t.Fatal("host failure withdrew the end mark")
	}
}

func TestTerminalGateMarkReadFailure(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	gh.releaseGate() // not an interleaving test; the host read must pass

	// A bound caller whose cycle's mark vanished — withdrawn by a
	// genuine reactivation elsewhere — matches nothing and keeps out.
	s.clearIssueEnd("demo", j.Issue.ID)
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalMarkMissing {
		t.Fatalf("verdict %s", res.Verdict)
	}
	// A corrupt mark is untrusted, not absent: the round is diagnosed and
	// every record is kept — it is never collapsed into a missing one.
	s.markIssueEnd("demo", j.Issue.ID, m.EndedAt)
	markPath := s.endmarkPath("demo", j.Issue.ID)
	if err := os.WriteFile(markPath, []byte("{bogus"), 0o600); err != nil {
		t.Fatal(err)
	}
	res = s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalMarkUnreadable || res.Err == nil {
		t.Fatalf("corrupt mark verdict %s err %v", res.Verdict, res.Err)
	}
	if _, err := os.Stat(markPath); err != nil {
		t.Fatalf("corrupt mark removed: %v", err)
	}
}

func TestTerminalGateDecisionErrorKeepsMark(t *testing.T) {
	t.Parallel()
	s, f, _, root := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	gh.releaseGate() // not an interleaving test; the host read must pass

	// Force the Git decision read to fail: the mark and every record stay
	// and the cause is diagnosable.
	s.projects["demo"] = p.Project{Name: "demo", Kind: "local", Path: filepath.Join(root, "gone"), Base: "main"}
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalDecisionError || res.Err == nil {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); !ok {
		t.Fatal("decision read failure withdrew the end mark")
	}
}

func TestTerminalGateBusyAndCancelledAndUnhosted(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	gh.releaseGate() // not an interleaving test; the host read must pass

	unlock, ok := s.tryLockIssue(context.Background(), "demo", j.Issue.ID)
	if !ok {
		t.Fatal("test could not take the issue lock")
	}
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{})
	if res.Verdict != terminalBusy || res.Err != nil {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res := s.confirmIssueTerminal(ctx, "demo", j.Issue.ID, m, terminalGateOpts{}); res.Verdict != terminalCancelled {
		t.Fatalf("verdict %s", res.Verdict)
	}
	if res := s.confirmIssueTerminal(context.Background(), "other", j.Issue.ID, m, terminalGateOpts{}); res.Verdict != terminalNotHosted {
		t.Fatalf("verdict %s", res.Verdict)
	}
}

func TestTerminalGateLegacyStamp(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, _ := gateSetup(t, s, f)
	gh.releaseGate()
	// Legacy record: no mark at all yet — the import target predates end
	// marks, so the finished issue's own mark is withdrawn for the
	// simulation. The unbound caller stamps the first trusted time only
	// after both passes and the host confirmed.
	s.clearIssueEnd("demo", j.Issue.ID)
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, endMark{Project: "demo", Issue: j.Issue.ID}, terminalGateOpts{Stamp: true})
	if res.Verdict != terminalConfirmed {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	m, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || m.EndedAt.IsZero() {
		t.Fatalf("legacy record not stamped: %+v ok=%v", m, ok)
	}
	if !res.Mark.EndedAt.Equal(m.EndedAt) {
		t.Fatal("result does not carry the stamped cycle")
	}
	// A caller bound to the stamped cycle confirms against it.
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{}); res.Verdict != terminalConfirmed {
		t.Fatalf("bound verdict %s", res.Verdict)
	}
	// An unbound caller meeting a mark that appeared is done — the cycle
	// moved, nothing to stamp twice.
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, endMark{}, terminalGateOpts{Stamp: true}); res.Verdict != terminalMarkChanged {
		t.Fatalf("unbound verdict %s", res.Verdict)
	}
	// Host open on a legacy record: nothing is stamped.
	s.clearIssueEnd("demo", j.Issue.ID)
	f.issues[0].Closed = false
	gh2 := newTerminalGateHost(f)
	s.hosts["demo"] = gh2
	gh2.releaseGate() // the gate was never reached; open it for Get
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, endMark{Project: "demo", Issue: j.Issue.ID}, terminalGateOpts{Stamp: true}); res.Verdict != terminalReopened {
		t.Fatalf("legacy open verdict %s", res.Verdict)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
		t.Fatal("legacy record stamped over an open issue")
	}
}

// The phase-two authority is always retained through the gate's own
// mutations: a legacy stamp and a reopen withdrawal happen under the held
// issue lock, and the authority is released before returning unless the
// caller keeps it via Hold on a confirmed verdict — including that a
// reopened verdict never carries an unlock even when Hold was set.
func TestTerminalGateMutationRetainsPhaseTwoAuthority(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, _ := gateSetup(t, s, f)
	gh.releaseGate()
	legacy := endMark{Project: "demo", Issue: j.Issue.ID}

	// Legacy stamp without Hold: confirmed, stamped, and the issue lock is
	// released for the next round.
	s.clearIssueEnd("demo", j.Issue.ID)
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, legacy, terminalGateOpts{Stamp: true})
	if res.Verdict != terminalConfirmed || res.Unlock != nil {
		t.Fatalf("verdict %s unlock nil=%v", res.Verdict, res.Unlock == nil)
	}
	stamped, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || stamped.EndedAt.IsZero() {
		t.Fatalf("legacy record not stamped: %+v ok=%v", stamped, ok)
	}
	unlock, ok := s.tryLockIssue(context.Background(), "demo", j.Issue.ID)
	if !ok {
		t.Fatal("authority still held after an unheld confirmed stamp")
	}
	unlock()

	// Reopen without Hold: the mark is withdrawn under the held authority
	// and the lock is released before the verdict returns.
	f.issues[0].Closed = false
	gh2 := newTerminalGateHost(f)
	s.hosts["demo"] = gh2
	gh2.releaseGate()
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, stamped, terminalGateOpts{}); res.Verdict != terminalReopened || res.Unlock != nil {
		t.Fatalf("reopen verdict %s unlock nil=%v", res.Verdict, res.Unlock == nil)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
		t.Fatal("reopened mark not withdrawn")
	}
	unlock, ok = s.tryLockIssue(context.Background(), "demo", j.Issue.ID)
	if !ok {
		t.Fatal("authority still held after an unheld reopen withdrawal")
	}
	unlock()

	// Hold on a verdict the caller must not act on: reopened never holds,
	// even though the mutation happened under the phase-two authority.
	s.markIssueEnd("demo", j.Issue.ID, stamped.EndedAt)
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, stamped, terminalGateOpts{Hold: true}); res.Verdict != terminalReopened || res.Unlock != nil {
		t.Fatalf("held reopen verdict %s unlock nil=%v", res.Verdict, res.Unlock == nil)
	}
	unlock, ok = s.tryLockIssue(context.Background(), "demo", j.Issue.ID)
	if !ok {
		t.Fatal("reopened verdict held the issue authority")
	}
	unlock()
}

// A legacy import meeting an unreadable mark keeps it exactly as it is:
// an untrusted mark is never collapsed into an absent one, so nothing is
// stamped over a document the server could not read, and the cause is
// diagnosable.
func TestTerminalGateLegacyKeepsUnreadableMark(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, _ := gateSetup(t, s, f)
	gh.releaseGate()
	markPath := s.endmarkPath("demo", j.Issue.ID)
	if err := os.WriteFile(markPath, []byte("not json at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, endMark{Project: "demo", Issue: j.Issue.ID}, terminalGateOpts{Stamp: true})
	if res.Verdict != terminalMarkUnreadable || res.Err == nil {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	b, err := os.ReadFile(markPath)
	if err != nil || string(b) != "not json at all" {
		t.Fatalf("unreadable mark modified: %q err %v", string(b), err)
	}
}

// A decision rewritten closed-to-closed during the host read is a changed
// authority, not a confirmation: both passes read terminal decisions, but
// their revisions differ, so the stale round keeps every record and
// releases the issue authority instead of stamping, clearing or
// reclaiming on an observation the host never answered for. A later round
// over the settled revision confirms normally.
func TestTerminalGateDecisionRevisionChangedDuringHostRead(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	res := endGateVerify(t, s, gh, j, m, func() {
		d := readDecisionOr(t, context.Background(), s.projects["demo"], j.Issue.ID)
		d.Detail = "re-delivered summary rewrite"
		if err := d.save(context.Background(), s.projects["demo"], j.Issue.ID); err != nil {
			t.Fatalf("test decision rewrite: %v", err)
		}
	})
	if res.Verdict != terminalDecisionChanged {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	// The mark survives untouched and the authority is released.
	cur, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || !cur.EndedAt.Equal(m.EndedAt) {
		t.Fatalf("mark disturbed: %+v ok=%v", cur, ok)
	}
	if unlock, ok := s.tryLockIssue(context.Background(), "demo", j.Issue.ID); !ok {
		t.Fatal("changed-authority verdict held the issue authority")
	} else {
		unlock()
	}
	// The settled revision confirms on the next round.
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{}); res.Verdict != terminalConfirmed {
		t.Fatalf("settled verdict %s err %v", res.Verdict, res.Err)
	}
}

// An unbound legacy caller meeting a zero-timed mark in both passes
// confirms and stamps it: a zero-timed mark IS the legacy record the
// stamp exists to confirm (within a pass, absent and zero-timed are
// alike for unbound callers — the stamp only adds a time and never
// clears or reclaims), while a timed mark remains mark_changed.
func TestTerminalGateLegacyStampOverZeroTimedMark(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, _ := gateSetup(t, s, f)
	gh.releaseGate()
	s.markIssueEnd("demo", j.Issue.ID, time.Time{}) // zero-timed legacy mark
	res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, endMark{Project: "demo", Issue: j.Issue.ID}, terminalGateOpts{Stamp: true})
	if res.Verdict != terminalConfirmed {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	m, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || m.EndedAt.IsZero() {
		t.Fatalf("zero-timed legacy mark not stamped: %+v ok=%v", m, ok)
	}
	// The same record is now bound: the caller bound to the stamped cycle
	// confirms, and the unbound caller stops — the cycle moved.
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, m, terminalGateOpts{}); res.Verdict != terminalConfirmed {
		t.Fatalf("bound verdict %s", res.Verdict)
	}
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, endMark{}, terminalGateOpts{Stamp: true}); res.Verdict != terminalMarkChanged {
		t.Fatalf("unbound timed verdict %s", res.Verdict)
	}
}

// The decision revision comparison happens BEFORE any Host-based
// mutation: a decision rewritten closed-to-closed while the host reports
// OPEN must not let the stale open result withdraw the mark — the host
// answered for an authority that no longer exists, so the verdict is
// decision_changed and the mark survives untouched.
func TestTerminalGateOpenWithDecisionRevisionChanged(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, m := gateSetup(t, s, f)
	f.issues[0].Closed = false // the host will answer open
	res := endGateVerify(t, s, gh, j, m, func() {
		d := readDecisionOr(t, context.Background(), s.projects["demo"], j.Issue.ID)
		d.Detail = "rewritten while host read in flight"
		if err := d.save(context.Background(), s.projects["demo"], j.Issue.ID); err != nil {
			t.Fatalf("test decision rewrite: %v", err)
		}
	})
	if res.Verdict != terminalDecisionChanged {
		t.Fatalf("verdict %s err %v", res.Verdict, res.Err)
	}
	cur, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || !cur.EndedAt.Equal(m.EndedAt) {
		t.Fatalf("mark withdrawn by a stale open result: %+v ok=%v", cur, ok)
	}
	if unlock, ok := s.tryLockIssue(context.Background(), "demo", j.Issue.ID); !ok {
		t.Fatal("changed-authority verdict held the issue authority")
	} else {
		unlock()
	}
}

// For an unbound legacy caller the mark's PRESENCE must be stable across
// the two passes: a zero-timed record inserted during the host read is
// not stamped on the old (absent) observation — the next round sees a
// settled zero-timed mark and stamps it — and a mark that disappeared
// during the read is likewise mark_changed, never recreated by a stamp.
func TestTerminalGateLegacyPresenceChangeAcrossPasses(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	gh, j, _ := gateSetup(t, s, f)
	legacy := endMark{Project: "demo", Issue: j.Issue.ID}

	// Absent in pass one, zero-timed inserted during the host read: keep
	// everything, stamp nothing this round.
	s.clearIssueEnd("demo", j.Issue.ID)
	res := endGateVerify(t, s, gh, j, legacy, func() {
		s.markIssueEnd("demo", j.Issue.ID, time.Time{})
	})
	if res.Verdict != terminalMarkChanged {
		t.Fatalf("insert verdict %s err %v", res.Verdict, res.Err)
	}
	if cur, ok := s.readIssueEnd("demo", j.Issue.ID); !ok || !cur.EndedAt.IsZero() {
		t.Fatalf("inserted zero-timed mark disturbed: %+v ok=%v", cur, ok)
	}
	// The settled zero-timed mark stamps on the next round.
	gh.releaseGate()
	if res := s.confirmIssueTerminal(context.Background(), "demo", j.Issue.ID, legacy, terminalGateOpts{Stamp: true}); res.Verdict != terminalConfirmed {
		t.Fatalf("settled verdict %s err %v", res.Verdict, res.Err)
	}
	stamped, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || stamped.EndedAt.IsZero() {
		t.Fatalf("settled mark not stamped: %+v ok=%v", stamped, ok)
	}

	// Present in pass one, withdrawn during the host read: the stamp must
	// not recreate a record that disappeared.
	gh2 := newTerminalGateHost(f)
	s.hosts["demo"] = gh2
	s.markIssueEnd("demo", j.Issue.ID, time.Time{})
	res = endGateVerify(t, s, gh2, j, legacy, func() {
		s.clearIssueEnd("demo", j.Issue.ID)
	})
	if res.Verdict != terminalMarkChanged {
		t.Fatalf("withdraw verdict %s err %v", res.Verdict, res.Err)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
		t.Fatal("stamp recreated a withdrawn mark")
	}
}
