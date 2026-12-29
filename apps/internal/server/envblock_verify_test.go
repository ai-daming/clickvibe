package server

// Issue #1027 workstream B tests: the platform-verify environment block and
// the verify-stage in-place re-verify, over the real platform-verify
// fixtures (a live original Team claim, an uploaded candidate, the exact
// binding) and the real /api/v1/exec protocol entries that move the
// authoritative record. Covered: the projection of an untestable record
// (target platform, candidate, commands, reason), recovery clearing the
// block, an old candidate's record never covering the current one, the
// in-place settlement's dispatched/unchanged/invariant judgement including
// duplicate clicks and stale-page binding, staleness keeping the record
// historical, and the redaction of the lease credential.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyExpire forces the record's bounded wait to end through the same
// normalization every reader uses, persisting the conclusion.
func verifyExpire(t *testing.T, s *Server, requestID string) *verifyRecord {
	t.Helper()
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	rec := s.verify.records["demo"][requestID]
	if rec == nil {
		t.Fatalf("no verify record %s", requestID)
	}
	rec.Deadline = s.now().Add(-time.Second)
	if err := s.verifyStep(rec); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if rec.State != p.PlatformVerifyUntested {
		t.Fatalf("state after expiry: %s", rec.State)
	}
	frozen := *rec
	return &frozen
}

// verifyUntestedNoRunner drives a request to the no-matching-runner
// conclusion without any Runner poll, through the real request endpoint.
func verifyUntestedNoRunner(t *testing.T, s *Server, key string, binding p.PlatformVerifyBinding, id string) (p.PlatformVerifyRequest, *verifyRecord) {
	t.Helper()
	req := verifyRequest(binding, p.PlatformTarget{HostOS: "linux", HostArch: "arm64"})
	req.RequestID = id
	w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusOK {
		t.Fatalf("verify request: %d %s", w.Code, w.Body.String())
	}
	return req, verifyExpire(t, s, id)
}

// TestVerifyEnvBlockProjectAndRecover checks acceptance: a supplement that
// cannot launch shows the target platform, candidate, commands and untested
// reason; after a passing re-verification the old reason is gone with the
// block itself.
func TestVerifyEnvBlockProjectAndRecover(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-proj")

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil {
		t.Fatal("expected a verify block for the untested record")
	}
	if blk.Stage != p.EnvBlockStageVerify || blk.Kind != p.EnvBlockOffline {
		t.Fatalf("stage/kind: %s %s", blk.Stage, blk.Kind)
	}
	if !blk.Recoverable || blk.Reverify == nil || blk.Reverify.Action != p.ActionEnvReverify {
		t.Fatalf("reverify offer missing: %+v", blk)
	}
	if blk.Reverify.ExpectedStatus != p.PlatformVerifyUntested ||
		blk.Reverify.VerifyRequestID != req.RequestID {
		t.Fatalf("offer binding: %+v", blk.Reverify)
	}
	if blk.Verify.Platform != "linux/arm64" {
		t.Fatalf("verify sub-block platform: %+v", blk.Verify)
	}
	if len(blk.Verify.Candidates) != 1 || blk.Verify.Candidates[0] != binding.Head {
		t.Fatalf("candidates: %v", blk.Verify.Candidates)
	}
	if len(blk.Verify.Commands) != 1 || !equalArgv(blk.Verify.Commands[0].Argv, req.Commands[0].Argv) {
		t.Fatalf("commands: %+v", blk.Verify.Commands)
	}
	if blk.Verify.UntestedReason != p.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("untested reason: %q", blk.Verify.UntestedReason)
	}
	// The projected block never ships the lease credential.
	raw, _ := json.Marshal(blk)
	if strings.Contains(string(raw), "lease") {
		t.Fatalf("block carries lease-shaped fields: %s", raw)
	}

	// Recovery: the in-place click reopens the proven absence, then an
	// independent Runner claims and passes; the block is gone.
	res, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested})
	if err != nil || res.State != p.EnvReverifyDispatched {
		t.Fatalf("reverify click: %v %+v", err, res)
	}
	w, c := verifyClaimPoll(s, "linux", "arm64", "0123456789abcdef")
	if w.Code != http.StatusOK {
		t.Fatalf("claim poll: %d %s", w.Code, w.Body.String())
	}
	if c.Lease == "" {
		t.Fatalf("empty claim: %+v", c)
	}
	w, _ = verifyPost(t, s, p.PlatformVerifyReceiptPath,
		verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed),
		p.PlatformVerifyLeaseHeader, c.Lease)
	if w.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
	}
	if blk := s.verifyEnvBlock(ctx, "demo", binding.Issue); blk != nil {
		t.Fatalf("block after passed receipt: %+v", blk)
	}
}

// TestVerifyEnvBlockNoRecordNil keeps historical rendering: no record, no
// block.
func TestVerifyEnvBlockNoRecordNil(t *testing.T) {
	s, _, _, _, binding := verifyFixture(t)

	if blk := s.verifyEnvBlock(context.Background(), "demo", binding.Issue); blk != nil {
		t.Fatalf("expected nil without a record: %+v", blk)
	}
}

// TestVerifyEnvBlockUnknownNoResult covers the unknown claimed run: the
// outcome is unknown, no in-place offer may silently re-run, and the
// settlement stays invariant.
func TestVerifyEnvBlockUnknownNoResult(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req := verifyRequest(binding, p.PlatformTarget{HostOS: "linux", HostArch: "arm64"})
	req.RequestID = "pv-unknown"
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("verify request: %d %s", w.Code, w.Body.String())
	}
	// A Runner claims and then goes silent past the lease: pending with
	// Attempt > 0 ends as no-result (unknown).
	w, c := verifyClaimPoll(s, "linux", "arm64", "0123456789abcde0")
	if w.Code != http.StatusOK || c.Lease == "" {
		t.Fatalf("claim poll: %d %+v", w.Code, c)
	}
	s.verify.mu.Lock()
	rec := s.verify.records["demo"][req.RequestID]
	rec.LeaseUntil = s.now().Add(-time.Second)
	s.verify.mu.Unlock()
	rec2 := verifyExpire(t, s, req.RequestID)
	if rec2.Reason != p.PlatformVerifyReasonNoResult {
		t.Fatalf("reason: %s", rec2.Reason)
	}

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil || blk.Kind != p.EnvBlockUnknown || blk.Recoverable || blk.Reverify != nil {
		t.Fatalf("unknown block: %+v", blk)
	}

	res, handled, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{
		Project: "demo", Issue: binding.Issue,
		VerifyRequestID: req.RequestID,
		ExpectedStatus:  p.PlatformVerifyUntested,
	})
	if !handled || err != nil {
		t.Fatalf("handled/err: %v %v", handled, err)
	}
	if res.State != p.EnvReverifyInvariant {
		t.Fatalf("unknown run settled %q, want invariant", res.State)
	}
	// The record is untouched: no fresh attempt, no state change.
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	if s.verify.records["demo"][req.RequestID].State != p.PlatformVerifyUntested {
		t.Fatal("invariant settlement changed the record")
	}
}

// TestVerifyEnvReverifyDispatchAndUnchanged covers the proven-absence
// reopen and the duplicate click: first click dispatches a fresh bounded
// attempt; a second click on the now-pending record reports unchanged
// without re-dispatching.
func TestVerifyEnvReverifyDispatchAndUnchanged(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-reopen")

	base := p.EnvReverifyRequest{Project: "demo", Issue: binding.Issue,
		VerifyRequestID: req.RequestID, ExpectedStatus: p.PlatformVerifyUntested}
	// Stale page: ExpectedStatus of a state the user never saw, while the
	// record still sits in the rendered untested state.
	if _, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyPassed}); err != errEnvReverifyStalePage {
		t.Fatalf("stale page: %v", err)
	}
	res, handled, err := s.envReverifyVerify(ctx, base)
	if !handled || err != nil {
		t.Fatalf("first click: %v %v", handled, err)
	}
	if res.State != p.EnvReverifyDispatched {
		t.Fatalf("first click state: %s", res.State)
	}
	s.verify.mu.Lock()
	rec := s.verify.records["demo"][req.RequestID]
	state, deadline := rec.State, rec.Deadline
	s.verify.mu.Unlock()
	if state != p.PlatformVerifyPending || !deadline.After(s.now()) {
		t.Fatalf("reopened record: %s %v", state, deadline)
	}

	// Duplicate click: wait active, nothing re-dispatched.
	res, _, err = s.envReverifyVerify(ctx, base)
	if err != nil {
		t.Fatalf("duplicate click: %v", err)
	}
	if res.State != p.EnvReverifyUnchanged {
		t.Fatalf("duplicate click state: %s", res.State)
	}
	s.verify.mu.Lock()
	rec2 := s.verify.records["demo"][req.RequestID]
	s.verify.mu.Unlock()
	if !rec2.Deadline.Equal(deadline) {
		t.Fatal("duplicate click moved the deadline")
	}
}

// TestVerifyEnvReverifyScopeSeparation: an old candidate's record never
// covers the current one, and a scope naming the old record settles exactly
// that record, never the newer one.
func TestVerifyEnvReverifyScopeSeparation(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	oldReq, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-old")
	s.verify.mu.Lock()
	s.verify.records["demo"]["pv-old"].UpdatedAt = s.now().Add(-time.Hour)
	s.verify.mu.Unlock()
	newReq, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-new")

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil || blk.Reverify == nil || blk.Reverify.VerifyRequestID != newReq.RequestID {
		t.Fatalf("projection must follow the current record: %+v", blk)
	}
	// The click bound to the old record id reopens exactly that record; the
	// current record is never touched by it.
	res, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: oldReq.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested})
	if err != nil || res.State != p.EnvReverifyDispatched {
		t.Fatalf("old-scope click: %v %s", err, res.State)
	}
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	if s.verify.records["demo"][newReq.RequestID].State != p.PlatformVerifyUntested {
		t.Fatal("old record's settlement touched the current record")
	}
	if s.verify.records["demo"][oldReq.RequestID].State != p.PlatformVerifyPending {
		t.Fatal("old record was not the one reopened")
	}
}

// TestVerifyEnvReverifyNoRecord: a scope that names nothing fails as a
// bounded client error without touching state.
func TestVerifyEnvReverifyNoRecord(t *testing.T) {
	s, _, _, _, binding := verifyFixture(t)

	_, handled, err := s.envReverifyVerify(context.Background(), p.EnvReverifyRequest{
		Project: "demo", Issue: binding.Issue, VerifyRequestID: "pv-missing"})
	if !handled || err != errEnvReverifyNoRecord {
		t.Fatalf("handled/err: %v %v", handled, err)
	}
}

// TestVerifyEnvBlockStaleBinding keeps an old candidate's result
// historical: when the candidate moved, the block names the staleness and
// offers no in-place reopen, and the settlement refuses.
func TestVerifyEnvBlockStaleBinding(t *testing.T) {
	s, _, pr, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-stale")

	// The original Team advances its candidate: the binding no longer
	// matches the installed progress.
	head2 := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "next candidate")
	writeProgress(t, ctx, pr, binding.Issue, head2, seed.base, binding.Digest, seed.head)

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil || blk.Recoverable || blk.Reverify != nil {
		t.Fatalf("stale block must offer nothing: %+v", blk)
	}
	if blk.Verify.UntestedReason != p.PlatformVerifyStaleCandidate {
		t.Fatalf("stale reason: %q", blk.Verify.UntestedReason)
	}
	res, handled, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested})
	if !handled || err != nil {
		t.Fatalf("handled/err: %v %v", handled, err)
	}
	if res.State != p.EnvReverifyInvariant {
		t.Fatalf("stale binding settled %q", res.State)
	}
}

// TestVerifyReceiptUntestedNoReopen covers a receipt-based untested result
// that cannot prove absence: the block keeps its cause as detail, offers no
// reopen, and the settlement stays invariant — real execution evidence is
// never replayed away.
func TestVerifyReceiptUntestedNoReopen(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req := verifyRequest(binding, p.PlatformTarget{HostOS: "linux", HostArch: "arm64"})
	req.RequestID = "pv-receipt"
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("verify request: %d %s", w.Code, w.Body.String())
	}
	w, c := verifyClaimPoll(s, "linux", "arm64", "0123456789abcde1")
	if w.Code != http.StatusOK {
		t.Fatalf("claim poll: %d", w.Code)
	}
	if c.Lease == "" {
		t.Fatalf("empty claim: %+v", c)
	}
	rcp := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyUntested)
	rcp.StartedAt, rcp.EndedAt = time.Time{}, time.Time{}
	rcp.Cause = p.PlatformVerifyPreparationCause + "dependency restore npm ci (exit 18)"
	rcp.Commands[0].Restore = &p.PlatformVerifyRestoreEvidence{
		Argv:      []string{"npm", "ci"},
		Outcome:   p.PlatformVerifyFailed,
		StartedAt: time.Now().Add(-time.Minute),
		EndedAt:   time.Now(),
	}
	w, _ = verifyPost(t, s, p.PlatformVerifyReceiptPath, rcp, p.PlatformVerifyLeaseHeader, c.Lease)
	if w.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
	}

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil || blk.Recoverable || blk.Reverify != nil {
		t.Fatalf("preparation-ran record must not reopen: %+v", blk)
	}
	if blk.Kind != p.EnvBlockUnknown || !strings.Contains(blk.Detail, "restore") {
		t.Fatalf("detail: kind %s detail %q", blk.Kind, blk.Detail)
	}
	res, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested})
	if err != nil {
		t.Fatalf("settlement: %v", err)
	}
	if res.State != p.EnvReverifyInvariant {
		t.Fatalf("receipt-backed record settled %q", res.State)
	}
}
