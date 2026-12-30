package server

// #1082: the Server-side four-tier model configuration, deterministic
// resolution, config-time capability pre-validation, the management API and
// its authentication. The tests drive the real Server (storage API and the
// real handler): the fixed resolution priority, gate pass/reject with
// per-Runner diagnostics, old-Runner `unknown` compatibility, offline
// Runner diagnostics, restart persistence, unrelated-edit pass-through and
// admin authentication.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// modelEnv is a one-project Server with the real handler; callers heartbeat
// Runner snapshots into its real registry through the handler routes.
func modelEnv(t *testing.T) (*Server, http.Handler, string, []p.Project, map[string]p.Host) {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	root := t.TempDir()
	s, err := New(root, []p.Project{demo}, map[string]p.Host{"demo": fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	h := s.Handler("exec-secret", "admin", "pass", &deskProbe{})
	return s, h, root, []p.Project{demo}, map[string]p.Host{"demo": fd}
}

// modelBeat reports one Runner's capability snapshot through the real
// heartbeat-capabilities route.
func modelBeat(t *testing.T, h http.Handler, id string, caps *p.RunnerCapabilities) {
	t.Helper()
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: time.Now().UTC(), Capabilities: caps}
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", execPath+"heartbeat-capabilities", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer exec-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("heartbeat %s: %d %s", id, w.Code, w.Body.String())
	}
}

// fullCLICaps builds a capability block whose claude/codex/pi probes are
// fully concluded: available, auth configured, sandbox available, with the
// given per-CLI model catalogs.
func fullCLICaps(models map[string][]string) *p.RunnerCapabilities {
	var catalog []p.CLIModels
	for cli, list := range models {
		catalog = append(catalog, p.CLIModels{CLI: cli, Models: list})
	}
	auth := p.CLIToolAuth{State: p.AuthConfigured}
	sandbox := p.SandboxObservation{State: p.ObservationAvailable}
	caps := &p.RunnerCapabilities{ModelCatalog: catalog}
	for _, cli := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		caps.CLITools = append(caps.CLITools, p.CLIToolObservation{Name: cli, State: p.ObservationAvailable, Auth: &auth, Sandbox: &sandbox})
	}
	return caps
}

// addCapableRunner registers one online Runner with fully concluded #1079
// probes (available, auth configured, sandbox available) for claude/codex/pi
// and the given per-CLI model catalogs, directly in the heartbeat registry.
func addCapableRunner(t *testing.T, s *Server, id string, models map[string][]string) {
	t.Helper()
	s.runnersMu.Lock()
	s.runners[id] = runnerRecord{snap: p.RunnerSnapshot{ID: id, Capabilities: fullCLICaps(models)}, lastSeen: s.now()}
	s.runnersMu.Unlock()
}

func modelReq(t *testing.T, h http.Handler, method, path, body string, auth bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if auth {
		r.SetBasicAuth("admin", "pass")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decodeModelBody(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode %v: %s", err, w.Body.String())
	}
}

// TestModelTierResolutionPriority pins the four-tier fold order through the
// Server's own resolution (projectRequirements): 项目内具体身份 > 项目兜底 >
// Runner 级默认 > 全局兜底, per-field inheritance downward, and the CLI-switch
// drop of the previous CLI's model.
func TestModelTierResolutionPriority(t *testing.T) {
	t.Parallel()
	global := &p.IdentityModel{CLI: "codex", Model: "global-m"}
	runner := &p.IdentityModel{CLI: "claude"}
	project := &p.IdentityModel{CLI: "codex", Model: "project-m"}
	identity := &p.IdentityModel{Model: "identity-m"}
	cat := identityCatalog{
		Initialized: true,
		Global: map[string]p.TeamIdentity{
			"worker": {ID: "worker", Role: p.IdentityRoleWorker, Model: global},
		},
		Projects: map[string]p.ProjectIdentities{
			"demo": {Default: project, Overlays: map[string]p.IdentityOverlay{"worker": {Model: identity}}},
		},
		RunnerDefaults: map[string]*p.IdentityModel{"a": runner},
	}
	// All four tiers set: the identity's model wins, the CLI chain codex →
	// claude → codex ends on codex with the identity's model.
	reqs := projectRequirements(cat, "demo", cat.RunnerDefaults["a"])
	if len(reqs) != 1 || reqs[0].ID != "worker" {
		t.Fatalf("requirements: %+v", reqs)
	}
	if got := reqs[0].Model; got.CLI != "codex" || got.Model != "identity-m" {
		t.Fatalf("all four tiers: %+v", got)
	}
	// No project identity tier: the project fallback's model survives the
	// codex switch back from the Runner's claude.
	delete(cat.Projects["demo"].Overlays, "worker")
	reqs = projectRequirements(cat, "demo", cat.RunnerDefaults["a"])
	if got := reqs[0].Model; got.CLI != "codex" || got.Model != "project-m" {
		t.Fatalf("project fallback tier: %+v", got)
	}
	// No project fallback either: the Runner's claude switch dropped the
	// global codex model, leaving the bare CLI.
	cat.Projects["demo"] = p.ProjectIdentities{}
	reqs = projectRequirements(cat, "demo", cat.RunnerDefaults["a"])
	if got := reqs[0].Model; got.CLI != "claude" || got.Model != "" {
		t.Fatalf("runner default tier: %+v", got)
	}
	// No Runner default: the global fallback stands alone.
	reqs = projectRequirements(cat, "demo", nil)
	if got := reqs[0].Model; got.CLI != "codex" || got.Model != "global-m" {
		t.Fatalf("global fallback tier: %+v", got)
	}
}

// TestModelConfigGatePassRejectAndPersist covers the management API: a
// supported project fallback saves with the matched Runner list, an
// unsupported one is refused with the exact missing-model diagnostic and
// leaves disk untouched, and accepted values survive a Server restart.
func TestModelConfigGatePassRejectAndPersist(t *testing.T) {
	t.Parallel()
	_, h, root, projects, hosts := modelEnv(t)
	const rid = "aaaaaaaaaaaaaaaa"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))

	// Writes need the verified admin pair.
	w := modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, false)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated write: %d %s", w.Code, w.Body.String())
	}

	// Supported: saved, with the matched Runner echoed.
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("accept: %d %s", w.Code, w.Body.String())
	}
	var res ModelsConfigResult
	decodeModelBody(t, w, &res)
	if !res.OK || len(res.MatchedRunners) != 1 || res.MatchedRunners[0] != rid {
		t.Fatalf("matched runners: %+v", res)
	}

	// Unsupported: refused with the missing-model diagnostic, nothing saved.
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"missing"}}`, true)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reject: %d %s", w.Code, w.Body.String())
	}
	var refusal struct {
		Error   string                 `json:"error"`
		Runners []ModelCapabilityIssue `json:"runners"`
	}
	decodeModelBody(t, w, &refusal)
	if !strings.Contains(refusal.Error, "missing") || len(refusal.Runners) != 1 || !strings.Contains(refusal.Runners[0].Reason, "缺少模型 missing") {
		t.Fatalf("refusal: %+v", refusal)
	}

	// The refused write never reached disk; the accepted value is still the
	// only one there, and it survives a full Server restart.
	var view ModelsConfigView
	w = modelReq(t, h, "GET", "/api/models/config", "", true)
	if w.Code != http.StatusOK {
		t.Fatalf("read: %d %s", w.Code, w.Body.String())
	}
	decodeModelBody(t, w, &view)
	if got := view.Projects["demo"]; got == nil || got.CLI != "codex" || got.Model != "gpt-x" {
		t.Fatalf("after refusal: %+v", view.Projects)
	}

	s2, err := New(root, projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	view2, err := s2.ModelsConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := view2.Projects["demo"]; got == nil || got.CLI != "codex" || got.Model != "gpt-x" || len(view2.Runners) != 0 {
		t.Fatalf("restart persistence: %+v", view2)
	}
}

// TestModelConfigRunnerDefaultTier covers the Runner-level default tier:
// registered-Runner requirement, gate against that Runner's own live
// capability, and clear.
func TestModelConfigRunnerDefaultTier(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := modelEnv(t)
	const rid = "bbbbbbbbbbbbbbbb"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"claude": {"claude-x"}}))

	// An unregistered Runner ID is refused before anything else.
	w := modelReq(t, h, "PUT", "/api/models/config/runner/cccccccccccccccc", `{"model":{"cli":"claude","model":"claude-x"}}`, true)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unregistered: %d %s", w.Code, w.Body.String())
	}

	// Supported on this Runner: saved.
	w = modelReq(t, h, "PUT", "/api/models/config/runner/"+rid, `{"model":{"cli":"claude","model":"claude-x"}}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("accept: %d %s", w.Code, w.Body.String())
	}
	var res ModelsConfigResult
	decodeModelBody(t, w, &res)
	if !res.OK || len(res.MatchedRunners) != 1 || res.MatchedRunners[0] != rid {
		t.Fatalf("matched: %+v", res)
	}

	// A model this Runner does not report: refused with the diagnostic.
	w = modelReq(t, h, "PUT", "/api/models/config/runner/"+rid, `{"model":{"cli":"claude","model":"other"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "缺少模型 other") {
		t.Fatalf("reject: %d %s", w.Code, w.Body.String())
	}

	// Clearing the tier never needs a capability fact.
	w = modelReq(t, h, "DELETE", "/api/models/config/runner/"+rid, "", true)
	if w.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
	var view ModelsConfigView
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config", "", true), &view)
	if len(view.Runners) != 0 {
		t.Fatalf("cleared: %+v", view.Runners)
	}
}

// TestModelConfigOldRunnerUnknown pins the compatibility contract: a Runner
// that never reported the #1079 probe fields (or only partially) is
// `unknown`, never fabricated into satisfaction, and a save that only that
// Runner could serve is refused with the exact diagnostic.
func TestModelConfigOldRunnerUnknown(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := modelEnv(t)
	const rid = "dddddddddddddddd"

	// A #1064-era Runner: capabilities present, CLI probes absent entirely.
	modelBeat(t, h, rid, &p.RunnerCapabilities{})
	w := modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "未上报 CLI codex 的探测结果") {
		t.Fatalf("no probe fields: %d %s", w.Code, w.Body.String())
	}

	// A partial Runner: CLI available but auth and sandbox sub-observations
	// and the model catalog not reported — each unknown, none satisfying.
	auth := p.CLIToolAuth{State: p.AuthConfigured}
	modelBeat(t, h, rid, &p.RunnerCapabilities{CLITools: []p.CLIToolObservation{{Name: p.CLIToolCodex, State: p.ObservationAvailable}}})
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "认证状态未知") {
		t.Fatalf("auth unknown: %d %s", w.Code, w.Body.String())
	}
	modelBeat(t, h, rid, &p.RunnerCapabilities{CLITools: []p.CLIToolObservation{{Name: p.CLIToolCodex, State: p.ObservationAvailable, Auth: &auth}}})
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "沙箱自检状态未知") {
		t.Fatalf("sandbox unknown: %d %s", w.Code, w.Body.String())
	}
	sandbox := p.SandboxObservation{State: p.ObservationAvailable}
	modelBeat(t, h, rid, &p.RunnerCapabilities{CLITools: []p.CLIToolObservation{{Name: p.CLIToolCodex, State: p.ObservationAvailable, Auth: &auth, Sandbox: &sandbox}}})
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "未上报 CLI codex 的可用模型清单") {
		t.Fatalf("catalog unknown: %d %s", w.Code, w.Body.String())
	}

	// Auth missing is a concluded failure, not unknown: re-beat with the
	// codex probe's auth sub-observation concluded missing.
	caps := fullCLICaps(map[string][]string{"codex": {"gpt-x"}})
	miss := p.CLIToolAuth{State: p.AuthMissing}
	for i := range caps.CLITools {
		if caps.CLITools[i].Name == p.CLIToolCodex {
			caps.CLITools[i].Auth = &miss
		}
	}
	modelBeat(t, h, rid, caps)
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "缺少登录/认证配置") {
		t.Fatalf("auth missing: %d %s", w.Code, w.Body.String())
	}
}

// TestModelConfigOfflineRunnerDiagnosed pins the failure path: when the only
// Runner that could serve goes offline, the save is refused and the Runner
// is named with its offline state instead of a fabricated pass.
func TestModelConfigOfflineRunnerDiagnosed(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const rid = "eeeeeeeeeeeeeeee"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))

	// Move the clock past the offline threshold.
	realNow := s.now
	s.now = func() time.Time { return realNow().Add(runnerOfflineAfter + time.Minute) }

	w := modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("offline reject: %d %s", w.Code, w.Body.String())
	}
	var refusal struct {
		Runners []ModelCapabilityIssue `json:"runners"`
	}
	decodeModelBody(t, w, &refusal)
	if len(refusal.Runners) != 1 || refusal.Runners[0].Runner != rid || refusal.Runners[0].State != "offline" {
		t.Fatalf("offline diagnostics: %+v", refusal.Runners)
	}
}

// TestModelConfigValidationOnlyOnModelChange pins the scope rule: model
// writes are gated on every model-writing entry point, but edits that do
// not touch a model fact pass even with no Runner fleet at all, and a
// no-op model save skips the gate.
func TestModelConfigValidationOnlyOnModelChange(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)

	// No Runner exists: an unrelated overlay prompt_append edit passes.
	w := modelReq(t, h, "PUT", "/api/projects/demo/identities/worker/overlay", `{"prompt_append":"new prompt"}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("unrelated overlay edit: %d %s", w.Code, w.Body.String())
	}
	// A project-local identity without a model preference passes too.
	w = modelReq(t, h, "POST", "/api/projects/demo/identities", `{"id":"designer","name":"Designer","role":"worker"}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("local create: %d %s", w.Code, w.Body.String())
	}
	// A model write is refused with the no-Runner diagnostic, on every
	// model-writing entry point.
	for _, tc := range []struct{ name, method, path, body string }{
		{"project default", "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`},
		{"overlay model", "PUT", "/api/projects/demo/identities/worker/overlay", `{"model":{"cli":"codex","model":"gpt-x"}}`},
		{"local identity model", "PUT", "/api/projects/demo/identities/designer", `{"id":"designer","name":"Designer","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`},
		{"global identity model", "PUT", "/api/identities/worker", `{"id":"worker","name":"Worker","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`},
	} {
		w := modelReq(t, h, tc.method, tc.path, tc.body, true)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "没有已注册的 Runner") {
			t.Fatalf("%s without runners: %d %s", tc.name, w.Code, w.Body.String())
		}
	}

	// With a fully capable Runner, all of the above model writes pass.
	const rid = "ffffffffffffffff"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))
	for _, tc := range []struct{ name, method, path, body string }{
		{"project default", "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`},
		{"overlay model", "PUT", "/api/projects/demo/identities/worker/overlay", `{"model":{"cli":"codex","model":"gpt-x"}}`},
		{"local identity model", "PUT", "/api/projects/demo/identities/designer", `{"id":"designer","name":"Designer","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`},
		{"global identity model", "PUT", "/api/identities/worker", `{"id":"worker","name":"Worker","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`},
	} {
		w := modelReq(t, h, tc.method, tc.path, tc.body, true)
		if w.Code != http.StatusOK {
			t.Fatalf("%s with capable runner: %d %s", tc.name, w.Code, w.Body.String())
		}
	}

	// The no-op rewrite of the same model value skips the gate even after
	// the Runner disappears again.
	s.now = func() time.Time { return time.Now().Add(runnerOfflineAfter + time.Minute) }
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("no-op save: %d %s", w.Code, w.Body.String())
	}
}

// TestModelConfigProjectViewEchoesDefault pins the project identity view's
// new Default echo field, so a console edits the tier where it lives.
func TestModelConfigProjectViewEchoesDefault(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := modelEnv(t)
	const rid = "0123456789abcdef"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))
	if w := modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	var view struct {
		Default *p.IdentityModel `json:"default"`
	}
	decodeModelBody(t, modelReq(t, h, "GET", "/api/projects/demo/identities", "", true), &view)
	if view.Default == nil || view.Default.CLI != "codex" || view.Default.Model != "gpt-x" {
		t.Fatalf("view default: %+v", view.Default)
	}
}
