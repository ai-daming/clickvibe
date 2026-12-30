package server

// The Server-side platform handoff lifecycle (#1128): a due platform wait
// whose target platform is still offline pauses once for a human with a
// line that names the target and the real cause, never re-dispatches the
// original platform into the same cv_wait loop, keeps the legacy persisted
// wait shape (Kind "model", Stage platform) flowing, and preserves the
// explicit resume and the online positive handoff.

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

func TestPlatformHandoffOfflineTargetPausesOnceWithRedaction(t *testing.T) {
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
		t.Fatalf("offline target must not dispatch: %+v %v", job, err)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}
	if !strings.Contains(d.Detail, "linux/amd64") {
		t.Fatalf("pause line lost the target platform: %s", d.Detail)
	}
	if !strings.Contains(d.Detail, "平台交接未完成") || strings.Contains(d.Detail, "自动等待 1 次") {
		t.Fatalf("pause line kept the external-fault template: %s", d.Detail)
	}
	if strings.Contains(d.Detail, key48) {
		t.Fatalf("pause detail leaked the claim key: %s", d.Detail)
	}
	if !strings.Contains(d.Detail, "[redacted]") || !strings.Contains(d.Detail, sha64) {
		t.Fatalf("pause detail lost the redaction boundary: %s", d.Detail)
	}
	// The only stated continuation is the explicit human resume: a paused
	// issue skips every claim, so the line never promises an automatic
	// target takeover.
	if !strings.Contains(d.Detail, "请通过人工恢复入口继续") || strings.Contains(d.Detail, "接手或人工恢复入口可继续") {
		t.Fatalf("pause tail must name the explicit resume entry: %s", d.Detail)
	}
	if d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v, want a single armed platform wait", d.Wait)
	}

	// Once: a further due pass neither re-dispatches nor re-renders.
	detail := d.Detail
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("paused issue re-dispatched: %+v %v", job, err)
	}
	if d2 := readDecisionOr(t, t.Context(), pr, "opaque"); d2.Detail != detail || d2.Wait.Count != 1 {
		t.Fatalf("pause re-rendered or re-counted: %s count %d", d2.Detail, d2.Wait.Count)
	}
}

// The legacy persisted shape — Kind "model", Stage platform, no capability
// block, old promise wording in the reason — takes the same offline pause
// path without new fields or schema.
func TestLegacyPlatformWaitOfflinePausesWithTarget(t *testing.T) {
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
	if d2.Hold != "paused" || !strings.Contains(d2.Detail, "linux/amd64") {
		t.Fatalf("legacy wait did not pause on the target: hold %q detail %s", d2.Hold, d2.Detail)
	}
	// The legacy pause line keeps the actual bounded cause but strips the
	// obsolete automatic-recovery promise, and never falls back to the
	// external remote-write template: the handoff pause names the explicit
	// human resume entry, not an automatic takeover or a write to verify.
	for _, gone := range []string{
		"系统将按退避计划自动重新领取并继续",
		"无需人工介入",
		"自动等待 3 次",
		"回执未确认",
		"目标平台接手或人工恢复入口可继续",
	} {
		if strings.Contains(d2.Detail, gone) {
			t.Fatalf("legacy pause line kept obsolete wording %q: %s", gone, d2.Detail)
		}
	}
	if !strings.Contains(d2.Detail, "需要 linux 实机验证") {
		t.Fatalf("legacy pause line lost the actual cause: %s", d2.Detail)
	}
	if !strings.Contains(d2.Detail, "请通过人工恢复入口继续") {
		t.Fatalf("legacy pause line does not name the resume entry: %s", d2.Detail)
	}
}

// An online target keeps the positive handoff, and the explicit human
// resume after an offline pause re-enters through Claim: the target
// platform claims and carries the saved handoff summary.
func TestPlatformHandoffResumeAfterOfflinePause(t *testing.T) {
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
	if d := readDecisionOr(t, t.Context(), s.projects["demo"], "opaque"); d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}

	// The target platform comes back online and the human resumes. The
	// resume withdraws the spent wait (a fresh round, as the explicit
	// recovery always does) and the target platform claims again.
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if err := s.Act(t.Context(), p.Action{Project: pr.Name, Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" {
		t.Fatalf("resume did not re-dispatch: %+v %v", job.Claim, err)
	}
}


// The missing online-but-unclaimed timeout path (#1128): the target stays
// online through fresh heartbeats but never claims, so after the single
// preference window (one deadline rule, shared with preferNative) elapses
// the original platform pauses once with the window-elapsed cause — never
// the offline wording, never the external-fault template — and further
// claims, heartbeats notwithstanding, neither re-dispatch nor re-render.
func TestPlatformHandoffOnlineButUnclaimedWindowPausesOnce(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	mac := claimContext(t.Context(), "darwin/arm64")
	armPlatformWait(t, s, &now, "native linux check")

	now = now.Add(waitBackoff(1, "model") + 2*time.Minute + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("expired window re-dispatched: %+v %v", job.Claim, err)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}
	if !strings.Contains(d.Detail, "优先窗口") || strings.Contains(d.Detail, "离线") {
		t.Fatalf("window-elapsed cause lost or confused with offline: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "自动等待 1 次") {
		t.Fatalf("pause kept the external-fault template: %s", d.Detail)
	}
	if d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v, want the single armed platform wait", d.Wait)
	}
	// The user-facing item projection carries the same truthful cause.
	issue := p.Issue{ID: "opaque"}
	it := s.displayItem(pr.Name, issue, d, lease{})
	if it.Status != "paused" || !strings.Contains(p.Diagnostic(it.Detail), "优先窗口") ||
		strings.Contains(p.Diagnostic(it.Detail), "离线") {
		t.Fatalf("item projection lost the cause: status %q detail %s", it.Status, it.Detail)
	}

	// Once: fresh heartbeats keep the target online, but the paused issue
	// neither re-dispatches nor re-renders.
	detail := d.Detail
	now = now.Add(time.Minute)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("paused issue re-dispatched: %+v %v", job.Claim, err)
	}
	if d2 := readDecisionOr(t, t.Context(), pr, "opaque"); d2.Detail != detail || d2.Wait.Count != 1 {
		t.Fatalf("pause re-rendered or re-counted: %s count %d", d2.Detail, d2.Wait.Count)
	}
}

// A matching target platform that arrives only after the window elapsed
// still completes the handoff positively with the saved summary through
// the human resume: the pause gate runs inside each claim scan, so the
// first (nonmatching) due pass settles the pause and the explicit resume
// lets the target take the issue.
func TestPlatformHandoffTargetClaimsAfterWindow(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	mac := claimContext(t.Context(), "darwin/arm64")
	armPlatformWait(t, s, &now, "native linux check")

	now = now.Add(waitBackoff(1, "model") + 2*time.Minute + time.Second)
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if job, err := s.Claim(mac); err != nil || job.Claim != "" {
		t.Fatalf("expired window re-dispatched to nonmatching platform: %+v %v", job.Claim, err)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Hold != "paused" || !strings.Contains(d.Detail, "优先窗口") {
		t.Fatalf("window pause lost: hold %q detail %s", d.Hold, d.Detail)
	}
	beatRunner(t, s, "aaaaaaaaaaaaaaaa", "linux/amd64", now)
	if err := s.Act(t.Context(), p.Action{Project: pr.Name, Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" {
		t.Fatalf("late target claim lost: %+v %v", job.Claim, err)
	}
}

// While the target platform stays online, the due pass keeps the positive
// handoff: the preference window blocks the original platform and the
// target claims with the saved handoff summary.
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
		t.Fatalf("preference window lost: %+v %v", job.Claim, err)
	}
	job, err := s.Claim(linux)
	if err != nil || job.Claim == "" || job.NativeCheck != "native linux check" {
		t.Fatalf("online handoff lost: %+v %v", job.NativeCheck, err)
	}
}
