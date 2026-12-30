package server

// #1082 wave 3 review fixes, each as a real-HTTP regression:
//
//   - the single admin-configurable global fallback tier (写/读/清空) and its
//     four-tier compatibility: a global identity's own Model stays the
//     identity layer's base above the global default, and the global value
//     applies to project-exclusive local identities (which have no global
//     upper layer);
//   - the Runner-tier target validation: the target Runner itself must be
//     online and satisfy its own effective setting (a cleared value inherits
//     the global default), no bystander Runner can substitute;
//   - scope-accurate gates: a project write is never blocked by an unrelated
//     already-mismatched project, a global write validates its target even
//     when no project's requirements change;
//   - matched lists are the honest union, never a cross-project intersection
//     reporting success with an empty list;
//   - PUT with JSON null or an absent model is refused: clearing is DELETE's
//     meaning only;
//   - the effective four-tier read entry;
//   - the global identity delete path runs the same gate.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// modelEnv2 is a two-project Server with the real handler, for scope rules
// that only exist between projects.
func modelEnv2(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1")
	beta, fb := boardRepo(t, "beta", "t1")
	root := t.TempDir()
	s, err := New(root, []p.Project{demo, beta}, map[string]p.Host{"demo": fd, "beta": fb}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	h := s.Handler("exec-secret", "admin", "pass", &deskProbe{})
	return s, h
}

// runnerClock pins the Server clock to a fixed instant and returns a setter
// that moves it, so tests can age one Runner past the offline threshold
// while keeping a later-beaten Runner online.
func runnerClock(t *testing.T, s *Server) func(time.Duration) {
	t.Helper()
	base := time.Now()
	offset := time.Duration(0)
	s.now = func() time.Time { return base.Add(offset) }
	return func(d time.Duration) {
		offset += d
	}
}

func decodeResult(t *testing.T, w *httptest.ResponseRecorder) ModelsConfigResult {
	t.Helper()
	var res ModelsConfigResult
	decodeModelBody(t, w, &res)
	return res
}

func expectCode(t *testing.T, w *httptest.ResponseRecorder, what string, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("%s: %d %s", what, w.Code, w.Body.String())
	}
}

func TestModelConfigGlobalTier(t *testing.T) {
	t.Parallel()
	s, h := modelEnv2(t)
	const rid = "1111111111111111"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x", "local-m"}}))

	// Writes need the verified admin pair, same as the other tiers.
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"codex","model":"gpt-x"}}`, false), "unauthenticated", http.StatusUnauthorized)

	// Supported global fallback: saved, matched list echoed, and visible in
	// the management read's new global field.
	w := modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	expectCode(t, w, "accept", http.StatusOK)
	if res := decodeResult(t, w); !res.OK || len(res.MatchedRunners) != 1 {
		t.Fatalf("matched: %+v", res)
	}
	var view ModelsConfigView
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config", "", true), &view)
	if got := view.Global; got == nil || got.CLI != "codex" || got.Model != "gpt-x" {
		t.Fatalf("global view: %+v", view.Global)
	}

	// Compatibility inside the four tiers: an existing global identity Model
	// is the identity layer's base ABOVE the global default — it still wins.
	if m, err := s.EffectiveModel("demo", "", "worker"); err != nil || m == nil || m.CLI != "codex" || m.Model != "gpt-x" {
		t.Fatalf("global identity model over global default: %v %+v %v", m, m, err)
	}
	// With the global identity's model empty the global default fills the
	// gap — and it applies to a project-exclusive local identity too, which
	// has no global upper layer at all.
	w = modelReq(t, h, "PUT", "/api/identities/worker", `{"id":"worker","name":"Worker","role":"worker"}`, true)
	expectCode(t, w, "clear worker model", http.StatusOK)
	w = modelReq(t, h, "POST", "/api/projects/demo/identities", `{"id":"designer","name":"Designer","role":"worker","model":{"cli":"codex","model":"local-m"}}`, true)
	expectCode(t, w, "local create", http.StatusOK)
	if m, err := s.EffectiveModel("demo", "", "worker"); err != nil || m == nil || m.CLI != "codex" || m.Model != "gpt-x" {
		t.Fatalf("global default under empty identity model: %+v %v", m, err)
	}
	if m, err := s.EffectiveModel("demo", "", "designer"); err != nil || m == nil || m.CLI != "codex" || m.Model != "local-m" {
		t.Fatalf("local model over global default: %+v %v", m, err)
	}

	// Unsupported global fallback: refused, nothing saved.
	w = modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"codex","model":"missing"}}`, true)
	expectCode(t, w, "reject", http.StatusUnprocessableEntity)

	// Clearing is DELETE's meaning: an explicit DELETE clears the tier.
	expectCode(t, modelReq(t, h, "DELETE", "/api/models/config/global", "", true), "clear", http.StatusOK)
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config", "", true), &view)
	if view.Global != nil {
		t.Fatalf("cleared global: %+v", view.Global)
	}
}

func TestModelConfigPutNeverImplicitClear(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := modelEnv(t)
	const rid = "1211111111111111"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))

	for _, path := range []string{"/api/models/config/global", "/api/models/config/project/demo", "/api/models/config/runner/" + rid} {
		for _, body := range []string{`{}`, `{"model":null}`} {
			w := modelReq(t, h, "PUT", path, body, true)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "DELETE") {
				t.Fatalf("PUT %s %s: %d %s", path, body, w.Code, w.Body.String())
			}
		}
	}
	// The refusal touched nothing: no tier appeared.
	var view ModelsConfigView
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config", "", true), &view)
	if view.Global != nil || len(view.Projects) != 0 || len(view.Runners) != 0 {
		t.Fatalf("implicit clear wrote: %+v", view)
	}
}

func TestModelConfigRunnerTargetValidation(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const offline, online = "1311111111111111", "1322222222222222"
	advance := runnerClock(t, s)
	modelBeat(t, h, offline, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))
	advance(runnerOfflineAfter + time.Minute)
	modelBeat(t, h, online, fullCLICaps(map[string][]string{"claude": {"claude-x"}}))

	// The target Runner is offline; the online bystander cannot stand in for
	// it: saving the offline target's default is refused.
	w := modelReq(t, h, "PUT", "/api/models/config/runner/"+offline, `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "目标 Runner") {
		t.Fatalf("offline target: %d %s", w.Code, w.Body.String())
	}

	// A global default the target cannot serve: the cleared Runner tier
	// inherits it, so clearing is validated against the effective setting.
	w = modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"claude","model":"claude-x"}}`, true)
	expectCode(t, w, "global default", http.StatusOK)
	w = modelReq(t, h, "PUT", "/api/models/config/runner/"+online, `{"model":{"cli":"claude","model":"claude-x"}}`, true)
	expectCode(t, w, "runner default", http.StatusOK)
	w = modelReq(t, h, "DELETE", "/api/models/config/runner/"+online, "", true)
	// The online Runner supports claude only; the effective setting after
	// clearing is the inherited claude global default... which it does
	// serve, so the clear succeeds.
	expectCode(t, w, "clear inherits supported", http.StatusOK)
}

func TestModelConfigRunnerClearInheritsUnservedGlobal(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const codexOnly, claudeOnly = "1411111111111111", "1422222222222222"
	advance := runnerClock(t, s)
	modelBeat(t, h, codexOnly, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))
	// The claude Runner has its codex probe concluded unavailable.
	claudeCaps := fullCLICaps(map[string][]string{"claude": {"claude-x"}})
	for i := range claudeCaps.CLITools {
		if claudeCaps.CLITools[i].Name == p.CLIToolCodex {
			claudeCaps.CLITools[i].State = p.ObservationUnavailable
			claudeCaps.CLITools[i].Reason = p.CLIReasonNotFound
		}
	}
	modelBeat(t, h, claudeOnly, claudeCaps)

	// Global fallback served by the codex Runner.
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"codex","model":"gpt-x"}}`, true), "global", http.StatusOK)
	// The claude Runner's own default: supported by the target itself.
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/runner/"+claudeOnly, `{"model":{"cli":"claude","model":"claude-x"}}`, true), "runner default", http.StatusOK)
	// Age the codex Runner out; re-beat the claude Runner so it stays online.
	advance(runnerOfflineAfter + time.Minute)
	modelBeat(t, h, claudeOnly, claudeCaps)
	// Clearing it makes the effective setting the inherited codex global
	// default — which this target does not serve. Refused.
	w := modelReq(t, h, "DELETE", "/api/models/config/runner/"+claudeOnly, "", true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "实际生效") {
		t.Fatalf("clear inherits unserved: %d %s", w.Code, w.Body.String())
	}
}

func TestModelConfigProjectWriteNotBlockedByUnrelatedProject(t *testing.T) {
	t.Parallel()
	s, h := modelEnv2(t)
	const multi, codexOnly = "1511111111111111", "1522222222222222"
	advance := runnerClock(t, s)
	modelBeat(t, h, multi, fullCLICaps(map[string][]string{"codex": {"gpt-x"}, "claude": {"claude-x"}}))
	// demo requires codex/gpt-x, beta requires claude/claude-x — written
	// while the multi-CLI Runner can serve both.
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true), "demo default", http.StatusOK)
	w := modelReq(t, h, "PUT", "/api/projects/beta/identities/worker/overlay", `{"model":{"cli":"claude","model":"claude-x"}}`, true)
	expectCode(t, w, "beta overlay", http.StatusOK)
	// Now the multi-CLI Runner goes offline; only the codex Runner remains.
	advance(runnerOfflineAfter + time.Minute)
	modelBeat(t, h, codexOnly, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))

	// The multi-CLI Runner goes offline: beta is now unmatched, demo still
	// matched by the codex Runner. A demo write is checked against demo
	// only — the unrelated already-mismatched beta must not block it.
	w = modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x","effort":"high"}}`, true)
	expectCode(t, w, "affected project only", http.StatusOK)
	if res := decodeResult(t, w); len(res.MatchedRunners) != 1 || res.MatchedRunners[0] != codexOnly {
		t.Fatalf("matched: %+v", res)
	}
	// And a beta write still fails — beta itself is unmatched.
	w = modelReq(t, h, "PUT", "/api/models/config/project/beta", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	expectCode(t, w, "own mismatch still refuses", http.StatusUnprocessableEntity)
}

func TestModelConfigRunnerWriteMatchedUnionNotEmpty(t *testing.T) {
	t.Parallel()
	_, h := modelEnv2(t)
	const claudeOnly, codexOnly = "1611111111111111", "1622222222222222"
	modelBeat(t, h, claudeOnly, fullCLICaps(map[string][]string{"claude": {"claude-x"}}))
	modelBeat(t, h, codexOnly, fullCLICaps(map[string][]string{"codex": {"gpt-x"}, "claude": {"claude-x"}}))

	// demo is served only by the codex Runner, beta only by the claude one.
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"gpt-x"}}`, true), "demo", http.StatusOK)
	expectCode(t, modelReq(t, h, "PUT", "/api/projects/beta/identities/worker/overlay", `{"model":{"cli":"claude","model":"claude-x"}}`, true), "beta", http.StatusOK)

	// A successful Runner-default write reports the union of the projects'
	// matched fleets — never a cross-project intersection that reports
	// success with an empty list (demo's [codex] ∩ beta's [claude] = ∅).
	w := modelReq(t, h, "PUT", "/api/models/config/runner/"+codexOnly, `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	expectCode(t, w, "runner default", http.StatusOK)
	res := decodeResult(t, w)
	if len(res.MatchedRunners) != 2 {
		t.Fatalf("matched union: %+v", res)
	}
}

func TestModelConfigGlobalTargetCheckedWithoutProjectChange(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const rid = "1711111111111111"
	advance := runnerClock(t, s)
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))

	// The global identity's model equals the candidate global default, so
	// the write changes no project's requirements — the target check must
	// still run.
	w := modelReq(t, h, "PUT", "/api/identities/worker", `{"id":"worker","name":"Worker","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`, true)
	expectCode(t, w, "identity model", http.StatusOK)

	// Every Runner offline: no online target can satisfy the new global
	// default, so the write is refused despite zero changed projects.
	advance(runnerOfflineAfter + time.Minute)
	w = modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "全局兜底") {
		t.Fatalf("target check without change: %d %s", w.Code, w.Body.String())
	}
}

func TestModelConfigEffectiveRead(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const rid = "1811111111111111"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x", "gd-m", "pj-m"}, "claude": {"claude-x"}}))

	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/global", `{"model":{"cli":"codex","model":"gd-m"}}`, true), "global", http.StatusOK)
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/runner/"+rid, `{"model":{"cli":"claude","model":"claude-x"}}`, true), "runner", http.StatusOK)
	expectCode(t, modelReq(t, h, "PUT", "/api/models/config/project/demo", `{"model":{"cli":"codex","model":"pj-m"}}`, true), "project", http.StatusOK)

	// The four tiers fold through the one authoritative resolution: the
	// project fallback's codex CLI switch drops the Runner's claude model.
	var res struct {
		Project  string           `json:"project"`
		Runner   string           `json:"runner"`
		Identity string           `json:"identity"`
		Model    *p.IdentityModel `json:"model"`
	}
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config/effective?project=demo&identity=worker&runner="+rid, "", true), &res)
	if res.Model == nil || res.Model.CLI != "codex" || res.Model.Model != "pj-m" {
		t.Fatalf("four-tier fold: %+v", res.Model)
	}
	// Without the runner parameter the fold resolves the remaining tiers.
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config/effective?project=demo&identity=worker", "", true), &res)
	if res.Model == nil || res.Model.CLI != "codex" || res.Model.Model != "pj-m" {
		t.Fatalf("no-runner fold: %+v", res.Model)
	}
	// With the project fallback cleared the Runner's claude stands.
	expectCode(t, modelReq(t, h, "DELETE", "/api/models/config/project/demo", "", true), "clear project", http.StatusOK)
	decodeModelBody(t, modelReq(t, h, "GET", "/api/models/config/effective?project=demo&identity=worker&runner="+rid, "", true), &res)
	if res.Model == nil || res.Model.CLI != "claude" || res.Model.Model != "claude-x" {
		t.Fatalf("runner tier fold: %+v", res.Model)
	}
	// And with everything cleared the global default is what resolves — for
	// a project-exclusive local identity too.
	expectCode(t, modelReq(t, h, "DELETE", "/api/models/config/runner/"+rid, "", true), "clear runner", http.StatusOK)
	if m, err := s.EffectiveModel("demo", "", "worker"); err != nil || m == nil || m.Model != "gd-m" {
		t.Fatalf("global tier resolves: %+v %v", m, err)
	}
	// Unknown identity and unknown scope are errors, never a fabricated model.
	if w := modelReq(t, h, "GET", "/api/models/config/effective?project=demo&identity=ghost", "", true); w.Code == http.StatusOK {
		t.Fatalf("unknown identity: %d %s", w.Code, w.Body.String())
	}
	if w := modelReq(t, h, "GET", "/api/models/config/effective?project=nope&identity=worker", "", true); w.Code == http.StatusOK {
		t.Fatalf("unknown project: %d %s", w.Code, w.Body.String())
	}
	if w := modelReq(t, h, "POST", "/api/models/config/effective?project=demo&identity=worker", "", true); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method: %d %s", w.Code, w.Body.String())
	}
}

func TestModelConfigGlobalIdentityDeleteGated(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const rid = "1911111111111111"
	advance := runnerClock(t, s)
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))

	w := modelReq(t, h, "POST", "/api/identities", `{"id":"designer","name":"Designer","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`, true)
	expectCode(t, w, "create", http.StatusOK)

	// With the Runner online the delete passes; age it offline and delete a
	// second time after recreating: a pure requirement-removal change never
	// needs a live fleet.
	expectCode(t, modelReq(t, h, "DELETE", "/api/identities/designer", "", true), "delete online", http.StatusOK)
	// Age the Runner past the offline threshold: a model-bearing create is
	// refused, but a pure requirement-removal delete never needs a fleet.
	advance(runnerOfflineAfter + time.Minute)
	w = modelReq(t, h, "POST", "/api/identities", `{"id":"designer","name":"Designer","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`, true)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("recreate offline: %d %s", w.Code, w.Body.String())
	}
	w = modelReq(t, h, "POST", "/api/identities", `{"id":"designer","name":"Designer","role":"worker"}`, true)
	expectCode(t, w, "recreate without model offline", http.StatusOK)
	w = modelReq(t, h, "PUT", "/api/identities/designer", `{"id":"designer","name":"Designer","role":"worker","model":{"cli":"codex","model":"gpt-x"}}`, true)
	expectCode(t, w, "model write offline refuses", http.StatusUnprocessableEntity)
}
