package server

// #1086: focused unit tests for the Server-side claim-time identity freeze —
// the frozen snapshot travels on every handed-out Job, expands layer 2 fully
// (global + project append/override + mounted snippets inline), carries the
// resolved model and narrowed tools, and stays byte-stable once claimed while
// background edits only affect later claims.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// freezeFixture seeds one snippet, one custom global worker identity
// (prompt + snippet mount + concrete model + narrowed tools) and a project
// append overlay on the worker, then returns the server.
func freezeFixture(t *testing.T) *Server {
	t.Helper()
	s, _, _, _ := setup(t, false)
	// #1082: the model-carrying fixture writes below run the config-time
	// capability gate, so a fully capable Runner must be online.
	addCapableRunner(t, s, "aaaaaaaaaaaaaaaa", map[string][]string{
		p.IdentityCLICodex: {"gpt-5.2"},
		p.IdentityCLIPi:    {"other/model", "glm-5.3"},
	})
	if _, err := s.CreateSnippet("style-go", p.SnippetInput{Name: "Go style", Body: "Always run gofmt before committing."}); err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := s.CreateGlobalIdentity(p.TeamIdentity{
		ID:          "go-worker",
		Name:        "Go Worker",
		Description: "writes Go services",
		Role:        p.IdentityRoleWorker,
		Prompt:      "Write Go code with tests.",
		SnippetIDs:  []string{"style-go"},
		Model:       &p.IdentityModel{CLI: p.IdentityCLICodex, Model: "gpt-5.2", Effort: "high"},
		Tools:       []string{"cv_exec", "cv_team", "cv_talk", "cv_inbox", "cv_done"},
		Enabled:     &enabled,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetProjectOverlay("demo", "worker", p.IdentityOverlay{Mode: p.IdentityOverlayAppend, PromptAppend: "Project append: follow the repo AGENTS.md."}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFreezeSnapshotClaim1086(t *testing.T) {
	s := freezeFixture(t)
	j, _ := ready(t, s)
	snap := j.IdentitySnapshot
	if snap == nil {
		t.Fatal("claim carried no IdentitySnapshot")
	}
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	if snap.Version != p.SnapshotDigest(*snap) {
		t.Fatalf("version %q does not seal the content", snap.Version)
	}
	var ids []string
	for _, id := range snap.Identities {
		ids = append(ids, id.ID)
	}
	// Base trio first in canonical order, then global customs by ID. The
	// project-local list is empty here.
	if got, want := strings.Join(ids, ","), "lead,worker,reviewer,go-worker"; got != want {
		t.Fatalf("identity order %q, want %q", got, want)
	}
	byID := map[string]p.FrozenIdentity{}
	for _, id := range snap.Identities {
		byID[id.ID] = id
	}
	// The worker identity carries the fully expanded layer 2: global
	// factory prompt, the project append, the snippet body inline and the
	// closing system declaration — and never the layer-1 base.
	w := byID["worker"]
	for _, part := range []string{"Project append: follow the repo AGENTS.md", "系统声明"} {
		if !strings.Contains(w.Prompt, part) {
			t.Fatalf("frozen worker prompt misses %q:\n%s", part, w.Prompt)
		}
	}
	if strings.Contains(w.Prompt, "[层 1 · 系统权限与流程底座]") {
		t.Fatal("frozen prompt must not carry the layer-1 base")
	}
	// The custom identity shows its description, prompt, snippet body,
	// concrete model and narrowed tools.
	g := byID["go-worker"]
	for _, part := range []string{"定位：writes Go services", "Write Go code with tests.", "Always run gofmt before committing."} {
		if !strings.Contains(g.Prompt, part) {
			t.Fatalf("frozen go-worker prompt misses %q:\n%s", part, g.Prompt)
		}
	}
	if g.Role != p.IdentityRoleWorker || g.Name != "Go Worker" {
		t.Fatalf("frozen custom identity %+v", g)
	}
	if g.Model == nil || g.Model.CLI != p.IdentityCLICodex || g.Model.Model != "gpt-5.2" || g.Model.Effort != "high" {
		t.Fatalf("frozen model %+v", g.Model)
	}
	if got := g.Tools; len(got) != 5 || got[0] != "cv_exec" || got[len(got)-1] != "cv_done" {
		t.Fatalf("frozen tools %v", got)
	}
	// A nil whitelist stays nil — the role's full set.
	if l := byID["lead"]; l.Tools != nil {
		t.Fatalf("lead tools %v, want nil", l.Tools)
	}
}

func TestFreezeSnapshotImmuneToBackgroundEdits1086(t *testing.T) {
	s := freezeFixture(t)
	// First claim freezes; the snapshot value is the Team's own copy.
	j, _ := ready(t, s)
	before := *j.IdentitySnapshot
	if err := before.Validate(); err != nil {
		t.Fatal(err)
	}
	// Background edits after the claim: rewrite the worker prompt, the
	// snippet body and the custom identity's model/tools, then delete the
	// custom identity outright.
	if _, err := s.UpdateGlobalIdentity("worker", p.TeamIdentity{
		ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "REWRITTEN worker discipline.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSnippet("style-go", p.SnippetInput{Name: "Go style", Body: "REWRITTEN style body."}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateGlobalIdentity("go-worker", p.TeamIdentity{
		ID: "go-worker", Name: "Go Worker", Role: p.IdentityRoleWorker, Prompt: "REWRITTEN go prompt.",
		Model: &p.IdentityModel{CLI: p.IdentityCLIPi, Model: "other/model", Effort: "low"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteGlobalIdentity("go-worker"); err != nil {
		t.Fatal(err)
	}
	// The claimed snapshot is byte-identical and still validates against
	// its own digest: no mid-flight drift.
	if err := before.Validate(); err != nil {
		t.Fatalf("claimed snapshot drifted: %v", err)
	}
	if got := p.SnapshotDigest(before); got != before.Version {
		t.Fatalf("claimed digest %q recomputed %q", before.Version, got)
	}
	if !strings.Contains(before.Identities[1].Prompt, "Project append: follow the repo AGENTS.md") ||
		strings.Contains(before.Identities[1].Prompt, "REWRITTEN") {
		t.Fatal("claimed snapshot picked up a background edit")
	}
	// A later claim resolves the edited state instead: new digest, new
	// prompt, custom identity gone.
	after, err := s.freezeIdentitySnapshot(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if after.Version == before.Version {
		t.Fatal("background edits did not change the snapshot version")
	}
	if !strings.Contains(after.Identities[1].Prompt, "REWRITTEN worker discipline") {
		t.Fatalf("later claim did not see the edit:\n%s", after.Identities[1].Prompt)
	}
	for _, id := range after.Identities {
		if id.ID == "go-worker" {
			t.Fatal("deleted custom identity reappeared in a later claim")
		}
	}
}

func TestFreezeSnapshotProjectOverrideAndLocal1086(t *testing.T) {
	s, _, _, _ := setup(t, false)
	// Baseline: the default worker text is the inherited global prompt.
	base, err := s.freezeIdentitySnapshot(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	var defaultWorkerPrompt string
	for _, id := range base.Identities {
		if id.ID == "worker" {
			defaultWorkerPrompt = id.Prompt
		}
	}
	if _, err := s.CreateSnippet("shared", p.SnippetInput{Name: "Shared", Body: "shared snippet body"}); err != nil {
		t.Fatal(err)
	}
	// Clone-independent override: the worker's whole prompt and snippet
	// list are replaced by the project's own.
	if _, err := s.SetProjectOverlay("demo", "worker", p.IdentityOverlay{
		Mode: p.IdentityOverlayOverride, Prompt: "Project-owned worker prompt.", SnippetIDs: []string{"shared"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProjectLocalIdentity("demo", p.TeamIdentity{
		ID: "doc-writer", Name: "Doc Writer", Role: p.IdentityRoleWorker, Prompt: "Own the docs.",
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.freezeIdentitySnapshot(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]p.FrozenIdentity{}
	for _, id := range snap.Identities {
		byID[id.ID] = id
	}
	if len(snap.Identities) != 4 {
		t.Fatalf("identities %v", frozenIDs(snap))
	}
	if got := strings.Join(frozenIDs(snap), ","); got != "lead,worker,reviewer,doc-writer" {
		t.Fatalf("order %q", got)
	}
	if w := byID["worker"]; !strings.Contains(w.Prompt, "Project-owned worker prompt.") ||
		!strings.Contains(w.Prompt, "shared snippet body") ||
		strings.Contains(w.Prompt, defaultWorkerPrompt) {
		// The override replaces the global text wholesale; the factory
		// worker text must not survive.
		t.Fatalf("override prompt:\n%s", w.Prompt)
	}
	if d := byID["doc-writer"]; !strings.Contains(d.Prompt, "Own the docs.") {
		t.Fatalf("local prompt:\n%s", d.Prompt)
	}
}

// TestFreezeSnapshotLeaseReplayAndTakeover1086 pins the Team-continuation
// boundary (#1086, docs/design/standalone-team.md): a live lease is the
// same Team — every replay of the claim returns the stored Job, so the
// frozen snapshot and its digest survive any background identity edit —
// while a claim after the lease expired is a new Team (a new claim token
// and a fresh freeze at the new dispatch time).
func TestFreezeSnapshotLeaseReplayAndTakeover1086(t *testing.T) {
	s := freezeFixture(t)
	j, _ := ready(t, s)
	frozen := *j.IdentitySnapshot

	// Background edits after the claim: the in-flight Team's basis must not
	// move. A live-lease replay (the heartbeat path) hands back the stored
	// job, frozen snapshot and digest unchanged.
	if _, err := s.UpdateGlobalIdentity("worker", p.TeamIdentity{
		ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "REWRITTEN worker discipline.",
	}); err != nil {
		t.Fatal(err)
	}
	replayed, err := s.current(j.Claim, false)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.IdentitySnapshot == nil || replayed.IdentitySnapshot.Version != frozen.Version {
		t.Fatalf("live-lease replay drifted: frozen %q replayed %v", frozen.Version, replayed.IdentitySnapshot)
	}
	// Renewing the same live lease is the same story.
	if _, err := s.current(j.Claim, true); err != nil {
		t.Fatal(err)
	}
	if again, err := s.current(j.Claim, false); err != nil || again.IdentitySnapshot.Version != frozen.Version {
		t.Fatalf("renewed replay drifted: %v %v", again.IdentitySnapshot, err)
	}

	// A Runner loss expires the lease; the takeover claim opens a new Team:
	// new claim token, and the snapshot re-frozen at the new dispatch time —
	// the edit now shows, with a different digest sealing it.
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Minute)
	s.leases.Unlock()
	next, err := s.Claim(claimCtx())
	if err != nil || next.Claim == "" {
		t.Fatalf("takeover claim: %v %+v", err, next)
	}
	if next.Claim == j.Claim {
		t.Fatal("takeover reused the old claim token")
	}
	if next.IdentitySnapshot == nil {
		t.Fatal("takeover carried no IdentitySnapshot")
	}
	if next.IdentitySnapshot.Version == frozen.Version {
		t.Fatal("takeover replayed the expired Team's frozen snapshot")
	}
	var workerPrompt string
	for _, id := range next.IdentitySnapshot.Identities {
		if id.ID == "worker" {
			workerPrompt = id.Prompt
		}
	}
	if !strings.Contains(workerPrompt, "REWRITTEN worker discipline") {
		t.Fatalf("takeover did not re-freeze the edited catalog:\n%s", workerPrompt)
	}
	if err := next.IdentitySnapshot.Validate(); err != nil {
		t.Fatal(err)
	}
}

func frozenIDs(snap p.IdentitySnapshot) []string {
	var out []string
	for _, id := range snap.Identities {
		out = append(out, id.ID)
	}
	return out
}

// TestFreezeRejectsPartialModelPreference1086 pins the compatibility
// boundary for preexisting partial IdentityModel preferences: the catalog
// legitimately stores CLI-only or model-only preferences (empty fields
// inherit down the §4.2 layers), but a frozen model must be concrete —
// once frozen it would leave the Team guessing — so the claim fails loudly
// with a bounded cause (§4.3, never a silent fallback).
func TestFreezeRejectsPartialModelPreference1086(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    p.IdentityModel
	}{
		{"cli-only", p.IdentityModel{CLI: p.IdentityCLIPi}},
		{"model-only", p.IdentityModel{Model: "glm-5.3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := setup(t, false)
			// The catalog accepts the partial preference at write time, which
			// runs the #1082 gate: a Runner with a concluded pi probe and model
			// catalog must be online.
			addCapableRunner(t, s, "aaaaaaaaaaaaaaaa", map[string][]string{
				p.IdentityCLIPi: {"glm-5.3"},
			})
			// The catalog accepts the partial preference at write time.
			if _, err := s.UpdateGlobalIdentity("worker", p.TeamIdentity{
				ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Model: &tc.m,
			}); err != nil {
				t.Fatalf("catalog must accept a partial preference: %v", err)
			}
			_, err := s.freezeIdentitySnapshot(context.Background(), "demo")
			if err == nil || !strings.Contains(err.Error(), "frozen model must be concrete") {
				t.Fatalf("freeze error %v, want the bounded concrete-model cause", err)
			}
		})
	}
}

func TestFreezeRejectsDisabledBaseIdentity1086(t *testing.T) {
	s, _, _, _ := setup(t, false)
	// Simulate a hand-edited catalog that disabled the canonical worker:
	// the HTTP layer refuses this write (ErrIdentityBase), but the claim
	// must still fail loudly rather than start a team without a producer.
	s.identitiesLock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	next := cloneIdentityCatalog(cat)
	w := cloneIdentity(next.Global["worker"])
	w.Enabled = &disabled
	next.Global["worker"] = w
	if err := s.saveIdentitiesLocked(next); err != nil {
		t.Fatal(err)
	}
	s.identities.catalog = next
	s.identitiesUnlock()
	_, err = s.freezeIdentitySnapshot(context.Background(), "demo")
	if err == nil || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("freeze error %v, want a diagnosable disabled-worker cause", err)
	}
	// A job handed out by a healthy catalog validates; a snapshot that
	// would smuggle a disabled trio member never validates.
	snap := p.IdentitySnapshot{Identities: []p.FrozenIdentity{{ID: "lead", Name: "L", Role: p.IdentityRoleLead}}}.Freeze()
	if err := snap.Validate(); err == nil {
		t.Fatal("snapshot without the base trio validated")
	}
}

// TestFreezeOverlayEffortOnlyInheritsConcreteModel1086 pins the shared
// effective preparation (#1086 follow-up): an effort-only project overlay
// must keep the global identity's concrete CLI and model — assembleIdentity
// replaces the model wholesale, so the freeze (like the admin preview) has
// to resolve the effective model and narrowed tools before assembly. The
// admin preview and the frozen snapshot must agree byte-for-byte.
func TestFreezeOverlayEffortOnlyInheritsConcreteModel1086(t *testing.T) {
	s := freezeFixture(t)
	if _, err := s.SetProjectOverlay("demo", "go-worker", p.IdentityOverlay{
		Mode:  p.IdentityOverlayAppend,
		Model: &p.IdentityModel{Effort: "low"},
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.freezeIdentitySnapshot(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	var frozen *p.FrozenIdentity
	for i := range snap.Identities {
		if snap.Identities[i].ID == "go-worker" {
			frozen = &snap.Identities[i]
		}
	}
	if frozen == nil {
		t.Fatal("snapshot lost go-worker")
	}
	if frozen.Model == nil || frozen.Model.CLI != p.IdentityCLICodex || frozen.Model.Model != "gpt-5.2" || frozen.Model.Effort != "low" {
		t.Fatalf("frozen model %+v, want the global CLI/model with the overlay effort", frozen.Model)
	}
	// Tools carry no overlay narrowing here: the global whitelist as stored.
	if got, want := frozen.Tools, []string{"cv_exec", "cv_team", "cv_talk", "cv_inbox", "cv_done"}; !slices.Equal(got, want) {
		t.Fatalf("frozen tools %v, want %v", got, want)
	}

	// The admin preview resolves the very same effective model and tools.
	body := `{"project":"demo","id":"go-worker"}`
	req := httptest.NewRequest(http.MethodPost, "/api/identities/preview", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.identitiesPreview(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status %d: %s", rec.Code, rec.Body.String())
	}
	var resp p.IdentityPreviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Model == nil || resp.Model.CLI != frozen.Model.CLI || resp.Model.Model != frozen.Model.Model || resp.Model.Effort != frozen.Model.Effort {
		t.Fatalf("preview model %+v diverges from frozen %+v", resp.Model, frozen.Model)
	}
	if !slices.Equal(resp.Tools, frozen.Tools) {
		t.Fatalf("preview tools %v diverge from frozen %v", resp.Tools, frozen.Tools)
	}
}

// TestFreezeOverlayToolNarrowing1086 pins the narrowing half of the shared
// preparation: a project overlay may only subtract from the global
// whitelist, and the frozen snapshot carries the intersection in global
// order — never the raw overlay list.
func TestFreezeOverlayToolNarrowing1086(t *testing.T) {
	s := freezeFixture(t)
	if _, err := s.SetProjectOverlay("demo", "go-worker", p.IdentityOverlay{
		Mode:  p.IdentityOverlayAppend,
		Tools: []string{"cv_inbox", "cv_done", "cv_talk", "cv_team"},
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.freezeIdentitySnapshot(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range snap.Identities {
		if id.ID != "go-worker" {
			continue
		}
		// Intersection in global order: cv_exec is subtracted and the
		// overlay's own scrambled order never leaks through.
		if got, want := id.Tools, []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}; !slices.Equal(got, want) {
			t.Fatalf("frozen tools %v, want the narrowed %v", got, want)
		}
		return
	}
	t.Fatal("snapshot lost go-worker")
}

// TestQueueVerifyDispatchIgnoresMalformedIdentityCatalog pins the follow-up
// boundary: the queue re-verification is a mechanical no-model job and its
// dispatch must not consult the identity catalog — a hand-broken catalog
// (here: a disabled canonical worker) still dispatches the verify job, with
// no snapshot attached, while an ordinary claim keeps failing loudly.
func TestQueueVerifyDispatchIgnoresMalformedIdentityCatalog1086(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	s.identitiesLock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	next := cloneIdentityCatalog(cat)
	w := cloneIdentity(next.Global["worker"])
	w.Enabled = &disabled
	next.Global["worker"] = w
	if err := s.saveIdentitiesLocked(next); err != nil {
		t.Fatal(err)
	}
	s.identities.catalog = next
	s.identitiesUnlock()
	if _, err := s.freezeIdentitySnapshot(context.Background(), pr.Name); err == nil {
		t.Fatal("catalog with a disabled base identity must fail the ordinary freeze")
	}
	j, err := s.queueTurn(t.Context(), pr, false, false)
	if err != nil || j.Claim == "" || j.Queue == nil {
		t.Fatalf("mechanical queue dispatch must ignore the broken catalog: %+v %v", j, err)
	}
	if j.IdentitySnapshot != nil {
		t.Fatal("queue verify job must carry no identity snapshot")
	}
}
