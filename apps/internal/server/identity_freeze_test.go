package server

// #1086: focused unit tests for the Server-side claim-time identity freeze —
// the frozen snapshot travels on every handed-out Job, expands layer 2 fully
// (global + project append/override + mounted snippets inline), carries the
// resolved model and narrowed tools, and stays byte-stable once claimed while
// background edits only affect later claims.

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// freezeFixture seeds one snippet, one custom global worker identity
// (prompt + snippet mount + concrete model + narrowed tools) and a project
// append overlay on the worker, then returns the server.
func freezeFixture(t *testing.T) *Server {
	t.Helper()
	s, _, _, _ := setup(t, false)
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
	after, err := s.freezeIdentitySnapshot("demo")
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
	base, err := s.freezeIdentitySnapshot("demo")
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
	snap, err := s.freezeIdentitySnapshot("demo")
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

func frozenIDs(snap p.IdentitySnapshot) []string {
	var out []string
	for _, id := range snap.Identities {
		out = append(out, id.ID)
	}
	return out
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
	_, err = s.freezeIdentitySnapshot("demo")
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
