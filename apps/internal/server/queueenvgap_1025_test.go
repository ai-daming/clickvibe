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
	"strings"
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

// gapObservation builds an observation whose node family carries the given
// probed version; a nonempty cache token means a configured cache, an
// empty token means no family fact at all.
func gapObservation(version, cache string) *p.EnvObservation {
	o := &p.EnvObservation{Platform: p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}}
	if version != "" || cache != "" {
		o.Tools = []p.EnvToolFact{{Tool: "node", Version: version, Cache: cache}}
	}
	return o
}

// gapFactObservation builds an observation carrying exactly the given
// family facts.
func gapFactObservation(facts ...p.EnvToolFact) *p.EnvObservation {
	return &p.EnvObservation{Platform: p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, Tools: facts}
}

// gapNodeFact is the node family fact the cache-proof tests dispatch with.
func gapNodeFact(version, cache string) p.EnvToolFact {
	return p.EnvToolFact{Tool: "node", Version: version, Cache: cache}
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
		Status:  "wait",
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
	// Same machine, unchanged observation: no dispatch. The family fact
	// is present on both sides (park and gate) — an omitted family is no
	// evidence of an unchanged environment and never suppresses. The
	// host-entry stage never proved anything about the cache, so an
	// unknown cache token on both sides still suppresses.
	unchanged := gapFactObservation(gapNodeFact("", ""))
	j := gapDispatch(t, s, pr, "m1", unchanged)
	if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
		t.Fatal(err)
	}
	if again := gapDispatch(t, s, pr, "m1", unchanged); again.Claim != "" {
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
	j3 := gapDispatch(t, s, pr, "m1", gapObservation("22.0.0", "none"))
	if j3.Claim == "" {
		t.Fatal("a changed relevant observation must re-run the normal verification")
	}
	if err := s.Finish(t.Context(), j3.Claim, gapResult(t, pr, j3)); err != nil {
		t.Fatal(err)
	}
	// A moved target invalidates the records' scope: the machine re-runs
	// and the old-scope records are pruned when the new gap is recorded.
	advance(t, f, pr, "base0", "1")
	j4 := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	if j4.Claim == "" {
		t.Fatal("a moved target must re-judge, not stay gated")
	}
	// A changed check configuration re-judges: prove it on a fresh scope.
	if err := s.Finish(t.Context(), j4.Claim, gapResult(t, pr, j4)); err != nil {
		t.Fatal(err)
	}
	if slot := laneOf(t, pr, "opaque"); slot == nil || len(slot.EnvGaps) != 1 || slot.EnvGaps["m2"] != nil {
		t.Fatalf("old-scope records must be pruned when a new gap is recorded: %+v", slot)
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

// TestQueueEnvGapGateNeedsProvedFamilyEvidence pins the gate's fail-closed
// family comparison: suppression needs positive evidence that the gap
// family stayed unchanged. A family omitted from both observations is
// never "unchanged" even though the other family rides along; a
// host-entry gap suppresses with an unknown cache token on both sides
// (the cache says nothing about the host entry); a release-entry gap
// needs the release listing known and equal on both sides — an unreadable
// or overflowed listing (the empty token) on either side proves nothing.
func TestQueueEnvGapGateNeedsProvedFamilyEvidence(t *testing.T) {
	t.Parallel()
	finish := func(t *testing.T, s *Server, pr p.Project, j p.Job, stage string) {
		t.Helper()
		r := gapResult(t, pr, j)
		r.EnvMissing.Stage = stage
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatal(err)
		}
	}

	// The node family omitted on both sides (only go rides along) is no
	// evidence of an unchanged environment: the machine re-runs.
	s, _, pr, _ := gapSetup(t)
	goOnly := gapFactObservation(p.EnvToolFact{Tool: "go"})
	j := gapDispatch(t, s, pr, "m1", goOnly)
	finish(t, s, pr, j, p.EnvStageHostEntry)
	if again := gapDispatch(t, s, pr, "m1", goOnly); again.Claim == "" {
		t.Fatal("a family omitted on both sides must never affirm an unchanged environment")
	}

	// Host-entry with an unknown cache token on both sides still
	// suppresses: the stage proved nothing about the cache.
	s2, _, pr2, _ := gapSetup(t)
	host := gapFactObservation(gapNodeFact("", ""))
	j2 := gapDispatch(t, s2, pr2, "m1", host)
	finish(t, s2, pr2, j2, p.EnvStageHostEntry)
	if again := gapDispatch(t, s2, pr2, "m1", host); again.Claim != "" {
		t.Fatal("host-entry suppression must not require a known cache token")
	}

	// Release-entry with an unknown cache token on both sides never
	// suppresses: an unproved listing cannot affirm the releases stayed
	// the same.
	s3, _, pr3, _ := gapSetup(t)
	unknown := gapFactObservation(gapNodeFact("22.0.0", ""))
	j3 := gapDispatch(t, s3, pr3, "m1", unknown)
	finish(t, s3, pr3, j3, p.EnvStageReleaseEntry)
	if again := gapDispatch(t, s3, pr3, "m1", unknown); again.Claim == "" {
		t.Fatal("an unknown release listing on both sides must not affirm an unchanged environment")
	}

	// Release-entry with a known, equal listing on both sides suppresses;
	// the listing going unknown re-runs.
	s4, _, pr4, _ := gapSetup(t)
	known := gapFactObservation(gapNodeFact("22.0.0", "c0ffee0011223344"))
	j4 := gapDispatch(t, s4, pr4, "m1", known)
	finish(t, s4, pr4, j4, p.EnvStageReleaseEntry)
	if again := gapDispatch(t, s4, pr4, "m1", known); again.Claim != "" {
		t.Fatal("a known, equal release listing on both sides must suppress")
	}
	if gone := gapDispatch(t, s4, pr4, "m1", unknown); gone.Claim == "" {
		t.Fatal("a release listing gone unknown must re-run the normal verification")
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
	jConfigured := gapDispatch(t, sConfigured, prConfigured, "m1", gapFactObservation(gapNodeFact("22.0.0", "c0ffee0011223344")))
	rConfigured := gapResult(t, prConfigured, jConfigured)
	rConfigured.EnvMissing.Stage = p.EnvStageCache
	rConfigured.EnvMissing.CacheUnconfigured = true // contradicts the poll's cache digest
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

	// The cache category proves only through the typed EnvMissing
	// CacheUnconfigured marker backed by the machine's own admitted host
	// fact — with or without a probed host version, which never blocks
	// the proof.
	sUnconf, _, prUnconf, _ := gapSetup(t)
	jUnconf := gapDispatch(t, sUnconf, prUnconf, "m1", gapFactObservation(gapNodeFact("22.0.0", "")))
	rUnconf := gapResult(t, prUnconf, jUnconf)
	rUnconf.EnvMissing.Stage = p.EnvStageCache
	rUnconf.EnvMissing.CacheUnconfigured = true
	if err := sUnconf.Finish(t.Context(), jUnconf.Claim, rUnconf); err != nil {
		t.Fatalf("finish unconfigured cache: %v", err)
	}
	if slot := laneOf(t, prUnconf, "opaque"); slot == nil || slot.EnvGaps["m1"] == nil {
		t.Fatalf("a proved unconfigured-cache gap must park and record: %+v", slot)
	}

	// A host version the probe could not read does not block the proof:
	// the typed marker is the admitted fact.
	sUnconfNoVersion, _, prUnconfNoVersion, _ := gapSetup(t)
	jUnconfNoVersion := gapDispatch(t, sUnconfNoVersion, prUnconfNoVersion, "m1", gapFactObservation(gapNodeFact("", "")))
	rUnconfNoVersion := gapResult(t, prUnconfNoVersion, jUnconfNoVersion)
	rUnconfNoVersion.EnvMissing.Stage = p.EnvStageCache
	rUnconfNoVersion.EnvMissing.CacheUnconfigured = true
	if err := sUnconfNoVersion.Finish(t.Context(), jUnconfNoVersion.Claim, rUnconfNoVersion); err != nil {
		t.Fatalf("finish unconfigured cache without a probed version: %v", err)
	}
	if slot := laneOf(t, prUnconfNoVersion, "opaque"); slot == nil || slot.EnvGaps["m1"] == nil {
		t.Fatalf("an unconfigured cache without a probed version must still prove: %+v", slot)
	}

	// A version with no cache token and no typed marker is NOT
	// unconfigured: the token is also empty when the probe failed or the
	// root was unreadable, and a blank config is a managed default — only
	// the typed marker decides.
	sBareVersion, _, prBareVersion, _ := gapSetup(t)
	jBareVersion := gapDispatch(t, sBareVersion, prBareVersion, "m1", gapFactObservation(gapNodeFact("22.0.0", "")))
	rBareVersion := gapResult(t, prBareVersion, jBareVersion)
	rBareVersion.EnvMissing.Stage = p.EnvStageCache
	if err := sBareVersion.Finish(t.Context(), jBareVersion.Claim, rBareVersion); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sBareVersion, prBareVersion)

	// The marker alone without an admitted host fact never proves: the
	// absent host family fact stays unproved (covered by sCache above, no
	// observation at all — this variant carries an observation of another
	// family only).
	sNoHost, _, prNoHost, _ := gapSetup(t)
	jNoHost := gapDispatch(t, sNoHost, prNoHost, "m1", gapFactObservation(p.EnvToolFact{Tool: "go"}))
	rNoHost := gapResult(t, prNoHost, jNoHost)
	rNoHost.EnvMissing.Stage = p.EnvStageCache
	rNoHost.EnvMissing.CacheUnconfigured = true
	if err := sNoHost.Finish(t.Context(), jNoHost.Claim, rNoHost); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sNoHost, prNoHost)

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
	j := gapDispatch(t, s, pr, "m1", gapFactObservation(gapNodeFact("", "")))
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
	if again := gapDispatch(t, r2, pr, "m1", gapFactObservation(gapNodeFact("", ""))); again.Claim != "" {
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
		// A distinct probed version each round is a changed relevant
		// observation, so the gate never masks a dispatch; the cache
		// token says nothing about a host entry and is not compared.
		obs := gapObservation(fmt.Sprintf("v%d", i), "")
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
	// Scope pruning keeps only the records matching the latest dispatch
	// scope: the last park happened after a target move, so the other
	// machine's old-scope record was pruned and only the latest scope's
	// record survives. The head and counters staying intact is asserted
	// per round above.
	if len(slot.EnvGaps) > 2 {
		t.Fatalf("records must stay bounded to the current scope: %+v", slot.EnvGaps)
	}
	if slot.EnvGaps["m1"] == nil {
		t.Fatalf("the latest park's record must survive: %+v", slot.EnvGaps)
	}
}

// TestQueueEnvGapBindingAndMixedPayload proves the remaining proof edges:
// the report's declared platform must match the admitted observation, the
// lease must carry the slot's own review binding, and a ready result that
// rides EnvMissing settles conservatively like any other non-ready result.
func TestQueueEnvGapBindingAndMixedPayload(t *testing.T) {
	t.Parallel()
	// Declared platform mismatch: unproved.
	sP, _, prP, _ := gapSetup(t)
	jP := gapDispatch(t, sP, prP, "m1", gapObservation("", ""))
	rP := gapResult(t, prP, jP)
	rP.EnvMissing.Platform = p.RunnerPlatform{GOOS: "windows", GOARCH: "arm64"}
	if !rP.EnvMissing.Valid() {
		t.Fatal("a well-formed foreign platform must stay wire-valid so the Server fail-closes it")
	}
	if err := sP.Finish(t.Context(), jP.Claim, rP); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sP, prP)

	// Rewritten review binding between the slot and the dispatched lease:
	// unproved even though every other fact matches.
	sR, _, prR, _ := gapSetup(t)
	jR := gapDispatch(t, sR, prR, "m1", gapObservation("", ""))
	d := readDecisionOr(t, t.Context(), prR, "opaque")
	d.Lane.Review.Base = gitTest(t, prR.Path, "rev-parse", jR.Queue.Base+"~1")
	if err := d.save(t.Context(), prR, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := sR.Finish(t.Context(), jR.Claim, gapResult(t, prR, jR)); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sR, prR)

	// The typed unconfigured-cache marker outside the cache stage is a
	// malformed report: Valid() rejects it, so the round stays unproved.
	sSt, _, prSt, _ := gapSetup(t)
	jSt := gapDispatch(t, sSt, prSt, "m1", gapObservation("", ""))
	rSt := gapResult(t, prSt, jSt)
	rSt.EnvMissing.CacheUnconfigured = true
	if rSt.EnvMissing.Valid() {
		t.Fatal("the marker outside the cache stage must be wire-invalid")
	}
	if err := sSt.Finish(t.Context(), jSt.Claim, rSt); err != nil {
		t.Fatal(err)
	}
	expectWithdrawn(t, sSt, prSt)

	// A ready result with an EnvMissing report is a mixed payload: the
	// gap can never ride or color an acceptance — conservative settlement.
	sM, _, prM, _ := gapSetup(t)
	jM := gapDispatch(t, sM, prM, "m1", gapObservation("", ""))
	rM := gapResult(t, prM, jM)
	rM.Status = "ready"
	rM.Head = jM.Head
	if err := sM.Finish(t.Context(), jM.Claim, rM); err != nil {
		t.Fatalf("finish mixed ready payload: %v", err)
	}
	expectWithdrawn(t, sM, prM)
}

// TestQueueEnvGapMergedReceiptIdentity proves the queueTurn rule in the
// gap path's remote reconciliation: a merged receipt without a recorded
// target never delivers, an ancestor target delivers, and any other head
// returns the round.
func TestQueueEnvGapMergedReceiptIdentity(t *testing.T) {
	t.Parallel()
	// Merged with no recorded target: the delivery is not provable.
	s0, f0, pr0, _ := gapSetup(t)
	j0 := gapDispatch(t, s0, pr0, "m1", gapObservation("", ""))
	slot0 := laneOf(t, pr0, "opaque")
	f0.mu.Lock()
	f0.pr = p.PR{ID: "PR1", Branch: slot0.Branch, Head: slot0.Head, Base: "", Merged: true}
	f0.mu.Unlock()
	if err := s0.Finish(t.Context(), j0.Claim, gapResult(t, pr0, j0)); err != nil {
		t.Fatalf("finish merged without a target: %v", err)
	}
	if slot := laneOf(t, pr0, "opaque"); slot != nil {
		t.Fatalf("a merge without a recorded target must return the round, not deliver: %+v", slot)
	}
	if d := readDecisionOr(t, t.Context(), pr0, "opaque"); d.Delivery != nil {
		t.Fatalf("nothing may deliver over an unprovable merge: %+v", d.Delivery)
	}

	// Merged over an ancestor of the current target: the exact candidate
	// in the exact target's history delivers, and the live lease settles.
	s1, f1, pr1, _ := gapSetup(t)
	j1 := gapDispatch(t, s1, pr1, "m1", gapObservation("", ""))
	slot1 := laneOf(t, pr1, "opaque")
	parent := gitTest(t, pr1.Path, "rev-parse", j1.Queue.Base+"^")
	f1.mu.Lock()
	f1.pr = p.PR{ID: "PR1", Branch: slot1.Branch, Head: slot1.Head, Base: parent, Merged: true}
	f1.mu.Unlock()
	if err := s1.Finish(t.Context(), j1.Claim, gapResult(t, pr1, j1)); err != nil {
		t.Fatalf("finish merged over an ancestor target: %v", err)
	}
	d := readDecisionOr(t, t.Context(), pr1, "opaque")
	if d.Delivery == nil || !d.Delivery.PR.Merged {
		t.Fatalf("an ancestor-target merge of the exact candidate must deliver: %+v", d.Delivery)
	}
	if slot := laneOf(t, pr1, "opaque"); slot != nil {
		t.Fatalf("a delivered candidate holds no lane position: %+v", slot)
	}
	if key := s1.issueLeaseKey(pr1.Name, "opaque"); key != "" {
		t.Fatalf("the live lease must settle with the resolution, got %q", key)
	}
}

// TestQueueEnvGapGateExecutableAndFamily proves the gate compares the new
// sibling and cache fields: a sibling-fact change re-runs the normal
// verification, and a known family that disappeared from the poll is a
// change, never a match.
func TestQueueEnvGapGateExecutableAndFamily(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := gapSetup(t)
	ref := gapFactObservation(gapNodeFact("", ""))
	j := gapDispatch(t, s, pr, "m1", ref)
	if j.Claim == "" {
		t.Fatal("the first dispatch must hand out the verify job")
	}
	if err := s.Finish(t.Context(), j.Claim, gapResult(t, pr, j)); err != nil {
		t.Fatal(err)
	}
	// Same explicit facts: blocked.
	if again := gapDispatch(t, s, pr, "m1", gapFactObservation(gapNodeFact("", ""))); again.Claim != "" {
		t.Fatalf("an unchanged explicit fact must stay gated, got %+v", again)
	}
	// The sibling probe flipped: the environment moved, re-run — and the
	// round parks again so the next poll has a fresh reference.
	changed := gapFactObservation(gapNodeFact("", ""))
	changed.Tools[0].Sibling = "s0me11"
	if moved := gapDispatch(t, s, pr, "m1", changed); moved.Claim == "" {
		t.Fatal("a changed executable probe must re-run the normal verification")
	} else if err := s.Finish(t.Context(), moved.Claim, gapResult(t, pr, moved)); err != nil {
		t.Fatal(err)
	}
	// A known family that vanished from the poll is a change, not a match.
	gone := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	if gone.Claim == "" {
		t.Fatal("a vanished known family must re-run the normal verification")
	}
	if err := s.Finish(t.Context(), gone.Claim, gapResult(t, pr, gone)); err != nil {
		t.Fatal(err)
	}
}

// TestQueueEnvGapDetailAndRecordBound proves the user-facing detail names
// the check index, the check command and the missing executable with a
// redacted bounded cause, and that per-machine records stay bounded: the
// cap stops recording instead of growing, and old scopes are pruned.
func TestQueueEnvGapDetailAndRecordBound(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	r := gapResult(t, pr, j)
	r.EnvMissing.Cause = "token gh ghp_secretvaluehere not found in PATH"
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	detail := readDecisionOr(t, t.Context(), pr, "opaque").Detail
	for _, want := range []string{"第 0 项检查", "npm ci", "node", "[redacted]"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the park detail must name %q: %s", want, detail)
		}
	}
	if strings.Contains(detail, "ghp_secretvaluehere") {
		t.Fatalf("the park detail must never carry a raw credential: %s", detail)
	}

	// The record cap: more machines than the cap simply stop recording —
	// they keep dispatching and re-judging instead of entering a loop.
	for i := 1; i <= maxLaneEnvGaps+1; i++ {
		id := fmt.Sprintf("m%d", i)
		obs := gapObservation("", fmt.Sprintf("token%d", i))
		jx := gapDispatch(t, s, pr, id, obs)
		if jx.Claim == "" {
			t.Fatalf("machine %s must be dispatched (changed observation)", id)
		}
		if err := s.Finish(t.Context(), jx.Claim, gapResult(t, pr, jx)); err != nil {
			t.Fatalf("machine %s finish: %v", id, err)
		}
	}
	slot := laneOf(t, pr, "opaque")
	if slot == nil || len(slot.EnvGaps) != maxLaneEnvGaps {
		t.Fatalf("the record map must stay bounded at the cap: %+v", slot)
	}
}

// TestQueueEnvGapTaskScopeNeverQualifies (#1024): a task-scoped gap
// report describes an ordinary claim, never a queue synthesis — even one
// whose incidental fields collide with this lease's binding stays
// unproved and keeps the conservative settlement.
func TestQueueEnvGapTaskScopeNeverQualifies(t *testing.T) {
	s, _, pr, _ := gapSetup(t)
	j := gapDispatch(t, s, pr, "m1", gapObservation("", ""))
	r := gapResult(t, pr, j)
	// Task shape: no synthesis binding, only the lease baseline — the same
	// Base this lease dispatched and the same check digest — yet bound as
	// an ordinary claim. Only the scope must keep it unproved.
	r.EnvMissing = &p.EnvMissing{
		Scope: p.EnvScopeTask, Base: j.Queue.Base, CheckIndex: 0,
		ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[0]),
		Tool:       "node", Stage: p.EnvStageHostEntry,
		Cause:    "no node executable in controlled PATH",
		Platform: p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"},
	}
	if !r.EnvMissing.Valid() {
		t.Fatalf("the task shape itself must stay wire-valid")
	}
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("finish task-scoped report: %v", err)
	}
	expectWithdrawn(t, s, pr)
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("a task-scoped report must never park the queue: %+v", slot)
	}
}
