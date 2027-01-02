package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func capTestServer(t *testing.T) (*Server, *fixture, p.Project, *fakeClock, http.Handler) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	h := s.Handler("exec-secret", "admin", "pass", &deskProbe{})
	return s, f, pr, clock, h
}

func capPlatform(t *testing.T, value string) *p.RunnerPlatform {
	t.Helper()
	plat, ok := p.ParseRunnerPlatform(value)
	if !ok {
		t.Fatalf("platform %q", value)
	}
	return &plat
}

func capReadyLogin(id string) p.ModelLoginCapability {
	return p.ModelLoginCapability{ID: id, State: p.CapabilityReady}
}

func capHeartbeatJSON(t *testing.T, h http.Handler, path, id, started string, caps *p.RunnerCapabilities) *httptest.ResponseRecorder {
	t.Helper()
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: mustTime(t, started), Capabilities: caps}
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", execPath+path, strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer exec-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func capHeartbeat(t *testing.T, h http.Handler, id string, caps *p.RunnerCapabilities) {
	t.Helper()
	if w := capHeartbeatJSON(t, h, "heartbeat-capabilities", id, startedAt, caps); w.Code != http.StatusOK {
		t.Fatalf("heartbeat-capabilities: %d %s", w.Code, w.Body.String())
	}
}

func capPostRaw(t *testing.T, h http.Handler, op, claim, runner, platform, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", execPath+op, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer exec-secret")
	if claim != "" {
		r.Header.Set("X-ClickVibe-Claim", claim)
	}
	if runner != "" {
		r.Header.Set("X-ClickVibe-Runner-ID", runner)
	}
	if platform != "" {
		r.Header.Set(p.ClaimPlatformHeader, platform)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func capClaimHTTP(t *testing.T, h http.Handler, claimKey, runner, platform string) (int, p.Job) {
	t.Helper()
	w := capPostRaw(t, h, p.ClaimAny, claimKey, runner, platform, "{}")
	var j p.Job
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
			t.Fatalf("claim response: %v %s", err, w.Body.String())
		}
	}
	return w.Code, j
}

func capResultHTTP(t *testing.T, h http.Handler, claimKey string, r p.Result) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return capPostRaw(t, h, "result", claimKey, "", "", string(body))
}

func capFactsHTTP(t *testing.T, h http.Handler, claimKey string) (*httptest.ResponseRecorder, p.OnlineCapabilityFacts) {
	t.Helper()
	r := httptest.NewRequest("POST", execPath+"runner-capabilities", strings.NewReader("null"))
	r.Header.Set("Authorization", "Bearer exec-secret")
	r.Header.Set("X-ClickVibe-Claim", claimKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var facts p.OnlineCapabilityFacts
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &facts); err != nil {
			t.Fatalf("runner-capabilities response: %v %s", err, w.Body.String())
		}
	}
	return w, facts
}

func capModelCaps(t *testing.T, platform string, logins ...p.ModelLoginCapability) *p.RunnerCapabilities {
	t.Helper()
	caps := &p.RunnerCapabilities{ModelLogins: logins}
	if platform != "" {
		caps.Platform = capPlatform(t, platform)
	}
	return caps
}

func capStatusJSON(t *testing.T, h http.Handler) (statusView, string) {
	t.Helper()
	return getStatus(t, h)
}

func TestCapabilityHeartbeatStatusAndClaimFacts1064(t *testing.T) {
	t.Parallel()
	_, _, _, clock, h := capTestServer(t)
	a, b := nodeID("cap-a"), nodeID("cap-b")
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("zhipu")))
	capHeartbeat(t, h, b, capModelCaps(t, "darwin/arm64", capReadyLogin("anthropic")))

	v, body := capStatusJSON(t, h)
	if len(v.Runners) != 2 {
		t.Fatalf("runners: %+v", v.Runners)
	}
	for _, r := range v.Runners {
		if !r.Online || r.Capabilities == nil {
			t.Fatalf("online capability missing: %+v", r)
		}
	}
	if strings.Contains(body, "exec-secret") || strings.Contains(body, "pass") {
		t.Fatalf("credential reached status: %s", body)
	}

	code, j := capClaimHTTP(t, h, "req-a", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	if w, _ := capFactsHTTP(t, h, "invalid"); w.Code == http.StatusOK || strings.Contains(w.Body.String(), "zhipu") {
		t.Fatalf("invalid claim must not read live capabilities: %d %s", w.Code, w.Body.String())
	}
	w, facts := capFactsHTTP(t, h, j.Claim)
	if w.Code != http.StatusOK || facts.Runners == nil || len(facts.Runners) != 2 {
		t.Fatalf("facts: %d %+v %s", w.Code, facts, w.Body.String())
	}
	if err := facts.Validate(); err != nil {
		t.Fatalf("facts validate: %v", err)
	}
	if facts.Runners[0].ID != a || facts.Runners[0].Capabilities == nil || facts.Runners[0].Capabilities.ModelLogins[0].ID != "zhipu" {
		t.Fatalf("facts do not mirror status: %+v", facts.Runners)
	}

	// Offline records disappear from both the live facts endpoint and the
	// status capability view; the old capability never reads as current.
	clock.Add(runnerOfflineAfter)
	if _, body = capStatusJSON(t, h); strings.Contains(body, "zhipu") || strings.Contains(body, "anthropic") {
		t.Fatalf("offline stale capability leaked into status: %s", body)
	}
	v, _ = capStatusJSON(t, h)
	for _, r := range v.Runners {
		if r.Online || r.Capabilities != nil {
			t.Fatalf("offline runner kept current capability: %+v", r)
		}
	}
	w, facts = capFactsHTTP(t, h, j.Claim)
	if w.Code != http.StatusOK || facts.Runners == nil || len(facts.Runners) != 0 || !strings.Contains(w.Body.String(), `"runners":[]`) {
		t.Fatalf("offline facts must be a confirmed empty list: %d %s", w.Code, w.Body.String())
	}
}

func TestCapabilityHeartbeatCompatibilityValidationAndRedaction1064(t *testing.T) {
	t.Parallel()
	_, _, _, _, h := capTestServer(t)
	a := nodeID("compat")
	// Plain heartbeat remains compatible and keeps an omitted capability
	// block unknown for an older Runner.
	if w := capHeartbeatJSON(t, h, "heartbeat", a, startedAt, nil); w.Code != http.StatusOK {
		t.Fatalf("plain heartbeat: %d %s", w.Code, w.Body.String())
	}
	v, raw := capStatusJSON(t, h)
	if len(v.Runners) != 1 || v.Runners[0].Capabilities != nil || strings.Contains(raw, "capabilities") {
		t.Fatalf("legacy heartbeat capabilities: %s", raw)
	}

	caps := capModelCaps(t, "linux/amd64", capReadyLogin("zhipu"))
	capHeartbeat(t, h, a, caps)
	// A same-process legacy beat without capabilities preserves the last
	// real report instead of erasing it.
	if w := capHeartbeatJSON(t, h, "heartbeat", a, startedAt, nil); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	v, _ = capStatusJSON(t, h)
	if v.Runners[0].Capabilities == nil || len(v.Runners[0].Capabilities.ModelLogins) != 1 {
		t.Fatalf("plain heartbeat erased reported capability: %+v", v.Runners[0])
	}
	// A plain heartbeat from a new process clears the old process report.
	if w := capHeartbeatJSON(t, h, "heartbeat", a, "2026-12-20T00:01:00Z", nil); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	v, _ = capStatusJSON(t, h)
	if v.Runners[0].Capabilities != nil {
		t.Fatalf("new process inherited old capabilities: %+v", v.Runners[0])
	}

	// Malformed capability blocks are refused without storing or echoing.
	bad := []string{
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"platform":{"goos":"Linux","goarch":"amd64"}}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"model_logins":[{"id":"zhipu","state":"maybe"}]}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"model_logins":[{"id":"zhipu","state":"ready"},{"id":"zhipu","state":"ready"}]}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"intake":{"state":"ready","reason":"ghp_secretvalue"}}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"model_logins":[{"id":"ghp_secretvalue","state":"ready"}]}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"model_logins":[{"id":"anthropic","state":"unknown"}]}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"model_logins":[{"id":"anthropic","state":"unavailable","reason":"probe-failed"}]}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"entries":[{"id":"intake","state":"ready"}]}}`,
		`{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"entries":[{"id":"platform-verify","state":"ready"},{"id":"platform-verify","state":"ready"}]}}`,
	}
	for _, body := range bad {
		r := httptest.NewRequest("POST", execPath+"heartbeat-capabilities", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer exec-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), "ghp_secretvalue") {
			t.Fatalf("invalid capability report: %d %s", w.Code, w.Body.String())
		}
	}
	// Credentials are refused even when they happen to form a valid id.
	secretBody := fmt.Sprintf(`{"id":%q,"capacity":1,"active":0,"version":"dev","started_at":%q,"capabilities":{"model_logins":[{"id":"exec-secret","state":"ready"}]}}`, a, startedAt)
	r := httptest.NewRequest("POST", execPath+"heartbeat-capabilities", strings.NewReader(secretBody))
	r.Header.Set("Authorization", "Bearer exec-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), "exec-secret") {
		t.Fatalf("credential-bearing capability report: %d %s", w.Code, w.Body.String())
	}
}

func TestCapabilityHTTPHandoffSamePlatformPreservesProgress1064(t *testing.T) {
	t.Parallel()
	_, _, pr, clock, h := capTestServer(t)
	a, b, c := nodeID("weak"), nodeID("strong"), nodeID("other")
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("zhipu")))
	capHeartbeat(t, h, b, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	capHeartbeat(t, h, c, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))

	code, j := capClaimHTTP(t, h, "first", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" || j.Issue.ID != "opaque" {
		t.Fatalf("initial claim: %d %+v", code, j)
	}
	// Save real development progress under the first Runner's lease.
	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "feature.txt", "saved before handoff\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	upload := progressUploadFor(t, j, meta, version, "")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
	if w.Code != http.StatusOK {
		t.Fatalf("progress save: %d %q", w.Code, w.Body)
	}

	reason := "需要 zhipu 模型登录完成原生验收"
	res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
		Stage:      p.WaitStagePlatform,
		Platform:   "linux/amd64",
		Reason:     reason,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
	}}
	if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
		t.Fatalf("wait result: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Wait == nil || d.Wait.Capability == nil || d.Wait.Capability.ID != "anthropic" || d.Wait.Platform != "linux/amd64" || d.Wait.Stage != p.WaitStagePlatform {
		t.Fatalf("persisted capability wait wrong: %+v %v", d.Wait, err)
	}

	// After the normal backoff the non-matching same-platform Runner must
	// not re-claim; it has no anthropic capability.
	now := d.Wait.Next.Add(time.Second)
	clock.cur = now
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("zhipu")))
	capHeartbeat(t, h, b, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	capHeartbeat(t, h, c, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	if code, got := capClaimHTTP(t, h, "retry-a", a, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
		t.Fatalf("incapable Runner re-claimed: %d %+v", code, got)
	}
	// A matching same-platform Runner receives the exact issue and the
	// saved progress.
	code, next := capClaimHTTP(t, h, "retry-b", b, "linux/amd64")
	if code != http.StatusOK || next.Claim == "" || next.Issue.ID != j.Issue.ID {
		t.Fatalf("capable Runner did not receive handoff: %d %+v", code, next)
	}
	if next.NativeCheck != reason {
		t.Fatalf("handoff reason lost: %q", next.NativeCheck)
	}
	if next.Progress == nil || next.Progress.Version != version {
		t.Fatalf("saved progress lost across handoff: %+v", next.Progress)
	}
	// While the matching Runner holds the live lease no other Runner may
	// steal or duplicate the running work, even with the same capability.
	if code, got := capClaimHTTP(t, h, "steal-c", c, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
		t.Fatalf("running lease was stolen: %d %+v", code, got)
	}
	if code, got := capClaimHTTP(t, h, "steal-a", a, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
		t.Fatalf("running lease was duplicated: %d %+v", code, got)
	}
}

func TestCapabilityWaitFactsTransitionAndNoFallback1064(t *testing.T) {
	t.Parallel()
	s, _, pr, clock, h := capTestServer(t)
	a, b := nodeID("missing"), nodeID("ready")
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("zhipu")))
	code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	reason := "需要 anthropic 模型登录验收"
	res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
		Stage:      p.WaitStagePlatform,
		Platform:   "linux/amd64",
		Reason:     reason,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
	}}
	if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
		t.Fatalf("wait: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Wait == nil {
		t.Fatal(d.Wait, err)
	}
	// Unknown/missing field is not absence: never claim the fleet lacks it.
	it, err := s.Item(t.Context(), pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(it.Detail, "anthropic") || !strings.Contains(it.Detail, "未知") ||
		strings.Contains(it.Detail, "所有在线 Runner 均明确不具备") || strings.Contains(it.Detail, "流转无法解决") {
		t.Fatalf("unknown capability rendered as absence: %q", it.Detail)
	}
	// A ready same-platform Runner updates the current explanation without
	// rewriting the persisted wait evidence.
	capHeartbeat(t, h, b, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	it, _ = s.Item(t.Context(), pr.Name, j.Issue.ID)
	if !strings.Contains(it.Detail, "已就绪") || strings.Contains(it.Detail, b) || strings.Contains(it.Detail, "未知") {
		t.Fatalf("ready Runner not shown in current explanation: %q", it.Detail)
	}
	d2, _ := readDecision(t.Context(), pr, j.Issue.ID)
	if d2.Wait.Reason != reason || d2.Wait.Capability == nil || d2.Wait.Capability.ID != "anthropic" {
		t.Fatalf("saved wait evidence was rewritten: %+v", d2.Wait)
	}
	// After the old 2-minute platform preference window the wait still does
	// not fall back to a non-matching Runner.
	clock.cur = d.Wait.Next.Add(3 * time.Minute)
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("zhipu")))
	capHeartbeat(t, h, b, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	if code, got := capClaimHTTP(t, h, "late-a", a, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
		t.Fatalf("capability wait fell back after preference window: %d %+v", code, got)
	}
	code, got := capClaimHTTP(t, h, "late-b", b, "linux/amd64")
	if code != http.StatusOK || got.Claim == "" || got.Issue.ID != j.Issue.ID {
		t.Fatalf("matching Runner did not take handoff after wait: %d %+v", code, got)
	}
}

func TestCapabilityWaitUnknownOfflineAndPlatformLimited1064(t *testing.T) {
	t.Parallel()
	s, _, pr, clock, h := capTestServer(t)
	legacy := nodeID("legacy")
	// Legacy Runner: plain heartbeat with no capability block.
	if w := capHeartbeatJSON(t, h, "heartbeat", legacy, startedAt, nil); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	code, j := capClaimHTTP(t, h, "seed-legacy", legacy, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("legacy claim: %d %+v", code, j)
	}
	reason := "需验证平台命令"
	res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
		Stage:      p.WaitStagePlatform,
		Reason:     reason,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "intake"},
	}}
	if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
		t.Fatalf("capability-only wait: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Wait == nil || d.Wait.Platform != "" || d.Wait.Capability == nil || d.Wait.Stage != p.WaitStagePlatform {
		t.Fatalf("platformless capability wait: %+v %v", d.Wait, err)
	}
	it, _ := s.Item(t.Context(), pr.Name, j.Issue.ID)
	if !strings.Contains(it.Detail, "未上报能力") || strings.Contains(it.Detail, "均明确不具备") {
		t.Fatalf("legacy unknown wording wrong: %q", it.Detail)
	}
	clock.cur = d.Wait.Next.Add(time.Second)
	capHeartbeatJSON(t, h, "heartbeat", legacy, startedAt, nil)
	if code, got := capClaimHTTP(t, h, "legacy-retry", legacy, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
		t.Fatalf("legacy unknown Runner satisfied capability: %d %+v", code, got)
	}

	// Explicit platform filter: a capable Runner on another platform is
	// shown as limited by the filter, not as fleet-wide absence.
	a := nodeID("filter-missing")
	capHeartbeat(t, h, a, capModelCaps(t, "darwin/arm64", capReadyLogin("anthropic")))
	// Re-arm a platform-narrowed capability wait on a fresh issue claim by
	// an eligible Runner; start from the still-due wait by making it match.
	// Use a second server/issue is unnecessary: report capability ready on
	// darwin and narrow the persisted requirement's platform directly via a
	// fresh Team result is impossible without claim, so verify the helper
	// projection and claim gate on a fresh fixture below.
	entries := s.onlineCapabilityEntries()
	req := p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"}
	status := capabilityWaitStatus(entries, req, "linux/amd64")
	if strings.Contains(status, a) || !strings.Contains(status, "已具备所需能力") || !strings.Contains(status, "不在指定平台 linux/amd64") {
		t.Fatalf("platform-limited status wrong: %q", status)
	}
	if strings.Contains(status, "均明确不具备") || strings.Contains(status, "流转无法解决") {
		t.Fatalf("platform-limited rendered as absence: %q", status)
	}
	// Target platform with no online Runner and no capable Runner elsewhere
	// reports the concrete platform-offline reason, never fleet absence.
	offlineEntries := []onlineCapabilityEntry{{ID: a, Platform: "darwin/arm64", Capabilities: capModelCaps(t, "darwin/arm64")}}
	status = capabilityWaitStatus(offlineEntries, req, "windows/amd64")
	if !strings.Contains(status, "windows/amd64") || !strings.Contains(status, "没有在线 Runner") ||
		strings.Contains(status, "流转无法解决") {
		t.Fatalf("target platform offline wording wrong: %q", status)
	}
}

func TestCapabilityWaitPreservesRequirementAcrossClaimFailures1064(t *testing.T) {
	t.Parallel()
	for _, fail := range []string{"blocker", "transient"} {
		t.Run(fail, func(t *testing.T) {
			s, f, pr, clock, h := capTestServer(t)
			a := nodeID("runner-" + fail)
			caps := capModelCaps(t, "linux/amd64", capReadyLogin("anthropic"))
			capHeartbeat(t, h, a, caps)
			code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
			if code != http.StatusOK || j.Claim == "" {
				t.Fatalf("claim: %d %+v", code, j)
			}
			reason := "requires anthropic"
			res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
				Stage:      p.WaitStagePlatform,
				Platform:   "linux/amd64",
				Reason:     reason,
				Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
			}}
			if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
				t.Fatalf("wait: %d %s", w.Code, w.Body.String())
			}
			d, _ := readDecision(t.Context(), pr, j.Issue.ID)
			clock.cur = d.Wait.Next.Add(time.Second)
			capHeartbeat(t, h, a, caps)
			if fail == "blocker" {
				f.mu.Lock()
				f.issues[0].OpenBlockers = []string{"other#1"}
				f.mu.Unlock()
			} else {
				s.hosts[pr.Name] = &transientGetHost{fixture: f}
				f.mu.Lock()
				f.failGet = 1
				f.mu.Unlock()
			}
			code, got := capClaimHTTP(t, h, "try-fail", a, "linux/amd64")
			if code != http.StatusNoContent || got.Claim != "" {
				t.Fatalf("failed claim unexpectedly dispatched: %d %+v", code, got)
			}
			d, err := readDecision(t.Context(), pr, j.Issue.ID)
			if err != nil || d.Wait == nil || d.Wait.Capability == nil || d.Wait.Capability.ID != "anthropic" || d.Wait.Platform != "linux/amd64" {
				t.Fatalf("capability requirement lost after %s: %+v %v", fail, d.Wait, err)
			}
			if fail == "transient" {
				// The persisted cause is this actual claim failure, not the
				// stale wait reason (#1064).
				if strings.TrimSpace(d.Wait.Reason) == "" || strings.Contains(d.Wait.Reason, reason) {
					t.Fatalf("transient claim failure must carry its own diagnosis: %q", d.Wait.Reason)
				}
			}
			// Restore the environment; the due retry is still restricted to
			// the matching capability before the next lease is admitted.
			f.mu.Lock()
			f.issues[0].OpenBlockers = nil
			f.mu.Unlock()
			clock.cur = d.Wait.Next.Add(time.Second)
			capHeartbeat(t, h, a, caps)
			code, got = capClaimHTTP(t, h, "try-ok", a, "linux/amd64")
			if code != http.StatusOK || got.Claim == "" || got.Issue.ID != j.Issue.ID {
				t.Fatalf("matching retry did not dispatch: %d %+v", code, got)
			}
		})
	}
}

func TestCapabilityAdmitPreparedRechecksLiveFacts1064(t *testing.T) {
	t.Parallel()
	s, _, pr, clock, h := capTestServer(t)
	a := nodeID("recheck")
	caps := capModelCaps(t, "linux/amd64", capReadyLogin("anthropic"))
	capHeartbeat(t, h, a, caps)
	code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	reason := "requires anthropic"
	res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
		Stage:      p.WaitStagePlatform,
		Platform:   "linux/amd64",
		Reason:     reason,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
	}}
	if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	d, _ := readDecision(t.Context(), pr, j.Issue.ID)
	clock.cur = d.Wait.Next.Add(time.Second)
	capHeartbeat(t, h, a, caps)
	ctx := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: a}), "linux/amd64")
	// Prepare a lease-free job shape; the first admit must fail after the
	// live capability fact changed before the lease write.
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("zhipu")))
	job := p.Job{Claim: "prepared-claim", Project: pr, Issue: j.Issue}
	if err := s.admitPrepared(ctx, job, d.revision, "", j.Base); err != errClaimLost {
		t.Fatalf("admitPrepared accepted changed capability: %v", err)
	}
	if s.owner(pr.Name, j.Issue.ID) != "" {
		t.Fatal("failed capability recheck still wrote a lease")
	}
	// Restoring the ready fact admits the same prepared candidate.
	capHeartbeat(t, h, a, caps)
	if err := s.admitPrepared(ctx, job, d.revision, "", j.Base); err != nil {
		t.Fatalf("ready recheck did not admit: %v", err)
	}
	if s.owner(pr.Name, j.Issue.ID) != "prepared-claim" {
		t.Fatalf("lease owner: %q", s.owner(pr.Name, j.Issue.ID))
	}
}

func TestCapabilityWaitStorageCompatibility1064(t *testing.T) {
	t.Parallel()
	// Legacy persisted wait JSON has no capability field and decodes as a
	// normal platform wait.
	var legacy extWait
	if err := json.Unmarshal([]byte(`{"platform":"linux/amd64","kind":"model","stage":"platform","reason":"native","count":1}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Capability != nil || legacy.Platform != "linux/amd64" || legacy.Stage != p.WaitStagePlatform {
		t.Fatalf("legacy wait decode: %+v", legacy)
	}
	w := &extWait{Platform: "linux/amd64", Kind: "model", Stage: p.WaitStagePlatform, Reason: "need", Count: 1,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"}}
	raw, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back extWait
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Capability == nil || *back.Capability != *w.Capability {
		t.Fatalf("capability wait round-trip: %s -> %+v", raw, back)
	}

	// The persisted decision keeps the requirement across a Server restart.
	s, _, pr, clock, h := capTestServer(t)
	a := nodeID("store")
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	reason := "requires anthropic"
	res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
		Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: reason,
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
	}}
	if wr := capResultHTTP(t, h, j.Claim, res); wr.Code != http.StatusOK {
		t.Fatal(wr.Code, wr.Body.String())
	}
	s2 := restart(t, s, pr)
	s2.now = clock.Now
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Wait == nil || d.Wait.Capability == nil || d.Wait.Capability.ID != "anthropic" {
		t.Fatalf("restart lost capability wait: %+v %v", d.Wait, err)
	}
}

func TestCapabilityWaitResultValidation1064(t *testing.T) {
	t.Parallel()
	_, _, _, _, h := capTestServer(t)
	a := nodeID("validate")
	capHeartbeat(t, h, a, capModelCaps(t, "linux/amd64", capReadyLogin("anthropic")))
	code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	bad := []p.Result{
		{Status: "wait", Summary: "bad kind", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: "x", Capability: &p.CapabilityRequirement{Kind: "platform", ID: "x"}}},
		{Status: "wait", Summary: "bad id", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: "x", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "Bad/ID"}}},
		{Status: "wait", Summary: "bad platform", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "not/platform/x", Reason: "x", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "intake"}}},
		{Status: "wait", Summary: "bad stage", Wait: &p.WaitFailure{Stage: p.WaitStageModelService, Platform: "linux/amd64", Reason: "x", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "intake"}}},
		{Status: "wait", Summary: "untrusted provider", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: "x", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "custom"}}},
		{Status: "wait", Summary: "untrusted entry", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: "x", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "custom-entry"}}},
	}
	for _, r := range bad {
		if w := capResultHTTP(t, h, j.Claim, r); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: expected 422, got %d %s", r.Summary, w.Code, w.Body.String())
		}
	}
	// The invalid attempts left the live lease and decision untouched.
	if _, err := sNowLease(t, h, j.Claim); err != nil {
		t.Fatal(err)
	}
}

func TestCapabilityMissingUnknownAndEntryFlow1064(t *testing.T) {
	t.Parallel()
	// Confirmed missing: every online Runner explicitly reports unavailable
	// (concluded states carry no reason in the refined protocol).
	t.Run("confirmed-missing", func(t *testing.T) {
		s, _, pr, clock, h := capTestServer(t)
		a, b := nodeID("unavail-a"), nodeID("unavail-b")
		capsA := &p.RunnerCapabilities{Platform: capPlatform(t, "linux/amd64"), ModelLogins: []p.ModelLoginCapability{{ID: "anthropic", State: p.CapabilityUnavailable}}}
		capsB := &p.RunnerCapabilities{Platform: capPlatform(t, "linux/amd64"), ModelLogins: []p.ModelLoginCapability{{ID: "anthropic", State: p.CapabilityUnavailable}}}
		capHeartbeat(t, h, a, capsA)
		code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
		if code != http.StatusOK || j.Claim == "" {
			t.Fatalf("claim: %d %+v", code, j)
		}
		capHeartbeat(t, h, b, capsB)
		reason := "requires anthropic"
		res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
			Stage: p.WaitStagePlatform, Reason: reason,
			Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
		}}
		if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
			t.Fatalf("wait: %d %s", w.Code, w.Body.String())
		}
		d, _ := readDecision(t.Context(), pr, j.Issue.ID)
		clock.cur = d.Wait.Next.Add(time.Second)
		capHeartbeat(t, h, a, capsA)
		capHeartbeat(t, h, b, capsB)
		it, err := s.Item(t.Context(), pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(it.Detail, "所有在线 Runner 均明确不具备所需能力") || !strings.Contains(it.Detail, "流转无法解决") {
			t.Fatalf("confirmed missing not rendered as such: %q", it.Detail)
		}
		if strings.Contains(it.Detail, "未知") {
			t.Fatalf("confirmed missing mislabeled unknown: %q", it.Detail)
		}
		if code, got := capClaimHTTP(t, h, "unavail-retry", a, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
			t.Fatalf("unavailable Runner claimed: %d %+v", code, got)
		}
	})

	// Probe failure/unsupported is unknown: name the concrete fixed reason
	// and never claim fleet-wide absence.
	t.Run("probe-unknown", func(t *testing.T) {
		s, _, pr, clock, h := capTestServer(t)
		a := nodeID("probe-failed")
		caps := &p.RunnerCapabilities{
			Platform: capPlatform(t, "linux/amd64"),
			ModelLogins: []p.ModelLoginCapability{{
				ID: "anthropic", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed,
			}},
			Intake: &p.IntakeCapability{State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported},
		}
		capHeartbeat(t, h, a, caps)
		code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
		if code != http.StatusOK || j.Claim == "" {
			t.Fatalf("claim: %d %+v", code, j)
		}
		reason := "requires anthropic"
		res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
			Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: reason,
			Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
		}}
		if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
			t.Fatalf("wait: %d %s", w.Code, w.Body.String())
		}
		d, _ := readDecision(t.Context(), pr, j.Issue.ID)
		clock.cur = d.Wait.Next.Add(time.Second)
		capHeartbeat(t, h, a, caps)
		it, _ := s.Item(t.Context(), pr.Name, j.Issue.ID)
		if !strings.Contains(it.Detail, "probe-failed") || !strings.Contains(it.Detail, "不判定为缺失") ||
			strings.Contains(it.Detail, "均明确不具备") || strings.Contains(it.Detail, "流转无法解决") {
			t.Fatalf("probe-failed wording wrong: %q", it.Detail)
		}
		entries := s.onlineCapabilityEntries()
		status := capabilityWaitStatus(entries, p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "intake"}, "")
		if !strings.Contains(status, "probe-unsupported") || strings.Contains(status, "均明确不具备") {
			t.Fatalf("probe-unsupported wording wrong: %q", status)
		}
		if code, got := capClaimHTTP(t, h, "unknown-retry", a, "linux/amd64"); code != http.StatusNoContent || got.Claim != "" {
			t.Fatalf("unknown Runner claimed: %d %+v", code, got)
		}
	})

	// Entry/platform-verify is retired (#1187): the old combined wait is
	// accepted but neutralized — the empty probe never gates a claim again,
	// and after the wait comes due any eligible Runner takes the handoff,
	// whether or not it still reports the retired entry.
	t.Run("entry-platform-verify", func(t *testing.T) {
		s, _, pr, clock, h := capTestServer(t)
		a, b := nodeID("entry-none"), nodeID("entry-ready")
		capsA := capModelCaps(t, "linux/amd64", capReadyLogin("zhipu"))
		capsB := &p.RunnerCapabilities{Platform: capPlatform(t, "linux/amd64"), Entries: []p.EntryCapability{{ID: "platform-verify", State: p.CapabilityReady}}}
		capHeartbeat(t, h, a, capsA)
		code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
		if code != http.StatusOK || j.Claim == "" {
			t.Fatalf("claim: %d %+v", code, j)
		}
		capHeartbeat(t, h, b, capsB)
		reason := "native platform-verify entry required"
		res := p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{
			Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: reason,
			Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "platform-verify"},
		}}
		if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
			t.Fatalf("wait: %d %s", w.Code, w.Body.String())
		}
		d, _ := readDecision(t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Capability != nil || d.Wait.Platform != "" {
			t.Fatalf("retired combined wait not neutralized: %+v", d.Wait)
		}
		it, _ := s.Item(t.Context(), pr.Name, j.Issue.ID)
		if strings.Contains(it.Detail, "所需能力：入口") || strings.Contains(it.Detail, "限定平台") {
			t.Fatalf("retired entry still rendered: %q", it.Detail)
		}
		clock.cur = d.Wait.Next.Add(time.Second)
		capHeartbeat(t, h, a, capsA)
		capHeartbeat(t, h, b, capsB)
		// The Runner without the retired entry is no longer excluded.
		code, got := capClaimHTTP(t, h, "entry-a", a, "linux/amd64")
		if code != http.StatusOK || got.Claim == "" || got.Issue.ID != j.Issue.ID {
			t.Fatalf("retired entry still gated the claim: %d %+v", code, got)
		}
	})
}

func sNowLease(t *testing.T, h http.Handler, claim string) (p.Job, error) {
	t.Helper()
	w := capPostRaw(t, h, "base", claim, "", "", "null")
	if w.Code != http.StatusOK {
		return p.Job{}, fmt.Errorf("lease not live: %d %s", w.Code, w.Body.String())
	}
	return p.Job{}, nil
}

func TestCapabilityLegacyCarryExpiresIndependently1064(t *testing.T) {
	t.Parallel()
	_, _, _, clock, h := capTestServer(t)
	a := nodeID("carry")
	caps := capModelCaps(t, "linux/amd64", capReadyLogin("openai"))
	capHeartbeat(t, h, a, caps)
	// A same-process legacy beat inside the carry window keeps the last
	// real report.
	if w := capHeartbeatJSON(t, h, "heartbeat", a, startedAt, nil); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	v, _ := capStatusJSON(t, h)
	if v.Runners[0].Capabilities == nil || !v.Runners[0].Online {
		t.Fatalf("carry dropped before its expiry point: %+v", v.Runners[0])
	}
	// Past the independent expiry point, beats that cannot carry a block
	// must not extend the old observation: the state returns to unknown
	// while liveness (platform-only behavior) is untouched.
	clock.Add(capabilityCarryTTL + time.Second)
	if w := capHeartbeatJSON(t, h, "heartbeat", a, startedAt, nil); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	v, _ = capStatusJSON(t, h)
	if v.Runners[0].Capabilities != nil || !v.Runners[0].Online {
		t.Fatalf("legacy carry extended expired capabilities: %+v", v.Runners[0])
	}
	// A fresh real report revives the block and its expiry point again.
	capHeartbeat(t, h, a, caps)
	v, _ = capStatusJSON(t, h)
	if v.Runners[0].Capabilities == nil {
		t.Fatalf("fresh report did not store capabilities: %+v", v.Runners[0])
	}
}

func TestCapabilityWaitDisplayCountsAndExpiredNext1064(t *testing.T) {
	t.Parallel()
	s, _, pr, clock, h := capTestServer(t)
	a := nodeID("ready-one")
	caps := capModelCaps(t, "linux/amd64", capReadyLogin("anthropic"))
	capHeartbeat(t, h, a, caps)
	code, j := capClaimHTTP(t, h, "seed", a, "linux/amd64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	res := p.Result{Status: "wait", Summary: "requires anthropic", Wait: &p.WaitFailure{
		Stage:      p.WaitStagePlatform,
		Platform:   "linux/amd64",
		Reason:     "requires anthropic",
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"},
	}}
	if w := capResultHTTP(t, h, j.Claim, res); w.Code != http.StatusOK {
		t.Fatalf("wait: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	w := d.Wait
	if w == nil || w.Capability == nil {
		t.Fatalf("no capability wait: %+v", w)
	}
	text := s.capabilityWaitText(w)
	if strings.Contains(text, a) {
		t.Fatalf("public wait text must not name Runner IDs: %q", text)
	}
	if !strings.Contains(text, "领取条件") || !strings.Contains(text, "实际领取结果") {
		t.Fatalf("ready wording must stay subject to claim conditions: %q", text)
	}
	if !strings.Contains(text, "将于") {
		t.Fatalf("future retry point must be stated: %q", text)
	}
	if summary := s.capabilityWaitSummary(w); strings.Contains(summary, a) {
		t.Fatalf("audit summary must not name Runner IDs: %q", summary)
	}
	// After the retry point has passed, no past instant is presented as a
	// future retry; the wording states the fact-change path instead.
	clock.cur = w.Next.Add(time.Second)
	expired := s.capabilityWaitText(w)
	if strings.Contains(expired, "将于") || strings.Contains(expired, a) {
		t.Fatalf("expired wait must not show a past retry time or IDs: %q", expired)
	}
	if !strings.Contains(expired, "事实变化") || !strings.Contains(expired, "实际领取结果") {
		t.Fatalf("expired wait must state the fact-change path: %q", expired)
	}
}

// With an explicit platform, a target-platform Runner that is clearly
// unavailable plus a platform-unknown Runner must not render as either
// "the target platform's status is unknown" (misattributing the
// platform-unknown record to target Runners) or as a scoped absence
// (the platform-unknown Runner cannot be excluded).
func TestCapabilityWaitStatusTargetUnknownPlatformNotMisattributed1064(t *testing.T) {
	t.Parallel()
	req := p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "zhipu"}
	entries := []onlineCapabilityEntry{
		{ID: "target-a", Platform: "linux/amd64", Capabilities: capModelCaps(t, "linux/amd64", p.ModelLoginCapability{ID: "zhipu", State: p.CapabilityUnavailable})},
		{ID: "unknown-plat", Platform: "", Capabilities: capModelCaps(t, "", p.ModelLoginCapability{ID: "zhipu", State: p.CapabilityUnavailable})},
	}
	status := capabilityWaitStatus(entries, req, "linux/amd64")
	if strings.Contains(status, "状态未知") || strings.Contains(status, "均明确不具备所需能力，当前限定平台内流转无法解决") {
		t.Fatalf("target unavailable plus platform-unknown misstated: %q", status)
	}
	if !strings.Contains(status, "均明确不具备所需能力") || !strings.Contains(status, "平台未知") || !strings.Contains(status, "不判定为缺失") {
		t.Fatalf("target unavailable plus platform-unknown wording wrong: %q", status)
	}
	// Without the platform-unknown record the scoped absence stands.
	entries = entries[:1]
	status = capabilityWaitStatus(entries, req, "linux/amd64")
	if !strings.Contains(status, "均明确不具备所需能力，当前限定平台内流转无法解决") {
		t.Fatalf("pure target absence wording wrong: %q", status)
	}
}

// The online capability facts pass the same platform fact status and
// dispatch already use: a Runner whose capability block omits its platform
// but whose claim recorded an effective one carries that platform in the
// view; a Runner with no capability block at all stays untouched (its
// block is only cloned when it exists).
func TestCapabilityFactsCarryEffectiveClaimPlatform1064(t *testing.T) {
	s, _, _, _, h := capTestServer(t)
	a := nodeID("claim-plat")
	// Capability block without a platform field.
	capHeartbeat(t, h, a, capModelCaps(t, "", capReadyLogin("zhipu")))
	if code, j := capClaimHTTP(t, h, "seed-plat", a, "linux/amd64"); code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	facts := s.onlineCapabilityFacts()
	if len(facts.Runners) != 1 || facts.Runners[0].ID != a {
		t.Fatalf("facts runners: %+v", facts.Runners)
	}
	caps := facts.Runners[0].Capabilities
	if caps == nil || caps.Platform == nil || caps.Platform.String() != "linux/amd64" {
		t.Fatalf("effective claim platform missing from the facts: %+v", caps)
	}
	// The filled platform is a clone: mutating it must not touch the
	// registry's stored snapshot.
	caps.Platform = capPlatform(t, "darwin/arm64")
	if again := s.onlineCapabilityFacts(); again.Runners[0].Capabilities.Platform.String() != "linux/amd64" {
		t.Fatalf("facts platform fill mutated the stored snapshot: %+v", again.Runners[0].Capabilities)
	}
}

// When no target-platform Runner is online but a platform-unknown Runner
// is, the wait status names that Runner's concrete unknown reason (e.g.
// probe-failed) — never the target-platform reason list, which is empty
// here and would degrade the wording to a bare "能力状态未知".
func TestCapabilityWaitStatusPlatformUnknownOnlyNamesConcreteReason1064(t *testing.T) {
	t.Parallel()
	req := p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "zhipu"}
	entries := []onlineCapabilityEntry{
		{ID: "unknown-plat", Platform: "", Capabilities: capModelCaps(t, "", p.ModelLoginCapability{
			ID: "zhipu", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed,
		})},
	}
	status := capabilityWaitStatus(entries, req, "linux/amd64")
	if !strings.Contains(status, "存在平台未知的在线 Runner") ||
		!strings.Contains(status, "平台未知且探测失败(probe-failed)") ||
		!strings.Contains(status, "不判定为缺失") {
		t.Fatalf("platform-unknown-only wording lost the concrete reason: %q", status)
	}
	if strings.Contains(status, "能力状态未知（") {
		t.Fatalf("platform-unknown-only wording must not fall back to the bare unknown text: %q", status)
	}
}
