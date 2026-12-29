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
		blk.Reverify.VerifyRequestID != req.RequestID ||
		blk.Reverify.ExpectedWaitID != "1" {
		t.Fatalf("offer binding: %+v", blk.Reverify)
	}
	if blk.Verify.Outcome != p.EnvVerifyOutcomeAvailable {
		t.Fatalf("outcome: %q", blk.Verify.Outcome)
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
	// independent Runner claims and passes; the block is gone. While the
	// fresh wait runs, the page shows the re-verify in progress — the
	// newer generation, no second offer, the old reason gone.
	res, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested, ExpectedWaitID: "1"})
	if err != nil || res.State != p.EnvReverifyDispatched {
		t.Fatalf("reverify click: %v %+v", err, res)
	}
	if blk := s.verifyEnvBlock(ctx, "demo", binding.Issue); blk == nil ||
		blk.Verify.Outcome != p.EnvVerifyOutcomePending || blk.Reverify != nil ||
		!strings.Contains(blk.Detail, "复查") {
		t.Fatalf("in-progress block: %+v", blk)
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

// TestVerifyEnvBlockCurrentSelection covers the current-record selection:
// a blocked record is never hidden by another current platform's passed
// result, and an old candidate's late-updated record never covers the
// record bound to the currently installed progress — the projection
// follows the origin Team's live claim and the binding's candidate,
// baseline and requirement match, not the mutable UpdatedAt.
func TestVerifyEnvBlockCurrentSelection(t *testing.T) {
	s, _, pr, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()

	// Platform A: a current record that passed — it must not hide the
	// other current platform's blocked record below.
	passReq := verifyRequest(binding, p.PlatformTarget{HostOS: "linux", HostArch: "amd64"})
	passReq.RequestID = "pv-pass-a"
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, passReq, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("verify request: %d %s", w.Code, w.Body.String())
	}
	w, c := verifyClaimPoll(s, "linux", "amd64", "0123456789abcde2")
	if w.Code != http.StatusOK || c.Lease == "" {
		t.Fatalf("claim poll: %d %+v", w.Code, c)
	}
	if w, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath,
		verifyReceiptResult(passReq, c.Attempt, p.PlatformVerifyPassed),
		p.PlatformVerifyLeaseHeader, c.Lease); w.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
	}

	// Platform B: a current record that ended untested with no Runner.
	blockReq, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-block-b")

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil || blk.Reverify == nil || blk.Reverify.VerifyRequestID != blockReq.RequestID {
		t.Fatalf("a passed platform must not hide the blocked one: %+v", blk)
	}

	// An old candidate's record: its binding pins the superseded head, yet
	// its UpdatedAt is the newest. The projection must follow the record
	// bound to the currently installed progress instead.
	s.verify.mu.Lock()
	s.verify.records["demo"][blockReq.RequestID].UpdatedAt = s.now().Add(time.Hour)
	s.verify.mu.Unlock()
	head2 := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "next candidate sel")
	writeProgress(t, ctx, pr, binding.Issue, head2, seed.base, binding.Digest, seed.head)
	jp2, err := readJobProgress(ctx, pr.Path, binding.Issue)
	if err != nil || jp2 == nil {
		t.Fatalf("read progress: %v", err)
	}
	binding2, err := p.PlatformVerifyBindingFor(j, *jp2)
	if err != nil {
		t.Fatalf("binding2: %v", err)
	}
	curReq, _ := verifyUntestedNoRunner(t, s, key, binding2, "pv-cur")
	// pv-cur is now the newest by UpdatedAt; make the stale record newer
	// still, so UpdatedAt alone would pick the wrong one.
	s.verify.mu.Lock()
	s.verify.records["demo"][blockReq.RequestID].UpdatedAt = s.now().Add(2 * time.Hour)
	s.verify.mu.Unlock()

	blk = s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil || blk.Reverify == nil || blk.Reverify.VerifyRequestID != curReq.RequestID {
		t.Fatalf("projection must follow the record bound to current work, not UpdatedAt: %+v", blk)
	}
	// A scope naming the old candidate's record settles exactly that
	// record — and only it: its binding no longer matches the installed
	// progress, so the settlement refuses it without touching the current
	// record.
	res, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: blockReq.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested, ExpectedWaitID: "1"})
	if err != nil || res.State != p.EnvReverifyInvariant {
		t.Fatalf("old-scope click on a stale binding: %v %s", err, res.State)
	}
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	if s.verify.records["demo"][curReq.RequestID].State != p.PlatformVerifyUntested {
		t.Fatal("old record's settlement touched the current record")
	}
}

// TestVerifyEnvReverifyGenerationBinding covers the wait-generation
// binding: after untested→pending→untested, a page from the earlier
// generation can only learn the newer state — it can never start another
// attempt, even though its ExpectedStatus matches the record's state
// again.
func TestVerifyEnvReverifyGenerationBinding(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req, _ := verifyUntestedNoRunner(t, s, key, binding, "pv-gen")

	// First generation's page dispatches a fresh attempt.
	res, _, err := s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested, ExpectedWaitID: "1"})
	if err != nil || res.State != p.EnvReverifyDispatched {
		t.Fatalf("first click: %v %s", err, res.State)
	}
	// That attempt also ends untested: the cycle untested→pending→untested
	// is complete, the record's generation has moved to 2.
	verifyExpire(t, s, req.RequestID)
	s.verify.mu.Lock()
	gen := s.verify.records["demo"][req.RequestID].Generation
	s.verify.mu.Unlock()
	if gen != 2 {
		t.Fatalf("generation after reopen cycle: %d", gen)
	}

	// The old page clicks again: same status it saw (untested), a fresh
	// HTTP request id, but the earlier wait generation. It must not start
	// another attempt and must not change the record.
	res, _, err = s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested, ExpectedWaitID: "1"})
	if err != nil || res.State != p.EnvReverifyInvariant {
		t.Fatalf("old-generation click: %v %s", err, res.State)
	}
	s.verify.mu.Lock()
	deadline := s.verify.records["demo"][req.RequestID].Deadline
	s.verify.mu.Unlock()
	res, _, err = s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested, ExpectedWaitID: "2"})
	if err != nil || res.State != p.EnvReverifyDispatched {
		t.Fatalf("current-generation click: %v %s", err, res.State)
	}
	s.verify.mu.Lock()
	rec := s.verify.records["demo"][req.RequestID]
	changed := rec.Generation == 3 && rec.Deadline.After(deadline)
	s.verify.mu.Unlock()
	if !changed {
		t.Fatal("current-generation click did not open a fresh attempt")
	}

	// After that attempt passes, the old generation's page learns the
	// conclusion instead of disturbing anything: a true duplicate only
	// ever returns the original receipt's outcome or no change.
	_, c := verifyClaimPoll(s, "linux", "arm64", "0123456789abcde3")
	if c.Lease == "" {
		t.Fatalf("empty claim: %+v", c)
	}
	if w, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath,
		verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed),
		p.PlatformVerifyLeaseHeader, c.Lease); w.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
	}
	res, _, err = s.envReverifyVerify(ctx, p.EnvReverifyRequest{Project: "demo",
		Issue: binding.Issue, VerifyRequestID: req.RequestID,
		ExpectedStatus: p.PlatformVerifyUntested, ExpectedWaitID: "1"})
	if err != nil || res.State != p.EnvReverifyInvariant || !strings.Contains(res.Detail, "通过") {
		t.Fatalf("old-generation click after pass: %v %s %+v", err, res.State, res)
	}
}

// TestVerifyEnvBlockRedaction covers the no-leak rule: a command argv and
// a receipt cause carrying credential patterns or private paths are
// redacted in the projection — the raw secrets never reach the page.
func TestVerifyEnvBlockRedaction(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	key := j.Claim
	ctx := context.Background()
	req := verifyRequest(binding, p.PlatformTarget{HostOS: "linux", HostArch: "arm64"})
	req.RequestID = "pv-redact"
	req.Commands[0].Argv = []string{"git", "clone",
		"https://alice:hunter2@example.com/team/repo.git",
		"/home/alice/.clickvibe/worktrees/demo"}
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatalf("verify request: %d %s", w.Code, w.Body.String())
	}
	// A receipt whose cause carries a token: the cause reaches the page
	// only through the shared redactor.
	w, c := verifyClaimPoll(s, "linux", "arm64", "0123456789abcde4")
	if w.Code != http.StatusOK || c.Lease == "" {
		t.Fatalf("claim poll: %d %+v", w.Code, c)
	}
	rcp := verifyReceiptResult(req, c.Attempt, p.PlatformVerifyUntested)
	rcp.StartedAt, rcp.EndedAt = time.Time{}, time.Time{}
	rcp.Cause = "checkout failed with token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ1234 for /Users/alice/secrets.env"
	w, _ = verifyPost(t, s, p.PlatformVerifyReceiptPath, rcp, p.PlatformVerifyLeaseHeader, c.Lease)
	if w.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
	}
	verifyExpireNoReceipt(t, s, req.RequestID)

	blk := s.verifyEnvBlock(ctx, "demo", binding.Issue)
	if blk == nil {
		t.Fatal("expected a block")
	}
	raw, _ := json.Marshal(blk)
	for _, secret := range []string{"hunter2", "ghp_ABCDEF", "/home/alice", "/Users/alice"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("projection leaked %q: %s", secret, raw)
		}
	}
	if !strings.Contains(string(raw), "[redacted]") || !strings.Contains(string(raw), "[path]") {
		t.Fatalf("projection kept no redaction markers: %s", raw)
	}
	// The original record keeps the exact request: redaction is display
	// only, the verify API behavior is unchanged.
	s.verify.mu.Lock()
	stored := s.verify.records["demo"][req.RequestID].Request.Commands[0].Argv
	s.verify.mu.Unlock()
	if !equalArgv(stored, req.Commands[0].Argv) {
		t.Fatalf("stored argv mutated: %v", stored)
	}
}

// verifyExpireNoReceipt ends a claimed-but-unanswered wait through the
// same normalization every reader uses, leaving the no-result conclusion.
func verifyExpireNoReceipt(t *testing.T, s *Server, requestID string) {
	t.Helper()
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	rec := s.verify.records["demo"][requestID]
	rec.LeaseUntil = s.now().Add(-time.Second)
	rec.Deadline = s.now().Add(-time.Second)
	if err := s.verifyStep(rec); err != nil {
		t.Fatalf("expire: %v", err)
	}
}
