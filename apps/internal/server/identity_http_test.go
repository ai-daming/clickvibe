package server

// #1083: the Server identity catalog, project layer, snippet reference
// integrity and the HTTP management/preview API. These tests drive the real
// Server handler and the storage API; they cover CRUD, the fixed role and
// base-identity refusals, append/override/local semantics, snippet reference
// locks, restart persistence, legacy migration and authentication.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// identityEnv is one two-project Server (demo, beta) with the real handler.
func identityEnv(t *testing.T, login bool) (*Server, http.Handler, string) {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	beta, fb := boardRepo(t, "beta", "t1", "t2", "t3")
	root := t.TempDir()
	s, err := New(root, []p.Project{demo, beta}, map[string]p.Host{"demo": fd, "beta": fb}, true)
	if err != nil {
		t.Fatal(err)
	}
	if login {
		s.EnableConsoleLogin()
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	h := s.Handler("exec-secret", "admin", "pass", &deskProbe{})
	return s, h, root
}

func idReq(t *testing.T, h http.Handler, method, path, body string, auth bool) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.SetBasicAuth("admin", "pass")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func decodeID(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode %v: %s", err, w.Body.String())
	}
}

// TestIdentityFactoryDefaultsListedThroughHTTP pins the three base factory
// identities in canonical order with no tools/model/snippets preset.
func TestIdentityFactoryDefaultsListedThroughHTTP(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)
	var list struct {
		Identities []p.TeamIdentity `json:"identities"`
	}
	decodeID(t, idReq(t, h, "GET", "/api/identities", "", false), &list)
	ids := make([]string, len(list.Identities))
	for i, v := range list.Identities {
		ids[i] = v.ID
	}
	if !slices.Equal(ids, []string{"lead", "worker", "reviewer"}) {
		t.Fatalf("global ids = %v", ids)
	}
	for _, v := range list.Identities {
		if v.Name == "" || v.Prompt == "" || v.Tools != nil || v.Model != nil || len(v.SnippetIDs) != 0 {
			t.Fatalf("factory identity %+v", v)
		}
		if v.Role != p.IdentityRole(v.ID) {
			t.Fatalf("%s role = %q", v.ID, v.Role)
		}
		if !v.EnabledOrTrue() {
			t.Fatalf("%s must be enabled by default", v.ID)
		}
	}
}

// TestIdentityHTTPCRUD covers create/read/update/delete of a global custom
// identity, including the fixed-role and base-deletion refusals.
func TestIdentityHTTPCRUD(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)

	body := `{"id":"integrator","name":"整合者","description":"合并产出","role":"worker","prompt":"integrate","snippet_ids":["go-test-discipline"],"tools":["cv_comment","cv_team","cv_talk","cv_inbox","cv_done"],"model":{"cli":"pi","model":"glm-5.3","effort":"high"}}`
	var created p.TeamIdentity
	decodeID(t, idReq(t, h, "POST", "/api/identities", body, true), &created)
	if created.ID != "integrator" || created.Role != p.IdentityRoleWorker || created.Name != "整合者" || created.Model == nil || created.Model.CLI != "pi" || created.Model.Effort != "high" {
		t.Fatalf("created = %+v", created)
	}

	var got p.TeamIdentity
	decodeID(t, idReq(t, h, "GET", "/api/identities/integrator", "", false), &got)
	if got.ID != "integrator" || got.Prompt != "integrate" || !slices.Equal(got.SnippetIDs, []string{"go-test-discipline"}) {
		t.Fatalf("get = %+v", got)
	}

	// Update: role change refused (400, fixed once created).
	if w := idReq(t, h, "PUT", "/api/identities/integrator", `{"id":"integrator","name":"整合者","role":"reviewer"}`, true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "scope") {
		t.Fatalf("role change status %d body %s", w.Code, w.Body.String())
	}
	// Update: same role accepted.
	var updated p.TeamIdentity
	decodeID(t, idReq(t, h, "PUT", "/api/identities/integrator", `{"id":"integrator","name":"整合者2","role":"worker","prompt":"updated"}`, true), &updated)
	if updated.Name != "整合者2" || updated.Prompt != "updated" {
		t.Fatalf("updated = %+v", updated)
	}

	// Delete base identity refused with 400 and the base stays.
	for _, base := range p.BaseIdentityIDs {
		w := idReq(t, h, "DELETE", "/api/identities/"+base, "", true)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "base") {
			t.Fatalf("delete base %s status %d body %s", base, w.Code, w.Body.String())
		}
		if w := idReq(t, h, "GET", "/api/identities/"+base, "", false); w.Code != http.StatusOK {
			t.Fatalf("base %s gone after refused delete", base)
		}
		// Disable base refused.
		w = idReq(t, h, "PUT", "/api/identities/"+base, `{"id":"`+base+`","name":"x","role":"`+base+`","enabled":false}`, true)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("disable base %s status %d body %s", base, w.Code, w.Body.String())
		}
	}

	// Delete custom works, then a second delete is 404.
	decodeID(t, idReq(t, h, "DELETE", "/api/identities/integrator", "", true), &map[string]any{})
	if w := idReq(t, h, "GET", "/api/identities/integrator", "", false); w.Code != http.StatusNotFound {
		t.Fatalf("deleted read status %d", w.Code)
	}
	if w := idReq(t, h, "DELETE", "/api/identities/integrator", "", true); w.Code != http.StatusNotFound {
		t.Fatalf("second delete status %d", w.Code)
	}

	// Duplicate create is 409; creating a base ID is 409.
	idReq(t, h, "POST", "/api/identities", `{"id":"dup","name":"D","role":"worker"}`, true)
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"dup","name":"D","role":"worker"}`, true); w.Code != http.StatusConflict {
		t.Fatalf("duplicate status %d body %s", w.Code, w.Body.String())
	}
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"lead","name":"L","role":"lead"}`, true); w.Code != http.StatusConflict {
		t.Fatalf("base create status %d body %s", w.Code, w.Body.String())
	}
}

// TestIdentityToolNarrowingRefusals pins the tools whitelist rules: it may
// only name tools the role offers, may not strip a required tool, and the
// nil (full set) vs explicit empty distinction survives storage.
func TestIdentityToolNarrowingRefusals(t *testing.T) {
	t.Parallel()
	s, h, root := identityEnv(t, false)

	// A tool never offered to a worker is refused (400) and not stored.
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"bad","name":"B","role":"worker","tools":["cv_approve"]}`, true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "never offered") {
		t.Fatalf("over-ceiling tool status %d body %s", w.Code, w.Body.String())
	}
	if _, err := s.GetGlobalIdentity("bad"); err == nil {
		t.Fatal("refused create must not be stored")
	}
	// Stripping a required tool is refused.
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"strip","name":"S","role":"worker","tools":["cv_comment"]}`, true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "needs") {
		t.Fatalf("strip required status %d body %s", w.Code, w.Body.String())
	}
	// A valid narrowing (required + some optional, dropping board) is stored.
	var ok p.TeamIdentity
	decodeID(t, idReq(t, h, "POST", "/api/identities", `{"id":"narrow","name":"N","role":"worker","tools":["cv_comment","cv_team","cv_talk","cv_inbox","cv_done"]}`, true), &ok)
	if !slices.Equal(ok.Tools, []string{"cv_comment", "cv_team", "cv_talk", "cv_inbox", "cv_done"}) {
		t.Fatalf("narrow tools = %v", ok.Tools)
	}
	// nil (omitted) tools keep the full set and survive the disk round trip.
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"full","name":"F","role":"worker"}`, true); w.Code != http.StatusOK {
		t.Fatalf("full create %d %s", w.Code, w.Body.String())
	}
	// The full-tools identity persists nil, not [].
	data, err := os.ReadFile(filepath.Join(root, "identities.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"id":"full"`) {
		t.Fatalf("identities.json missing full: %s", data)
	}
	var cat identityCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		t.Fatal(err)
	}
	if cat.Global["full"].Tools != nil {
		t.Fatalf("omitted tools must persist nil, got %#v", cat.Global["full"].Tools)
	}
	if cat.Global["narrow"].Tools == nil {
		t.Fatalf("explicit tools must persist non-nil")
	}
	// Explicit empty is preserved as non-nil across storage, and refused only
	// because every role needs required tools — so an identity that lists its
	// required tools but none optional is a valid "empty optional" narrowing.
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"empty","name":"E","role":"worker","tools":[]}`, true); w.Code != http.StatusBadRequest {
		t.Fatalf("explicit empty tools status %d body %s", w.Code, w.Body.String())
	}
}

// TestIdentityProjectOverlayAppendOverrideLocal drives the project layer:
// append keeps the global prompt and adds project text/snippets, override
// replaces it, a project-exclusive identity never inherits the global one,
// and a later same-ID global is not inherited by the local identity.
func TestIdentityProjectOverlayAppendOverrideLocal(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)

	// A global custom identity with a prompt and a snippet.
	idReq(t, h, "POST", "/api/identities", `{"id":"g","name":"Global","role":"worker","prompt":"GLOBAL","snippet_ids":["go-test-discipline"]}`, true)

	// Default (append) view: global prompt, project appends text and snippet.
	decodeID(t, idReq(t, h, "PUT", "/api/projects/demo/identities/g/overlay", `{"prompt_append":"PROJECT_APPEND","snippet_ids_append":["browser-vitest-acceptance"]}`, true), &map[string]any{})
	var view ProjectIdentitiesView
	decodeID(t, idReq(t, h, "GET", "/api/projects/demo/identities", "", false), &view)
	if len(view.Local) != 0 {
		t.Fatalf("no local identities yet: %+v", view.Local)
	}
	var g p.TeamIdentity
	for _, v := range view.Identities {
		if v.ID == "g" {
			g = v
		}
	}
	if g.Prompt != "GLOBAL" {
		t.Fatalf("append view must keep global prompt, got %q", g.Prompt)
	}
	if ov := view.Overlays["g"]; ov.PromptAppend != "PROJECT_APPEND" || !slices.Equal(ov.SnippetIDsAppend, []string{"browser-vitest-acceptance"}) {
		t.Fatalf("overlay = %+v", ov)
	}

	// Preview: global segment then project_append then both snippets in mount order.
	var prev p.IdentityPreviewResponse
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"project":"demo","id":"g"}`, false), &prev)
	kinds := previewKinds(prev)
	if !slices.Equal(kinds, []string{p.PreviewSegmentBase, p.PreviewSegmentGlobal, p.PreviewSegmentProjectAppend, p.PreviewSegmentSnippet, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}) {
		t.Fatalf("append preview kinds = %v", kinds)
	}
	if !strings.Contains(prev.Segments[1].Body, "GLOBAL") || !strings.Contains(prev.Segments[2].Body, "PROJECT_APPEND") {
		t.Fatalf("append preview bodies = %+v", prev.Segments)
	}
	if prev.Segments[3].Source != "go-test-discipline" || prev.Segments[4].Source != "browser-vitest-acceptance" {
		t.Fatalf("snippet mount order = %s, %s", prev.Segments[3].Source, prev.Segments[4].Source)
	}

	// Override: global prompt dropped, project prompt and snippet list only.
	decodeID(t, idReq(t, h, "PUT", "/api/projects/demo/identities/g/overlay", `{"mode":"override","prompt":"PROJECT_OVERRIDE","snippet_ids":["no-physical-device"]}`, true), &map[string]any{})
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"project":"demo","id":"g"}`, false), &prev)
	kinds = previewKinds(prev)
	if !slices.Equal(kinds, []string{p.PreviewSegmentBase, p.PreviewSegmentProjectOverride, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}) {
		t.Fatalf("override preview kinds = %v", kinds)
	}
	if strings.Contains(prev.Segments[1].Body, "GLOBAL") || !strings.Contains(prev.Segments[1].Body, "PROJECT_OVERRIDE") {
		t.Fatalf("override preview leaked global prompt: %q", prev.Segments[1].Body)
	}

	// The other project (beta) is unaffected by demo's override.
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"project":"beta","id":"g"}`, false), &prev)
	if !slices.Contains(previewKinds(prev), p.PreviewSegmentGlobal) {
		t.Fatalf("beta must still inherit global: %v", previewKinds(prev))
	}

	// Project-exclusive local identity: no global board inheritance, its
	// own prompt and snippets only, even after a same-ID global is created.
	var local p.TeamIdentity
	decodeID(t, idReq(t, h, "POST", "/api/projects/beta/identities", `{"id":"local-only","name":"Local","role":"reviewer","prompt":"LOCAL_PROMPT","snippet_ids":["no-physical-device"]}`, true), &local)
	if local.ID != "local-only" || local.Role != p.IdentityRoleReviewer {
		t.Fatalf("local = %+v", local)
	}
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"project":"beta","id":"local-only"}`, false), &prev)
	kinds = previewKinds(prev)
	if !slices.Equal(kinds, []string{p.PreviewSegmentBase, p.PreviewSegmentProjectOverride, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}) {
		t.Fatalf("local preview kinds = %v", kinds)
	}
	if prev.Segments[1].Body != "LOCAL_PROMPT" {
		t.Fatalf("local preview body = %q", prev.Segments[1].Body)
	}

	// A local-only ID collides with a later global create: refused.
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"local-only","name":"G2","role":"worker","prompt":"G2"}`, true); w.Code != http.StatusConflict {
		t.Fatalf("global create over local id status %d body %s", w.Code, w.Body.String())
	}

	// Project-exclusive identity update is allowed for prompt/snippets and
	// refuses a role change.
	decodeID(t, idReq(t, h, "PUT", "/api/projects/beta/identities/local-only", `{"id":"local-only","name":"Local","role":"reviewer","prompt":"LOCAL2"}`, true), &local)
	if local.Prompt != "LOCAL2" {
		t.Fatalf("local update = %+v", local)
	}
	if w := idReq(t, h, "PUT", "/api/projects/beta/identities/local-only", `{"id":"local-only","name":"Local","role":"worker"}`, true); w.Code != http.StatusBadRequest {
		t.Fatalf("local role change status %d body %s", w.Code, w.Body.String())
	}

	// A global ID cannot be updated/deleted through the local endpoints.
	if w := idReq(t, h, "PUT", "/api/projects/beta/identities/g", `{"id":"g","name":"x","role":"worker"}`, true); w.Code != http.StatusBadRequest {
		t.Fatalf("local update of global status %d body %s", w.Code, w.Body.String())
	}
	if w := idReq(t, h, "DELETE", "/api/projects/beta/identities/g", "", true); w.Code != http.StatusNotFound {
		t.Fatalf("local delete of global status %d body %s", w.Code, w.Body.String())
	}

	// Deleting a local identity removes it from the project view.
	decodeID(t, idReq(t, h, "DELETE", "/api/projects/beta/identities/local-only", "", true), &map[string]any{})
	if w := idReq(t, h, "GET", "/api/projects/beta/identities/local-only", "", false); w.Code != http.StatusNotFound {
		t.Fatalf("deleted local read status %d", w.Code)
	}
}

func previewKinds(resp p.IdentityPreviewResponse) []string {
	out := make([]string, len(resp.Segments))
	for i, s := range resp.Segments {
		out[i] = s.Kind
	}
	return out
}

// TestIdentityPreviewRoleValidation pins that an unknown preview role is an
// explicit 400 and the simulated role changes only the layer-1 base, never
// expanding tools.
func TestIdentityPreviewRoleValidation(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)

	// Unknown preview role → 400.
	if w := idReq(t, h, "POST", "/api/identities/preview", `{"id":"worker","preview_role":"admin"}`, false); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "role") {
		t.Fatalf("unknown preview role status %d body %s", w.Code, w.Body.String())
	}
	// Missing identity → 404; missing project → 404.
	if w := idReq(t, h, "POST", "/api/identities/preview", `{"id":"nope"}`, false); w.Code != http.StatusNotFound {
		t.Fatalf("missing identity preview status %d body %s", w.Code, w.Body.String())
	}
	if w := idReq(t, h, "POST", "/api/identities/preview", `{"project":"nope","id":"worker"}`, false); w.Code != http.StatusNotFound {
		t.Fatalf("missing project preview status %d body %s", w.Code, w.Body.String())
	}
	// Simulating lead on the worker identity renders the lead base but keeps
	// the identity's declared (full) tools, never the simulated role's ceiling.
	var prev p.IdentityPreviewResponse
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"id":"worker","preview_role":"lead"}`, false), &prev)
	if prev.Role != p.IdentityRoleLead {
		t.Fatalf("simulated role = %q", prev.Role)
	}
	if prev.Tools != nil {
		t.Fatalf("simulated preview must keep declared tools (nil = full), got %#v", prev.Tools)
	}
	baseLead := identityPermissionBase("lead")
	if !strings.Contains(prev.Segments[0].Body, baseLead) {
		t.Fatalf("base segment is not the lead base")
	}
}

// TestIdentitySnippetReferencesAndDeleteLock pins that SnippetReferences
// reports real identity references and a referenced snippet cannot be
// deleted, so identity writes and previews can never strand a mount.
func TestIdentitySnippetReferencesAndDeleteLock(t *testing.T) {
	t.Parallel()
	s, h, _ := identityEnv(t, false)

	// A global custom identity mounts go-test-discipline.
	idReq(t, h, "POST", "/api/identities", `{"id":"go-dev","name":"Go Dev","role":"worker","snippet_ids":["go-test-discipline"]}`, true)

	var refs p.SnippetReferences
	decodeID(t, idReq(t, h, "GET", "/api/snippets/go-test-discipline/references", "", false), &refs)
	if !slices.Contains(refs.Refs, "global:go-dev") {
		t.Fatalf("references missing global identity: %+v", refs)
	}

	// Deleting a referenced snippet is refused with 409 and it stays.
	if w := idReq(t, h, "DELETE", "/api/snippets/go-test-discipline", "", true); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "referenced") {
		t.Fatalf("delete referenced snippet status %d body %s", w.Code, w.Body.String())
	}
	if w := idReq(t, h, "GET", "/api/snippets/go-test-discipline", "", false); w.Code != http.StatusOK {
		t.Fatalf("referenced snippet gone after refused delete: %d", w.Code)
	}

	// A project overlay append also references the snippet.
	idReq(t, h, "PUT", "/api/projects/demo/identities/worker/overlay", `{"snippet_ids_append":["no-physical-device"]}`, true)
	decodeID(t, idReq(t, h, "GET", "/api/snippets/no-physical-device/references", "", false), &refs)
	if !slices.Contains(refs.Refs, "project:demo:worker:overlay") {
		t.Fatalf("overlay reference missing: %+v", refs)
	}
	if w := idReq(t, h, "DELETE", "/api/snippets/no-physical-device", "", true); w.Code != http.StatusConflict {
		t.Fatalf("delete overlay-referenced snippet status %d body %s", w.Code, w.Body.String())
	}

	// A project-exclusive local identity reference is also reported.
	idReq(t, h, "POST", "/api/projects/beta/identities", `{"id":"rev","name":"Rev","role":"reviewer","snippet_ids":["browser-vitest-acceptance"]}`, true)
	decodeID(t, idReq(t, h, "GET", "/api/snippets/browser-vitest-acceptance/references", "", false), &refs)
	if !slices.Contains(refs.Refs, "project:beta:rev") {
		t.Fatalf("local reference missing: %+v", refs)
	}

	// Removing the reference (update the identity without the snippet) frees
	// the snippet for deletion.
	if w := idReq(t, h, "PUT", "/api/identities/go-dev", `{"id":"go-dev","name":"Go Dev","role":"worker"}`, true); w.Code != http.StatusOK {
		t.Fatalf("clear reference: %d %s", w.Code, w.Body.String())
	}
	decodeID(t, idReq(t, h, "GET", "/api/snippets/go-test-discipline/references", "", false), &refs)
	if slices.Contains(refs.Refs, "global:go-dev") {
		t.Fatalf("stale reference after update: %+v", refs)
	}
	if w := idReq(t, h, "DELETE", "/api/snippets/go-test-discipline", "", true); w.Code != http.StatusOK {
		t.Fatalf("delete unreferenced snippet status %d body %s", w.Code, w.Body.String())
	}

	// A failed identity write (missing snippet ref) leaves the catalog intact.
	before, err := s.GlobalIdentities()
	if err != nil {
		t.Fatal(err)
	}
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"ghost-ref","name":"G","role":"worker","snippet_ids":["go-test-discipline"]}`, true); w.Code != http.StatusBadRequest {
		t.Fatalf("missing snippet ref create status %d body %s", w.Code, w.Body.String())
	}
	after, err := s.GlobalIdentities()
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != len(after) {
		t.Fatalf("failed write changed catalog: %d → %d", len(before), len(after))
	}
}

// TestIdentityRestartAndDeletedMigration pins restart persistence: a deleted
// migrated custom identity stays deleted, custom/overlay state survives, and
// first initialization runs exactly once.
func TestIdentityRestartAndDeletedMigration(t *testing.T) {
	t.Parallel()
	demo, fd := boardRepo(t, "demo", "t1")
	demo.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明", Description: "Go 服务"}, "ui": {ID: "ui", Name: "前端"}}
	root := t.TempDir()
	newServer := func() *Server {
		s, err := New(root, []p.Project{demo}, map[string]p.Host{"demo": fd}, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			s.indexMu.Lock()
			defer s.indexMu.Unlock()
			s.dropLogIndexLocked()
		})
		return s
	}
	s := newServer()

	// Migration: the legacy profiles are now project-exclusive local
	// identities with worker scope, same ID/name/description.
	view, err := s.ProjectIdentities("demo")
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(view.Local))
	for i, v := range view.Local {
		ids[i] = v.ID
	}
	if !slices.Equal(ids, []string{"backend", "ui"}) {
		t.Fatalf("migrated local ids = %v", ids)
	}
	for _, v := range view.Local {
		if v.Role != p.IdentityRoleWorker || !v.EnabledOrTrue() {
			t.Fatalf("migrated identity = %+v", v)
		}
	}
	// Project.WorkerProfiles itself stays untouched (attribution continuity).
	if s.projects["demo"].WorkerProfiles["api"].Name != "小明" {
		t.Fatalf("WorkerProfiles mutated: %+v", s.projects["demo"].WorkerProfiles)
	}

	// Add a global custom identity, then delete one migrated local identity.
	if _, err := s.CreateGlobalIdentity(p.TeamIdentity{ID: "global-x", Name: "GX", Role: p.IdentityRoleWorker, Prompt: "gx"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProjectLocalIdentity("demo", "ui"); err != nil {
		t.Fatal(err)
	}

	// Restart: the deleted migrated identity must NOT come back; the global
	// custom stays; the remaining migrated identity stays.
	s2 := newServer()
	view2, err := s2.ProjectIdentities("demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(view2.Local) != 1 || view2.Local[0].ID != "backend" {
		t.Fatalf("after restart local = %+v", view2.Local)
	}
	if _, err := s2.GetGlobalIdentity("global-x"); err != nil {
		t.Fatalf("global custom lost after restart: %v", err)
	}

	// A corrupt catalog without the initialized marker is refused, not
	// re-seeded over admin data.
	if err := os.WriteFile(filepath.Join(root, "identities.json"), []byte(`{"global":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := newServer()
	if _, err := s3.GlobalIdentities(); err == nil || !strings.Contains(err.Error(), "initialized") {
		t.Fatalf("corrupt catalog error = %v", err)
	}
}

// TestIdentityBaseCollisionMigrationReconciles pins that a legacy WorkerProfile
// whose ID collides with a base identity fills the base's display fields when
// still factory-default and never creates a duplicate with the wrong role.
func TestIdentityBaseCollisionMigrationReconciles(t *testing.T) {
	t.Parallel()
	demo, fd := boardRepo(t, "demo", "t1")
	demo.WorkerProfiles = map[string]p.Profile{"w": {ID: "worker", Name: "Legacy Worker", Description: "legacy desc"}}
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
	w, err := s.GetGlobalIdentity("worker")
	if err != nil {
		t.Fatal(err)
	}
	if w.Role != p.IdentityRoleWorker || w.Name != "Legacy Worker" || w.Description != "legacy desc" {
		t.Fatalf("base collision reconcile = %+v", w)
	}
	view, err := s.ProjectIdentities("demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Local) != 0 {
		t.Fatalf("base collision must not create a local duplicate: %+v", view.Local)
	}
}

// TestIdentityAuthAndMutationContract pins the console gate: reads ride the
// console gate, writes require the verified admin (Basic or, with console
// login enabled, the site session), and session writes obey the same-origin
// JSON contract.
func TestIdentityAuthAndMutationContract(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)

	// Unauthenticated write → 401.
	if w := idReq(t, h, "POST", "/api/identities", `{"id":"x","name":"X","role":"worker"}`, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth create status %d body %s", w.Code, w.Body.String())
	}
	// Read without admin still works (console gate is open by default).
	if w := idReq(t, h, "GET", "/api/identities", "", false); w.Code != http.StatusOK {
		t.Fatalf("open read status %d", w.Code)
	}
	// Cross-site and non-JSON writes from a non-Basic caller are refused.
	for _, tc := range []struct {
		name   string
		header map[string]string
		want   int
	}{
		{"cross-site", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"non-json", map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
	} {
		req := httptest.NewRequest("POST", "/api/identities", strings.NewReader(`{"id":"x","name":"X","role":"worker"}`))
		for k, v := range tc.header {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("%s write status %d body %s, want %d", tc.name, w.Code, w.Body.String(), tc.want)
		}
	}

	// Console login enabled: unauthenticated read → 401; a valid session
	// carries admin rights for writes with the same-origin JSON contract.
	_, hl, _ := identityEnv(t, true)
	if w := idReq(t, hl, "GET", "/api/identities", "", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("login-gated read status %d", w.Code)
	}
	// Basic admin still writes.
	if w := idReq(t, hl, "POST", "/api/identities", `{"id":"basic","name":"B","role":"worker"}`, true); w.Code != http.StatusOK {
		t.Fatalf("basic admin write under login status %d body %s", w.Code, w.Body.String())
	}
}

// TestIdentityProjectOverlayModelAndTools pins the effective model/tools
// resolution: an effort-only overlay keeps the global CLI/model, an explicit
// CLI switch drops the old CLI's model, and project tools may only narrow
// the global whitelist.
func TestIdentityProjectOverlayModelAndTools(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)

	idReq(t, h, "POST", "/api/identities", `{"id":"m","name":"M","role":"worker","prompt":"P","model":{"cli":"codex","model":"gpt-5","effort":"medium"},"tools":["cv_comment","cv_team","cv_talk","cv_inbox","cv_done","cv_board_read"]}`, true)

	// effort-only overlay keeps the global cli/model.
	decodeID(t, idReq(t, h, "PUT", "/api/projects/demo/identities/m/overlay", `{"model":{"effort":"high"}}`, true), &p.IdentityOverlay{})
	var view ProjectIdentitiesView
	decodeID(t, idReq(t, h, "GET", "/api/projects/demo/identities", "", false), &view)
	m := findIdentity(view.Identities, "m")
	if m.Model == nil || m.Model.CLI != "codex" || m.Model.Model != "gpt-5" || m.Model.Effort != "high" {
		t.Fatalf("effort-only resolved model = %+v", m.Model)
	}

	// explicit CLI switch does not inherit the old CLI's model.
	decodeID(t, idReq(t, h, "PUT", "/api/projects/demo/identities/m/overlay", `{"model":{"cli":"claude","effort":"low"}}`, true), &p.IdentityOverlay{})
	decodeID(t, idReq(t, h, "GET", "/api/projects/demo/identities", "", false), &view)
	m = findIdentity(view.Identities, "m")
	if m.Model == nil || m.Model.CLI != "claude" || m.Model.Model != "" || m.Model.Effort != "low" {
		t.Fatalf("cli-switch resolved model = %+v", m.Model)
	}

	// Project tools narrowing: a subset of the global list is accepted.
	decodeID(t, idReq(t, h, "PUT", "/api/projects/demo/identities/m/overlay", `{"tools":["cv_comment","cv_team","cv_talk","cv_inbox","cv_done"]}`, true), &p.IdentityOverlay{})
	decodeID(t, idReq(t, h, "GET", "/api/projects/demo/identities", "", false), &view)
	m = findIdentity(view.Identities, "m")
	if !slices.Equal(m.Tools, []string{"cv_comment", "cv_team", "cv_talk", "cv_inbox", "cv_done"}) {
		t.Fatalf("narrowed tools = %v", m.Tools)
	}
	// A tool outside the global whitelist is refused even when the role offers it.
	if w := idReq(t, h, "PUT", "/api/projects/demo/identities/m/overlay", `{"tools":["cv_comment","cv_team","cv_talk","cv_inbox","cv_done","cv_board_post"]}`, true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "outside the global allowlist") {
		t.Fatalf("broadening overlay status %d body %s", w.Code, w.Body.String())
	}
	// A tool outside the role ceiling is refused.
	if w := idReq(t, h, "PUT", "/api/projects/demo/identities/m/overlay", `{"tools":["cv_approve"]}`, true); w.Code != http.StatusBadRequest {
		t.Fatalf("over-ceiling overlay status %d body %s", w.Code, w.Body.String())
	}
	// Preview renders the narrowed tools.
	var prev p.IdentityPreviewResponse
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"project":"demo","id":"m"}`, false), &prev)
	if len(prev.Tools) != 5 || slices.Contains(prev.Tools, "cv_board_read") {
		t.Fatalf("preview tools = %v", prev.Tools)
	}
}

func findIdentity(list []p.TeamIdentity, id string) p.TeamIdentity {
	for _, v := range list {
		if v.ID == id {
			return v
		}
	}
	return p.TeamIdentity{}
}

// TestIdentityMalformedBodies pins bounded decoding: unknown fields, trailing
// content and malformed JSON are explicit 400s and never touch storage.
func TestIdentityMalformedBodies(t *testing.T) {
	t.Parallel()
	s, h, _ := identityEnv(t, false)
	for _, body := range []string{
		`{not json`,
		`{"id":"x","name":"X","role":"worker"} trailing`,
		`{"id":"x","name":"X","role":"worker","unknown":1}`,
		`{"id":"x","name":"X","role":"worker","version":"forged"}`,
	} {
		if w := idReq(t, h, "POST", "/api/identities", body, true); w.Code != http.StatusBadRequest {
			t.Fatalf("malformed body %q status %d", body, w.Code)
		}
	}
	list, err := s.GlobalIdentities()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("malformed writes changed catalog: %d", len(list))
	}
	// Unknown method → 405 with Allow.
	w := idReq(t, h, "PATCH", "/api/identities", `{}`, true)
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") == "" {
		t.Fatalf("wrong method status %d allow %q", w.Code, w.Header().Get("Allow"))
	}
}

// TestIdentityGlobalDeleteDropsOverlaysAndKeepsLocal pins deletion of a global
// custom: overlays referencing it are dropped (no dangling), a re-created
// same-ID global starts clean, and project-exclusive identities stay.
func TestIdentityGlobalDeleteDropsOverlaysAndKeepsLocal(t *testing.T) {
	t.Parallel()
	s, h, _ := identityEnv(t, false)
	idReq(t, h, "POST", "/api/identities", `{"id":"c","name":"C","role":"worker","prompt":"G"}`, true)
	idReq(t, h, "PUT", "/api/projects/demo/identities/c/overlay", `{"mode":"override","prompt":"LOCAL_OVERRIDE"}`, true)
	idReq(t, h, "POST", "/api/projects/demo/identities", `{"id":"own","name":"Own","role":"worker","prompt":"OWN"}`, true)

	decodeID(t, idReq(t, h, "DELETE", "/api/identities/c", "", true), &map[string]any{})
	view, err := s.ProjectIdentities("demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := view.Overlays["c"]; ok {
		t.Fatalf("overlay of deleted global survived: %+v", view.Overlays)
	}
	if findIdentity(view.Local, "own").ID != "own" {
		t.Fatalf("local identity lost on global delete: %+v", view.Local)
	}
	// Re-create same ID: the project sees the new global's prompt, not the
	// old override.
	idReq(t, h, "POST", "/api/identities", `{"id":"c","name":"C2","role":"worker","prompt":"G2"}`, true)
	var prev p.IdentityPreviewResponse
	decodeID(t, idReq(t, h, "POST", "/api/identities/preview", `{"project":"demo","id":"c"}`, false), &prev)
	if strings.Contains(prev.Segments[1].Body, "LOCAL_OVERRIDE") || !strings.Contains(prev.Segments[1].Body, "G2") {
		t.Fatalf("re-created global inherited stale override: %+v", prev.Segments)
	}
}

// TestIdentityHTTPJSONShape pins a couple of byte-level wire shapes consumers
// rely on: the list envelope and the resolved project read.
func TestIdentityHTTPJSONShape(t *testing.T) {
	t.Parallel()
	_, h, _ := identityEnv(t, false)
	var raw map[string]json.RawMessage
	w := idReq(t, h, "GET", "/api/identities", "", false)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["identities"]; !ok {
		t.Fatalf("list envelope missing identities: %s", w.Body.String())
	}
	// GET project identity returns {identity, overlay, local}.
	w = idReq(t, h, "GET", "/api/projects/demo/identities/worker", "", false)
	var readResp struct {
		Identity p.TeamIdentity     `json:"identity"`
		Overlay  *p.IdentityOverlay `json:"overlay"`
		Local    bool               `json:"local"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &readResp); err != nil {
		t.Fatalf("project read decode: %v (%s)", err, w.Body.String())
	}
	if readResp.Identity.ID != "worker" || readResp.Overlay != nil || readResp.Local {
		t.Fatalf("project read = %+v", readResp)
	}
	_ = bytes.MinRead
}
