package server

// Server-side acceptance of required Go case facts (#1190): the record's
// terminal state is the effective acceptance derived with failure dominance,
// persisted and reloaded independently of the receipt's command execution
// outcome. An older Runner's legacy receipt (exit 0, no case facts) keeps its
// known execution facts but can never promote the request to passed; a
// partial fact list keeps the reported facts and names the missing ones; a
// genuinely failed case dominates a zero-exit command; only every required
// case with a real passed fact passes. Case facts are validated against the
// exact request before normalization, so a fact for a case the request never
// required is a conflict, not silently dropped evidence. Requests without
// required cases keep their historical acceptance unchanged.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyGoClaim requests the named required cases on the host platform and
// returns the request plus the live claim answering its first attempt.
func verifyGoClaim(t *testing.T, s *Server, binding p.PlatformVerifyBinding, id string, required ...p.PlatformVerifyGoCase) (p.PlatformVerifyRequest, p.PlatformVerifyClaim) {
	t.Helper()
	target := p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}
	req := p.PlatformVerifyRequest{
		RequestID: id,
		Binding:   binding,
		Target:    target,
		Scope:     "required go case acceptance",
		Commands: []p.PlatformVerifyCommand{{
			Name:     "go-test",
			Argv:     []string{"go", "test", "./..."},
			Required: required,
		}},
		WaitSeconds: 60,
	}
	key := s.owner(binding.Project, binding.Issue)
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("request %s answered %d: %s", id, w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim for the required-case request")
	}
	return req, c
}

// verifyGoReceipt builds an exit-0 receipt for req whose command optionally
// carries the given case facts, as a Runner reporting structured Go evidence
// would.
func verifyGoReceipt(req p.PlatformVerifyRequest, attempt int, facts []p.PlatformVerifyGoCaseResult) p.PlatformVerifyReceipt {
	now := time.Now()
	zero := 0
	return p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyPassed,
		StartedAt: now.Add(-time.Minute),
		EndedAt:   now,
		Commands: []p.PlatformVerifyCommandResult{{
			Name:      req.Commands[0].Name,
			Argv:      req.Commands[0].Argv,
			Outcome:   p.PlatformVerifyPassed,
			StartedAt: now.Add(-time.Minute),
			EndedAt:   now,
			ExitCode:  &zero,
			GoCases:   facts,
		}},
	}
}

func verifyGoCase(pkg, test, outcome, cause string) p.PlatformVerifyGoCaseResult {
	return p.PlatformVerifyGoCaseResult{Package: pkg, Test: test, Outcome: outcome, Cause: cause}
}

func verifyGoCases(pkg string, names ...string) []p.PlatformVerifyGoCase {
	out := make([]p.PlatformVerifyGoCase, 0, len(names))
	for _, n := range names {
		out = append(out, p.PlatformVerifyGoCase{Package: pkg, Test: n})
	}
	return out
}

func verifyGoPost(t *testing.T, s *Server, receipt p.PlatformVerifyReceipt, lease string) p.PlatformVerifyReceiptAck {
	t.Helper()
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, lease)
	var ack p.PlatformVerifyReceiptAck
	if w.Code != http.StatusOK {
		t.Fatalf("receipt answered %d: %s", w.Code, w.Body.String())
	}
	if err := dec(&ack); err != nil {
		t.Fatalf("receipt ack decode: %v (%s)", err, w.Body.String())
	}
	if err := ack.Validate(); err != nil {
		t.Fatalf("receipt ack invalid: %v (%s)", err, w.Body.String())
	}
	return ack
}

func verifyGoQuery(t *testing.T, s *Server, binding p.PlatformVerifyBinding, id string) p.PlatformVerifyStatus {
	t.Helper()
	key := s.owner(binding.Project, binding.Issue)
	w, dec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: id}, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusOK {
		t.Fatalf("query %s answered %d: %s", id, w.Code, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil {
		t.Fatalf("query decode: %v", err)
	}
	if err := st.Validate(); err != nil {
		t.Fatalf("query status invalid: %v (%+v)", err, st)
	}
	return st
}

// The pkg import path used by every scenario.
const verifyGoPkg = "example.org/pkg"

// A legacy Runner receipt (exit 0, no case facts) on a request with required
// cases keeps its real execution evidence, lands as untested — never passed —
// names every missing case with the bounded incomplete-evidence cause, and an
// exact replay of the same raw receipt stays a duplicate.
func TestPlatformVerifyLegacyReceiptWithRequiredCasesStaysUntested(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-legacy", verifyGoCases(verifyGoPkg, "TestOne", "TestTwo/Sub")...)
	ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, nil), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("legacy receipt must be accepted: %+v", ack)
	}
	st := ack.Status
	if st.State != p.PlatformVerifyUntested {
		t.Fatalf("exit-0 receipt without case facts must stay untested, got %s: %+v", st.State, st)
	}
	if st.Receipt == nil || st.Receipt.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("the receipt's own execution outcome must stay a visible fact: %+v", st.Receipt)
	}
	if len(st.Receipt.Commands) != 1 || st.Receipt.Commands[0].ExitCode == nil || *st.Receipt.Commands[0].ExitCode != 0 {
		t.Fatalf("known execution facts must survive normalization: %+v", st.Receipt.Commands)
	}
	got := st.Receipt.Commands[0].GoCases
	if len(got) != 2 {
		t.Fatalf("every required case must carry an explicit fact: %+v", got)
	}
	want := map[p.PlatformVerifyGoCase]string{
		{Package: verifyGoPkg, Test: "TestOne"}:     p.PlatformVerifyCaseNoFactCause,
		{Package: verifyGoPkg, Test: "TestTwo/Sub"}: p.PlatformVerifyCaseNoFactCause,
	}
	for _, fact := range got {
		if fact.Outcome != p.PlatformVerifyUntested || fact.Cause != want[p.PlatformVerifyGoCase{Package: fact.Package, Test: fact.Test}] {
			t.Fatalf("missing case %s %s must be untested with the incomplete cause: %+v", fact.Package, fact.Test, fact)
		}
	}

	// The exact accepted receipt replays as a duplicate against the
	// normalized stored record.
	replay := verifyGoPost(t, s, *st.Receipt, "pv-replayed-lease")
	if replay.Outcome != p.PlatformVerifyReceiptDuplicate || replay.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("exact replay must be a duplicate keeping untested: %+v", replay)
	}

	// The query view answers the same conclusion.
	if q := verifyGoQuery(t, s, binding, req.RequestID); q.State != p.PlatformVerifyUntested || q.Receipt == nil || len(q.Receipt.Commands[0].GoCases) != 2 {
		t.Fatalf("query must carry the untested conclusion and case facts: %+v", q)
	}
}

// A partial fact list keeps the reported passed fact verbatim and fills only
// the absent ones; the whole stays untested.
func TestPlatformVerifyPartialCaseFactsKeepKnownResults(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-partial", verifyGoCases(verifyGoPkg, "TestA", "TestB")...)
	passed := verifyGoCase(verifyGoPkg, "TestA", p.PlatformVerifyPassed, "")
	ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, []p.PlatformVerifyGoCaseResult{passed}), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("partial evidence must be accepted as untested: %+v", ack)
	}
	got := ack.Status.Receipt.Commands[0].GoCases
	if len(got) != 2 || got[0] != passed {
		t.Fatalf("the reported fact must be kept verbatim: %+v", got)
	}
	if got[1].Test != "TestB" || got[1].Outcome != p.PlatformVerifyUntested || got[1].Cause == "" {
		t.Fatalf("the absent fact must be explicit: %+v", got[1])
	}
}

// A genuinely failed required case dominates the zero-exit command: the
// record lands failed, and neither the command's exit 0 nor sibling passed
// facts can mask it.
func TestPlatformVerifyFailedCaseDominatesZeroExit(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-failed", verifyGoCases(verifyGoPkg, "TestGood", "TestBad")...)
	facts := []p.PlatformVerifyGoCaseResult{
		verifyGoCase(verifyGoPkg, "TestGood", p.PlatformVerifyPassed, ""),
		verifyGoCase(verifyGoPkg, "TestBad", p.PlatformVerifyFailed, "TestBad: expected 1, got 2"),
	}
	ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, facts), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyFailed {
		t.Fatalf("a failed case must dominate a zero-exit command: %+v", ack)
	}
	if q := verifyGoQuery(t, s, binding, req.RequestID); q.State != p.PlatformVerifyFailed || q.Receipt.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("failed conclusion must persist while the execution outcome stays visible: %+v", q)
	}
}

// Every required case with a real passed fact and a zero-exit command passes.
func TestPlatformVerifyAllCasesPass(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-pass", verifyGoCases(verifyGoPkg, "TestOne", "TestTwo")...)
	facts := []p.PlatformVerifyGoCaseResult{
		verifyGoCase(verifyGoPkg, "TestOne", p.PlatformVerifyPassed, ""),
		verifyGoCase(verifyGoPkg, "TestTwo", p.PlatformVerifyPassed, ""),
	}
	ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, facts), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyPassed || len(ack.Status.Untested) != 0 {
		t.Fatalf("complete passed evidence must pass: %+v", ack)
	}
	replay := verifyGoPost(t, s, *ack.Status.Receipt, "pv-replayed-lease")
	if replay.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("exact replay of the accepted receipt must stay a duplicate: %+v", replay)
	}
}

// A terminal replay is compared only after its identity is revalidated:
// normalization drops facts this request does not require, so a replay of
// the accepted receipt with one appended unknown case must conflict — never
// be acknowledged as a duplicate of the stored record — while the exact raw
// replay and the older Runner's missing-fact shape still stay duplicates.
func TestPlatformVerifyTerminalReplayExtraCaseConflicts(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-replay-extra", verifyGoCases(verifyGoPkg, "TestKept")...)
	facts := []p.PlatformVerifyGoCaseResult{verifyGoCase(verifyGoPkg, "TestKept", p.PlatformVerifyPassed, "")}
	ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, facts), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyPassed {
		t.Fatalf("the accepted receipt must pass: %+v", ack)
	}
	accepted := *ack.Status.Receipt

	// The exact raw receipt replays as a duplicate.
	if replay := verifyGoPost(t, s, accepted, "pv-replayed-lease"); replay.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("exact replay must stay a duplicate: %+v", replay)
	}
	// The same receipt with one appended fact for a case this request never
	// required must conflict: normalization may never silently reduce it to
	// the stored record.
	forged := accepted
	forged.Commands = append([]p.PlatformVerifyCommandResult(nil), accepted.Commands...)
	forged.Commands[0].GoCases = append(append([]p.PlatformVerifyGoCaseResult(nil), facts...),
		verifyGoCase("example.org/other", "TestUnwanted", p.PlatformVerifyPassed, ""))
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, forged, p.PlatformVerifyLeaseHeader, "pv-replayed-lease")
	var conflict p.PlatformVerifyReceiptAck
	if w.Code != http.StatusOK || dec(&conflict) != nil || conflict.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("a terminal replay with an extra case must conflict: %d %+v %s", w.Code, conflict, w.Body.String())
	}
	if conflict.Status.State != p.PlatformVerifyPassed || conflict.Status.Receipt == nil ||
		len(conflict.Status.Receipt.Commands[0].GoCases) != 1 {
		t.Fatalf("the conflict must keep the accepted record untouched: %+v", conflict.Status)
	}
}

// A fact naming a case the request never required is a conflict — never
// silently dropped evidence — and the record keeps waiting.
func TestPlatformVerifyUnknownCaseFactConflicts(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-extra", verifyGoCases(verifyGoPkg, "TestWanted")...)
	receipt := verifyGoReceipt(req, c.Attempt, []p.PlatformVerifyGoCaseResult{
		verifyGoCase("example.org/other", "TestUnwanted", p.PlatformVerifyPassed, ""),
	})
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if w.Code != http.StatusOK || dec(&ack) != nil || ack.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("a fact outside the required cases must conflict: %d %+v %s", w.Code, ack, w.Body.String())
	}
	// The record keeps its claimed attempt: a valid receipt for the same
	// lease still answers.
	ack = verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, nil), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("the live attempt must survive the conflicting receipt: %+v", ack)
	}
}

// A malformed case fact is rejected before normalization: an invalid package
// path can never be dropped into acceptance, and the lease can retry.
func TestPlatformVerifyMalformedCaseFactRejected(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-bad", verifyGoCases(verifyGoPkg, "TestWanted")...)
	receipt := verifyGoReceipt(req, c.Attempt, []p.PlatformVerifyGoCaseResult{
		verifyGoCase("/bad pkg//", "TestWanted", p.PlatformVerifyPassed, ""),
	})
	w, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	if w.Code == http.StatusOK {
		t.Fatalf("a malformed case fact must be rejected: %s", w.Body.String())
	}
	ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, nil), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("the lease must survive a rejected malformed receipt: %+v", ack)
	}
}

// Requests without required cases keep their historical acceptance: a legacy
// case-less receipt passes exactly as before, and its record is untouched by
// normalization.
func TestPlatformVerifyCaseLessReceiptHistoryUnchanged(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	req.RequestID = "pv-go-history"
	key := s.owner(binding.Project, binding.Issue)
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("request answered %d", w.Code)
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	ack := verifyGoPost(t, s, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyPassed {
		t.Fatalf("historical case-less acceptance must be unchanged: %+v", ack)
	}
}

// The terminal state survives a restart: a record concluded untested from
// missing case facts reloads as untested — never as the receipt's exit-0
// pass — with every case fact intact, and the replay stays a duplicate.
// The record carries a realistic case count (two commands x the full
// per-command case bound).
func TestPlatformVerifyEffectiveStateRestarts(t *testing.T) {
	t.Parallel()
	s, f, pr, _, binding := verifyFixture(t)

	target := p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}
	all := verifyGoCases(verifyGoPkg, "TestC00")
	for i := 1; i < p.PlatformVerifyMaxGoCases; i++ {
		all = append(all, p.PlatformVerifyGoCase{Package: verifyGoPkg, Test: "TestCase" + strconv.Itoa(i)})
	}
	req := p.PlatformVerifyRequest{
		RequestID: "pv-go-restart",
		Binding:   binding,
		Target:    target,
		Scope:     "restart bound with a realistic case count",
		Commands: []p.PlatformVerifyCommand{
			{Name: "go-test", Argv: []string{"go", "test", "./..."}, Required: all},
			{Name: "go-vet", Argv: []string{"go", "vet", "./..."}, Required: all[:p.PlatformVerifyMaxGoCases/2]},
		},
		WaitSeconds: 60,
	}
	key := s.owner(binding.Project, binding.Issue)
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("request answered %d: %s", w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	now := time.Now()
	zero := 0
	receipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID, Binding: req.Binding, Attempt: c.Attempt,
		Actual: p.PlatformTarget{HostOS: target.HostOS, HostArch: target.HostArch},
		Entry:  p.PlatformVerifyEntry, Scope: req.Scope,
		Outcome:   p.PlatformVerifyPassed,
		StartedAt: now.Add(-time.Minute), EndedAt: now,
		Cause: "not every required case reported a passed fact",
	}
	for i, cmd := range req.Commands {
		var facts []p.PlatformVerifyGoCaseResult
		for j, want := range cmd.Required {
			// The first command reports all but the last case; the second
			// reports none. Both keep zero-exit execution facts.
			if i == 0 && j < len(cmd.Required)-1 {
				facts = append(facts, verifyGoCase(want.Package, want.Test, p.PlatformVerifyPassed, ""))
			}
		}
		receipt.Commands = append(receipt.Commands, p.PlatformVerifyCommandResult{
			Name: cmd.Name, Argv: cmd.Argv, Outcome: p.PlatformVerifyPassed,
			StartedAt: now.Add(-time.Minute), EndedAt: now, ExitCode: &zero, GoCases: facts,
		})
	}
	ack := verifyGoPost(t, s, receipt, c.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("missing required facts must keep the whole untested: %+v", ack)
	}

	restored, err := New(s.root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		restored.indexMu.Lock()
		defer restored.indexMu.Unlock()
		restored.dropLogIndexLocked()
	})

	h := restored.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	data, _ := json.Marshal(p.PlatformVerifyQuery{RequestID: req.RequestID})
	r := httptest.NewRequest("POST", "/api/v1/exec/"+p.PlatformVerifyQueryPath, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+verifySecret)
	r.Header.Set("X-ClickVibe-Claim", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("restored query answered %d: %s", w.Code, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	if err := json.NewDecoder(w.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	if st.State != p.PlatformVerifyUntested || st.Receipt == nil || st.Receipt.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("restart must reload the effective untested state, not the exit-0 pass: %+v", st)
	}
	got := st.Receipt.Commands[0].GoCases
	if len(got) != p.PlatformVerifyMaxGoCases {
		t.Fatalf("every required case fact must survive the restart: %d facts", len(got))
	}
	if got[len(got)-1].Outcome != p.PlatformVerifyUntested || got[len(got)-1].Cause != p.PlatformVerifyCaseNoFactCause {
		t.Fatalf("the unreported case must stay explicit after restart: %+v", got[len(got)-1])
	}
	if len(st.Receipt.Commands[1].GoCases) != p.PlatformVerifyMaxGoCases/2 {
		t.Fatalf("the second command's filled facts must survive: %+v", st.Receipt.Commands[1].GoCases)
	}
	// The exact raw receipt replays as a duplicate against the reloaded
	// normalized record.
	w2, dec := verifyPost(t, restored, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, "pv-restarted-lease")
	var replay p.PlatformVerifyReceiptAck
	if w2.Code != http.StatusOK || dec(&replay) != nil || replay.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("raw replay after restart must be a duplicate: %d %+v %s", w2.Code, replay, w2.Body.String())
	}
}

// A fresh supplemental request under the same binding keeps the original
// record's accepted evidence untouched: the legacy untested conclusion stays
// readable while the supplemental attempt runs independently.
func TestPlatformVerifySupplementalRequestKeepsOriginalEvidence(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)

	req, c := verifyGoClaim(t, s, binding, "pv-go-original", verifyGoCases(verifyGoPkg, "TestOne")...)
	if ack := verifyGoPost(t, s, verifyGoReceipt(req, c.Attempt, nil), c.Lease); ack.Status.State != p.PlatformVerifyUntested {
		t.Fatalf("original record must be untested: %+v", ack)
	}

	// A supplemental request with the same commands but no required cases is
	// accepted on its own id and passes on its own attempt without touching
	// the original record.
	sup := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	sup.RequestID = "pv-go-supplemental"
	key := s.owner(binding.Project, binding.Issue)
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, sup, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("supplemental request answered %d", w.Code)
	}
	_, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c2.Lease == "" {
		t.Fatal("no claim for the supplemental request")
	}
	ack := verifyGoPost(t, s, verifyReceiptResult(sup, c2.Attempt, p.PlatformVerifyPassed), c2.Lease)
	if ack.Outcome != p.PlatformVerifyReceiptAccepted || ack.Status.State != p.PlatformVerifyPassed {
		t.Fatalf("supplemental attempt must pass independently: %+v", ack)
	}

	if q := verifyGoQuery(t, s, binding, req.RequestID); q.State != p.PlatformVerifyUntested || q.Receipt == nil || len(q.Receipt.Commands[0].GoCases) != 1 {
		t.Fatalf("the original evidence must stay untouched: %+v", q)
	}
}
