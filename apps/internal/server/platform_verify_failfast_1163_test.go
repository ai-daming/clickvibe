package server

// Issue #1163: the accept path checks the Server's local online-Runner
// facts before opening the bounded wait. Without an online independent
// target-matching Runner — the origin Runner is excluded with the same
// semantics the claim path applies — the request persists immediately as
// an explicit untested proven absence (reason no-matching-runner) naming
// every untested command, and an exact replay re-pends nothing until an
// independent match is actually online. All scenarios run through the real
// /api/v1/exec/ HTTP entries over the live original Team claim.

import (
	"net/http"
	"runtime"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The single-Runner case from #1163: the origin is the only Runner, the
// target names its own platform, and the request answers untested at once
// instead of holding a wait no poll can ever answer. An online-but-busy
// independent match keeps the wait instead (covered by
// TestPlatformVerifyNoMatchingRunner's bounded timeout path).
func TestPlatformVerifyFailFastNoIndependentRunner(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	// Target a platform no online Runner carries (the fixture's online
	// independent Runners carry the host platform and linux arches).
	req := verifyRequest(binding, p.PlatformTarget{HostOS: "plan9", HostArch: "mips"})
	w, dec := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusOK {
		t.Fatalf("request: %d %s", w.Code, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil {
		t.Fatal(err)
	}
	if st.State != p.PlatformVerifyUntested || st.Reason != p.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("accept must fail fast untested/no-matching-runner: %+v", st)
	}
	if len(st.Untested) != 1 || st.Untested[0] != req.Commands[0].Name {
		t.Fatalf("the conclusion must list every untested command: %+v", st)
	}
	if st.Attempt != 0 || st.Receipt != nil {
		t.Fatalf("nothing ran: %+v", st)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	// Nothing is claimable: the record never entered a wait.
	if w, c := verifyClaimPoll(s, "plan9", "mips", "0123456789abcdef"); w.Code != http.StatusNoContent || c.Lease != "" {
		t.Fatalf("a fast-failed request must not be claimable: %d %+v", w.Code, c)
	}

	// The same request replayed while still nothing matches must not
	// re-pend: it answers the persisted untested record unchanged.
	s.verify.mu.Lock()
	stored := *s.verify.records[binding.Project][req.RequestID]
	s.verify.mu.Unlock()
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusOK {
		t.Fatalf("replay: %d %s", w.Code, w.Body.String())
	}
	var again p.PlatformVerifyStatus
	if err := dec(&again); err != nil || again.State != p.PlatformVerifyUntested ||
		again.Reason != p.PlatformVerifyReasonNoMatchingRunner || again.Attempt != 0 || again.Receipt != nil {
		t.Fatalf("replay without a match must stay untested, not re-pend: %+v %v", again, err)
	}
	s.verify.mu.Lock()
	after := *s.verify.records[binding.Project][req.RequestID]
	s.verify.mu.Unlock()
	if after.UpdatedAt != stored.UpdatedAt || after.Deadline != stored.Deadline || after.Generation != stored.Generation {
		t.Fatalf("the declined replay must not disturb the record: %+v vs %+v", after, stored)
	}

	// The explicit envblock recovery boundary stays reachable: while the
	// record sits in the fast-failed untested state, the projection offers
	// the recoverable verify block, and the in-place click still reopens —
	// the explicit recovery contract is unchanged (#1163 keeps it).
	blk := s.verifyEnvBlock(t.Context(), binding.Project, binding.Issue)
	if blk == nil || !blk.Recoverable || blk.Reverify == nil ||
		blk.Reverify.ExpectedStatus != p.PlatformVerifyUntested ||
		blk.Reverify.VerifyRequestID != req.RequestID {
		t.Fatalf("the fast-failed record must project a recoverable verify block: %+v", blk)
	}
	res, handled, err := s.envReverifyVerify(t.Context(), p.EnvReverifyRequest{
		Project: binding.Project, Issue: binding.Issue,
		VerifyRequestID: req.RequestID, ExpectedStatus: p.PlatformVerifyUntested})
	if !handled || err != nil || res.State != p.EnvReverifyDispatched {
		t.Fatalf("the explicit in-place recovery click keeps its contract: %v %v %+v", handled, err, res)
	}
	s.verify.mu.Lock()
	state := s.verify.records[binding.Project][req.RequestID].State
	s.verify.mu.Unlock()
	if state != p.PlatformVerifyPending {
		t.Fatalf("the explicit click reopened the record: %s", state)
	}

	// An independent target-matching Runner comes online: the identical
	// replay reopens a fresh bounded wait (proven-absence reopen), and that
	// Runner — not the origin — claims and delivers.
	beatRunner(t, s, "0123456789abcdef", "plan9/mips", time.Now())
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var reopened p.PlatformVerifyStatus
	if err := dec(&reopened); err != nil || reopened.State != p.PlatformVerifyPending ||
		reopened.Reason != "" || len(reopened.Untested) != 0 {
		t.Fatalf("replay after an independent match is online must reopen: %+v %v %s", reopened, err, w.Body.String())
	}
	w, c := verifyClaimPoll(s, "plan9", "mips", "0123456789abcdef")
	if w.Code != http.StatusOK || c.Lease == "" || c.Attempt != 1 {
		t.Fatalf("independent claim after reopen: %d %+v %s", w.Code, c, w.Body.String())
	}
	w, dec = verifyPost(t, s, p.PlatformVerifyReceiptPath,
		verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
}

// The origin Runner itself is online and matches the target, but no
// independent Runner does: the accept fails fast with the same
// no-matching-runner conclusion — the origin never counts as its own
// independent match (#1163).
func TestPlatformVerifyFailFastOriginExcludedFromMatch(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	// Bind the original Team's claim to a runner identity and make it the
	// only online Runner, on the exact target platform.
	s.leases.Lock()
	s.active[key].RunnerID = "1111111111111111"
	s.leases.Unlock()
	s.runnersMu.Lock()
	s.runners = map[string]runnerRecord{}
	s.runnersMu.Unlock()
	beatRunner(t, s, "1111111111111111", runtime.GOOS+"/"+runtime.GOARCH, time.Now())

	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	w, dec := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	if w.Code != http.StatusOK {
		t.Fatalf("request: %d %s", w.Code, w.Body.String())
	}
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested ||
		st.Reason != p.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("the online origin must not satisfy the independent-match check: %+v %v %s", st, err, w.Body.String())
	}
	// The origin polls its own platform and still cannot claim; nothing
	// waits for it.
	if w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "1111111111111111"); w.Code != http.StatusNoContent || c.Lease != "" {
		t.Fatalf("the origin runner must not claim its own request: %d %+v", w.Code, c)
	}
	// Once an independent Runner on the same platform is online, the exact
	// replay opens a fresh wait that the independent Runner takes.
	beatRunner(t, s, "2222222222222222", runtime.GOOS+"/"+runtime.GOARCH, time.Now())
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var reopened p.PlatformVerifyStatus
	if err := dec(&reopened); err != nil || reopened.State != p.PlatformVerifyPending {
		t.Fatalf("replay after an independent match is online: %+v %v %s", reopened, err, w.Body.String())
	}
	w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "2222222222222222")
	if w.Code != http.StatusOK || c.Lease == "" || c.Attempt != 1 {
		t.Fatalf("independent claim: %d %+v %s", w.Code, c, w.Body.String())
	}
	// The origin is still excluded from the reopened request.
	if w, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "1111111111111111"); w.Code != http.StatusNoContent || c.Lease != "" {
		t.Fatalf("origin exclusion survives the reopen: %d %+v", w.Code, c)
	}
}
