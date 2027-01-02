package server

// The Server-side platform handoff lifecycle: a due plain platform handoff
// whose target condition is still missing stays an automatic wait (#1199) —
// the issue keeps its persisted target and cause, never re-dispatches the
// original platform into the same cv_wait loop (#1128 core), and no
// missing-target cause (offline, online-but-unclaimed) pauses for a human.
// Only an explicit human pause or cancel ends the wait early, and a target
// that returns or claims at any time completes the handoff without one.
// Legacy persisted wait shapes (Kind "model", Stage platform) flow through
// the same path without new fields or schema.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	key48 = "0123456789abcdef0123456789abcdef0123456789abcdef"
	sha64 = "5f1c0d2e3a4b59687182a9baccddeeff0123456789abcdef0123456789abcdef"
)

func beatRunner(t *testing.T, s *Server, id string, plat string, at time.Time) {
	t.Helper()
	if err := s.heartbeat(p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: at}, "", ""); err != nil {
		t.Fatal(err)
	}
	s.observePlatform(claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: id}), plat))
}

// armPlatformWait drives the real Finish path: the original platform hands
// the issue over with cv_wait(platform) and the Server arms the persisted
// wait (legacy shape: Kind "model", Stage platform).
func armPlatformWait(t *testing.T, s *Server, now *time.Time, reason string) p.Job {
	t.Helper()
	mac := claimContext(t.Context(), "darwin/arm64")
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", *now)
	j, err := s.Claim(mac)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: reason}}
	if err := s.Finish(mac, j.Claim, res); err != nil {
		t.Fatal(err)
	}
	return j
}

// An offline target is an automatic wait (#1199): the due pass keeps the
// persisted handoff — target, cause, redaction boundary, untouched budget —
// the original platform never reclaims, and no pause is armed.
func TestPlatformHandoffOfflineTargetAutoWaitsKeepsRedaction(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	reason := "需要 windows 实机验收；候选 " + key48 + "，摘要 " + sha64
	armPlatformWait(t, s, &now, reason)

	// The wait is due only after its backoff, and the target platform's
	// record goes stale before the due pass.
	now = now.Add(waitBackoff(1, "model") + runnerOfflineAfter + time.Second)

	mac := claimContext(t.Context(), "darwin/arm64")
	job, err := s.Claim(mac)
	if err != nil || job.Claim != "" {
		t.Fatalf("offline target must not dispatch to the original platform: %+v %v", job, err)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Hold != "" {
		t.Fatalf("hold %q, want an automatic wait without a hold", d.Hold)
	}
	if d.Wait == nil || d.Wait.Count != 1 || d.Wait.Platform != "linux/amd64" ||
		!strings.Contains(d.Wait.Reason, "需要 windows 实机验收") || !strings.Contains(d.Wait.Reason, sha64) {
		t.Fatalf("wait %+v, want the untouched armed platform wait", d.Wait)
	}
	if !strings.Contains(d.Detail, "linux/amd64") || !strings.Contains(d.Detail, "离线") {
		t.Fatalf("wait line lost the target platform or the offline cause: %s", d.Detail)
	}
	for _, gone := range []string{"平台交接未完成", "请通过人工恢复入口继续", "自动等待 1 次"} {
		if strings.Contains(d.Detail, gone) {
			t.Fatalf("wait line kept a pause template %q: %s", gone, d.Detail)
		}
	}
	if strings.Contains(d.Detail, key48) {
		t.Fatalf("wait detail leaked the claim key: %s", d.Detail)
	}
	if !strings.Contains(d.Detail, "[redacted]") || !strings.Contains(d.Detail, sha64) {
		t.Fatalf("wait detail lost the redaction boundary: %s", d.Detail)
	}
	if !strings.Contains(d.Detail, "无需人工介入") {
		t.Fatalf("wait line must name the automatic recovery: %s", d.Detail)
	}

	// Once: a further due pass neither re-dispatches nor re-renders.
	detail := d.Detail
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("queued issue re-dispatched: %+v %v", job, err)
	}
	if d2 := readDecisionOr(t, t.Context(), pr, "opaque"); d2.Detail != detail || d2.Wait.Count != 1 {
		t.Fatalf("queue re-rendered or re-counted: %s count %d", d2.Detail, d2.Wait.Count)
	}
}

// The legacy persisted shape — Kind "model", Stage platform, no capability
// block, old promise wording in the reason — takes the same automatic-wait
// path without new fields or schema.
func TestLegacyPlatformWaitOfflineAutoWaitsWithTarget(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	armPlatformWait(t, s, &now, "需要 linux 实机验证；系统将按退避计划自动重新领取并继续，无需人工介入。")

	// Rewind the record to the legacy persisted shape: the old runner
	// summary's promise wording is still in the reason and no modern
	// scheduling fields are set beyond the count.
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	d.Wait.Kind = "model"
	d.Wait.Stage = p.WaitStagePlatform
	d.Wait.Capability = nil
	d.Wait.Count = 3
	d.Wait.Next = now
	if err := d.save(t.Context(), pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(runnerOfflineAfter + time.Second)

	mac := claimContext(t.Context(), "darwin/arm64")
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("offline target dispatched: %+v %v", job, err)
	}
	d2 := readDecisionOr(t, t.Context(), pr, "opaque")
	if d2.Hold != "" || !strings.Contains(d2.Detail, "linux/amd64") {
		t.Fatalf("legacy wait did not stay queued on the target: hold %q detail %s", d2.Hold, d2.Detail)
	}
	// The automatic line keeps the bounded actual cause — the old promise
	// it carries is now true again, since the queued handoff really is an
	// automatic wait — and never falls back to the external remote-write
	// template or a human breakpoint.
	for _, gone := range []string{
		"请通过人工恢复入口继续",
		"回执未确认",
	} {
		if strings.Contains(d2.Detail, gone) {
			t.Fatalf("legacy wait line kept obsolete wording %q: %s", gone, d2.Detail)
		}
	}
	if !strings.Contains(d2.Detail, "需要 linux 实机验证") || !strings.Contains(d2.Detail, "无需人工介入") {
		t.Fatalf("legacy wait line lost the actual cause or the automatic recovery: %s", d2.Detail)
	}
}

// A target that returns from offline completes the handoff without any
// human step: the automatic wait never needed a resume, and the target
// claims with the saved handoff summary.
func TestPlatformHandoffOfflineReturnNeedsNoHuman(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	mac := claimContext(t.Context(), "darwin/arm64")
	armPlatformWait(t, s, &now, "native linux check")

	now = now.Add(waitBackoff(1, "model") + runnerOfflineAfter + time.Second)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("offline target dispatched: %+v %v", job, err)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Hold != "" {
		t.Fatalf("hold %q, want an automatic wait", d.Hold)
	}

	// The target platform comes back online: the next claim completes the
	// handoff directly — no explicit resume exists to ask for.
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" || job.NativeCheck != "native linux check" {
		t.Fatalf("offline return did not re-dispatch: %+v %v", job.Claim, err)
	}
}

// The online-but-unclaimed case (#1128 core, #1199): the target stays
// online through fresh heartbeats but never claims. The due pass keeps the
// issue queued as an automatic wait that names the eligible-but-open slot —
// never a window-elapsed pause — and the original platform stays blocked.
func TestPlatformHandoffOnlineButUnclaimedStaysQueued(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	mac := claimContext(t.Context(), "darwin/arm64")
	armPlatformWait(t, s, &now, "native linux check")

	now = now.Add(waitBackoff(1, "model") + 2*time.Minute + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("unclaimed target re-dispatched the original platform: %+v %v", job.Claim, err)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v hold %q, want the untouched queued handoff", d.Wait, d.Hold)
	}
	if !strings.Contains(d.Detail, "有空位") || strings.Contains(d.Detail, "离线") || strings.Contains(d.Detail, "优先窗口") {
		t.Fatalf("queue line lost the open-slot cause or kept a pause template: %s", d.Detail)
	}
	// The user-facing item projection carries the same truthful cause.
	it, err := s.Item(t.Context(), pr.Name, "opaque")
	if err != nil || it.Status != "blocked" || !strings.Contains(p.Diagnostic(it.Detail), "有空位") {
		t.Fatalf("item projection lost the cause: status %q detail %s (%v)", it.Status, it.Detail, err)
	}

	// Once: fresh heartbeats keep the target online, but the queued issue
	// neither re-dispatches nor re-renders.
	detail := d.Detail
	now = now.Add(time.Minute)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("queued issue re-dispatched: %+v %v", job, err)
	}
	if d2 := readDecisionOr(t, t.Context(), pr, "opaque"); d2.Detail != detail || d2.Wait.Count != 1 {
		t.Fatalf("queue re-rendered or re-counted: %s count %d", d2.Detail, d2.Wait.Count)
	}
}

// A matching target platform that arrives only after any earlier window
// still completes the handoff positively with the saved summary — directly,
// with no pause and no resume, because the automatic wait kept the handoff
// open the whole time.
func TestPlatformHandoffTargetClaimsDirectlyAfterWindow(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	mac := claimContext(t.Context(), "darwin/arm64")
	armPlatformWait(t, s, &now, "native linux check")

	now = now.Add(waitBackoff(1, "model") + 2*time.Minute + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("late target re-dispatched to nonmatching platform: %+v %v", job.Claim, err)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Hold != "" {
		t.Fatalf("hold %q, want the still-open automatic wait", d.Hold)
	}
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" || job.NativeCheck != "native linux check" {
		t.Fatalf("late target claim lost: %+v %v", job.Claim, err)
	}
}

// While the target platform stays online, the due pass keeps the positive
// handoff: the original platform yields and the target claims with the
// saved handoff summary.
func TestPlatformHandoffDueOnlineKeepsHandoff(t *testing.T) {
	s, _, _, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	mac := claimContext(t.Context(), "darwin/arm64")
	armPlatformWait(t, s, &now, "native linux check")

	now = now.Add(waitBackoff(1, "model") + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("preference lost: %+v %v", job.Claim, err)
	}
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" || job.NativeCheck != "native linux check" {
		t.Fatalf("online handoff lost: %+v %v", job.NativeCheck, err)
	}
}

// A transient claim read failure never relabels a persisted platform
// handoff (#1199): the re-armed wait keeps the handoff's target, summary
// and stage, the read failure is only the bounded cause, and the ordinary
// retry schedule re-drives the same handoff to a real claim.
func TestPlatformHandoffTransientClaimReadKeepsTarget(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	armPlatformWait(t, s, &now, "native linux check")
	now = now.Add(waitBackoff(1, "model") + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)

	// The due target claim runs into a lost host read: the transient
	// failure arms the persisted wait — never an error to the poller — and
	// the arm keeps the handoff identity on the ordinary retry schedule.
	s.hosts[pr.Name] = &lostGetHost{fixture: f}
	if job, err := s.Claim(linux); err != nil || job.Claim != "" {
		t.Fatalf("lost read dispatched or errored: %+v %v", job.Claim, err)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Wait == nil || d.Wait.Stage != p.WaitStagePlatform || d.Wait.Platform != "linux/amd64" ||
		d.Wait.Reason != "native linux check" || d.Wait.Count != 2 {
		t.Fatalf("transient claim read relabelled the handoff: %+v", d.Wait)
	}
	if strings.Contains(d.Wait.Reason, "read lost") {
		t.Fatalf("the read failure replaced the handoff cause: %+v", d.Wait)
	}

	// The read recovers and the backoff passes: the same handoff claims.
	s.hosts[pr.Name] = f
	now = now.Add(waitBackoff(2, "model") + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" || job.NativeCheck != "native linux check" {
		t.Fatalf("recovered handoff claim lost: %+v %v", job.Claim, err)
	}
}
