package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func runtimeOfflineRunner(t *testing.T, s *Server, id string) {
	t.Helper()
	s.runnersMu.Lock()
	defer s.runnersMu.Unlock()
	rec := s.runners[id]
	rec.lastSeen = s.now().Add(-runnerOfflineAfter - time.Second)
	s.runners[id] = rec
}

func runtimeOnlineRunner(t *testing.T, s *Server, id string) {
	t.Helper()
	s.runnersMu.Lock()
	defer s.runnersMu.Unlock()
	rec := s.runners[id]
	rec.lastSeen = s.now()
	s.runners[id] = rec
}

func runtimeFactFor(t *testing.T, s *Server, project string, scope RuntimeCapabilityScope) RuntimeCapabilityFact {
	t.Helper()
	fact, err := s.RuntimeCapability(project, scope)
	if err != nil {
		t.Fatalf("RuntimeCapability(%s): %v", project, err)
	}
	return fact
}

func runtimeRequirementByID(fact RuntimeCapabilityFact, identity string) (RuntimeCapabilityRequirement, bool) {
	for _, r := range fact.Requirements {
		if r.Identity == identity {
			return r, true
		}
	}
	return RuntimeCapabilityRequirement{}, false
}

func runtimeDiagnosticFor(diags []RuntimeCapabilityDiagnostic, identity string, reason RuntimeCapabilityReason) (RuntimeCapabilityDiagnostic, bool) {
	for _, d := range diags {
		if (identity == "" || d.Identity == identity) && d.Reason == reason {
			return d, true
		}
	}
	return RuntimeCapabilityDiagnostic{}, false
}

// TestRuntimeCapabilityModelMatchReasons1085 pins the structured form of the
// reused #1082 CLI → model matcher: every failure carries a stable reason
// code, an optional fixed protocol cause, and the exact bounded message the
// config-time gate already uses; unknown facts never satisfy.
func TestRuntimeCapabilityModelMatchReasons1085(t *testing.T) {
	t.Parallel()
	available := &p.CLIToolObservation{
		Name: p.CLIToolCodex, State: p.ObservationAvailable,
		Auth:    &p.CLIToolAuth{State: p.AuthConfigured},
		Sandbox: &p.SandboxObservation{State: p.ObservationAvailable},
	}
	catalog := func(models ...string) []p.CLIModels {
		return []p.CLIModels{{CLI: p.CLIToolCodex, Models: models}}
	}
	need := &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}

	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{}, need); ok || fail.Reason != RuntimeCapabilityReasonCLIUnknown || fail.State != p.CapabilityUnknown || fail.Message != "未上报 CLI codex 的探测结果（旧 Runner 或探针未完成）" {
		t.Fatalf("missing CLI observation: ok=%v fail=%+v", ok, fail)
	}
	if ok, fail := modelCapabilityFailure(nil, need); ok || fail.Reason != RuntimeCapabilityReasonCLIUnknown {
		t.Fatalf("nil capabilities: ok=%v fail=%+v", ok, fail)
	}

	unavailable := *available
	unavailable.State = p.ObservationUnavailable
	unavailable.Reason = p.CLIReasonSandboxRefused
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{unavailable}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonCLIUnavailable || fail.Cause != p.CLIReasonSandboxRefused || fail.State != p.ObservationUnavailable ||
		fail.Message != "CLI codex 不可用（sandbox-refused）" {
		t.Fatalf("unavailable CLI: ok=%v fail=%+v", ok, fail)
	}

	unknownCLI := *available
	unknownCLI.State = p.ObservationUnknown
	unknownCLI.Reason = p.CapabilityReasonProbeFailed
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{unknownCLI}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonCLIUnknown || fail.Cause != p.CapabilityReasonProbeFailed || fail.State != p.ObservationUnknown {
		t.Fatalf("unknown CLI: ok=%v fail=%+v", ok, fail)
	}

	noAuth := *available
	noAuth.Auth = nil
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{noAuth}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonAuthUnknown || fail.Message != "CLI codex 认证状态未知（未上报 auth 子观测）" {
		t.Fatalf("missing auth: ok=%v fail=%+v", ok, fail)
	}
	missingAuth := *available
	missingAuth.Auth = &p.CLIToolAuth{State: p.AuthMissing}
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{missingAuth}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonAuthMissing || fail.State != p.CapabilityUnknown || fail.Message != "CLI codex 缺少登录/认证配置" {
		t.Fatalf("auth missing: ok=%v fail=%+v", ok, fail)
	}
	unknownAuth := *available
	unknownAuth.Auth = &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{unknownAuth}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonAuthUnknown || fail.Cause != p.CapabilityReasonProbeFailed {
		t.Fatalf("auth unknown: ok=%v fail=%+v", ok, fail)
	}

	noSandbox := *available
	noSandbox.Sandbox = nil
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{noSandbox}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonSandboxUnknown || fail.Message != "CLI codex 沙箱自检状态未知（未上报 sandbox 子观测）" {
		t.Fatalf("missing sandbox: ok=%v fail=%+v", ok, fail)
	}
	badSandbox := *available
	badSandbox.Sandbox = &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonTimeout}
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{badSandbox}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonSandboxUnavailable || fail.Cause != p.CLIReasonTimeout || fail.State != p.ObservationUnavailable {
		t.Fatalf("sandbox unavailable: ok=%v fail=%+v", ok, fail)
	}
	unknownSandbox := *available
	unknownSandbox.Sandbox = &p.SandboxObservation{State: p.ObservationUnknown, Reason: p.CapabilityReasonProbeFailed}
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{unknownSandbox}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonSandboxUnknown || fail.Cause != p.CapabilityReasonProbeFailed {
		t.Fatalf("sandbox unknown: ok=%v fail=%+v", ok, fail)
	}

	noCatalog := *available
	if ok, fail := modelCapabilityFailure(&p.RunnerCapabilities{CLITools: []p.CLIToolObservation{noCatalog}}, need); ok ||
		fail.Reason != RuntimeCapabilityReasonModelCatalogUnknown || fail.Message != "未上报 CLI codex 的可用模型清单" {
		t.Fatalf("missing catalog: ok=%v fail=%+v", ok, fail)
	}
	caps := &p.RunnerCapabilities{CLITools: []p.CLIToolObservation{*available}, ModelCatalog: catalog("gpt-y")}
	if ok, fail := modelCapabilityFailure(caps, need); ok ||
		fail.Reason != RuntimeCapabilityReasonModelMissing || fail.State != p.CapabilityUnavailable || fail.Message != "缺少模型 gpt-x" {
		t.Fatalf("missing model: ok=%v fail=%+v", ok, fail)
	}
	caps.ModelCatalog = catalog("gpt-x")
	if ok, fail := modelCapabilityFailure(caps, need); !ok || fail.State != "" || fail.Message != "" {
		t.Fatalf("model present: ok=%v fail=%+v", ok, fail)
	}
	if ok, _ := modelCapabilityFailure(caps, &p.IdentityModel{CLI: p.CLIToolCodex}); !ok {
		t.Fatal("CLI-only requirement must match without a configured model catalog")
	}
	if ok, _ := modelCapabilityFailure(caps, nil); !ok {
		t.Fatal("nil model preference imposes nothing")
	}

	// Unknown/unvalidated free text from a capability block must never enter
	// the structured Cause or the display Message as a credential.
	bad := &p.RunnerCapabilities{
		CLITools: []p.CLIToolObservation{{Name: p.CLIToolCodex, State: p.ObservationUnavailable, Reason: "token=exec-secret /etc/private path"}},
	}
	if ok, fail := modelCapabilityFailure(bad, need); ok || fail.Cause != "" || strings.Contains(fail.Message, "exec-secret") || strings.Contains(fail.Message, "/etc/private") {
		t.Fatalf("unvalidated reason leaked into diagnostic: ok=%v fail=%+v", ok, fail)
	}
}

// TestRuntimeCapabilityFactBlockedOfflineRecovery1085 covers the central
// runtime contract through the real Server: requirements fold per the #1082
// project resolution, unknown/offline runners are diagnosed, a healthy
// online capable Runner clears the block, and recovery produces a new
// stable signature. It also proves load/lease state never alters the fact.
func TestRuntimeCapabilityFactBlockedOfflineRecovery1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"

	addCapableRunner(t, s, goodID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	addCapableRunner(t, s, badID, map[string][]string{p.CLIToolClaude: {"claude-y"}})
	// Keep only the claude CLI probe so the second Runner is genuinely
	// incompatible with the project's codex requirement.
	s.runnersMu.Lock()
	badRec := s.runners[badID]
	kept := badRec.snap.Capabilities.CLITools[:0]
	for _, tool := range badRec.snap.Capabilities.CLITools {
		if tool.Name == p.CLIToolClaude {
			kept = append(kept, tool)
		}
	}
	badRec.snap.Capabilities.CLITools = kept
	s.runners[badID] = badRec
	s.runnersMu.Unlock()

	fact := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if fact.Blocked {
		t.Fatalf("a capable online Runner must clear the block: %+v", fact)
	}
	if len(fact.Requirements) != 3 {
		t.Fatalf("expected lead/worker/reviewer resolved targets, got %+v", fact.Requirements)
	}
	for _, id := range p.BaseIdentityIDs {
		req, ok := runtimeRequirementByID(fact, id)
		if !ok || req.CLI != p.CLIToolCodex || req.Model != "gpt-x" {
			t.Fatalf("requirement for %s = %+v (found=%v)", id, req, ok)
		}
	}
	good, ok := fact.Runner(goodID)
	if !ok || !good.Online || !good.Satisfied || len(good.Diagnostics) != 0 {
		t.Fatalf("good runner = %+v found=%v", good, ok)
	}
	bad, ok := fact.Runner(badID)
	if !ok || !bad.Online || bad.Satisfied || len(bad.Diagnostics) != 3 {
		t.Fatalf("bad runner = %+v found=%v", bad, ok)
	}
	for _, d := range bad.Diagnostics {
		if d.Reason != RuntimeCapabilityReasonCLIUnknown || d.State != p.CapabilityUnknown || !strings.Contains(d.Message, "未上报 CLI codex") {
			t.Fatalf("bad runner diagnostic = %+v", d)
		}
	}
	if !fact.AllowsRunner(goodID) || fact.AllowsRunner(badID) || fact.AllowsRunner("3333333333333333") {
		t.Fatalf("request predicate disagreed with fact: %+v", fact)
	}
	if fact.Signature == "" {
		t.Fatal("fact carries no stable signature")
	}

	// Load and lease availability are deliberately outside this fact: a
	// busy Runner with the same heartbeat and capabilities stays healthy,
	// capable and satisfied.
	s.runnersMu.Lock()
	rec := s.runners[goodID]
	rec.snap.Capacity = 1
	rec.snap.Active = 1
	s.runners[goodID] = rec
	s.runnersMu.Unlock()
	s.leases.Lock()
	s.active["load-only"] = &lease{
		Job:   p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: "issue-1"}},
		Until: s.now().Add(time.Hour),
	}
	s.leases.Unlock()
	t.Cleanup(func() {
		s.leases.Lock()
		delete(s.active, "load-only")
		s.leases.Unlock()
	})

	busyFact := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if busyFact.Blocked || !busyFact.AllowsRunner(goodID) || busyFact.Signature != fact.Signature {
		t.Fatalf("busy/lease state changed runtime capability health: before=%+v after=%+v", fact, busyFact)
	}

	// The only capable Runner goes offline; the remaining online Runner is
	// incompatible, so the project blocks with both diagnostics named.
	runtimeOfflineRunner(t, s, goodID)
	blocked := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if !blocked.Blocked {
		t.Fatalf("offline capable Runner must block: %+v", blocked)
	}
	if blocked.Signature == fact.Signature {
		t.Fatal("a changed fact kept the old dedup signature")
	}
	offline, ok := blocked.Runner(goodID)
	if !ok || offline.Online || offline.Satisfied || len(offline.Diagnostics) != 1 || offline.Diagnostics[0].Reason != RuntimeCapabilityReasonRunnerOffline || offline.Diagnostics[0].State != "offline" {
		t.Fatalf("offline runner diagnostic = %+v found=%v", offline.Diagnostics, ok)
	}
	if _, ok := runtimeDiagnosticFor(runtimeRunnerDiagnostics(blocked, badID), "", RuntimeCapabilityReasonCLIUnknown); !ok {
		t.Fatalf("online incompatible Runner lost its diagnostic: %+v", runtimeRunnerDiagnostics(blocked, badID))
	}

	// Repeated identical observations keep one signature; a Runner coming
	// back online restores dispatchability and changes the signature again.
	again := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if again.Signature != blocked.Signature || !again.Blocked {
		t.Fatalf("unchanged fact changed signature: %+v vs %+v", blocked, again)
	}
	runtimeOnlineRunner(t, s, goodID)
	recovered := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if recovered.Blocked || !recovered.AllowsRunner(goodID) {
		t.Fatalf("Runner recovery did not restore capability: %+v", recovered)
	}
	if recovered.Signature == blocked.Signature || recovered.Signature != fact.Signature {
		t.Fatalf("recovered signature = %q; want the earlier healthy state signature %q (offline/blocked was %q)", recovered.Signature, fact.Signature, blocked.Signature)
	}
}

func runtimeRunnerDiagnostics(f RuntimeCapabilityFact, runnerID string) []RuntimeCapabilityDiagnostic {
	for _, r := range f.Runners {
		if r.ID == runnerID {
			return r.Diagnostics
		}
	}
	return nil
}

// TestRuntimeCapabilityRunnerDefaultFold1085 proves the fact resolves each
// Runner's own default tier per candidate Runner (reusing #1082's fold), so
// two Runners with different Runner-default CLIs satisfy the same project
// under their own folds and one going offline never invalidates the other.
func TestRuntimeCapabilityRunnerDefaultFold1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const aID = "aaaaaaaaaaaaaaaa"
	const bID = "bbbbbbbbbbbbbbbb"
	addCapableRunner(t, s, aID, map[string][]string{p.CLIToolCodex: {"gpt-a"}})
	addCapableRunner(t, s, bID, map[string][]string{p.CLIToolClaude: {"claude-b"}})
	if _, err := s.SetRunnerDefaultModel(aID, &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-a"}); err != nil {
		t.Fatalf("set runner a default: %v", err)
	}
	if _, err := s.SetRunnerDefaultModel(bID, &p.IdentityModel{CLI: p.CLIToolClaude, Model: "claude-b"}); err != nil {
		t.Fatalf("set runner b default: %v", err)
	}
	fact := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if fact.Blocked {
		t.Fatalf("two per-Runner folds must both pass: %+v", fact)
	}
	var sawCodex, sawClaude bool
	for _, r := range fact.Requirements {
		if r.CLI == p.CLIToolCodex && r.Model == "gpt-a" {
			sawCodex = true
		}
		if r.CLI == p.CLIToolClaude && r.Model == "claude-b" {
			sawClaude = true
		}
	}
	if !sawCodex || !sawClaude {
		t.Fatalf("requirements missed per-Runner folds: %+v", fact.Requirements)
	}
	runtimeOfflineRunner(t, s, aID)
	fact = runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if fact.Blocked || !fact.AllowsRunner(bID) {
		t.Fatalf("remaining Runner fold must keep the project dispatchable: %+v", fact)
	}
}

// TestRuntimeCapabilityScopePlatformAndWait1085 covers request-specific
// wait/platform eligibility: a platform scope excludes mismatched and
// platform-unknown Runners, and an existing #1064 wait capability is
// evaluated with its own stable reason codes without reading load state.
func TestRuntimeCapabilityScopePlatformAndWait1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const darwinID = "cccccccccccccccc"
	const linuxID = "dddddddddddddddd"
	const unknownPlatID = "eeeeeeeeeeeeeeee"

	addCapableRunner(t, s, darwinID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	addCapableRunner(t, s, linuxID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	addCapableRunner(t, s, unknownPlatID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	s.runnersMu.Lock()
	for _, id := range []string{darwinID, linuxID, unknownPlatID} {
		rec := s.runners[id]
		rec.snap.Capabilities.Platform = capPlatform(t, "darwin/arm64")
		if id == linuxID {
			rec.snap.Capabilities.Platform = capPlatform(t, "linux/amd64")
		}
		if id == unknownPlatID {
			rec.snap.Capabilities.Platform = nil
			rec.platform = ""
		}
		s.runners[id] = rec
	}
	s.runnersMu.Unlock()
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}

	// No scope: all three healthy Runners satisfy.
	if fact := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{}); fact.Blocked || !fact.AllowsRunner(unknownPlatID) {
		t.Fatalf("unscoped fact blocked: %+v", fact)
	}

	linuxScope := RuntimeCapabilityScope{Platform: "linux/amd64"}
	fact := runtimeFactFor(t, s, "demo", linuxScope)
	if fact.Blocked || !fact.AllowsRunner(linuxID) || fact.AllowsRunner(darwinID) || fact.AllowsRunner(unknownPlatID) {
		t.Fatalf("linux scope predicate = %+v", fact)
	}
	darwinFact, ok := fact.Runner(darwinID)
	if !ok || darwinFact.Satisfied {
		t.Fatalf("darwin runner under linux scope = %+v", darwinFact)
	}
	if d, ok := runtimeDiagnosticFor(darwinFact.Diagnostics, "", RuntimeCapabilityReasonPlatformMismatch); !ok || !strings.Contains(d.Message, "linux/amd64") {
		t.Fatalf("platform mismatch diagnostic = %+v", darwinFact.Diagnostics)
	}
	unknownFact, ok := fact.Runner(unknownPlatID)
	if !ok || unknownFact.Satisfied {
		t.Fatalf("unknown-platform runner under scope = %+v", unknownFact)
	}
	if d, ok := runtimeDiagnosticFor(unknownFact.Diagnostics, "", RuntimeCapabilityReasonPlatformUnknown); !ok || d.State != p.CapabilityUnknown {
		t.Fatalf("platform unknown diagnostic = %+v", unknownFact.Diagnostics)
	}

	noMatch := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{Platform: "windows/amd64"})
	if !noMatch.Blocked || noMatch.AllowsRunner(darwinID) || noMatch.AllowsRunner(linuxID) {
		t.Fatalf("empty platform scope must block: %+v", noMatch)
	}

	// Wait capability from #1064: a ready model login narrows to that
	// Runner; unavailable/unknown states produce stable reason codes.
	s.runnersMu.Lock()
	rec := s.runners[linuxID]
	for i := range rec.snap.Capabilities.ModelLogins {
		_ = i
	}
	rec.snap.Capabilities.ModelLogins = []p.ModelLoginCapability{
		{ID: "anthropic", State: p.CapabilityReady},
	}
	s.runners[linuxID] = rec
	rec = s.runners[darwinID]
	rec.snap.Capabilities.ModelLogins = []p.ModelLoginCapability{
		{ID: "anthropic", State: p.CapabilityUnavailable},
	}
	s.runners[darwinID] = rec
	s.runnersMu.Unlock()

	waitScope := RuntimeCapabilityScope{Platform: "darwin/arm64", WaitCapability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"}}
	waitFact := runtimeFactFor(t, s, "demo", waitScope)
	if !waitFact.Blocked || waitFact.AllowsRunner(darwinID) {
		t.Fatalf("darwin scope lacks ready anthropic login: %+v", waitFact)
	}
	if d, ok := runtimeDiagnosticFor(runtimeRunnerDiagnostics(waitFact, darwinID), "", RuntimeCapabilityReasonWaitCapabilityUnavailable); !ok || d.State != p.CapabilityUnavailable {
		t.Fatalf("wait capability diagnostic = %+v", runtimeRunnerDiagnostics(waitFact, darwinID))
	}
	if waitFact.WaitCapability == nil || waitFact.WaitCapability.ID != "anthropic" {
		t.Fatalf("scope wait capability missing from fact: %+v", waitFact)
	}

	// The persisted platform-stage wait projects into the same scope; other
	// waits carry no platform/capability constraint.
	w := &extWait{Stage: p.WaitStagePlatform, Platform: "darwin/arm64", Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "anthropic"}}
	scoped := runtimeCapabilityScopeFromWait(w)
	if scoped.Platform != "darwin/arm64" || scoped.WaitCapability == nil || scoped.WaitCapability.ID != "anthropic" {
		t.Fatalf("wait scope projection = %+v", scoped)
	}
	w.Stage = p.WaitStageModelService
	if got := runtimeCapabilityScopeFromWait(w); got.Platform != "" || got.WaitCapability != nil {
		t.Fatalf("non-platform wait gained a scope: %+v", got)
	}

	invalidScope := RuntimeCapabilityScope{WaitCapability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "untrusted"}}
	invalidFact := runtimeFactFor(t, s, "demo", invalidScope)
	if !invalidFact.Blocked {
		t.Fatalf("invalid wait capability must fail closed: %+v", invalidFact)
	}
	if d, ok := runtimeDiagnosticFor(runtimeRunnerDiagnostics(invalidFact, linuxID), "", RuntimeCapabilityReasonWaitCapabilityInvalid); !ok || !strings.Contains(d.Message, "无效") {
		t.Fatalf("invalid wait capability diagnostic = %+v", runtimeRunnerDiagnostics(invalidFact, linuxID))
	}
}

// TestRuntimeCapabilityEmptyAndSignatureContract1085 covers the no-requirement
// pass-through, unknown project error, JSON contract shape and structured
// signature independence from display wording.
func TestRuntimeCapabilityEmptyAndSignatureContract1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)

	empty := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{})
	if empty.Required() || empty.Blocked || len(empty.Requirements) != 0 || len(empty.Runners) != 0 {
		t.Fatalf("empty project fact = %+v", empty)
	}
	if !empty.AllowsRunner("not-registered") {
		t.Fatal("a project with no requirement must not block a capability predicate")
	}
	if len(empty.Signature) != 64 {
		t.Fatalf("empty fact signature = %q, want a stable hash", empty.Signature)
	}
	if _, err := s.RuntimeCapability("missing", RuntimeCapabilityScope{}); err == nil {
		t.Fatal("unknown project must error")
	} else if !strings.Contains(err.Error(), "unknown project") {
		t.Fatalf("unknown project error = %v", err)
	}

	// A wait capability alone is a requirement even with no model targets.
	const readyID = "ffffffffffffffff"
	addCapableRunner(t, s, readyID, nil)
	s.runnersMu.Lock()
	rec := s.runners[readyID]
	rec.snap.Capabilities.ModelLogins = []p.ModelLoginCapability{{ID: "zhipu", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}}
	s.runners[readyID] = rec
	s.runnersMu.Unlock()
	waitOnly := runtimeFactFor(t, s, "demo", RuntimeCapabilityScope{WaitCapability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "zhipu"}})
	if !waitOnly.Required() || !waitOnly.Blocked || len(waitOnly.Requirements) != 0 {
		t.Fatalf("wait-only fact = %+v", waitOnly)
	}
	if d, ok := runtimeDiagnosticFor(runtimeRunnerDiagnostics(waitOnly, readyID), "", RuntimeCapabilityReasonWaitCapabilityUnknown); !ok || d.Cause != p.CapabilityReasonProbeFailed {
		t.Fatalf("wait-only diagnostic = %+v", runtimeRunnerDiagnostics(waitOnly, readyID))
	}

	// The JSON contract is self-describing and round-trips.
	raw, err := json.Marshal(waitOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"project":"demo"`, `"blocked":true`, `"runners"`, `"signature"`, `"reason":"wait-capability-unknown"`, `"cause":"probe-failed"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("fact JSON misses %s: %s", key, raw)
		}
	}
	var decoded RuntimeCapabilityFact
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("fact JSON decode: %v", err)
	}
	if decoded.Signature != waitOnly.Signature || decoded.Blocked != waitOnly.Blocked {
		t.Fatalf("fact JSON drift: %+v vs %+v", decoded, waitOnly)
	}

	// Signature hashes structured codes, not display wording.
	a := waitOnly
	b := waitOnly
	b.Runners = append([]RuntimeCapabilityRunnerFact(nil), waitOnly.Runners...)
	b.Runners[0].Diagnostics = append([]RuntimeCapabilityDiagnostic(nil), waitOnly.Runners[0].Diagnostics...)
	b.Runners[0].Diagnostics[0].Message = "different display wording"
	if runtimeCapabilitySignature(a) != runtimeCapabilitySignature(b) {
		t.Fatal("display wording changed the dedup signature")
	}
	b.Runners[0].Diagnostics[0].Cause = p.CapabilityReasonProbeUnsupported
	if runtimeCapabilitySignature(a) == runtimeCapabilitySignature(b) {
		t.Fatal("structured cause change kept the dedup signature")
	}

}
