package server

// Failure-path tests for the cross-platform verification protocol (#828):
// an accepted execution failure, a matching Runner that goes silent and
// never delivers a receipt, an all-untested receipt, unauthorized or
// foreign receipts, baseline and requirement changes invalidating earlier
// results, and conclusion idempotency across a restart. Every scenario also
// asserts the invariant that verification never moves the issue's claim.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The commands ran and failed: the failure cause survives to the original
// Team, a late passing receipt cannot flip the conclusion, and the issue's
// claim never moves.
func TestPlatformVerifyExecutionFailure(t *testing.T) {
	t.Parallel()
	s, _, _, j, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	failed := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyFailed)
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, failed, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("failed receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyFailed || !st.Applicable {
		t.Fatalf("failed status: %+v %v", st, err)
	}
	if st.Receipt == nil || st.Receipt.Cause != failed.Cause || len(st.Receipt.Commands) != 1 ||
		st.Receipt.Commands[0].Outcome != p.PlatformVerifyFailed || st.Receipt.Commands[0].Cause != "exit 1" {
		t.Fatalf("the failure cause must survive intact: %+v", st.Receipt)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	// A late passing receipt for the same attempt is a conflict that leaves
	// the failure untouched.
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("late pass over a failure: %+v %v", ack, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyFailed || st.Receipt.Cause != failed.Cause {
		t.Fatalf("the failure must survive the late pass: %+v %v", st, err)
	}
	after, err := s.current(key, false)
	if err != nil || p.RunSession(after.Claim) != binding.OriginSession || after.Issue.ID != j.Issue.ID {
		t.Fatalf("verification must never move the claim: %+v %v", after, err)
	}
}

// A matching Runner claims, goes silent and never delivers a receipt: the
// bounded wait ends in an untested conclusion that reports a missing result
// — not a missing Runner — and its dead lease can never conclude anything.
func TestPlatformVerifySilentRunnerNoResult(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	// The Runner goes silent: shorten its lease and the wait inside the
	// original claim's own TTL (a larger clock jump would revoke the
	// original Team instead).
	end := time.Now().Add(5 * time.Second)
	func() {
		s.verify.mu.Lock()
		defer s.verify.mu.Unlock()
		rec := s.verifyLookup(binding.Project, req.RequestID)
		rec.LeaseUntil, rec.Deadline = end, end
	}()
	s.now = func() time.Time { return end.Add(time.Second) }
	var st p.PlatformVerifyStatus
	w, dec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested {
		t.Fatalf("untested conclusion: %d %+v %v", w.Code, st, err)
	}
	if st.Reason != p.PlatformVerifyReasonNoResult {
		t.Fatalf("a matched Runner without a receipt is a missing result, not a missing Runner: %+v", st)
	}
	if st.Receipt != nil || len(st.Untested) != 1 || st.Untested[0] != "smoke" {
		t.Fatalf("untested view must name every command without a receipt: %+v", st)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	// The dead attempt's late receipt stays stale and changes nothing.
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptStale {
		t.Fatalf("late receipt after a missing result: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoResult {
		t.Fatalf("the missing-result conclusion must survive: %+v %v", st, err)
	}
	if after, err := s.current(key, false); err != nil || p.RunSession(after.Claim) != binding.OriginSession {
		t.Fatalf("verification must never move the claim: %+v %v", after, err)
	}
}

// A receipt may itself conclude untested: every command stayed unexecuted
// with a cause, which is accepted as explicit evidence of a non-pass, and a
// different later receipt cannot replace it.
func TestPlatformVerifyUntestedReceipt(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	receipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   c.Attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		Commands: []p.PlatformVerifyCommandResult{{
			Name:    req.Commands[0].Name,
			Argv:    req.Commands[0].Argv,
			Outcome: p.PlatformVerifyUntested,
			Cause:   "sandbox could not start the command",
		}},
		Cause: "no command could start",
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("untested receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || !st.Applicable {
		t.Fatalf("untested status: %+v %v", st, err)
	}
	if st.Receipt == nil || st.Receipt.Cause != "no command could start" || len(st.Untested) != 1 || st.Untested[0] != "smoke" {
		t.Fatalf("untested evidence: %+v", st)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	// A different receipt for the concluded request conflicts; the recorded
	// untested evidence stays.
	different := receipt
	different.Cause = "a later story"
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, different, p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("different receipt over an untested conclusion: %+v %v", ack, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.Receipt.Cause != "no command could start" {
		t.Fatalf("untested evidence must survive: %+v %v", st, err)
	}
}

// An explicit untested receipt (a missing prerequisite or failed dependency
// preparation) is not a pass or a failed test: replaying the exact same
// request on the same candidate/platform/commands opens a fresh bounded
// attempt so another suitable machine or a fixed environment can complete
// it, while the old attempt's lease and receipt stay gone. A real passed or
// failed receipt remains final against replay.
func TestPlatformVerifyUntestedReceiptAllowsFreshAttempt(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c1 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c1.Lease == "" || c1.Attempt != 1 {
		t.Fatalf("first claim: %+v", c1)
	}
	untested := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   c1.Attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		Commands: []p.PlatformVerifyCommandResult{{
			Name:    req.Commands[0].Name,
			Argv:    req.Commands[0].Argv,
			Outcome: p.PlatformVerifyUntested,
			Cause:   "pre-start missing prerequisite: node 22.14.0 (provision stage, command \"node\"): source unavailable",
		}},
		Cause: "pre-start missing prerequisite: node 22.14.0 (provision stage, command \"node\"): source unavailable",
		Gaps:  []string{"missing prerequisite before start: smoke: node 22.14.0"},
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, untested, p.PlatformVerifyLeaseHeader, c1.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("untested receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Receipt == nil {
		t.Fatalf("untested status: %+v %v", st, err)
	}
	// The identical request replay opens a fresh bounded attempt bound to
	// the same candidate, platform, scope and commands.
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var fresh p.PlatformVerifyStatus
	if err := dec(&fresh); err != nil || fresh.State != p.PlatformVerifyPending || fresh.Receipt != nil ||
		fresh.Attempt != 0 || fresh.Reason != "" || len(fresh.Untested) != 0 || !fresh.Deadline.After(time.Now()) {
		t.Fatalf("replay after an untested receipt must reopen a fresh attempt: %d %+v %v %s", w.Code, fresh, err, w.Body.String())
	}
	// The previous attempt's lease can no longer answer the fresh record.
	late := verifyReceiptResult(req, c1.Attempt, p.PlatformVerifyPassed)
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, late, p.PlatformVerifyLeaseHeader, c1.Lease)
	if err := dec(&ack); err != nil || ack.Outcome == p.PlatformVerifyReceiptAccepted {
		t.Fatalf("old attempt receipt must stay rejected: %+v %v", ack, err)
	}
	// Another suitable machine claims the fresh attempt and completes it.
	_, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210")
	if c2.Lease == "" || c2.Attempt != 1 {
		t.Fatalf("fresh attempt claim: %+v", c2)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c2.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c2.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("fresh attempt receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var final p.PlatformVerifyStatus
	if err := dec(&final); err != nil || final.State != p.PlatformVerifyPassed || final.Receipt == nil {
		t.Fatalf("passed receipt stays final under replay: %d %+v %v %s", w.Code, final, err, w.Body.String())
	}
}

// A partial untested receipt (some requested commands passed, another never
// launched) is not reopened by exact replay: the passed evidence stays
// intact, and completing the missing item uses the existing supplementary
// request mechanism with only that argv, bound to the same candidate,
// platform and commands.
func TestPlatformVerifyPartialUntestedReceiptIsNotReplayed(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "smoke", Argv: []string{"go", "test", "./..."}},
		{Name: "extra", Argv: []string{"node", "probe.js"}},
	}
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	now := time.Now()
	zero := 0
	partial := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   c.Attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		StartedAt: now.Add(-time.Second),
		EndedAt:   now,
		Commands: []p.PlatformVerifyCommandResult{
			{Name: "smoke", Argv: req.Commands[0].Argv, Outcome: p.PlatformVerifyPassed, StartedAt: now.Add(-time.Second), EndedAt: now, ExitCode: &zero},
			{Name: "extra", Argv: req.Commands[1].Argv, Outcome: p.PlatformVerifyUntested, Cause: "pre-start missing prerequisite: node 22.14.0 (provision stage, command \"node\"): unavailable"},
		},
		Cause: "not every requested command completed on this platform",
		Gaps:  []string{"missing prerequisite before start: extra: node 22.14.0"},
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, partial, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("partial untested receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	// Replaying the identical request keeps the recorded partial result and
	// its passed command evidence; it does not reopen or erase it.
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Receipt == nil ||
		st.Receipt.Commands[0].Outcome != p.PlatformVerifyPassed || st.Receipt.Commands[1].Outcome != p.PlatformVerifyUntested {
		t.Fatalf("partial receipt must stay final under replay: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	if w, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210"); w.Code != http.StatusNoContent || c2.Lease != "" {
		t.Fatalf("partial receipt must not reopen the same request for claim: %d %+v", w.Code, c2)
	}
	// The existing supplementary mechanism: a new request carrying only the
	// missing argv keeps the same candidate/baseline/requirement/target.
	extraReq := req
	extraReq.RequestID = "pv-extra"
	extraReq.Commands = []p.PlatformVerifyCommand{req.Commands[1]}
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, extraReq, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("supplementary missing-argv request: %d %s", w.Code, w.Body.String())
	}
	_, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210")
	if c2.Lease == "" || c2.Request.RequestID != extraReq.RequestID || c2.Request.Binding != req.Binding {
		t.Fatalf("supplementary claim binding: %+v", c2)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(extraReq, c2.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c2.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("supplementary receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	// The original partial result remains intact beside the supplementary one.
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Receipt == nil {
		t.Fatalf("original partial evidence changed: %+v %v", st, err)
	}
}

// An all-untested receipt whose preparation step actually ran (dependency
// restore failed) is not auto-reopened by exact replay: the preparation may
// have had effects, so the Lead decides through an explicit new request
// instead of blindly re-running it.
func TestPlatformVerifyPreparationFailureReceiptIsNotReplayed(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	receipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   c.Attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		Commands: []p.PlatformVerifyCommandResult{{
			Name:    req.Commands[0].Name,
			Argv:    req.Commands[0].Argv,
			Outcome: p.PlatformVerifyUntested,
			Cause:   p.PlatformVerifyPreparationCause + "dependency restore npm ci --ignore-scripts (exit 1): source unavailable; original command did not run",
		}},
		Cause: "not every requested command completed on this platform",
		Gaps:  []string{"preparation failed before start: smoke: dependency restore npm ci --ignore-scripts failed"},
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("preparation failure receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Receipt == nil || st.Receipt.Cause != receipt.Cause {
		t.Fatalf("preparation failure receipt must stay final under replay: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	if w, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210"); w.Code != http.StatusNoContent || c2.Lease != "" {
		t.Fatalf("preparation failure must not auto-reopen for claim: %d %+v", w.Code, c2)
	}
}

// A receipt with a genuine executed failure stays final under an exact
// request replay: a real test failure is never reopened as untested or
// replaced by a later attempt.
func TestPlatformVerifyFailedReceiptStaysFinalOnReplay(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	failed := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyFailed)
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, failed, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("failed receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyFailed || st.Receipt == nil || st.Receipt.Cause != failed.Cause {
		t.Fatalf("failed receipt must stay final under replay: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	if w, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210"); w.Code != http.StatusNoContent || c2.Lease != "" {
		t.Fatalf("a failed request must not be claimable again: %d %+v", w.Code, c2)
	}
}

// Authorization and addressing: without the execution token nobody can
// poll; a receipt without its lease header, for a foreign project, or for
// another attempt is refused, and none of it disturbs the live request.
func TestPlatformVerifyForeignAndUnauthorized(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	// Without the execution token the poll never reaches the protocol.
	h := s.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	data, _ := json.Marshal(p.PlatformVerifyClaimPoll{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	r := httptest.NewRequest("POST", "/api/v1/exec/"+p.PlatformVerifyClaimPath, bytes.NewReader(data))
	r.Header.Set("X-ClickVibe-Runner-ID", "0123456789abcdef")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized poll: %d %s", w.Code, w.Body.String())
	}
	// A receipt without its verification lease is refused outright.
	if w, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), "", ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("receipt without a lease: %d %s", w.Code, w.Body.String())
	}
	// A receipt naming a foreign project finds no request to answer.
	foreign := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed)
	foreign.Binding.Project = "other"
	if w, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath, foreign, p.PlatformVerifyLeaseHeader, c.Lease); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign receipt: %d %s", w.Code, w.Body.String())
	}
	// A receipt answering another attempt under the live lease conflicts
	// without touching the live attempt.
	w2, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt+1, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict || ack.Status.State != p.PlatformVerifyClaimed {
		t.Fatalf("wrong-attempt receipt: %d %+v %v %s", w2.Code, ack, err, w2.Body.String())
	}
	// The request is untouched and still concludes normally.
	w3, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt after the refusals: %d %+v %v %s", w3.Code, ack, err, w3.Body.String())
	}
}

// A baseline or requirement change after an accepted result marks it
// explicitly non-applicable with its own reason, while the historical
// evidence stays readable.
func TestPlatformVerifyStaleBaselineAndRequirement(t *testing.T) {
	t.Parallel()
	s, _, pr, j, binding := verifyFixture(t)
	ctx := t.Context()
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	_, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt: %+v %v", ack, err)
	}
	var st p.PlatformVerifyStatus
	query := func() {
		t.Helper()
		_, dec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
		if err := dec(&st); err != nil {
			t.Fatal(err)
		}
	}
	// A new baseline invalidates the earlier result.
	base2 := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-m", "baseline2")
	writeProgress(t, ctx, pr, j.Issue.ID, seed.head, base2, j.Digest, seed.head)
	query()
	if st.Applicable || st.StaleReason != p.PlatformVerifyStaleBaseline || st.State != p.PlatformVerifyPassed || st.Receipt == nil {
		t.Fatalf("baseline change must mark the result non-applicable: %+v", st)
	}
	// A new requirement version does the same, with its own reason.
	writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, "requirement-v2", seed.head)
	query()
	if st.Applicable || st.StaleReason != p.PlatformVerifyStaleRequirement || st.State != p.PlatformVerifyPassed || st.Receipt == nil {
		t.Fatalf("requirement change must mark the result non-applicable: %+v", st)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
}

// A terminal conclusion survives a restart together with its idempotency:
// replaying the request does not open a new wait, and a receipt from the
// lease that died with the old process cannot change the conclusion.
func TestPlatformVerifyRestartConclusion(t *testing.T) {
	t.Parallel()
	s, f, pr, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt: %+v %v", ack, err)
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
	// The replay is idempotent across the restart: no new wait opens.
	var st p.PlatformVerifyStatus
	w, dec = verifyPost(t, restored, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPassed || st.Attempt != c.Attempt || !st.Applicable {
		t.Fatalf("replay after restart: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	w, dec = verifyPost(t, restored, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPassed || st.Receipt == nil || st.Receipt.Attempt != c.Attempt {
		t.Fatalf("query after restart: %+v %v", st, err)
	}
	// The dead lease's late receipt conflicts and the conclusion stands.
	w, dec = verifyPost(t, restored, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyFailed), p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("late receipt after restart: %+v %v", ack, err)
	}
	w, dec = verifyPost(t, restored, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPassed {
		t.Fatalf("conclusion after restart: %+v %v", st, err)
	}
}

// A receipt whose persistence fails must not leave the conclusion in
// memory only: the Server answers the failure, the record stays claimed,
// and an exact retry of the same receipt with the same lease is accepted
// and reaches the disk (issue finding F2).
func TestPlatformVerifyReceiptSaveFailureKeepsDiskTruth(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	path := s.verifyPath(binding.Project, req.RequestID)
	durable, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Force the committing rename to fail: a directory sits where the
	// record file must land.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	passed := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed)
	w, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath, passed, p.PlatformVerifyLeaseHeader, c.Lease)
	if w.Code == http.StatusOK {
		t.Fatalf("a failed persistence must not report success: %d %s", w.Code, w.Body.String())
	}
	// The in-memory record must not have advanced: the query still shows
	// the live claimed attempt, not an unbacked passed conclusion.
	var st p.PlatformVerifyStatus
	w, dec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyClaimed || st.Receipt != nil {
		t.Fatalf("state must stay claimed after a save failure: %d %+v %v", w.Code, st, err)
	}
	// Restore the durable record and retry the exact same receipt.
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, durable, 0o600); err != nil {
		t.Fatal(err)
	}
	var ack p.PlatformVerifyReceiptAck
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, passed, p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("exact retry after a save failure must be accepted, not duplicate: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	var onDisk struct {
		State   string                   `json:"state"`
		Lease   string                   `json:"lease"`
		Receipt *p.PlatformVerifyReceipt `json:"receipt"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.State != p.PlatformVerifyPassed || onDisk.Lease != "" || onDisk.Receipt == nil {
		t.Fatalf("the disk must carry the accepted conclusion: %+v", onDisk)
	}
	// An exact replay stays a duplicate and a restart restores the result.
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, passed, p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("replay: %+v %v", ack, err)
	}
	func() {
		s.verify.mu.Lock()
		defer s.verify.mu.Unlock()
		s.verify.records = nil
	}()
	if err := s.restoreVerifyRecords(); err != nil {
		t.Fatal(err)
	}
	s.verify.mu.Lock()
	rec := s.verifyLookup(binding.Project, req.RequestID)
	state := rec.State
	s.verify.mu.Unlock()
	if state != p.PlatformVerifyPassed {
		t.Fatalf("restart must restore the accepted result, got %q", state)
	}
}

// A normalization transition whose persistence fails must not advance the
// in-memory state past the disk: the same bounded-wait expiry re-derives
// the identical untested conclusion on retry and then reaches the disk.
func TestPlatformVerifyNormalizeSaveFailureRetries(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: "linux", HostArch: "arm64"})
	req.WaitSeconds = 2
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	path := s.verifyPath(binding.Project, req.RequestID)
	durable, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Now().Add(3 * time.Second) }
	w, _ := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if w.Code == http.StatusOK {
		t.Fatalf("a normalization that cannot persist must fail, not answer: %d %s", w.Code, w.Body.String())
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, durable, 0o600); err != nil {
		t.Fatal(err)
	}
	var st p.PlatformVerifyStatus
	w, dec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("retry after save failure: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	var onDisk struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.State != p.PlatformVerifyUntested || onDisk.Reason != p.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("the untested conclusion must reach the disk: %+v", onDisk)
	}
}

// A receipt where the host filesystem isolation refused before the requested
// command started (#1131: sandbox setup fails, or the sandbox wrapper itself
// refuses to apply the isolation) is an explicit all-untested record with no
// execution window — never a failed test. Replaying the exact same request
// on the same candidate/platform/commands opens a fresh bounded attempt so
// a host that can isolate again, or another suitable machine, completes it.
func TestPlatformVerifyIsolationRefusalReceiptAllowsFreshAttempt(t *testing.T) {
	t.Parallel()
	const sandboxSetupCause = "filesystem isolation unavailable: sandbox executable: lstat /usr: operation not permitted"
	const wrapperRefusalCause = "sandboxed launch: the sandbox wrapper refused to apply the filesystem isolation; the command never started: sandbox-exec: sandbox_apply: Operation not permitted"
	for _, tc := range []struct {
		name  string
		cause string
		gap   string
	}{
		{"sandbox setup refusal", sandboxSetupCause, "filesystem isolation unavailable before start: smoke: " + sandboxSetupCause},
		{"wrapper apply refusal", wrapperRefusalCause, "sandboxed launch refused before start: smoke: " + wrapperRefusalCause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _, binding := verifyFixture(t)
			key := s.owner(binding.Project, binding.Issue)
			req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
			if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
				t.Fatal(w.Code, w.Body.String())
			}
			_, c1 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
			if c1.Lease == "" || c1.Attempt != 1 {
				t.Fatalf("first claim: %+v", c1)
			}
			receipt := p.PlatformVerifyReceipt{
				RequestID: req.RequestID,
				Binding:   req.Binding,
				Attempt:   c1.Attempt,
				Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
				Entry:     p.PlatformVerifyEntry,
				Scope:     req.Scope,
				Outcome:   p.PlatformVerifyUntested,
				Commands: []p.PlatformVerifyCommandResult{{
					Name:    req.Commands[0].Name,
					Argv:    req.Commands[0].Argv,
					Outcome: p.PlatformVerifyUntested,
					Cause:   tc.cause,
				}},
				Cause: "smoke: " + tc.cause,
				Gaps:  []string{tc.gap},
			}
			w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c1.Lease)
			var ack p.PlatformVerifyReceiptAck
			if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
				t.Fatalf("%s receipt: %d %+v %v %s", tc.name, w.Code, ack, err, w.Body.String())
			}
			w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
			var st p.PlatformVerifyStatus
			if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Receipt == nil {
				t.Fatalf("%s status: %+v %v", tc.name, st, err)
			}
			if len(st.Untested) != 1 || st.Untested[0] != req.Commands[0].Name {
				t.Fatalf("%s must list the untested command: %+v", tc.name, st)
			}
			// The identical request replay opens a fresh bounded attempt:
			// the same-condition spin is bounded by the replay contract, and
			// a host that isolates again can complete the verification.
			w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
			var fresh p.PlatformVerifyStatus
			if err := dec(&fresh); err != nil || fresh.State != p.PlatformVerifyPending || fresh.Receipt != nil ||
				fresh.Attempt != 0 || !fresh.Deadline.After(time.Now()) {
				t.Fatalf("%s replay must reopen a fresh attempt: %d %+v %v %s", tc.name, w.Code, fresh, err, w.Body.String())
			}
			_, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210")
			if c2.Lease == "" || c2.Attempt != 1 {
				t.Fatalf("%s fresh attempt claim: %+v", tc.name, c2)
			}
			w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c2.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c2.Lease)
			if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
				t.Fatalf("%s fresh attempt receipt: %d %+v %v %s", tc.name, w.Code, ack, err, w.Body.String())
			}
		})
	}
}

// A receipt that mixes one isolation-refused command with a genuinely
// executed failure is a failed conclusion: the executed failure stays final
// under replay, and the refused sibling stays visible as untested.
func TestPlatformVerifyMixedIsolationRefusalReceiptIsNotReplayed(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	req.Commands = []p.PlatformVerifyCommand{
		req.Commands[0],
		{Name: "realfail", Argv: []string{"sh", "-c", "exit 3"}},
	}
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c1 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c1.Lease == "" {
		t.Fatal("no claim")
	}
	receipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   c1.Attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyFailed,
		StartedAt: time.Now().Add(-time.Second),
		EndedAt:   time.Now(),
		Commands: []p.PlatformVerifyCommandResult{
			{
				Name:    req.Commands[0].Name,
				Argv:    req.Commands[0].Argv,
				Outcome: p.PlatformVerifyUntested,
				Cause:   "filesystem isolation unavailable: sandbox executable: lstat /usr: operation not permitted",
			},
			{
				Name:      req.Commands[1].Name,
				Argv:      req.Commands[1].Argv,
				Outcome:   p.PlatformVerifyFailed,
				StartedAt: time.Now().Add(-time.Second),
				EndedAt:   time.Now(),
				ExitCode:  &three,
				Cause:     "exited abnormally: exit status 3",
			},
		},
		Cause: req.Commands[1].Name + ": exited abnormally: exit status 3",
		Gaps:  []string{"filesystem isolation unavailable before start: " + req.Commands[0].Name + ": sandbox executable"},
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c1.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("mixed receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	// The executed failure is final evidence: replaying the identical
	// request must not reopen or erase it.
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyFailed || st.Receipt == nil ||
		len(st.Receipt.Commands) != 2 || st.Receipt.Commands[0].Outcome != p.PlatformVerifyUntested {
		t.Fatalf("mixed receipt must stay final under replay: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
}

var three = 3
