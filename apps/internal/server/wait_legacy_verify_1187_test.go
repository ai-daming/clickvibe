package server

// Issue #1187: the entry/platform-verify empty-probe capability is retired.
// The strict capability matching stays for every live requirement; only the
// retired requirement — and the platform preference that existed only as
// part of the old combined wait — stops gating a claim, on both the live
// result path and the persisted wait a restarted Server restores.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func legacyVerifyEntryCaps(t *testing.T, platform string) *p.RunnerCapabilities {
	t.Helper()
	return &p.RunnerCapabilities{
		Platform: capPlatform(t, platform),
		Entries:  []p.EntryCapability{{ID: p.PlatformVerifyEntry, State: p.CapabilityReady}},
	}
}

func legacyVerifyWaitFailure(reason, platform string) *p.WaitFailure {
	return &p.WaitFailure{
		Stage:      p.WaitStagePlatform,
		Platform:   platform,
		Reason:     reason,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: p.PlatformVerifyEntry},
	}
}

// An old Runner's combined platform+entry/platform-verify wait is accepted
// but neutralized: the retired requirement and the combination's platform
// preference never persist, the rendered facts carry no retired-probe
// wording, and after the wait comes due any eligible Runner on any platform
// can claim — the issue is not locked to the old combination.
func TestLegacyPlatformVerifyWaitIncomingNeutralized1187(t *testing.T) {
	t.Parallel()
	s, _, pr, clock, h := capTestServer(t)
	old := nodeID("old-mac")
	capHeartbeat(t, h, old, legacyVerifyEntryCaps(t, "darwin/amd64"))
	code, j := capClaimHTTP(t, h, "seed", old, "darwin/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	reason := "需要跨平台接手完成验证"
	if w := capResultHTTP(t, h, j.Claim, p.Result{Status: "wait", Summary: reason, Wait: legacyVerifyWaitFailure(reason, "darwin/amd64")}); w.Code != http.StatusOK {
		t.Fatalf("wait: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Wait == nil {
		t.Fatalf("armed wait: %+v %v", d.Wait, err)
	}
	if d.Wait.Capability != nil || d.Wait.Platform != "" || d.Wait.Count != 1 {
		t.Fatalf("legacy wait not neutralized: %+v", d.Wait)
	}
	if strings.Contains(d.Wait.Reason, p.PlatformVerifyEntry) || strings.Contains(d.Wait.Reason, "所需能力") {
		t.Fatalf("neutralized cause keeps retired summary: %q", d.Wait.Reason)
	}
	it, err := s.Item(t.Context(), pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(it.Detail, p.PlatformVerifyEntry) || strings.Contains(it.Detail, "所需能力") {
		t.Fatalf("item detail keeps retired summary: %q", it.Detail)
	}
	// After the wait comes due, a Linux Runner — no reported entry, different
	// platform — takes the issue: no permanent block, no legacy preference.
	clock.cur = d.Wait.Next.Add(3 * time.Minute)
	other := nodeID("linux")
	capHeartbeat(t, h, other, capModelCaps(t, "linux/amd64"))
	if code, got := capClaimHTTP(t, h, "takeover", other, "linux/amd64"); code != http.StatusOK || got.Claim == "" || got.Issue.ID != j.Issue.ID {
		t.Fatalf("neutralized wait still blocked other platform: %d %+v", code, got)
	}
}

// A combined wait persisted by an older Server keeps its schedule and count
// through a restart, but is restored neutralized: no retired requirement, no
// legacy platform preference, and a cause without the retired summary.
func TestLegacyPlatformVerifyWaitRestoreNeutralized1187(t *testing.T) {
	t.Parallel()
	s, _, pr, clock, h := capTestServer(t)
	old := nodeID("persist-mac")
	capHeartbeat(t, h, old, legacyVerifyEntryCaps(t, "darwin/amd64"))
	code, j := capClaimHTTP(t, h, "seed", old, "darwin/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	// Persist the exact wait shape an older Server saved, including its
	// rendered capability summary and detail.
	now := clock.Now().UTC()
	ctx := t.Context()
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	cause := "所需能力：入口 " + p.PlatformVerifyEntry + "；限定平台 darwin/amd64；目标平台 darwin/amd64 的在线 Runner 能力状态未知（探测失败(probe-failed)），无法确认是否具备所需能力；不判定为缺失，等待在线事实变化"
	d.Wait = &extWait{
		Platform: "darwin/amd64", Kind: "claim", Stage: p.WaitStagePlatform,
		Reason: cause, Count: 2, First: now.Add(-time.Minute), Next: now.Add(time.Minute),
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: p.PlatformVerifyEntry},
	}
	d.Detail = "等待具备所需能力的在线 Runner 接手，已保留已保存的工作进度（第 2 次）：" + cause
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	// A restarted Server rebuilds the chain from the persisted record alone.
	s2 := restart(t, s, pr)
	s2.now = clock.Now
	h2 := s2.Handler("exec-secret", "admin", "pass", &deskProbe{})
	d2, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d2.Wait == nil {
		t.Fatalf("restored wait: %+v %v", d2.Wait, err)
	}
	if d2.Wait.Capability != nil || d2.Wait.Platform != "" {
		t.Fatalf("restored legacy wait not neutralized: %+v", d2.Wait)
	}
	if d2.Wait.Count != 2 || d2.Wait.Kind != "claim" {
		t.Fatalf("restore lost schedule facts: %+v", d2.Wait)
	}
	if strings.Contains(d2.Wait.Reason, p.PlatformVerifyEntry) || strings.Contains(d2.Wait.Reason, "所需能力：") ||
		!strings.Contains(d2.Wait.Reason, "等待在线事实变化") {
		t.Fatalf("restored cause not stripped to the live status: %q", d2.Wait.Reason)
	}
	if strings.Contains(d2.Detail, p.PlatformVerifyEntry) || strings.Contains(d2.Detail, "所需能力：") {
		t.Fatalf("restored detail keeps retired summary: %q", d2.Detail)
	}
	// The live console renders the restored wait as an ordinary retry: no
	// blank or stale platform-preference head, no retired wording. The item
	// projection and the same render call the console branch uses are both
	// checked.
	it, err := s2.Item(t.Context(), pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitText := renderWaitLine(d2.Wait, true)
	for _, text := range []string{it.Detail, it.WaitText, waitText} {
		if strings.Contains(text, "优先由") || strings.Contains(text, "环境接手") ||
			strings.Contains(text, p.PlatformVerifyEntry) || strings.Contains(text, "所需能力：") {
			t.Fatalf("restored console render keeps platform preference or retired wording: %q / %q", it.Detail, text)
		}
	}
	if !strings.Contains(waitText, "自动退避重试") {
		t.Fatalf("restored wait not rendered as ordinary retry: %q", waitText)
	}
	// The restored chain dispatches to any eligible Runner once due.
	s2.now = func() time.Time { return d2.Wait.Next.Add(5 * time.Minute) }
	other := nodeID("restore-linux")
	capHeartbeat(t, h2, other, capModelCaps(t, "linux/amd64"))
	if code, got := capClaimHTTP(t, h2, "restored-takeover", other, "linux/amd64"); code != http.StatusOK || got.Claim == "" || got.Issue.ID != j.Issue.ID {
		t.Fatalf("restored legacy wait blocked claim: %d %+v", code, got)
	}
}

// Old Runners keep reporting the retired probe and their heartbeats stay
// accepted; the Server's capability projections (status view and claim
// facts) hide the retired entry while keeping every other reported fact,
// and the stored registry block still holds the report as received.
func TestLegacyPlatformVerifyHeartbeatAcceptedAndHiddenFromProjections1187(t *testing.T) {
	t.Parallel()
	s, _, _, _, h := capTestServer(t)
	old := nodeID("reporting-mac")
	caps := legacyVerifyEntryCaps(t, "darwin/amd64")
	caps.ModelLogins = []p.ModelLoginCapability{{ID: "anthropic", State: p.CapabilityReady}}
	if w := capHeartbeatJSON(t, h, "heartbeat-capabilities", old, startedAt, caps); w.Code != http.StatusOK {
		t.Fatalf("old heartbeat refused: %d %s", w.Code, w.Body.String())
	}
	// The status projection hides the retired entry and keeps the rest.
	sv, _ := capStatusJSON(t, h)
	var proj *p.RunnerCapabilities
	for _, r := range sv.Runners {
		if r.ID == old {
			proj = r.Capabilities
		}
	}
	if proj == nil {
		t.Fatal("runner missing from status view")
	}
	for _, e := range proj.Entries {
		if e.ID == p.PlatformVerifyEntry {
			t.Fatalf("retired entry projected to status: %+v", proj.Entries)
		}
	}
	if len(proj.ModelLogins) != 1 || proj.ModelLogins[0].ID != "anthropic" || proj.ModelLogins[0].State != p.CapabilityReady {
		t.Fatalf("projection lost other facts: %+v", proj)
	}
	// The claim facts the Lead tools read hide the retired entry too.
	code, j := capClaimHTTP(t, h, "seed", old, "darwin/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	_, facts := capFactsHTTP(t, h, j.Claim)
	for _, r := range facts.Runners {
		if r.ID != old || r.Capabilities == nil {
			continue
		}
		for _, e := range r.Capabilities.Entries {
			if e.ID == p.PlatformVerifyEntry {
				t.Fatalf("retired entry projected to claim facts: %+v", r.Capabilities.Entries)
			}
		}
	}
	// The stored registry keeps the report as received: the shared matcher
	// still answers unknown for the retired requirement, so the entry can
	// never satisfy a wait even before projection.
	s.runnersMu.Lock()
	stored := s.runners[old].snap.Capabilities
	s.runnersMu.Unlock()
	if stored == nil || len(stored.Entries) != 1 || stored.Entries[0].ID != p.PlatformVerifyEntry {
		t.Fatalf("stored report was rewritten: %+v", stored)
	}
	if state := p.CapabilityState(stored, &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: p.PlatformVerifyEntry}); state != p.CapabilityUnknown {
		t.Fatalf("retired entry satisfied a wait: %s", state)
	}
}

// Failure path: the combined wait's existing malformed handling is
// preserved — the retired requirement does not bypass the stage or
// validation checks that guard every capability handoff.
func TestLegacyPlatformVerifyWaitMalformedStillRefused1187(t *testing.T) {
	t.Parallel()
	_, _, prj, _, h := capTestServer(t)
	old := nodeID("malformed-mac")
	capHeartbeat(t, h, old, legacyVerifyEntryCaps(t, "darwin/amd64"))
	code, j := capClaimHTTP(t, h, "seed", old, "darwin/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	bad := []p.Result{
		{Status: "wait", Summary: "bad stage", Wait: &p.WaitFailure{Stage: p.WaitStageModelService, Reason: "x", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: p.PlatformVerifyEntry}}},
	}
	for _, r := range bad {
		if w := capResultHTTP(t, h, j.Claim, r); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: expected 422, got %d %s", r.Summary, w.Code, w.Body.String())
		}
	}
	// A legacy combination with an unparsable platform is not a live
	// capability handoff: the whole combination is neutralized instead of
	// permanently failing the chain.
	if w := capResultHTTP(t, h, j.Claim, p.Result{Status: "wait", Summary: "legacy bad platform", Wait: legacyVerifyWaitFailure("x", "not/a/platform")}); w.Code != http.StatusOK {
		t.Fatalf("legacy bad platform: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), prj, j.Issue.ID)
	if err != nil || d.Wait == nil || d.Wait.Capability != nil || d.Wait.Platform != "" {
		t.Fatalf("legacy bad platform wait not neutralized: %+v %v", d.Wait, err)
	}
}
