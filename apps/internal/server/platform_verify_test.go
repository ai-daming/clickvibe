package server

// End-to-end server tests for the cross-platform verification protocol
// (#828): request idempotency and binding validity, target matching and
// lease bounds, the read-only exact-head Git fetch, receipt application
// with stale/conflict/duplicate handling, deadline exhaustion, restart
// recovery, and candidate-change staleness. The HTTP tests exercise the
// real /api/v1/exec/ routes; a Runner identity is any valid runner id
// header, matching the ordinary claim channel's authorization.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const verifySecret = "pv-secret"

// Online independent Runner identities the fixture keeps in the heartbeat
// registry, so the existing pending→claim→receipt scenarios keep a live
// independent target match (#1163): a busy online Runner still keeps the
// bounded wait.
const (
	verifyOnlineHostID  = "2468ace02468ace0"
	verifyOnlineLinuxID = "13579b113579b113"
)

// verifyFixture prepares one server with a live original Team claim holding
// an uploaded progress candidate, plus the exact binding for it.
func verifyFixture(t *testing.T) (*Server, *fixture, p.Project, p.Job, p.PlatformVerifyBinding) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, j.Digest, seed.head)
	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil {
		t.Fatalf("read progress: %v", err)
	}
	binding, err := p.PlatformVerifyBindingFor(j, *jp)
	if err != nil {
		t.Fatalf("binding: %v", err)
	}
	// Online Runner facts (heartbeats only — claims never refresh them): one
	// on the host's own platform and one on each linux arch, so a request
	// for those targets keeps its bounded wait while an origin-only platform
	// fast-fails.
	beatRunner(t, s, verifyOnlineHostID, runtime.GOOS+"/"+runtime.GOARCH, time.Now())
	beatRunner(t, s, verifyOnlineLinuxID, "linux/arm64", time.Now())
	beatRunner(t, s, "1468ad41468ad414", "linux/amd64", time.Now())
	return s, f, pr, j, binding
}

func verifyRequest(binding p.PlatformVerifyBinding, target p.PlatformTarget) p.PlatformVerifyRequest {
	return p.PlatformVerifyRequest{
		RequestID: "pv-1",
		Binding:   binding,
		Target:    target,
		Scope:     "missing platform acceptance",
		Commands:  []p.PlatformVerifyCommand{{Name: "smoke", Argv: []string{"go", "test", "./..."}}},
	}
}

func verifyPost(t *testing.T, s *Server, op string, body any, header, value string) (*httptest.ResponseRecorder, func(any) error) {
	t.Helper()
	h := s.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/v1/exec/"+op, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+verifySecret)
	if header != "" {
		r.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w, func(dst any) error { return json.NewDecoder(w.Body).Decode(dst) }
}

func verifyClaimPoll(s *Server, os, arch, runner string) (*httptest.ResponseRecorder, p.PlatformVerifyClaim) {
	body := p.PlatformVerifyClaimPoll{HostOS: os, HostArch: arch}
	w, dec := func() (*httptest.ResponseRecorder, func(any) error) {
		h := s.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
		data, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/api/v1/exec/"+p.PlatformVerifyClaimPath, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+verifySecret)
		r.Header.Set("X-ClickVibe-Runner-ID", runner)
		r.Header.Set("X-ClickVibe-Runner-Name", "verify-runner")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w, func(dst any) error { return json.NewDecoder(w.Body).Decode(dst) }
	}()
	var c p.PlatformVerifyClaim
	if w.Code == http.StatusOK {
		if err := dec(&c); err != nil {
			return w, p.PlatformVerifyClaim{}
		}
	}
	return w, c
}

func verifyReceiptResult(req p.PlatformVerifyRequest, attempt int, outcome string) p.PlatformVerifyReceipt {
	now := time.Now()
	rec := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   outcome,
		StartedAt: now.Add(-time.Minute),
		EndedAt:   now,
	}
	for _, c := range req.Commands {
		switch outcome {
		case p.PlatformVerifyPassed:
			zero := 0
			rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyPassed, StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, ExitCode: &zero})
		case p.PlatformVerifyFailed:
			rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyFailed, StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, Cause: "exit 1"})
		default:
			rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyUntested, Cause: "runner went offline"})
		}
	}
	if outcome != p.PlatformVerifyPassed {
		rec.Cause = "not every command passed"
	}
	return rec
}

// The full link: request, matching claim, exact-head Git fetch, accepted
// receipt, and the original Team's query carrying real evidence.
func TestPlatformVerifyEndToEnd(t *testing.T) {
	t.Parallel()
	s, _, pr, _, binding := verifyFixture(t)
	ctx := t.Context()
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})

	key := s.owner(binding.Project, binding.Issue)
	if key == "" {
		t.Fatal("no live claim")
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusOK {
		t.Fatalf("request: %d %s", w.Code, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPending || !st.Applicable {
		t.Fatalf("pending status: %+v %v", st, err)
	}

	// A poll on a platform that matches the target claims it; a wrong
	// platform or a missing runner identity never does.
	if w, c := verifyClaimPoll(s, "plan9", "arm", "0123456789abcdef"); w.Code != http.StatusNoContent || c.Lease != "" {
		t.Fatalf("mismatched platform claimed: %d %+v", w.Code, c)
	}
	if w, _ := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("claim without runner identity: %d", w.Code)
	}
	w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if w.Code != http.StatusOK || c.Lease == "" || c.Attempt != 1 {
		t.Fatalf("claim: %d %+v %s", w.Code, c, w.Body.String())
	}
	if !c.LeaseUntil.After(s.now()) || c.LeaseUntil.After(req.Deadline(s.now())) {
		t.Fatalf("lease must be bounded by the TTL and the request deadline: %v", c.LeaseUntil)
	}

	// The lease fetches only the pinned head through the Git channel.
	h := s.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	gitCall := func(path string, body []byte, lease string) *httptest.ResponseRecorder {
		var r *http.Request
		if body == nil {
			r = httptest.NewRequest("GET", path, nil)
		} else {
			r = httptest.NewRequest("POST", path, bytes.NewReader(body))
		}
		r.Header.Set("Authorization", "Bearer "+verifySecret)
		r.Header.Set(p.PlatformVerifyLeaseHeader, lease)
		if body != nil {
			r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	refs := "/api/v1/exec/" + p.ExecGitPath + "info/refs?service=git-upload-pack"
	if w := gitCall(refs, nil, c.Lease); w.Code != http.StatusOK {
		t.Fatalf("advertisement with lease: %d", w.Code)
	}
	if w := gitCall(refs, nil, "bogus"); w.Code != http.StatusForbidden {
		t.Fatalf("bogus lease must be forbidden: %d", w.Code)
	}
	upload := "/api/v1/exec/" + p.ExecGitPath + "git-upload-pack"
	pkt := func(line string) string { return fmt.Sprintf("%04x%s", len(line)+4, line) }
	wantBody := pkt("want "+c.Request.Binding.Head+" multi_ack_detailed") + "0000" + pkt("done")
	if w := gitCall(upload, []byte(wantBody), c.Lease); w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("fetch of the pinned head: %d", w.Code)
	}
	other := pkt("want "+c.Request.Binding.Base+" multi_ack_detailed") + "0000" + pkt("done")
	if w := gitCall(upload, []byte(other), c.Lease); w.Code != http.StatusForbidden {
		t.Fatalf("fetch of any other object, even the baseline, must be forbidden: %d", w.Code)
	}

	// The receipt is accepted and the original Team reads real evidence.
	receipt := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed)
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	if w.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
	}
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt ack: %+v %v %s", ack, err, w.Body.String())
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPassed || !st.Applicable || len(st.Untested) != 0 {
		t.Fatalf("passed status: %+v %v", st, err)
	}
	if st.Receipt == nil || st.Receipt.Actual.HostOS != runtime.GOOS || st.Receipt.Entry != p.PlatformVerifyEntry {
		t.Fatalf("receipt evidence missing: %+v", st.Receipt)
	}

	// An exact replay is a duplicate; a different receipt conflicts and
	// never replaces the accepted evidence.
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("duplicate ack: %+v %v", ack, err)
	}
	failed := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyFailed)
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, failed, p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("conflict ack: %+v %v", ack, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPassed || st.Receipt.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("conflict changed the status: %+v %v", st, err)
	}
	_ = pr
	_ = ctx
}

// Without a matching Runner the bounded wait ends in an explicit untested
// conclusion naming every command; nothing waits forever and nothing passes.
func TestPlatformVerifyNoMatchingRunner(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	req.WaitSeconds = 2 // a bounded wait well inside the original claim's own TTL
	w, dec := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPending {
		t.Fatalf("pending: %+v %v", st, err)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("request status: %d %s", w.Code, w.Body.String())
	}
	// Before the deadline the status stays pending; a busy online matching
	// Runner keeps the wait, and a claim poll on another target OS never
	// matches.
	if w, c := verifyClaimPoll(s, "plan9", "arm", "0123456789abcdef"); w.Code != http.StatusNoContent {
		t.Fatalf("a wrong-target poll must not claim: %d %+v", w.Code, c)
	}
	s.now = func() time.Time { return time.Now().Add(3 * time.Second) }
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	var qerr error
	if qerr = dec(&st); qerr != nil {
		t.Fatal(qerr)
	}
	if st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoMatchingRunner ||
		len(st.Untested) != 1 || st.Untested[0] != "smoke" {
		t.Fatalf("untested status: %+v %v", st, qerr)
	}
	if st.Validate() != nil {
		t.Fatalf("untested status invalid: %v", st.Validate())
	}
	// A replay of the identical request after the old wait expired starts
	// a fresh bounded attempt (#828 F3): the untested conclusion was a lack
	// of evidence, not evidence, so the same unchanged candidate and scope
	// may wait again while an independent matching Runner is still online
	// (#1163 keeps this reopen available).
	beatRunner(t, s, verifyOnlineHostID, runtime.GOOS+"/"+runtime.GOARCH, time.Now().Add(3*time.Second))
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPending || !st.Deadline.After(time.Now()) {
		t.Fatalf("replay after expiry must start a fresh attempt: %+v %v %s", st, err, w.Body.String())
	}
	// The fresh wait is bounded too: past its own deadline it is untested
	// again, never an open wait and never a pass.
	s.now = func() time.Time { return time.Now().Add(6 * time.Second) }
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("fresh attempt expires untested as well: %+v %v", st, err)
	}
}

// A no-result untested conclusion — a matching Runner claimed it but never
// delivered an accepted receipt before the deadline — is an unknown outcome:
// the claimed command may have started and had side effects, so an identical
// status requery and a replay of the exact same request never release it for
// another automatic attempt; the record, binding and reason stay untouched,
// and the dead attempt's late receipt stays stale. Recovery is an explicit
// new request id for the same candidate, which another Runner may claim,
// while a passed or failed accepted receipt stays final against any replay
// (#828 F3).
func TestPlatformVerifyFreshAttemptAfterExpiredWait(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	req.WaitSeconds = 60
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	_, c1 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c1.Lease == "" || c1.Attempt != 1 {
		t.Fatalf("first claim: %+v", c1)
	}
	// The claiming Runner goes silent and the whole wait expires.
	jump := time.Now().Add(5 * time.Second)
	s.now = func() time.Time { return jump.Add(60 * time.Second) }
	// An identical status requery of the unknown claimed run must not
	// release it: the outcome is unknown, the record is untouched.
	var st p.PlatformVerifyStatus
	w, dec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoResult {
		t.Fatalf("expired wait must end no-result untested: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	// The first attempt's late receipt stays stale.
	late := verifyReceiptResult(req, c1.Attempt, p.PlatformVerifyPassed)
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, late, p.PlatformVerifyLeaseHeader, c1.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptStale {
		t.Fatalf("late receipt after expiry: %+v %v", ack, err)
	}
	// The clock jumped past the fixture runners' heartbeat window: refresh
	// the online independent match so the explicit new request keeps its
	// bounded wait instead of failing fast on a stale availability view.
	beatRunner(t, s, verifyOnlineHostID, runtime.GOOS+"/"+runtime.GOARCH, jump)
	// A replay of the exact same request must not reopen either: a claimed
	// run without a receipt is an unknown outcome, not a proven absence.
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var unknown p.PlatformVerifyStatus
	if err := dec(&unknown); err != nil || unknown.State != p.PlatformVerifyUntested || unknown.Reason != p.PlatformVerifyReasonNoResult || unknown.Attempt != 1 || unknown.Receipt != nil {
		t.Fatalf("unknown claimed run must stay closed under replay: %d %+v %v %s", w.Code, unknown, err, w.Body.String())
	}
	// The original binding survives the declined reopen untouched.
	if unknown.Request.Binding != req.Binding || unknown.Deadline != st.Deadline {
		t.Fatalf("declined reopen must preserve the record: %+v", unknown)
	}
	// Recovery is an explicit new request id for the same candidate: another
	// Runner may claim it and the fresh attempt renumbers from one.
	retry := req
	retry.RequestID = req.RequestID + "-retry"
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, retry, "X-ClickVibe-Claim", key)
	var fresh p.PlatformVerifyStatus
	if err := dec(&fresh); err != nil || fresh.State != p.PlatformVerifyPending || fresh.Reason != "" || len(fresh.Untested) != 0 || fresh.Attempt != 0 || !fresh.Deadline.After(time.Now()) {
		t.Fatalf("explicit new request must open a fresh attempt: %d %+v %v %s", w.Code, fresh, err, w.Body.String())
	}
	// A matching Runner can now deliver; the fresh attempt renumbers from one.
	_, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210")
	if c2.Lease == "" || c2.Attempt != 1 {
		t.Fatalf("fresh attempt claim: %+v", c2)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(retry, c2.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c2.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("fresh receipt: %+v %v %s", ack, err, w.Body.String())
	}
	// Both conclusions are final: the retry's accepted receipt stays put and
	// the unknown claimed run stays unknown; the first attempt's receipt
	// never becomes either.
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, retry, "X-ClickVibe-Claim", key)
	var final p.PlatformVerifyStatus
	if err := dec(&final); err != nil || final.State != p.PlatformVerifyPassed || final.Attempt != 1 || final.Receipt == nil {
		t.Fatalf("accepted receipt stays final under replay: %d %+v %v", w.Code, unknown, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoResult {
		t.Fatalf("the unknown conclusion must survive: %+v %v", st, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, late, p.PlatformVerifyLeaseHeader, c1.Lease)
	if err := dec(&ack); err != nil || ack.Outcome == p.PlatformVerifyReceiptAccepted {
		t.Fatalf("first attempt's receipt must never overwrite: %+v %v", ack, err)
	}
}

// Lease expiry returns the request to pending; a late receipt is stale and
// the next matching poll starts a fresh attempt. A receipt that does not
// answer the active attempt never becomes evidence.
func TestPlatformVerifyLeaseExpiry(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	// A wait longer than the lease TTL but short of the original claim's
	// own 90s TTL, so the expiry jump below cannot revoke the original Team.
	req.WaitSeconds = 60
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	// Simulate the Runner going silent: shorten its lease inside the
	// deadline directly (the negotiated TTL itself is longer than a safe
	// simulated clock jump, which would revoke the original claim).
	deadlineJump := time.Now().Add(5 * time.Second)
	func() {
		s.verify.mu.Lock()
		defer s.verify.mu.Unlock()
		s.verifyLookup(binding.Project, req.RequestID).LeaseUntil = deadlineJump
	}()
	s.now = func() time.Time { return deadlineJump.Add(time.Second) }
	receipt := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed)
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptStale {
		t.Fatalf("late receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPending {
		t.Fatalf("expired lease returns to pending: %+v %v", st, err)
	}
	// The lease no longer authorizes a fetch.
	h := s.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	r := httptest.NewRequest("GET", "/api/v1/exec/"+p.ExecGitPath+"info/refs?service=git-upload-pack", nil)
	r.Header.Set("Authorization", "Bearer "+verifySecret)
	r.Header.Set(p.PlatformVerifyLeaseHeader, c.Lease)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("expired lease fetch: %d", w2.Code)
	}
	// A fresh attempt can succeed.
	_, c2 := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "fedcba9876543210")
	if c2.Lease == "" || c2.Attempt != 2 {
		t.Fatalf("second attempt: %+v", c2)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c2.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c2.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("second receipt: %+v %v", ack, err)
	}
	// The first attempt's receipt, replayed late, stays stale forever.
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath, receipt, p.PlatformVerifyLeaseHeader, c.Lease)
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict && ack.Outcome != p.PlatformVerifyReceiptStale {
		t.Fatalf("first receipt after conclusion: %+v %v", ack, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPassed || st.Attempt != 2 {
		t.Fatalf("conclusion must survive late receipts: %+v %v", st, err)
	}
}

// Durable records survive a restart; the restored server continues the
// state machine and rejects receipts whose lease died with the old process.
func TestPlatformVerifyRestore(t *testing.T) {
	t.Parallel()
	s, f, pr, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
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
	// The live lease survives the restart through its own record.
	h := restored.Handler(verifySecret, "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	r := httptest.NewRequest("GET", "/api/v1/exec/"+p.ExecGitPath+"info/refs?service=git-upload-pack", nil)
	r.Header.Set("Authorization", "Bearer "+verifySecret)
	r.Header.Set(p.PlatformVerifyLeaseHeader, c.Lease)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r)
	if w2.Code != http.StatusOK {
		t.Fatalf("restored lease fetch: %d", w2.Code)
	}
	w, dec := verifyPost(t, restored, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt after restore: %+v %v %s", ack, err, w.Body.String())
	}
}

// A candidate, baseline or requirement change after the request makes the
// historical result explicitly non-applicable; a request whose binding no
// longer matches the installed progress is rejected outright.
func TestPlatformVerifyStaleBinding(t *testing.T) {
	t.Parallel()
	s, f, pr, j, binding := verifyFixture(t)
	ctx := t.Context()
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" {
		t.Fatal("no claim")
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt: %+v %v", ack, err)
	}
	// A new progress upload changes the candidate.
	head2 := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "next candidate")
	writeProgress(t, ctx, pr, j.Issue.ID, head2, seed.base, j.Digest, seed.head)
	var st p.PlatformVerifyStatus
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil {
		t.Fatal(err)
	}
	if st.Applicable || st.StaleReason != p.PlatformVerifyStaleCandidate {
		t.Fatalf("stale status: %+v", st)
	}
	if st.State != p.PlatformVerifyPassed || st.Receipt == nil {
		t.Fatalf("historical result must stay readable: %+v", st)
	}
	// A request whose binding no longer matches is refused outright.
	staleReq := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS})
	staleReq.RequestID = "pv-2"
	w, _ = verifyPost(t, s, p.PlatformVerifyRequestPath, staleReq, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stale request must be refused: %d %s", w.Code, w.Body.String())
	}
	// An unknown issue or another claim's session is refused too.
	foreign := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS})
	foreign.RequestID = "pv-3"
	foreign.Binding.Issue = "other"
	w, _ = verifyPost(t, s, p.PlatformVerifyRequestPath, foreign, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign issue binding must be refused: %d", w.Code)
	}
	_ = f
}

// A request that goes stale after it was posted must stop dispatching:
// the idle matching Runner receives no lease for the old head once the
// origin's query already answers candidate-changed (#828 F4).
func TestPlatformVerifyStaleRequestNotDispatched(t *testing.T) {
	t.Parallel()
	s, f, pr, j, binding := verifyFixture(t)
	ctx := t.Context()
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("request: %d %s", w.Code, w.Body.String())
	}
	// The origin Team uploads a new candidate; the query answers the change.
	head2 := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "next candidate")
	writeProgress(t, ctx, pr, j.Issue.ID, head2, seed.base, j.Digest, seed.head)
	var st p.PlatformVerifyStatus
	qw, qdec := verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: req.RequestID}, "X-ClickVibe-Claim", key)
	if qw.Code != http.StatusOK {
		t.Fatalf("query: %d %s", qw.Code, qw.Body.String())
	}
	if err := qdec(&st); err != nil || st.Applicable || st.StaleReason != p.PlatformVerifyStaleCandidate {
		t.Fatalf("query must report the change: %+v %v", st, err)
	}
	// The idle matching Runner gets no lease for the stale head.
	if w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef"); w.Code != http.StatusNoContent || c.Lease != "" {
		t.Fatalf("stale request must not dispatch: %d %+v %s", w.Code, c, w.Body.String())
	}
	_ = f
}

// Request idempotency: an identical replay returns the current status, the
// same id with different content is a conflict, and unknown request ids are
// a plain miss — never a fabricated result.
func TestPlatformVerifyIdempotency(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	w, dec := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPending {
		t.Fatalf("request: %+v %v", st, err)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyPending {
		t.Fatalf("identical replay: %+v %v", st, err)
	}
	other := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	other.Commands = append(other.Commands, p.PlatformVerifyCommand{Name: "vet", Argv: []string{"go", "vet", "./..."}})
	w, _ = verifyPost(t, s, p.PlatformVerifyRequestPath, other, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("id reuse with different content: %d", w.Code)
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyQueryPath, p.PlatformVerifyQuery{RequestID: "no-such"}, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown request query: %d", w.Code)
	}
	// A stale claim key can neither request nor query.
	w, _ = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", "dead")
	if w.Code != http.StatusConflict {
		t.Fatalf("stale claim: %d", w.Code)
	}
}

// The Runner hosting the original Team never supplements its own request;
// an independent Runner on the same platform can, and no platform match
// alone is enough.
func TestPlatformVerifySelfExclusion(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	// Bind the original Team's claim to a runner identity.
	s.leases.Lock()
	s.active[key].RunnerID = "1111111111111111"
	s.leases.Unlock()
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	// The origin runner polls the exact target platform and still gets 204.
	if w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "1111111111111111"); w.Code != http.StatusNoContent {
		t.Fatalf("the origin runner must not claim its own request: %d %+v", w.Code, c)
	}
	// A second runner on the same platform takes it.
	w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "2222222222222222")
	if w.Code != http.StatusOK || c.Lease == "" || c.Attempt != 1 {
		t.Fatalf("independent runner claim: %d %+v %s", w.Code, c, w.Body.String())
	}
	// An unbound origin (legacy claim without a runner id) is not excluded:
	// the ordinary single-runner setup keeps working.
	s2, _, _, _, b2 := verifyFixture(t)
	key2 := s2.owner(b2.Project, b2.Issue)
	req2 := verifyRequest(b2, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	req2.RequestID = "pv-self"
	if w, _ := verifyPost(t, s2, p.PlatformVerifyRequestPath, req2, "X-ClickVibe-Claim", key2); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	w, c = verifyClaimPoll(s2, runtime.GOOS, runtime.GOARCH, "3333333333333333")
	if w.Code != http.StatusOK || c.Lease == "" {
		t.Fatalf("unbound origin runner poll: %d %+v", w.Code, c)
	}
}

func TestVerifyWantsParsing(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("a", 40)
	pkt := func(line string) string { return fmt.Sprintf("%04x%s", len(line)+4, line) }
	body := []byte(pkt("want "+head+" multi_ack_detailed side-band") + "0000" + pkt("done"))
	wants, ok := verifyWants(body)
	if !ok || len(wants) != 1 || wants[0] != head {
		t.Fatalf("wants: %v %v", wants, ok)
	}
	if _, ok := verifyWants([]byte("zzzz")); ok {
		t.Fatal("malformed pkt-line must not parse")
	}
	wants, ok = verifyWants([]byte("0000"))
	if !ok || len(wants) != 0 {
		t.Fatalf("flush-only body: %v %v", wants, ok)
	}
}
