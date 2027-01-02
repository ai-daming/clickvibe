package integration

// Wave-2 server acceptance for required Go case facts (#1190) over the real
// HTTP channel: the record's terminal state is the effective acceptance of
// the required cases, persisted and reloaded independently of the receipt's
// command execution outcome.
//
// EVIDENCE BOUNDARY (do not conflate the two halves):
//   - "actual runner use" is the real node.Serve helper claiming, executing
//     and posting its own receipt. The current Runner does not yet collect
//     structured Go case evidence, so its receipts are exactly the legacy
//     shape (exit 0, no case facts) — the compatibility case the Server must
//     hold at untested.
//   - the case-fact scenarios (all-pass, failed dominance, partial facts,
//     unknown-case conflict, realistic case bounds) are synthesized receipts
//     posted over the same real HTTP claim/receipt endpoints under a real
//     verification lease, because the production Runner cannot yet produce
//     them. They prove the Server's acceptance semantics, not Runner
//     evidence collection.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	pvGoPkg        = "example.org/clickvibe/internal/undertest"
	pvGoRunnerID   = "2469bef12469bef1"
	pvGoRunnerName = "pv-go-manual"
)

// pvGoRequired builds n distinct required case names under one package.
func pvGoRequired(n int) []p.PlatformVerifyGoCase {
	out := make([]p.PlatformVerifyGoCase, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, p.PlatformVerifyGoCase{Package: pvGoPkg, Test: fmt.Sprintf("TestCase%02d", i)})
	}
	return out
}

func pvGoFact(pkg, test, outcome, cause string) p.PlatformVerifyGoCaseResult {
	return p.PlatformVerifyGoCaseResult{Package: pkg, Test: test, Outcome: outcome, Cause: cause}
}

// pvGoFactReceipt builds an exit-0 receipt for req whose commands carry the
// given case facts (the same facts on every command).
func pvGoFactReceipt(req p.PlatformVerifyRequest, attempt int, facts []p.PlatformVerifyGoCaseResult) p.PlatformVerifyReceipt {
	now := time.Now()
	zero := 0
	rec := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyPassed,
		StartedAt: now.Add(-time.Minute),
		EndedAt:   now,
	}
	for _, c := range req.Commands {
		rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{
			Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyPassed,
			StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, ExitCode: &zero,
			GoCases: append([]p.PlatformVerifyGoCaseResult(nil), facts...),
		})
	}
	return rec
}

// pvGoManualClaim takes one pending request with a manual Runner identity on
// the real claim endpoint and returns the live verification claim.
func (f *pvFixture) pvGoManualClaim(id string) p.PlatformVerifyClaim {
	f.t.Helper()
	var c p.PlatformVerifyClaim
	code, body := f.postExec(p.PlatformVerifyClaimPath,
		p.PlatformVerifyClaimPoll{HostOS: runtime.GOOS, HostArch: runtime.GOARCH},
		"X-ClickVibe-Runner-ID", pvGoRunnerID)
	if code != http.StatusOK {
		f.t.Fatalf("manual claim for %s answered %d: %s", id, code, body)
	}
	if err := json.Unmarshal(body, &c); err != nil || c.Lease == "" {
		f.t.Fatalf("manual claim for %s invalid: %+v %v %s", id, c, err, body)
	}
	return c
}

// pvGoPostReceipt posts one receipt under the lease on the real receipt
// endpoint and returns the acknowledgement.
func (f *pvFixture) pvGoPostReceipt(receipt p.PlatformVerifyReceipt, lease string) p.PlatformVerifyReceiptAck {
	f.t.Helper()
	code, body := f.postExec(p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, lease)
	if code != http.StatusOK {
		f.t.Fatalf("receipt answered %d: %s", code, body)
	}
	var ack p.PlatformVerifyReceiptAck
	if err := json.Unmarshal(body, &ack); err != nil {
		f.t.Fatalf("receipt ack decode: %v (%s)", err, body)
	}
	return ack
}

func (f *pvFixture) pvGoQuery(client *node.Client, id string) p.PlatformVerifyStatus {
	f.t.Helper()
	st, err := client.QueryPlatformVerify(f.ctx, p.PlatformVerifyQuery{RequestID: id})
	if err != nil {
		f.t.Fatalf("query %s: %v", id, err)
	}
	return st
}

func TestPlatformVerifyRequiredGoCases(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX acceptance commands; the Windows stub path is covered by the runner's own unit tests")
	}
	f := newPvFixture(t)
	script := &pvOriginScript{
		facts:    make(chan pvOriginFacts, 1),
		release1: make(chan struct{}),
		head2:    make(chan string, 1),
		release2: make(chan struct{}),
	}
	origin := f.startRunner(pvOriginRunnerName, true, script.run())
	var facts pvOriginFacts
	select {
	case facts = <-script.facts:
	case <-origin.ready:
		t.Fatalf("origin Runner ended early: %v", origin.err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	client := f.client(facts.Claim)
	target := p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}

	// ---- Half 1: actual runner use. The real helper claims, runs the
	// command to exit 0 and posts its legacy receipt without case facts.
	helper := f.startRunner(pvHelperRunnerName, false, nil)
	f.awaitRunnerOnline(pvHelperRunnerName, target)

	required := pvGoRequired(2)
	live := f.request(client, "pv-go-live-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "go-test", Argv: []string{"true"}, Required: required})
	liveSt := f.await(client, live.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyPassed || st.State == p.PlatformVerifyFailed || st.State == p.PlatformVerifyUntested
	}, "actual legacy receipt conclusion")
	if liveSt.State != p.PlatformVerifyUntested {
		t.Fatalf("an exit-0 receipt without case facts must stay untested, got %s: %+v", liveSt.State, liveSt)
	}
	r := liveSt.Receipt
	if r == nil || r.Outcome != p.PlatformVerifyPassed || r.Commands[0].ExitCode == nil || *r.Commands[0].ExitCode != 0 {
		t.Fatalf("the receipt's own execution facts must survive: %+v", r)
	}
	got := r.Commands[0].GoCases
	if len(got) != 2 {
		t.Fatalf("every required case must carry an explicit fact: %+v", got)
	}
	for i, fact := range got {
		if fact.Package != required[i].Package || fact.Test != required[i].Test ||
			fact.Outcome != p.PlatformVerifyUntested || fact.Cause != p.PlatformVerifyCaseNoFactCause {
			t.Fatalf("case %d must be explicit untested with the incomplete cause: %+v", i, fact)
		}
	}
	if !liveSt.Applicable {
		t.Fatalf("the conclusion must stay applicable: %+v", liveSt)
	}

	// The exact receipt replayed on the wire is a duplicate.
	ack := f.pvGoPostReceipt(*liveSt.Receipt, "pv-go-replayed-lease")
	if ack.Outcome != p.PlatformVerifyReceiptDuplicate || ack.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("exact replay must be a duplicate keeping untested: %+v", ack)
	}

	// ---- Half 2: synthesized case-fact receipts on the real endpoints.

	// Failed dominance: a zero-exit command with a genuinely failed required
	// case lands failed; the passed sibling cannot mask it.
	dom := f.request(client, "pv-go-dom-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "go-test", Argv: []string{"true"},
			Required: pvGoRequired(2)})
	domClaim := f.pvGoManualClaim(dom.RequestID)
	domAck := f.pvGoPostReceipt(pvGoFactReceipt(dom, domClaim.Attempt, []p.PlatformVerifyGoCaseResult{
		pvGoFact(pvGoPkg, "TestCase00", p.PlatformVerifyPassed, ""),
		pvGoFact(pvGoPkg, "TestCase01", p.PlatformVerifyFailed, "TestCaseB: expected 1, got 2"),
	}), domClaim.Lease)
	if domAck.Outcome != p.PlatformVerifyReceiptAccepted || domAck.Status.State != p.PlatformVerifyFailed {
		t.Fatalf("a failed case must dominate a zero-exit command: %+v", domAck)
	}
	if q := f.pvGoQuery(client, dom.RequestID); q.State != p.PlatformVerifyFailed || q.Receipt.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("failed conclusion with the visible execution outcome: %+v", q)
	}

	// Partial facts: the reported passed fact is kept verbatim, the absent
	// one is explicit, the whole stays untested.
	part := f.request(client, "pv-go-part-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "go-test", Argv: []string{"true"},
			Required: pvGoRequired(2)})
	partClaim := f.pvGoManualClaim(part.RequestID)
	passedFact := pvGoFact(pvGoPkg, "TestCase00", p.PlatformVerifyPassed, "")
	partAck := f.pvGoPostReceipt(pvGoFactReceipt(part, partClaim.Attempt, []p.PlatformVerifyGoCaseResult{passedFact}), partClaim.Lease)
	if partAck.Outcome != p.PlatformVerifyReceiptAccepted || partAck.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("partial evidence must be accepted as untested: %+v", partAck)
	}
	partGot := partAck.Status.Receipt.Commands[0].GoCases
	if len(partGot) != 2 || partGot[0] != passedFact ||
		partGot[1].Test != "TestCase01" || partGot[1].Outcome != p.PlatformVerifyUntested || partGot[1].Cause == "" {
		t.Fatalf("partial facts must keep the known result and fill the gap: %+v", partGot)
	}

	// Unknown-case conflict: a fact for a case the request never required is
	// a conflict on the wire, and the live attempt survives it.
	extra := f.request(client, "pv-go-extra-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "go-test", Argv: []string{"true"},
			Required: pvGoRequired(1)})
	extraClaim := f.pvGoManualClaim(extra.RequestID)
	extraAck := f.pvGoPostReceipt(pvGoFactReceipt(extra, extraClaim.Attempt, []p.PlatformVerifyGoCaseResult{
		pvGoFact("example.org/other", "TestUnwanted", p.PlatformVerifyPassed, ""),
	}), extraClaim.Lease)
	if extraAck.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("a fact outside the required cases must conflict: %+v", extraAck)
	}
	if extraAck.Status.State != p.PlatformVerifyClaimed || extraClaim.Lease == "" {
		t.Fatalf("the live attempt must survive the conflict: %+v", extraAck.Status)
	}
	okAck := f.pvGoPostReceipt(pvGoFactReceipt(extra, extraClaim.Attempt, []p.PlatformVerifyGoCaseResult{
		pvGoFact(pvGoPkg, "TestCase00", p.PlatformVerifyPassed, ""),
	}), extraClaim.Lease)
	if okAck.Outcome != p.PlatformVerifyReceiptAccepted || okAck.Status.State != p.PlatformVerifyPassed {
		t.Fatalf("the same lease must still deliver the valid receipt: %+v", okAck)
	}

	// All-pass: every required case with a real passed fact and exit 0 passes.
	all := f.request(client, "pv-go-all-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "go-test", Argv: []string{"true"},
			Required: pvGoRequired(2)})
	allClaim := f.pvGoManualClaim(all.RequestID)
	allAck := f.pvGoPostReceipt(pvGoFactReceipt(all, allClaim.Attempt, []p.PlatformVerifyGoCaseResult{
		pvGoFact(pvGoPkg, "TestCase00", p.PlatformVerifyPassed, ""),
		pvGoFact(pvGoPkg, "TestCase01", p.PlatformVerifyPassed, ""),
	}), allClaim.Lease)
	if allAck.Outcome != p.PlatformVerifyReceiptAccepted || allAck.Status.State != p.PlatformVerifyPassed || len(allAck.Status.Untested) != 0 {
		t.Fatalf("complete passed evidence must pass: %+v", allAck)
	}

	// Realistic case bounds: two commands carrying the full per-command case
	// bound; an actual-shaped legacy receipt leaves every case explicit.
	big := pvGoRequired(p.PlatformVerifyMaxGoCases)
	bigReq := f.request(client, "pv-go-big-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "go-test", Argv: []string{"true"}, Required: big},
		p.PlatformVerifyCommand{Name: "go-vet", Argv: []string{"true"}, Required: big[:p.PlatformVerifyMaxGoCases/2]})
	bigClaim := f.pvGoManualClaim(bigReq.RequestID)
	bigAck := f.pvGoPostReceipt(pvReceipt(bigReq, bigClaim.Attempt, p.PlatformVerifyPassed), bigClaim.Lease)
	if bigAck.Outcome != p.PlatformVerifyReceiptAccepted || bigAck.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("the legacy receipt on the bounded request must stay untested: %+v", bigAck)
	}

	// ---- Restart: the effective terminal state reloads from disk, the
	// original claim keeps the issue, and every conclusion stays exact.
	f.reopen()
	f.awaitRunnerOnline(pvHelperRunnerName, target)
	for _, id := range []string{live.RequestID, dom.RequestID, part.RequestID, extra.RequestID, all.RequestID, bigReq.RequestID} {
		st := f.pvGoQuery(client, id)
		if !st.Applicable {
			t.Fatalf("%s must stay applicable across the restart: %+v", id, st)
		}
	}
	if q := f.pvGoQuery(client, live.RequestID); q.State != p.PlatformVerifyUntested || len(q.Receipt.Commands[0].GoCases) != 2 {
		t.Fatalf("the actual-runner untested conclusion must reload exactly: %+v", q)
	}
	if q := f.pvGoQuery(client, dom.RequestID); q.State != p.PlatformVerifyFailed {
		t.Fatalf("the failed dominance conclusion must reload exactly: %+v", q)
	}
	if q := f.pvGoQuery(client, all.RequestID); q.State != p.PlatformVerifyPassed {
		t.Fatalf("the all-pass conclusion must reload exactly: %+v", q)
	}
	bigQ := f.pvGoQuery(client, bigReq.RequestID)
	if bigQ.State != p.PlatformVerifyUntested ||
		len(bigQ.Receipt.Commands[0].GoCases) != p.PlatformVerifyMaxGoCases ||
		len(bigQ.Receipt.Commands[1].GoCases) != p.PlatformVerifyMaxGoCases/2 {
		t.Fatalf("the bounded record must reload with every case fact: %+v", bigQ)
	}

	// ---- Supplemental recovery: a fresh request on the same binding passes
	// on its own while the original untested record keeps its evidence.
	close(script.release1) // no Second candidate; the script just waits for release2
	sup := f.request(client, "pv-go-sup-1", facts.Binding, target, 90,
		p.PlatformVerifyCommand{Name: "smoke", Argv: []string{"true"}})
	supSt := f.await(client, sup.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyPassed
	}, "supplemental receipt")
	if supSt.Receipt == nil || supSt.Receipt.Binding.Head != facts.Head {
		t.Fatalf("the supplemental receipt must bind the same candidate: %+v", supSt)
	}
	if q := f.pvGoQuery(client, live.RequestID); q.State != p.PlatformVerifyUntested || len(q.Receipt.Commands[0].GoCases) != 2 {
		t.Fatalf("the original evidence must stay untouched by the supplemental run: %+v", q)
	}

	f.assertOwnership()
	f.stopRunner(helper)
	close(script.release2)
	f.finishRunner(origin, 30*time.Second)
}
