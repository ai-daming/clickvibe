package server

// Issue #1085 wave 2: the claim-side wiring of the runtime model-capability
// gate (§4.3.2). These tests drive the real authenticated claim route, the
// real heartbeat registry and the real decision records: an incompatible or
// degraded requester is refused without a lease, a wait, a backoff or a
// failure count; the issue stays claimable in place and dispatch resumes
// automatically when the Runner recovers; no-model projects and the
// no-model queue re-verification dispatch keep their existing behaviour.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const gateRunnerGood = "1111111111111111"
const gateRunnerB = "2222222222222222"

// gateEnv is modelEnv with the fixture retained so queue scenarios can
// advance the target branch through the fixture host.
func gateEnv(t *testing.T) (*Server, http.Handler, *fixture, p.Project, []p.Project) {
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
	return s, h, fd, demo, []p.Project{demo}
}

// gateClaimHTTP drives the real authenticated exec claim route with the
// Runner identification headers and reports whether a job was handed out.
func gateClaimHTTP(t *testing.T, h http.Handler, id string) (bool, int) {
	t.Helper()
	r := httptest.NewRequest("POST", execPath+p.ClaimAny, strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer exec-secret")
	r.Header.Set("X-ClickVibe-Runner-ID", id)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
		t.Fatalf("claim route: %d %s", w.Code, w.Body.String())
	}
	return w.Code == http.StatusOK, w.Code
}

// gateLeases reports how many live leases the Server currently holds.
func gateLeases(s *Server) int {
	s.leases.Lock()
	defer s.leases.Unlock()
	return len(s.active)
}

// gateDecisionNoWait asserts the issue's decision record carries no armed
// wait, no blocked state and no lane move: the gate refusal is not an
// execution failure and never arms a retry schedule.
func gateDecisionNoWait(t *testing.T, pr p.Project, id string) {
	t.Helper()
	d := readDecisionOr(t, t.Context(), pr, id)
	if d.Wait != nil {
		t.Fatalf("gate refusal armed a wait: %+v", d.Wait)
	}
	if d.Hold != "" {
		t.Fatalf("gate refusal set hold %q", d.Hold)
	}
	if d.Lane != nil {
		t.Fatalf("gate refusal moved the lane: %+v", d.Lane)
	}
}

func gateSetRunnerCaps(t *testing.T, s *Server, id string, caps *p.RunnerCapabilities) {
	t.Helper()
	s.runnersMu.Lock()
	rec := s.runners[id]
	rec.snap.Capabilities = caps
	s.runners[id] = rec
	s.runnersMu.Unlock()
}

func gateCapsCodexModels(models ...string) *p.RunnerCapabilities {
	auth := p.CLIToolAuth{State: p.AuthConfigured}
	sandbox := p.SandboxObservation{State: p.ObservationAvailable}
	return &p.RunnerCapabilities{
		CLITools: []p.CLIToolObservation{{
			Name: p.CLIToolCodex, State: p.ObservationAvailable, Auth: &auth, Sandbox: &sandbox,
		}},
		ModelCatalog: []p.CLIModels{{CLI: p.CLIToolCodex, Models: models}},
	}
}

// TestClaimCapabilityGateAuthenticatedRoute1085 drives the real HTTP claim
// route: a compatible authenticated Runner receives the dispatch; the same
// Runner with a lost model catalog, lost auth, a failed sandbox or an
// expired heartbeat is refused with no lease, no wait and no failure, the
// issue stays claimable in place, and recovery re-opens dispatch without
// any data cleanup.
func TestClaimCapabilityGateAuthenticatedRoute1085(t *testing.T) {
	s, h, _, pr, _ := gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}

	got, code := gateClaimHTTP(t, h, gateRunnerGood)
	if !got || code != http.StatusOK {
		t.Fatalf("compatible runner must receive the dispatch: got=%v code=%d", got, code)
	}
	leased := gateLeases(s)

	// Lost model catalog: the model requirement can no longer be proven.
	gateSetRunnerCaps(t, s, gateRunnerGood, gateCapsCodexModels())
	got, _ = gateClaimHTTP(t, h, gateRunnerGood)
	if got {
		t.Fatal("runner without the required model catalog must not receive a dispatch")
	}
	if gateLeases(s) != leased {
		t.Fatalf("refusal created a lease: %d -> %d", leased, gateLeases(s))
	}
	gateDecisionNoWait(t, pr, "t1")
	gateDecisionNoWait(t, pr, "t2")

	// Lost auth: the concluded configured sub-observation is gone.
	gateSetRunnerCaps(t, s, gateRunnerGood, func() *p.RunnerCapabilities {
		caps := gateCapsCodexModels("gpt-x")
		caps.CLITools[0].Auth = &p.CLIToolAuth{State: p.AuthMissing}
		return caps
	}())
	if got, _ := gateClaimHTTP(t, h, gateRunnerGood); got {
		t.Fatal("runner with lost auth must not receive a dispatch")
	}
	gateDecisionNoWait(t, pr, "t2")

	// Sandbox self-check failed: #1024 must not repeat as a blind dispatch.
	gateSetRunnerCaps(t, s, gateRunnerGood, func() *p.RunnerCapabilities {
		caps := gateCapsCodexModels("gpt-x")
		caps.CLITools[0].Sandbox = &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused}
		return caps
	}())
	if got, _ := gateClaimHTTP(t, h, gateRunnerGood); got {
		t.Fatal("runner with failed sandbox self-check must not receive a dispatch")
	}
	gateDecisionNoWait(t, pr, "t2")

	// Heartbeat expired: the Runner is offline, not healthy.
	gateSetRunnerCaps(t, s, gateRunnerGood, gateCapsCodexModels("gpt-x"))
	runtimeOfflineRunner(t, s, gateRunnerGood)
	if got, _ := gateClaimHTTP(t, h, gateRunnerGood); got {
		t.Fatal("offline runner must not receive a dispatch")
	}
	gateDecisionNoWait(t, pr, "t2")
	if gateLeases(s) != leased {
		t.Fatalf("refusals changed the lease table: %d -> %d", leased, gateLeases(s))
	}

	// Recovery: the Runner comes back healthy with the exact model — no
	// manual data cleanup, dispatch resumes automatically.
	runtimeOnlineRunner(t, s, gateRunnerGood)
	got, _ = gateClaimHTTP(t, h, gateRunnerGood)
	if !got {
		t.Fatal("recovered runner must receive the next dispatch")
	}
}

// TestClaimCapabilityGateUnauthenticatedRequester1085 pins the exact
// authenticated requester boundary: while a requirement is active, a claim
// with an unregistered Runner ID and a claim with no Runner identity at all
// (the direct Server.Claim path) are both refused without a lease or a
// wait — an unknown fact never satisfies.
func TestClaimCapabilityGateUnauthenticatedRequester1085(t *testing.T) {
	s, h, _, pr, _ := gateEnv(t)
	modelBeat(t, h, gateRunnerB, gateCapsCodexModels("gpt-x"))
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	// Drop the only runner's heartbeat: the fleet is online-empty, so no
	// requester can prove the requirement.
	runtimeOfflineRunner(t, s, gateRunnerB)

	if got, _ := gateClaimHTTP(t, h, gateRunnerB); got {
		t.Fatal("unregistered runner must not receive a dispatch while a requirement is active")
	}
	j, err := s.claim(context.Background(), p.ClaimAny)
	if err != nil || j.Claim != "" {
		t.Fatalf("direct claim with no authenticated runner: job=%+v err=%v", j, err)
	}
	if gateLeases(s) != 0 {
		t.Fatalf("refusal created a lease: %d", gateLeases(s))
	}
	gateDecisionNoWait(t, pr, "t1")

	// The runner's heartbeat returns; the same header identity now dispatches.
	modelBeat(t, h, gateRunnerB, gateCapsCodexModels("gpt-x"))
	got, _ := gateClaimHTTP(t, h, gateRunnerB)
	if !got {
		t.Fatal("heartbeat-registered compatible runner must receive the dispatch")
	}
}

// TestClaimCapabilityGateRunnerDefaultTier1085 pins the tiered fold at the
// gate: a requirement that exists only in one Runner's own default tier
// gates exactly that Runner — the Runner whose fold resolves the
// requirement is refused until it satisfies it, while a Runner whose fold
// imposes nothing keeps dispatching; no-model compatibility is preserved.
func TestClaimCapabilityGateRunnerDefaultTier1085(t *testing.T) {
	s, h, _, _, _ := modelEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	addCapableRunner(t, s, gateRunnerB, map[string][]string{p.CLIToolCodex: {"other-m", "b-m"}})
	if _, err := s.SetRunnerDefaultModel(gateRunnerB, &p.IdentityModel{CLI: p.CLIToolCodex, Model: "b-m"}); err != nil {
		t.Fatalf("set runner default: %v", err)
	}
	// Runtime drift: B loses exactly the model its own default tier names.
	gateSetRunnerCaps(t, s, gateRunnerB, gateCapsCodexModels("other-m"))

	// Runner B's own fold demands codex/b-m, which B does not carry.
	if got, _ := gateClaimHTTP(t, h, gateRunnerB); got {
		t.Fatal("runner whose own default tier is unsatisfied must not receive a dispatch")
	}
	// Runner A's fold imposes nothing: no-model compatibility for A.
	got, _ := gateClaimHTTP(t, h, gateRunnerGood)
	if !got {
		t.Fatal("runner whose fold imposes no requirement must keep dispatching")
	}

	// B recovers by probing the exact model its default tier names; the
	// next claimable issue dispatches to it without any data cleanup.
	gateSetRunnerCaps(t, s, gateRunnerB, gateCapsCodexModels("b-m"))
	if got, _ := gateClaimHTTP(t, h, gateRunnerB); !got {
		t.Fatal("recovered runner B must receive the next dispatch")
	}
}

// TestClaimCapabilityGateQueueVerifyApplicability1085 proves the gate
// follows the job, not the entry point: while the project's model
// requirement blocks every ordinary team-round dispatch (empty fleet), the
// merge lane's mechanical no-model re-verification still dispatches — the
// queue keeps its existing #1064/#1022 checks and is never blocked here.
func TestClaimCapabilityGateQueueVerifyApplicability1085(t *testing.T) {
	s, _, f, pr, _ := gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}

	// Drive the candidate through the ordinary claim path with a ctx
	// runner, exactly as the handler would, then park it in the merge lane.
	ctx := context.WithValue(context.Background(), claimRunnerKey{}, runnerIdentity{id: gateRunnerGood})
	candidateFile(t, pr, "one.txt", "one")
	j, err := s.claim(ctx, p.ClaimAny)
	if err != nil || j.Claim == "" {
		t.Fatalf("candidate claim: %+v %v", j, err)
	}
	tree := gitTest(t, j.Project.Path, "write-tree")
	head := gitTest(t, j.Project.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate t1")
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, head)
	resetIndex(t, j.Project.Path)
	r := p.Result{Status: "ready", Summary: "done t1", Head: head, Evidence: "changed files: one.txt",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(context.Background(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if slot := laneOf(t, pr, "t1"); slot == nil {
		t.Fatal("finish did not park the candidate in the merge lane")
	}
	// Now the only capable runner's heartbeat expires: the fleet is blocked
	// for ordinary model work from here on.
	runtimeOfflineRunner(t, s, gateRunnerGood)
	if j, err := s.claim(context.Background(), p.ClaimWork); err != nil || j.Claim != "" {
		t.Fatalf("ordinary work claim under blocked fleet must be refused: %+v %v", j, err)
	}

	// The queue turn dispatches the mechanical re-verification despite the
	// empty, blocked fleet: a no-model job is out of this gate's scope.
	vj, err := s.claim(ctx, p.ClaimQueue)
	if err != nil || vj.Claim == "" || vj.Queue == nil {
		t.Fatalf("queue verify dispatch must not be model-gated: job=%+v err=%v", vj, err)
	}
}

// gateSnapshotModel reads one frozen member's model preference from a claim
// response.
func gateSnapshotModel(j p.Job, id string) *p.IdentityModel {
	if j.IdentitySnapshot == nil {
		return nil
	}
	for _, f := range j.IdentitySnapshot.Identities {
		if f.ID == id {
			return f.Model
		}
	}
	return nil
}

// gateClaimJob performs one authenticated claim and returns the full job.
func gateClaimJob(t *testing.T, h http.Handler, id string) p.Job {
	t.Helper()
	r := httptest.NewRequest("POST", execPath+p.ClaimAny, strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer exec-secret")
	r.Header.Set("X-ClickVibe-Runner-ID", id)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("claim route: %d %s", w.Code, w.Body.String())
	}
	var j p.Job
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	return j
}

// TestClaimCapabilityGateSnapshotCarriesFoldModels1085 pins the
// admission/execution identity: the outgoing frozen snapshot's member
// models are exactly the #1082 four-tier fold resolved for the
// authenticated requesting Runner — project default, global default,
// Runner default and project overlay tiers all land in the snapshot, so
// the Team can never silently substitute an unrelated Runner-local
// fallback for a configured tier.
func TestClaimCapabilityGateSnapshotCarriesFoldModels1085(t *testing.T) {
	codex := func(m string) *p.IdentityModel { return &p.IdentityModel{CLI: p.CLIToolCodex, Model: m} }

	// Project default tier: a fresh catalog with no identity model still
	// freezes the project default into every canonical member.
	s, h, _, _, _ := gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", codex("gpt-x")); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	j := gateClaimJob(t, h, gateRunnerGood)
	for _, id := range p.BaseIdentityIDs {
		if got := gateSnapshotModel(j, id); got == nil || got.CLI != p.CLIToolCodex || got.Model != "gpt-x" {
			t.Fatalf("project-default tier: %s frozen model %+v, want codex/gpt-x", id, got)
		}
	}

	// Global default tier: with no project default and no identity model,
	// the global default fills the snapshot.
	s, h, _, _, _ = gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"global-x"}})
	if _, err := s.SetGlobalDefaultModel(codex("global-x")); err != nil {
		t.Fatalf("set global default: %v", err)
	}
	j = gateClaimJob(t, h, gateRunnerGood)
	if got := gateSnapshotModel(j, "worker"); got == nil || got.Model != "global-x" {
		t.Fatalf("global-default tier: worker frozen model %+v, want codex/global-x", got)
	}

	// Runner default tier: the requirement only the requesting Runner's own
	// default tier resolves is exactly what its snapshot freezes.
	s, h, _, _, _ = gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolClaude: {"claude-y"}})
	if _, err := s.SetRunnerDefaultModel(gateRunnerGood, &p.IdentityModel{CLI: p.CLIToolClaude, Model: "claude-y"}); err != nil {
		t.Fatalf("set runner default: %v", err)
	}
	j = gateClaimJob(t, h, gateRunnerGood)
	if got := gateSnapshotModel(j, "worker"); got == nil || got.CLI != p.CLIToolClaude || got.Model != "claude-y" {
		t.Fatalf("runner-default tier: worker frozen model %+v, want claude/claude-y", got)
	}

	// Project overlay tier: the most specific tier wins the snapshot.
	s, h, _, _, _ = gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-x"}, p.CLIToolPi: {"pi-z"}})
	if _, err := s.SetProjectDefaultModel("demo", codex("gpt-x")); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	if _, err := s.SetProjectOverlay("demo", "worker", p.IdentityOverlay{Mode: p.IdentityOverlayAppend, Model: &p.IdentityModel{CLI: p.CLIToolPi, Model: "pi-z"}}); err != nil {
		t.Fatalf("set overlay: %v", err)
	}
	j = gateClaimJob(t, h, gateRunnerGood)
	if got := gateSnapshotModel(j, "worker"); got == nil || got.CLI != p.CLIToolPi || got.Model != "pi-z" {
		t.Fatalf("overlay tier: worker frozen model %+v, want pi/pi-z", got)
	}
	if got := gateSnapshotModel(j, "reviewer"); got == nil || got.Model != "gpt-x" {
		t.Fatalf("overlay tier keeps other members on the project default: reviewer %+v", got)
	}
}
