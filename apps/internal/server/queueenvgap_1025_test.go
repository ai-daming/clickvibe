package server

// Issue #1025 wave 2, server side: a queue re-verification that proves a
// pre-start environment gap keeps the queue head and its re-verification
// counters unchanged — no drift, no pause, no return of the round —
// records the gap per machine, and the dispatch gate skips one unchanged
// incompatible machine. Unproved reports, real interruptions and ordinary
// failures keep the conservative settlement; external receipts that
// already happened are reconciled before anything parks.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gapSetup parks one candidate with a single configured check and moves the
// target past it, ready for a queue dispatch.
func gapSetup(t *testing.T) (*Server, *fixture, p.Project, string) {
	t.Helper()
	s, f, pr, root := setup(t, false)
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	parkOne(t, s, f, pr)
	advance(t, f, pr, "base0", "0")
	return s, f, pr, root
}

// gapRunnerCtx is the claim context a real poll would carry: the
// authenticated Runner identity and its optional environment observation.
func gapRunnerCtx(ctx context.Context, id string, obs *p.EnvObservation) context.Context {
	ctx = context.WithValue(ctx, claimRunnerKey{}, runnerIdentity{id: id, name: id})
	if obs != nil {
		ctx = context.WithValue(ctx, claimObservationKey{}, obs)
	}
	return ctx
}

func gapObservation(nodeVersion, cache string) *p.EnvObservation {
	o := &p.EnvObservation{Platform: p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}}
	if nodeVersion != "" || cache != "" {
		o.Tools = []p.EnvToolFact{{Tool: "node", Version: nodeVersion, Cache: cache}}
	}
	return o
}

// gapDispatch runs one queue turn as machine id and returns the dispatched job.
func gapDispatch(t *testing.T, s *Server, pr p.Project, id string, obs *p.EnvObservation) p.Job {
	t.Helper()
	j, err := s.queueTurn(gapRunnerCtx(t.Context(), id, obs), pr, false, false)
	if err != nil {
		t.Fatalf("queue turn: %v", err)
	}
	return j
}

// gapResult builds a proved environment-gap result bound to the dispatched
// lease: it reproduces the synthesis tree exactly the way the Server will.
func gapResult(t *testing.T, pr p.Project, j p.Job) p.Result {
	t.Helper()
	tree, err := synthTreeSHA(t.Context(), pr.Path, j.Queue.Base, j.Head)
	if err != nil {
		t.Fatalf("synth tree: %v", err)
	}
	return p.Result{
		Status: "wait",
		Summary: "缺少 node 可执行文件",
		EnvMissing: &p.EnvMissing{
			Base: j.Queue.Base, Head: j.Head, CandidateBase: j.Queue.CandidateBase,
			Synth: j.Head, SynthTree: tree, CheckIndex: 0,
			ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[0]),
			Tool:       "node", Stage: p.EnvStageHostEntry,
			Cause:    "no node executable in controlled PATH",
			Platform: p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"},
		},
	}
}

// TestQueueEnvGapKeepsHeadAndCounters proves the core acceptance: a
// proved gap parks the head at the front with its claim released, charges
// nothing, and records the gap on the reporting machine.
func TestQueueEnvGapKeepsHeadAndCounters(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	if j.Claim == "" {
		t.Fatal("first dispatch must hand out the verify job")
	}
	if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
		t.Fatalf("finish env gap: %v", err)
	}
	slot := laneOf(t, pr, "opaque")
	if slot == nil {
		t.Fatal("the proved gap must keep the queue head, not clear it")
	}
	if slot.Stage != laneWait || slot.Claim != "" {
		t.Fatalf("head must stay parked at the front with its claim released: %+v", slot)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Seq == 0 {
		t.Fatal("the lane sequence must be preserved")
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Drifts != 0 || d.DriftBase != "" || d.Hold != "queue" {
		t.Fatalf("a proved gap must charge no drift and must not pause: %+v", d)
	}
	g := slot.EnvGaps["m1"]
	if g == nil || g.CheckIndex != 0 || g.Base != j.Queue.Base || g.Head != j.Head {
		t.Fatalf("the gap must be recorded on the reporting machine: %+v", slot.EnvGaps)
	}
	if g.Observation == nil {
		t.Fatalf("the admitted observation must travel with the record: %+v", g)
	}
	if key := s.issueLeaseKey(pr.Name, "opaque"); key != "" {
		t.Fatalf("the settled lease must be released, got %q", key)
	}
	_ = f
}

// TestQueueEnvGapGateSkipsOnlyUnchangedMachine proves the dispatch gate:
// the same machine with the same relevant observation is skipped; a
// different machine, a changed relevant observation, a moved target or a
// changed check configuration re-runs the normal verification. Records of
// different machines never clear each other.
func TestQueueEnvGapGateSkipsOnlyUnchangedMachine(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
		t.Fatal(err)
	}
	// Same machine, unchanged observation: no dispatch.
	if again := gapDispatch(t, s, pr, "m1", gapObservation("", "")); again.Claim != "" {
		t.Fatalf("unchanged incompatible machine must be skipped, got %+v", again)
	}
	if slot := laneOf(t, pr, "opaque"); slot == nil || slot.Stage != laneWait || slot.Claim != "" {
		t.Fatalf("skipped head must stay parked: %+v", slot)
	}
	// A different machine claims normally.
	j2 := gapDispatch(t, s, pr, "m2", gapObservation("22.0.0", "abc"))
	if j2.Claim == "" {
		t.Fatal("a known different machine must re-run the normal verification")
	}
	if err := s.Finish(t.Context(), j2.Claim, gapResult(t, pr, j2)); err != nil {
		t.Fatal(err)
	}
	// Both records persist: one machine's settlement never clears another's.
	slot := laneOf(t, pr, "opaque")
	if slot.EnvGaps["m1"] == nil || slot.EnvGaps["m2"] == nil {
		t.Fatalf("records must not clear each other: %+v", slot.EnvGaps)
	}
	// The same machine with a changed relevant observation re-runs.
	j3 := gapDispatch(t, s, pr, "m1", gapObservation("22.0.0", ""))
	if j3.Claim == "" {
		t.Fatal("a changed relevant observation must re-run the normal verification")
	}
	if err := s.Finish(t.Context(), j3.Claim, gapResult(t, pr, j3)); err != nil {
		t.Fatal(err)
	}
	// A moved target invalidates the records' scope: the machine re-runs.
	advance(t, f, pr, "base0", "1")
	j4 := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	if j4.Claim == "" {
		t.Fatal("a moved target must re-judge, not stay gated")
	}
	// A changed check configuration re-judges: prove it on a fresh scope.
	if err := s.Finish(t.Context(), j4.Claim, gapResult(t, pr, j4)); err != nil {
		t.Fatal(err)
	}
	// A changed check configuration is a delivery-rule change: the existing
	// policy rule returns the candidate to a real team round before any
	// dispatch — the config is re-judged, never silently gated or parked.
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"npm", "ci"}, {"go", "test", "./..."}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	if j5 := gapDispatch(t, s, pr, "m1", gapObservation("", "")); j5.Claim != "" {
		t.Fatal("a changed check configuration must not dispatch over the changed rule")
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("a delivery-rule change must return the round to a real review: %+v", slot)
	}
}

// TestQueueEnvGapUnprovedKeepsOldSettlement proves the conservative edge:
// status, stage vocabulary or error text alone never buys the park — an
// invalid or unbinding report, a structurally valid but nonqualifying
// stage, a cache gap without positive poll proof of an unconfigured
// cache, a mixed wait/ready payload, and a plain failure without the
// field settle exactly as before (charge and return to the Lead).
func expectWithdrawn(t *testing.T, s *Server, pr p.Project) {
	t.Helper()
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("an unproved report must follow the old settlement (return to the Lead): %+v", slot)
	}
}
func TestQueueEnvGapUnprovedKeepsOldSettlement(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	r := gapResult(t, pr, j)
	r.Status = "error" // the dedicated disposition is "wait"; anything else is unproved
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("finish unproved: %v", err)
	}
	expectWithdrawn(t, s, pr)

	s2, _, pr2, _ := gapSetup(t)
	j2 := gapDispatch(t, s2, pr2, "m1", gapObservation("", ""))
	r2 := gapResult(t, pr2, j2)
	r2.EnvMissing.Head = "0000000000000000000000000000000000000000" // wrong candidate binding
	if err := s2.Finish(t.Context(), j2.Claim, r2); err != nil {
		t.Fatalf("finish unproved: %v", err)
	}
	if slot := laneOf(t, pr2, "opaque"); slot != nil {
		t.Fatalf("a report that does not bind to the lease must stay unproved: %+v", slot)
	}

	s3, _, pr3, _ := gapSetup(t)
	j3 := gapDispatch(t, s3, pr3, "m1", gapObservation("", ""))
	r3 := gapResult(t, pr3, j3)
	r3.EnvMissing.ArgvDigest = p.EnvMissingArgvDigest([]string{"other", "argv"})
	if err := s3.Finish(t.Context(), j3.Claim, r3); err != nil {
		t.Fatalf("finish unproved: %v", err)
	}
	if slot := laneOf(t, pr3, "opaque"); slot != nil {
		t.Fatalf("a mismatched check digest must stay unproved: %+v", slot)
	}

	// A structurally valid but nonqualifying stage is unproved: spec and
	// provision are declaration contradictions, never a missing tool.
	for _, stage := range []string{p.EnvStageSpec, p.EnvStageProvision,
		p.EnvStageReleasePath, p.EnvStageWriteGuard, p.EnvStageValidate, p.EnvStageNPM} {
		sx, _, prx, _ := gapSetup(t)
		jx := gapDispatch(t, sx, prx, "m1", gapObservation("", ""))
		rx := gapResult(t, prx, jx)
		rx.EnvMissing.Stage = stage
		if !rx.EnvMissing.Valid() {
			t.Fatalf("stage %q must stay wire-valid so the Server — not the validator — fail-closes it", stage)
		}
		if err := sx.Finish(t.Context(), jx.Claim, rx); err != nil {
			t.Fatalf("finish stage %q: %v", stage, err)
		}
		expectWithdrawn(t, sx, prx)
	}

	// A cache-stage gap needs positive poll proof of an unconfigured
	// cache: no observation, a cache token (configured), an absent family
	// fact or a fact without a probed version is never enough — and the
	// cause text is never parsed.
	sCache, _, prCache, _ := gapSetup(t)
	jCache := gapDispatch(t, sCache, prCache, "m1", nil) // no poll observation
	rCache := gapResult(t, prCache, jCache)
	rCache.EnvMissing.Stage = p.EnvStageCache
	if err := sCache.Finish(t.Context(), jCache.Claim, rCache); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sCache, prCache)

	sConfigured, _, prConfigured, _ := gapSetup(t)
	jConfigured := gapDispatch(t, sConfigured, prConfigured, "m1", gapObservation("22.0.0", "abcdef01"))
	rConfigured := gapResult(t, prConfigured, jConfigured)
	rConfigured.EnvMissing.Stage = p.EnvStageCache
	if err := sConfigured.Finish(t.Context(), jConfigured.Claim, rConfigured); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sConfigured, prConfigured)

	sAbsent, _, prAbsent, _ := gapSetup(t)
	jAbsent := gapDispatch(t, sAbsent, prAbsent, "m1", gapObservation("", "")) // family fact absent entirely
	rAbsent := gapResult(t, prAbsent, jAbsent)
	rAbsent.EnvMissing.Stage = p.EnvStageCache
	if err := sAbsent.Finish(t.Context(), jAbsent.Claim, rAbsent); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sAbsent, prAbsent)

	// The cache category proves only over the admitted observation: a
	// probed version with no configured cache token.
	sUnconf, _, prUnconf, _ := gapSetup(t)
	jUnconf := gapDispatch(t, sUnconf, prUnconf, "m1", gapObservation("22.0.0", ""))
	rUnconf := gapResult(t, prUnconf, jUnconf)
	rUnconf.EnvMissing.Stage = p.EnvStageCache
	if err := sUnconf.Finish(t.Context(), jUnconf.Claim, rUnconf); err != nil {
		t.Fatalf("finish unconfigured cache: %v", err)
	}
	if slot := laneOf(t, prUnconf, "opaque"); slot == nil || slot.EnvGaps["m1"] == nil {
		t.Fatalf("a proved unconfigured-cache gap must park and record: %+v", slot)
	}

	// A mixed payload — an interruption wait fact or a ready head riding
	// the same result — can never buy the exemption.
	sMixed, _, prMixed, _ := gapSetup(t)
	jMixed := gapDispatch(t, sMixed, prMixed, "m1", gapObservation("", ""))
	rMixed := gapResult(t, prMixed, jMixed)
	rMixed.Wait = &p.WaitFailure{Stage: p.WaitStageModelService, Reason: "interrupted"}
	if err := sMixed.Finish(t.Context(), jMixed.Claim, rMixed); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sMixed, prMixed)

	sReady, _, prReady, _ := gapSetup(t)
	jReady := gapDispatch(t, sReady, prReady, "m1", gapObservation("", ""))
	rReady := gapResult(t, prReady, jReady)
	rReady.Head = jReady.Head
	if err := sReady.Finish(t.Context(), jReady.Claim, rReady); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sReady, prReady)

	// A synthesized tree that does not reproduce independently is unproved.
	s4, _, pr4, _ := gapSetup(t)
	j4 := gapDispatch(t, s4, pr4, "m1", gapObservation("", ""))
	r4 := gapResult(t, pr4, j4)
	r4.EnvMissing.SynthTree = "1111111111111111111111111111111111111111"
	if err := s4.Finish(t.Context(), j4.Claim, r4); err != nil {
		t.Fatalf("finish unproved: %v", err)
	}
	if slot := laneOf(t, pr4, "opaque"); slot != nil {
		t.Fatalf("an unmatched synthesis tree must stay unproved: %+v", slot)
	}
}

// TestQueueEnvGapDuplicateReceiptAndRestart proves the settlement is bound
// to the exact claim: a duplicate result after settlement never settles
// again, and a restart keeps the record gating the same machine.
func TestQueueEnvGapDuplicateReceiptAndRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, root := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
		t.Fatal(err)
	}
	// Duplicate receipt: the claim is gone, the duplicate must be a no-op
	// that neither re-charges nor resurrects the position.
	drifts := readDecisionOr(t, t.Context(), pr, "opaque").Drifts
	err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j))
	if !errors.Is(err, ErrStale) {
		t.Fatalf("duplicate receipt must be refused as stale, got %v", err)
	}
	if got := readDecisionOr(t, t.Context(), pr, "opaque").Drifts; got != drifts {
		t.Fatalf("duplicate receipt must not charge again: %d then %d", drifts, got)
	}
	if slot := laneOf(t, pr, "opaque"); slot == nil || slot.Claim != "" {
		t.Fatalf("duplicate receipt must not resurrect the dispatched claim: %+v", slot)
	}
	// Restart: the persisted record still gates the same machine.
	pj := s.projects[pr.Name]
	r2, err := New(root, []p.Project{pj}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if again := gapDispatch(t, r2, pr, "m1", gapObservation("", "")); again.Claim != "" {
		t.Fatalf("after a restart the unchanged machine must still be gated, got %+v", again)
	}
	if fresh := gapDispatch(t, r2, pr, "m3", gapObservation("22.0.0", "")); fresh.Claim == "" {
		t.Fatal("after a restart a fresh machine must still be dispatched")
	}
}

// TestQueueEnvGapReconcilesExternalReceiptFirst proves the already-happened
// external truth outranks the environment: an externally merged exact
// candidate delivers before anything parks; an externally changed PR or
// branch returns the round.
func TestQueueEnvGapReconcilesExternalReceiptFirst(t *testing.T) {
	t.Parallel()
	// Externally merged: the gap result must not park over the delivery.
	s, f, pr, _ := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	slot := laneOf(t, pr, "opaque")
	f.mu.Lock()
	f.pr = p.PR{ID: "PR1", Branch: slot.Branch, Head: slot.Head, Base: j.Queue.Base, Merged: true}
	f.mu.Unlock()
	if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
		t.Fatalf("finish over external merge: %v", err)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Delivery == nil || !d.Delivery.PR.Merged {
		t.Fatalf("the external delivery must be reconciled before parking: %+v", d.Delivery)
	}
	if d.Lane != nil {
		t.Fatalf("a delivered candidate holds no lane position: %+v", d.Lane)
	}

	// Externally moved branch: the round returns instead of parking.
	s2, f2, pr2, _ := gapSetup(t)
	j2 := gapDispatch(t, s2, pr2, "m1", gapObservation("", ""))
	slot2 := laneOf(t, pr2, "opaque")
	gitTest(t, pr2.Path, "update-ref", "refs/heads/"+slot2.Branch, j2.Queue.Base)
	if err := s2.Finish(t.Context(), j2.Claim, gapResult(t, pr2, j2)); err != nil {
		t.Fatalf("finish over moved branch: %v", err)
	}
	if slot := laneOf(t, pr2, "opaque"); slot != nil {
		t.Fatalf("an externally moved branch must not park over an unknown state: %+v", slot)
	}
	_ = f2
}

// TestQueueEnvGapRepeatsWithoutChargeOrPause proves the acceptance across
// repeated gaps, different machines and moved baselines: a proved gap
// never charges a drift and never pauses the head, while the queue head
// and its re-verification counters stay preserved.
func TestQueueEnvGapRepeatsWithoutChargeOrPause(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := gapSetup(t)
	for i := 0; i < maxQueueDrifts+2; i++ {
		// Round-robin two machines and move the target between rounds:
		// the no-charge rule holds whatever machine or baseline reports.
		id := "m1"
		if i%2 == 1 {
			id = "m2"
		}
		// A distinct cache token each round is a changed relevant
		// observation, so the gate never masks a dispatch.
		obs := gapObservation("", fmt.Sprintf("round%d", i))
		j := gapDispatch(t, s, pr, id, obs)
		if j.Claim == "" {
			t.Fatalf("round %d: a changed observation must be dispatched", i)
		}
		if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
			t.Fatalf("round %d: finish: %v", i, err)
		}
		d := readDecisionOr(t, t.Context(), pr, "opaque")
		if d.Hold != "queue" || d.Lane == nil || d.Drifts != 0 || d.DriftBase != "" {
			t.Fatalf("round %d: a proved gap must keep the head without charge or pause: hold=%q lane=%+v drifts=%d", i, d.Hold, d.Lane, d.Drifts)
		}
		if d.Seq == 0 {
			t.Fatalf("round %d: the lane sequence must be preserved", i)
		}
		if i%2 == 1 {
			advance(t, f, pr, "base0", fmt.Sprintf("%d", i))
		}
	}
	slot := laneOf(t, pr, "opaque")
	if slot == nil || slot.Stage != laneWait || slot.Claim != "" {
		t.Fatalf("the head must stay parked at the front: %+v", slot)
	}
	if len(slot.EnvGaps) != 2 {
		t.Fatalf("both machines must carry their own gap record: %+v", slot.EnvGaps)
	}
}
