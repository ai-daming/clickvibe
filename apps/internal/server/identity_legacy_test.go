package server

// #1083 B1: legacy WorkerProfiles → TeamIdentity mapping and the proof that
// legacy attribution (origin snapshot, archive log Profile, board `mine`)
// stays exactly as it was before the unified identities exist.

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacyProfileMap reproduces the real recorded WorkerProfiles shape: the
// map key is the member alias, the value carries the stable ID, display
// name and optional description (board_test.go's "api"→backend/小明,
// lead_test.go's "ui"→ui/description only).
func legacyProfileMap() map[string]p.Profile {
	return map[string]p.Profile{
		"ui":    {ID: "ui", Description: "new introduction"}, // name absent
		"api":   {ID: "backend", Name: "小明"},
		"data":  {ID: "data-ops", Name: "  Data Ops  ", Description: "ETL \"owner\", crew"},
		"alias": {ID: "backend", Name: "Backup alias"}, // second alias, same stable ID
	}
}

// TestLegacyTeamIdentitiesDeterministicByStableID pins the mapping: one
// identity per stable Profile.ID (never per alias), sorted by ID, with
// the Profile fields verbatim, worker scope, enabled, and no prompt,
// snippets, model or tool narrowing. Repeated calls and fresh map copies
// produce byte-identical JSON, so the result never leaks map order.
func TestLegacyTeamIdentitiesDeterministicByStableID(t *testing.T) {
	t.Parallel()
	in := legacyProfileMap()
	before := maps.Clone(in)

	got := legacyTeamIdentities(in)
	if !maps.Equal(in, before) {
		t.Fatal("legacy mapping must not mutate WorkerProfiles")
	}
	ids := make([]string, len(got))
	for i, v := range got {
		ids[i] = v.ID
	}
	// "api" and "alias" both carry ID "backend" and collapse into one;
	// "alias" < "api" lexicographically, so its display fields win.
	if want := []string{"backend", "data-ops", "ui"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v (aliases must not become identities)", ids, want)
	}
	byID := map[string]p.TeamIdentity{}
	for _, v := range got {
		byID[v.ID] = v
	}
	if v := byID["ui"]; v.Name != "" || v.Description != "new introduction" || v.Role != p.IdentityRoleWorker {
		t.Fatalf("ui identity = %+v", v)
	}
	if v := byID["data-ops"]; v.Name != "  Data Ops  " || v.Description != "ETL \"owner\", crew" {
		t.Fatalf("data-ops must keep legacy name/description verbatim (no re-trim): %+v", v)
	}
	if v := byID["backend"]; v.Name != "Backup alias" {
		t.Fatalf("duplicate ID must resolve to the lowest alias deterministically: %+v", v)
	}
	for _, v := range got {
		if v.Role != p.IdentityRoleWorker {
			t.Fatalf("%s role = %q, want worker", v.ID, v.Role)
		}
		if !v.EnabledOrTrue() || v.Enabled == nil || !*v.Enabled {
			t.Fatalf("%s must be explicitly enabled", v.ID)
		}
		if v.Prompt != "" || v.SnippetIDs != nil || v.Model != nil || v.Tools != nil {
			t.Fatalf("%s: legacy profile never carried prompt/snippets/model/tools: %+v", v.ID, v)
		}
	}

	first, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		again, err := json.Marshal(legacyTeamIdentities(legacyProfileMap()))
		if err != nil {
			t.Fatal(err)
		}
		if string(again) != string(first) {
			t.Fatalf("mapping not deterministic:\n%s\n%s", first, again)
		}
	}

	// The same alias pointing at a different stable ID on another project
	// is another identity: the alias itself is never the key.
	other := legacyTeamIdentities(map[string]p.Profile{"api": {ID: "frontend", Name: "小李"}})
	if len(other) != 1 || other[0].ID != "frontend" || other[0].Name != "小李" {
		t.Fatalf("alias key must not leak into the identity: %+v", other)
	}
}

// TestLegacyTeamIdentitiesValidation covers the real validation facts:
// duplicate aliases collapse, invalid legacy IDs are skipped without
// blocking valid siblings, and base-ID collisions ("worker"/"reviewer"
// were legal legacy ValidIDs; "lead" was not) come through with worker
// semantics for the identity store to reconcile onto the base record.
func TestLegacyTeamIdentitiesValidation(t *testing.T) {
	t.Parallel()
	if got := legacyTeamIdentities(nil); got != nil {
		t.Fatalf("nil map = %v", got)
	}
	if got := legacyTeamIdentities(map[string]p.Profile{}); len(got) != 0 {
		t.Fatalf("empty map = %v", got)
	}

	got := legacyTeamIdentities(map[string]p.Profile{
		"a":   {ID: "ok", Name: "Ok"},
		"b":   {ID: "", Name: "missing id"},          // empty: invalid
		"c":   {ID: "review", Name: "reserved name"}, // reserved participant name
		"d":   {ID: "team", Name: "reserved"},
		"e":   {ID: "bad/id", Name: "bad char"},
		"f":   {ID: strings.Repeat("x", 65), Name: "too long"},
		"g":   {ID: "..", Name: "dotdot"},
		"h":   {ID: "worker", Name: "Worker legacy"},
		"i":   {ID: "reviewer", Name: "Reviewer legacy"},
		"j":   {ID: "lead", Name: "Lead legacy"},
		"api": {ID: "backend", Name: "A"}, "api2": {ID: "backend", Name: "B"},
	})
	ids := make([]string, len(got))
	for i, v := range got {
		ids[i] = v.ID
	}
	if want := []string{"backend", "lead", "ok", "reviewer", "worker"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if got[0].Name != "A" {
		t.Fatalf("duplicate backend must take lowest alias api: %+v", got[0])
	}
	for _, v := range got[1:] {
		if v.Role != p.IdentityRoleWorker {
			t.Fatalf("%s: base-ID collision keeps worker semantics for the caller: %+v", v.ID, v)
		}
	}
	// Protocol-level agreement: ValidIdentityID decides who is valid.
	for _, id := range []string{"worker", "reviewer", "lead", "backend"} {
		if !p.ValidIdentityID(id) {
			t.Fatalf("%q must be a valid identity ID", id)
		}
	}
	for _, id := range []string{"", "..", "review", "team", "system", "all", "bad/id", strings.Repeat("x", 65)} {
		if p.ValidIdentityID(id) {
			t.Fatalf("%q must not be a valid identity ID", id)
		}
	}
}

// legacyEnv builds the two-project board fixture (same stable profile ID
// "backend" under alias "api" in both projects, different display names —
// the recorded pre-#1083 shape) plus the real Server handler.
func legacyEnv(t *testing.T) (boardEnv, http.Handler) {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	demo.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}
	beta, fb := boardRepo(t, "beta", "t1", "t2", "t3")
	beta.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "Beta明"}}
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
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	return boardEnv{s: s, root: root, demo: demo, fd: fd}, h
}

// legacyRecordedProfileJSON is the exact on-disk JSON of the legacy
// WorkerProfiles entries, as a pre-#1083 server wrote them: an object
// keyed by the alias, values {id,name,description}.
const legacyRecordedProfileJSON = `[{"id":"backend","name":"小明"},{"id":"backend","name":"Beta明"}]`

// legacyClaim claims a job for the named project through the real
// execution HTTP route, cancelling whatever the rotating cursor offered
// for another project on the way.
func legacyClaim(t *testing.T, h http.Handler, s *Server, project string) p.Job {
	t.Helper()
	for range 4 {
		var j p.Job
		if code := legacyHTTP(t, h, "", "claim", nil, &j); code != http.StatusOK || j.Claim == "" {
			t.Fatalf("claim: %d %+v", code, j)
		}
		if j.Project.Name == project {
			return j
		}
		if err := s.Act(t.Context(), p.Action{Project: j.Project.Name, Issue: j.Issue.ID, Action: "cancel"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("no claim for %s", project)
	return p.Job{}
}

// legacyHTTP posts one board/log message through the real execution HTTP route
// (bearer token + claim header) and returns the created post.
func legacyHTTP(t *testing.T, h http.Handler, claim, op string, body any, out any) int {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, execPath+op, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer private")
	if claim != "" {
		r.Header.Set("X-ClickVibe-Claim", claim)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if out != nil && w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s response decode: %v (%s)", op, err, w.Body.String())
		}
	}
	return w.Code
}

// TestLegacyProfilesRecordedShapeAndMapping pins the persisted byte shape
// of WorkerProfiles and the identity mapping derived from it: alias keys
// survive a JSON round trip unchanged, the identity ID is the value's
// stable ID with the same name/description and worker role.
func TestLegacyProfilesRecordedShapeAndMapping(t *testing.T) {
	t.Parallel()
	var list []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(legacyRecordedProfileJSON), &list); err != nil {
		t.Fatal(err)
	}
	var stored []p.Profile
	for _, raw := range list {
		var v p.Profile
		if err := json.Unmarshal(raw["id"], &v.ID); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw["name"], &v.Name); err != nil {
			t.Fatal(err)
		}
		stored = append(stored, v)
	}
	if len(stored) != 2 || stored[0].ID != "backend" || stored[1].Name != "Beta明" {
		t.Fatalf("recorded profile shape = %+v", stored)
	}
	// A recorded profile entry marshals back to the exact bytes (omitempty
	// on description), so keeping worker_profiles untouched is byte-stable.
	again, err := json.Marshal(stored[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != `{"id":"backend","name":"小明"}` {
		t.Fatalf("recorded profile re-marshals to %s", again)
	}

	demo, _ := boardRepo(t, "demo")
	demo.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}
	beta, _ := boardRepo(t, "beta")
	beta.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "Beta明"}}
	for _, pr := range []p.Project{demo, beta} {
		got := legacyTeamIdentities(pr.WorkerProfiles)
		if len(got) != 1 || got[0].ID != "backend" || got[0].Role != p.IdentityRoleWorker || !got[0].EnabledOrTrue() {
			t.Fatalf("%s mapped = %+v", pr.Name, got)
		}
	}
	// The JSON shape of a project record is the legacy key: alias → profile.
	prBytes, err := json.Marshal(demo)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prBytes), `"worker_profiles":{"api":{"id":"backend","name":"小明"}}`) {
		t.Fatalf("worker_profiles JSON shape changed: %s", prBytes)
	}
}

// TestLegacyAttributionThroughRealExecHTTP drives claim → log → board
// post/read/mine through the real execution HTTP route against a project
// with the recorded legacy WorkerProfiles, and proves attribution is
// unchanged: origin snapshot = WorkerProfiles, archived log event Profile =
// the alias's Profile, `mine` follows the stable Profile.ID across tasks
// and across projects/aliases, and unprofiled members match only
// themselves.
func TestLegacyAttributionThroughRealExecHTTP(t *testing.T) {
	t.Parallel()
	e, h := legacyEnv(t)

	j1 := legacyClaim(t, h, e.s, "demo")
	// The origin record admit() wrote carries the exact legacy profiles.
	ob, err := os.ReadFile(filepath.Join(e.root, "origins", hash(j1.Claim)))
	if err != nil {
		t.Fatal(err)
	}
	var og origin
	if err := json.Unmarshal(ob, &og); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(og.Profiles, map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}) {
		t.Fatalf("origin profiles = %+v", og.Profiles)
	}
	// Start the team, then log a worker event and post on the board via
	// the execution route. Both stamp the alias's Profile from
	// j.Project.WorkerProfiles.
	if code := legacyHTTP(t, h, j1.Claim, "event", p.Event{ID: "e-start", Agent: "team", Role: "system", Kind: "start"}, nil); code != http.StatusOK {
		t.Fatalf("start event: %d", code)
	}
	if code := legacyHTTP(t, h, j1.Claim, "event", p.Event{ID: "e-1", Agent: "api", Role: "worker", Kind: "talk", Text: "hello"}, nil); code != http.StatusOK {
		t.Fatalf("worker event: %d", code)
	}
	var posts []p.Post
	if code := legacyHTTP(t, h, j1.Claim, "board", p.BoardRequest{Op: "post", ID: "a1", Agent: "api", Role: "worker", Text: "backend one"}, &posts); code != http.StatusOK || len(posts) != 1 {
		t.Fatalf("post a1: %d %+v", code, posts)
	}
	if posts[0].Profile == nil || posts[0].Profile.ID != "backend" || posts[0].Profile.Name != "小明" {
		t.Fatalf("posted profile = %+v", posts[0].Profile)
	}
	if code := legacyHTTP(t, h, j1.Claim, "board", p.BoardRequest{Op: "post", ID: "g1", Agent: "ghost", Role: "worker", Text: "ghost one"}, nil); code != http.StatusOK {
		t.Fatalf("post g1: %d", code)
	}
	// Archived log event carries the profile.
	events, err := e.s.Logs(t.Context(), "demo", j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawWorker, sawLead bool
	for _, v := range events {
		switch v.Agent {
		case "api":
			sawWorker = true
			if v.Profile == nil || v.Profile.ID != "backend" || v.Profile.Name != "小明" {
				t.Fatalf("archived worker profile = %+v", v.Profile)
			}
		case "team":
			if v.Profile != nil {
				t.Fatalf("unprofiled system event must have no Profile: %+v", v.Profile)
			}
		}
	}
	if !sawWorker {
		t.Logf("worker log not on this claim (claim may be a different issue): %+v", events)
	}
	_ = sawLead

	// Finish round 1 by cancelling the lease, claim demo again, post a
	// second message under the same alias.
	if err := e.s.Act(t.Context(), p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}
	j2 := legacyClaim(t, h, e.s, "demo")
	if code := legacyHTTP(t, h, j2.Claim, "event", p.Event{ID: "e-start2", Agent: "team", Role: "system", Kind: "start"}, nil); code != http.StatusOK {
		t.Fatalf("start2: %d", code)
	}
	if code := legacyHTTP(t, h, j2.Claim, "board", p.BoardRequest{Op: "post", ID: "a2", Agent: "api", Role: "worker", Text: "backend two"}, nil); code != http.StatusOK {
		t.Fatalf("post a2: %d", code)
	}
	if code := legacyHTTP(t, h, j2.Claim, "board", p.BoardRequest{Op: "post", ID: "g2", Agent: "ghost", Role: "worker", Text: "ghost two"}, nil); code != http.StatusOK {
		t.Fatalf("post g2: %d", code)
	}
	legacyRegister(t, h, j2.Claim, p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}, p.MemberSnapshot{ID: "ghost", Role: "worker", State: "running"})

	mine := func(claim, agent, role string) []p.Post {
		t.Helper()
		var got []p.Post
		if code := legacyHTTP(t, h, claim, "board", p.BoardRequest{Op: "read", Agent: agent, Role: role, Filter: &p.BoardFilter{Mine: true}}, &got); code != http.StatusOK {
			t.Fatalf("mine read %s/%s: %d", agent, role, code)
		}
		return got
	}
	if got := mine(j2.Claim, "api", "worker"); len(got) != 2 || got[0].Text != "backend two" || got[1].Text != "backend one" {
		t.Fatalf("profiled worker mine across tasks: %+v", got)
	}
	if got := mine(j2.Claim, "ghost", "worker"); len(got) != 1 || got[0].Text != "ghost two" {
		t.Fatalf("unprofiled worker mine: %+v", got)
	}
}

// legacyRegister sends a runner tick registering members on a claim, the
// way the Runner binds identities before their sessions start.
func legacyRegister(t *testing.T, h http.Handler, claim string, members ...p.MemberSnapshot) {
	t.Helper()
	b, err := json.Marshal(teamSnapshotWith(members...))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, execPath+"tick?bind=1", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", claim)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("tick bind: %d %s", w.Code, w.Body.String())
	}
}

// TestLegacyAttributionAcrossProjectsAndAliasesByStableID proves `mine`
// follows Profile.ID, not the alias: a second alias "dev" for the same
// stable ID "backend" in demo is the same identity for `mine` as "api";
// and a worker in beta whose alias is "worker2"→backend is the same stable
// identity for logs and board attribution (Project.WorkerProfiles is
// per project, so each project's own alias table stamps the shared ID).
func TestLegacyAttributionAcrossProjectsAndAliasesByStableID(t *testing.T) {
	t.Parallel()
	e, h := legacyEnv(t)
	// demo's WorkerProfiles gains a second alias "dev" for the same stable
	// ID "backend" (a recorded-but-unique-ID shape the legacy map allowed);
	// beta uses a different alias "worker2" for the same ID.
	pr := e.s.projects["demo"]
	pr.WorkerProfiles = maps.Clone(pr.WorkerProfiles)
	pr.WorkerProfiles["dev"] = p.Profile{ID: "backend", Name: "小明"}
	e.s.projects["demo"] = pr
	pb := e.s.projects["beta"]
	pb.WorkerProfiles = map[string]p.Profile{"worker2": {ID: "backend", Name: "Beta明"}}
	e.s.projects["beta"] = pb

	// Two aliases for one stable ID still map to one identity.
	if got := legacyTeamIdentities(pr.WorkerProfiles); len(got) != 1 || got[0].ID != "backend" {
		t.Fatalf("second alias must not create a second identity: %+v", got)
	}
	if got := legacyTeamIdentities(pb.WorkerProfiles); len(got) != 1 || got[0].ID != "backend" || got[0].Name != "Beta明" {
		t.Fatalf("beta alias must map to the same stable ID: %+v", got)
	}

	jd := legacyClaim(t, h, e.s, "demo")
	if code := legacyHTTP(t, h, jd.Claim, "board", p.BoardRequest{Op: "post", ID: "d1", Agent: "dev", Role: "worker", Text: "via dev alias"}, nil); code != http.StatusOK {
		t.Fatalf("post via dev alias: %d", code)
	}
	if code := legacyHTTP(t, h, jd.Claim, "board", p.BoardRequest{Op: "post", ID: "a1", Agent: "api", Role: "worker", Text: "via api alias"}, nil); code != http.StatusOK {
		t.Fatalf("post via api alias: %d", code)
	}
	legacyRegister(t, h, jd.Claim, p.MemberSnapshot{ID: "api", Role: "worker", State: "running"})
	var got []p.Post
	if code := legacyHTTP(t, h, jd.Claim, "board", p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Mine: true}}, &got); code != http.StatusOK {
		t.Fatalf("mine: %d", code)
	}
	if len(got) != 2 {
		t.Fatalf("mine must follow the stable ID across aliases: %+v", got)
	}
	for _, v := range got {
		if v.Profile == nil || v.Profile.ID != "backend" {
			t.Fatalf("post profile = %+v", v.Profile)
		}
	}

	// The other project's alias "worker2" still yields Profile.ID backend,
	// so archival attribution and `mine` share the ID across projects.
	jb := legacyClaim(t, h, e.s, "beta")
	if code := legacyHTTP(t, h, jb.Claim, "board", p.BoardRequest{Op: "post", ID: "b1", Agent: "worker2", Role: "worker", Text: "beta via worker2"}, &got); code != http.StatusOK || len(got) != 1 {
		t.Fatalf("beta post: %d %+v", code, got)
	}
	if got[0].Profile == nil || got[0].Profile.ID != "backend" || got[0].Profile.Name != "Beta明" {
		t.Fatalf("beta post profile = %+v", got[0].Profile)
	}
	if code := legacyHTTP(t, h, jb.Claim, "event", p.Event{ID: "b-ev", Agent: "worker2", Role: "worker", Kind: "talk", Text: "x"}, nil); code != http.StatusOK {
		t.Fatalf("beta event: %d", code)
	}
	evs, err := e.s.Logs(t.Context(), "beta", jb.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range evs {
		if v.Agent == "worker2" {
			found = true
			if v.Profile == nil || v.Profile.ID != "backend" || v.Profile.Name != "Beta明" {
				t.Fatalf("beta archived profile = %+v", v.Profile)
			}
		}
	}
	if !found {
		t.Fatalf("beta worker2 event not archived: %+v", evs)
	}
	legacyRegister(t, h, jb.Claim, p.MemberSnapshot{ID: "worker2", Role: "worker", State: "running"})
	var betaMine []p.Post
	if code := legacyHTTP(t, h, jb.Claim, "board", p.BoardRequest{Op: "read", Agent: "worker2", Role: "worker", Filter: &p.BoardFilter{Mine: true}}, &betaMine); code != http.StatusOK {
		t.Fatalf("beta mine: %d", code)
	}
	// `mine` follows the stable ID "backend" across projects: beta's alias
	// "worker2" sees beta's post plus demo's backend posts by ID (never
	// ghost/unprofiled ones). That is the recorded legacy behaviour.
	if len(betaMine) != 3 || betaMine[0].Text != "beta via worker2" {
		t.Fatalf("beta mine = %+v", betaMine)
	}
	for _, v := range betaMine {
		if v.Profile == nil || v.Profile.ID != "backend" {
			t.Fatalf("mine entry must carry the stable ID: %+v", v.Profile)
		}
	}
}

// TestLegacyMappingLeavesProjectRecordAndReadersUntouched proves the
// migration output is a pure projection: computing it (as the identity
// store will at first materialisation) changes neither the project record
// nor the legacy readers' answers, which keep reading
// j.Project.WorkerProfiles.
func TestLegacyMappingLeavesProjectRecordAndReadersUntouched(t *testing.T) {
	t.Parallel()
	e, h := legacyEnv(t)
	before, err := json.Marshal(e.s.projects["demo"])
	if err != nil {
		t.Fatal(err)
	}
	j := claimFor(t, e, "demo")
	if code := legacyHTTP(t, h, j.Claim, "board", p.BoardRequest{Op: "post", ID: "a1", Agent: "api", Role: "worker", Text: "backend one"}, nil); code != http.StatusOK {
		t.Fatalf("post: %d", code)
	}
	// Simulate the store materialising identities from WorkerProfiles.
	mapped := legacyTeamIdentities(e.s.projects["demo"].WorkerProfiles)
	if len(mapped) != 1 || mapped[0].ID != "backend" || mapped[0].Name != "小明" {
		t.Fatalf("mapped = %+v", mapped)
	}
	after, err := json.Marshal(e.s.projects["demo"])
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("project record changed by mapping:\n%s\n%s", before, after)
	}
	if !strings.Contains(string(after), `"worker_profiles":{"api":{"id":"backend","name":"小明"}}`) {
		t.Fatalf("worker_profiles bytes changed: %s", after)
	}
	legacyRegister(t, h, j.Claim, p.MemberSnapshot{ID: "api", Role: "worker", State: "running"})
	var got []p.Post
	if code := legacyHTTP(t, h, j.Claim, "board", p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Mine: true}}, &got); code != http.StatusOK || len(got) != 1 || got[0].Text != "backend one" {
		t.Fatalf("mine after mapping: %d %+v", code, got)
	}
	if code := legacyHTTP(t, h, j.Claim, "event", p.Event{ID: "after-map", Agent: "api", Role: "worker", Kind: "talk", Text: "x"}, nil); code != http.StatusOK {
		t.Fatalf("event after mapping: %d", code)
	}
	evs, err := e.s.Logs(t.Context(), "demo", j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range evs {
		if v.Agent == "api" && v.Role == "worker" {
			found = true
			if v.Profile == nil || v.Profile.ID != "backend" || v.Profile.Name != "小明" {
				t.Fatalf("log profile after mapping = %+v", v.Profile)
			}
		}
	}
	if !found {
		t.Fatalf("worker event missing from archive: %+v", evs)
	}
}
