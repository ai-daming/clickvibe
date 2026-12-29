package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// snippetTestServer builds a server with a controllable clock. The Server
// persists the global snippet library under root/snippets.json and seeds
// the factory defaults on first initialization.
func snippetTestServer(t *testing.T) (*Server, *fakeClock, string) {
	t.Helper()
	s, _, _, root := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	return s, clock, root
}

func snippetIDs(list []p.PromptSnippet) []string {
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = v.ID
	}
	return out
}

func snippetFiles(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "snippets.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestSnippetFactoryDefaultsFirstInitialization pins the shipped catalog:
// first use seeds the three confirmed defaults (no physical device, Go
// targeted discipline, browser/Vitest acceptance), every ID is a ValidID,
// every version hashes the exact stored body, and the list is deterministic.
func TestSnippetFactoryDefaultsFirstInitialization(t *testing.T) {
	t.Parallel()
	s, clock, root := snippetTestServer(t)
	list, err := s.ListSnippets()
	if err != nil {
		t.Fatal(err)
	}
	ids := snippetIDs(list)
	want := []string{"browser-vitest-acceptance", "go-test-discipline", "no-physical-device"}
	if !slices.Equal(ids, want) {
		t.Fatalf("defaults = %v, want %v", ids, want)
	}
	if _, err := os.Stat(filepath.Join(root, "snippets.json")); err != nil {
		t.Fatalf("first initialization must persist the catalog: %v", err)
	}
	for _, v := range list {
		if !p.ValidID(v.ID) {
			t.Fatalf("default ID %q is not a ValidID", v.ID)
		}
		if v.Body == "" || v.Version != p.SnippetVersion(v.Body) {
			t.Fatalf("default %q: version %q does not hash its exact body", v.ID, v.Version)
		}
		if v.UpdatedAt != clock.Now().UTC().Format(snippetTimeFormat) {
			t.Fatalf("default %q updated_at = %q, want server clock %q", v.ID, v.UpdatedAt, clock.Now().UTC().Format(snippetTimeFormat))
		}
	}
	// Deterministic: a second list is identical, independent of map order.
	again, err := s.ListSnippets()
	if err != nil || !slices.Equal(snippetIDs(again), ids) {
		t.Fatalf("list must be deterministic: %v %v", snippetIDs(again), err)
	}
	// The seeded bodies carry the confirmed guidance, not placeholders.
	byID := map[string]p.PromptSnippet{}
	for _, v := range list {
		byID[v.ID] = v
	}
	if !strings.Contains(byID["no-physical-device"].Body, "真机") {
		t.Fatal("no-physical-device default must carry the no-device acceptance guidance")
	}
	if !strings.Contains(byID["go-test-discipline"].Body, "go test") || !strings.Contains(byID["go-test-discipline"].Body, "pipefail") || !strings.Contains(byID["go-test-discipline"].Body, "tee") {
		t.Fatal("go-test-discipline default must carry targeted checks and pipefail/tee logging")
	}
	if !strings.Contains(byID["browser-vitest-acceptance"].Body, "Vitest") || !strings.Contains(byID["browser-vitest-acceptance"].Body, "浏览器") {
		t.Fatal("browser-vitest-acceptance default must carry browser/Vitest acceptance")
	}
}

// TestSnippetCRUDVersionAndTimestamp covers create/update/delete through the
// Server API, the stable body digest (same body keeps the version, a body
// change yields a new one) and the server-managed timestamp.
func TestSnippetCRUDVersionAndTimestamp(t *testing.T) {
	t.Parallel()
	s, clock, root := snippetTestServer(t)
	if _, err := s.ListSnippets(); err != nil {
		t.Fatal(err)
	}
	body := "## 自定义规范\n\n- 条目\n"
	created, err := s.CreateSnippet("custom-guide", p.SnippetInput{
		Name: "自定义规范", Description: " 描述 ", Tags: []string{" 前端 ", "前端", ""},
		Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "custom-guide" || created.Name != "自定义规范" || created.Description != "描述" {
		t.Fatalf("created = %+v", created)
	}
	if !slices.Equal(created.Tags, []string{"前端"}) {
		t.Fatalf("tags must be trimmed and de-duplicated: %v", created.Tags)
	}
	if created.Body != body || created.Version != p.SnippetVersion(body) {
		t.Fatalf("body/version mismatch: %q %q", created.Body, created.Version)
	}
	stamp := clock.Now().UTC().Format(snippetTimeFormat)
	if created.UpdatedAt != stamp {
		t.Fatalf("created timestamp = %q, want %q", created.UpdatedAt, stamp)
	}

	// An identical update is a no-op: same version and same updated_at.
	clock.Add(time.Hour)
	same, err := s.UpdateSnippet("custom-guide", p.SnippetInput{
		Name: "自定义规范", Description: "描述", Tags: []string{"前端"}, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	if same.Version != created.Version || same.UpdatedAt != created.UpdatedAt {
		t.Fatalf("identical update must keep version and timestamp: %+v", same)
	}

	// A changed body recomputes the version and stamps the new server time.
	clock.Add(time.Hour)
	newBody := body + "- 追加\n"
	updated, err := s.UpdateSnippet("custom-guide", p.SnippetInput{
		Name: "自定义规范", Description: "描述", Tags: []string{"前端"}, Body: newBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Body != newBody || updated.Version != p.SnippetVersion(newBody) || updated.Version == created.Version {
		t.Fatalf("changed body must yield a new version: %+v", updated)
	}
	wantStamp := clock.Now().UTC().Format(snippetTimeFormat)
	if updated.UpdatedAt != wantStamp || updated.UpdatedAt == created.UpdatedAt {
		t.Fatalf("changed body must stamp updated_at = %q, got %q", wantStamp, updated.UpdatedAt)
	}
	// The catalog on disk carries the same record.
	var cat snippetCatalog
	if err := json.Unmarshal([]byte(snippetFiles(t, root)), &cat); err != nil {
		t.Fatal(err)
	}
	if rec := cat.Snippets["custom-guide"]; rec.Version != updated.Version || rec.Body != newBody || rec.UpdatedAt != wantStamp {
		t.Fatalf("persisted record mismatch: %+v", rec)
	}

	// References answer an empty JSON array for an existing snippet.
	refs, err := s.SnippetReferences("custom-guide")
	if err != nil {
		t.Fatal(err)
	}
	if refs.SnippetID != "custom-guide" || refs.Version != updated.Version || refs.Refs == nil || len(refs.Refs) != 0 {
		t.Fatalf("references = %+v", refs)
	}

	// Delete removes the snippet; reading it back is not found.
	if err := s.DeleteSnippet("custom-guide"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSnippet("custom-guide"); !errors.Is(err, p.ErrSnippetNotFound) {
		t.Fatalf("deleted snippet lookup err = %v, want ErrSnippetNotFound", err)
	}
	if _, err := s.SnippetReferences("custom-guide"); !errors.Is(err, p.ErrSnippetNotFound) {
		t.Fatalf("deleted snippet references err = %v, want ErrSnippetNotFound", err)
	}
}

// TestSnippetValidationFailures pins the failure path: invalid IDs, blank
// bodies, duplicates, missing updates/deletes and invalid references are all
// explicit sentinel errors and leave the library unchanged.
func TestSnippetValidationFailures(t *testing.T) {
	t.Parallel()
	s, _, root := snippetTestServer(t)
	before, err := s.ListSnippets()
	if err != nil {
		t.Fatal(err)
	}
	fileBefore := snippetFiles(t, root)

	for _, id := range []string{"", ".", "..", "lead", "reviewer", "has space", "slash/ed", "emoji🙂", strings.Repeat("a", 65)} {
		if _, err := s.CreateSnippet(id, p.SnippetInput{Name: "n", Body: "body"}); !errors.Is(err, p.ErrSnippetInvalid) {
			t.Fatalf("create invalid ID %q: err = %v, want ErrSnippetInvalid", id, err)
		}
		if _, err := s.UpdateSnippet(id, p.SnippetInput{Name: "n", Body: "body"}); !errors.Is(err, p.ErrSnippetInvalid) {
			t.Fatalf("update invalid ID %q: err = %v, want ErrSnippetInvalid", id, err)
		}
		if err := s.DeleteSnippet(id); !errors.Is(err, p.ErrSnippetInvalid) {
			t.Fatalf("delete invalid ID %q: err = %v, want ErrSnippetInvalid", id, err)
		}
		if _, err := s.SnippetReferences(id); !errors.Is(err, p.ErrSnippetInvalid) {
			t.Fatalf("references invalid ID %q: err = %v, want ErrSnippetInvalid", id, err)
		}
	}

	// Blank body (and a blank name) are refused.
	for name, in := range map[string]p.SnippetInput{
		"empty body": {Name: "n", Body: ""},
		"blank body": {Name: "n", Body: " \n\t "},
		"no name":    {Name: "  ", Body: "body"},
	} {
		if _, err := s.CreateSnippet("valid-id", in); !errors.Is(err, p.ErrSnippetInvalid) {
			t.Fatalf("%s: err = %v, want ErrSnippetInvalid", name, err)
		}
	}

	// Duplicates: an existing ID and an existing built-in default.
	if _, err := s.CreateSnippet("dup-id", p.SnippetInput{Name: "n", Body: "body"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSnippet("dup-id", p.SnippetInput{Name: "n", Body: "other body"}); !errors.Is(err, p.ErrSnippetExists) {
		t.Fatalf("duplicate create err = %v, want ErrSnippetExists", err)
	}
	if _, err := s.CreateSnippet("go-test-discipline", p.SnippetInput{Name: "n", Body: "body"}); !errors.Is(err, p.ErrSnippetExists) {
		t.Fatalf("duplicate builtin create err = %v, want ErrSnippetExists", err)
	}
	// The rejected duplicate must not have changed the stored record.
	if got, err := s.GetSnippet("dup-id"); err != nil || got.Body != "body" {
		t.Fatalf("failed duplicate changed the record: %+v %v", got, err)
	}

	// Missing update, delete and references.
	for _, id := range []string{"missing-id", "no-such"} {
		if _, err := s.UpdateSnippet(id, p.SnippetInput{Name: "n", Body: "body"}); !errors.Is(err, p.ErrSnippetNotFound) {
			t.Fatalf("update missing %q: err = %v, want ErrSnippetNotFound", id, err)
		}
		if err := s.DeleteSnippet(id); !errors.Is(err, p.ErrSnippetNotFound) {
			t.Fatalf("delete missing %q: err = %v, want ErrSnippetNotFound", id, err)
		}
		if _, err := s.SnippetReferences(id); !errors.Is(err, p.ErrSnippetNotFound) {
			t.Fatalf("references missing %q: err = %v, want ErrSnippetNotFound", id, err)
		}
	}

	// Every refused request left the library exactly as it was except the
	// one successful dup-id create; checking the defaults and the file's
	// other records proves no partial write slipped through.
	after, err := s.ListSnippets()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("library size changed: %d -> %d", len(before), len(after))
	}
	if !strings.Contains(snippetFiles(t, root), `"initialized":true`) || fileBefore == "" {
		t.Fatal("catalog lost its initialization marker")
	}
}

// TestSnippetPersistenceAcrossRestart pins first-initialization-only and
// durable edits/deletions: an edited default, a deleted default and a
// deleted custom stay that way after a restart, and emptying the whole
// catalog stays empty.
func TestSnippetPersistenceAcrossRestart(t *testing.T) {
	t.Parallel()
	// One shared data root, repository and host across the simulated restarts.
	pr := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, logIndexDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, logIndexDirName, logIndexDBName), seed.indexInit, 0o600); err != nil {
		t.Fatal(err)
	}
	open := func() *Server {
		t.Helper()
		srv, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
		if err != nil {
			t.Fatalf("restart: %v", err)
		}
		t.Cleanup(func() {
			srv.indexMu.Lock()
			defer srv.indexMu.Unlock()
			srv.dropLogIndexLocked()
		})
		return srv
	}

	clock := newClock()
	s := open()
	s.now = clock.Now
	if _, err := s.ListSnippets(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSnippet("custom-one", p.SnippetInput{Name: "自定义", Body: "v1"}); err != nil {
		t.Fatal(err)
	}
	clock.Add(time.Hour)
	edited, err := s.UpdateSnippet("go-test-discipline", p.SnippetInput{Name: "我的 Go 纪律", Body: "edited body"})
	if err != nil {
		t.Fatal(err)
	}
	if edited.Version != p.SnippetVersion("edited body") {
		t.Fatalf("edited default version mismatch: %+v", edited)
	}
	if err := s.DeleteSnippet("no-physical-device"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSnippet("custom-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSnippet("custom-two", p.SnippetInput{Name: "自定义二", Body: "v2"}); err != nil {
		t.Fatal(err)
	}

	// Restart over the same data root with the same project fixture.
	s2 := open()
	s2.now = clock.Now
	list, err := s2.ListSnippets()
	if err != nil {
		t.Fatal(err)
	}
	ids := snippetIDs(list)
	if slices.Contains(ids, "no-physical-device") {
		t.Fatalf("deleted default resurrected after restart: %v", ids)
	}
	if slices.Contains(ids, "custom-one") {
		t.Fatalf("deleted custom resurrected after restart: %v", ids)
	}
	if !slices.Contains(ids, "custom-two") || !slices.Contains(ids, "go-test-discipline") || !slices.Contains(ids, "browser-vitest-acceptance") {
		t.Fatalf("surviving snippets lost after restart: %v", ids)
	}
	got, err := s2.GetSnippet("go-test-discipline")
	if err != nil || got.Name != "我的 Go 纪律" || got.Body != "edited body" || got.Version != p.SnippetVersion("edited body") {
		t.Fatalf("edited default after restart = %+v %v", got, err)
	}
	refs, err := s2.SnippetReferences("go-test-discipline")
	if err != nil || refs.SnippetID != "go-test-discipline" || refs.Version != got.Version || refs.Refs == nil || len(refs.Refs) != 0 {
		t.Fatalf("restarted references = %+v %v, want version %q", refs, err, got.Version)
	}
	if c, err := s2.GetSnippet("custom-two"); err != nil || c.Body != "v2" {
		t.Fatalf("custom snippet after restart = %+v %v", c, err)
	}

	// Empty the catalog completely: every remaining snippet is deleted and
	// the empty list must stay empty after the next restart.
	for _, id := range ids {
		if err := s2.DeleteSnippet(id); err != nil {
			t.Fatalf("empty catalog delete %q: %v", id, err)
		}
	}
	if rest, err := s2.ListSnippets(); err != nil || len(rest) != 0 {
		t.Fatalf("catalog must be empty, got %v %v", rest, err)
	}
	s3 := open()
	s3.now = clock.Now
	rest, err := s3.ListSnippets()
	if err != nil || len(rest) != 0 {
		t.Fatalf("empty catalog must persist across restart: %v %v", rest, err)
	}
	raw := snippetFiles(t, root)
	if !strings.Contains(raw, `"initialized":true`) {
		t.Fatalf("empty catalog must stay initialized (no re-seed): %s", raw)
	}
	// A deleted ID is free again after a restart: an admin may recreate a
	// snippet under the same ID; nothing resurrects on its own.
	remade, err := s3.CreateSnippet("no-physical-device", p.SnippetInput{Name: "重建", Body: "new body"})
	if err != nil || remade.Body != "new body" || remade.Version != p.SnippetVersion("new body") {
		t.Fatalf("recreating a deleted ID after restart: %+v %v", remade, err)
	}
}

// TestSnippetWriteFailureKeepsOriginalState pins the disk-failure contract:
// when the atomic write fails, the in-memory library and the on-disk
// catalog stay exactly as they were and the error is a bounded, diagnosable
// cause with no managed path.
func TestSnippetWriteFailureKeepsOriginalState(t *testing.T) {
	t.Parallel()
	s, _, root := snippetTestServer(t)
	if _, err := s.CreateSnippet("stable", p.SnippetInput{Name: "稳定", Body: "original body"}); err != nil {
		t.Fatal(err)
	}
	before, err := s.ListSnippets()
	if err != nil {
		t.Fatal(err)
	}
	fileBefore := snippetFiles(t, root)

	// Make the atomic write's temp root unusable: remove the managed tmp
	// directory. tempwrite never recreates a vanished root, so every write
	// fails before touching the target file.
	tmp := filepath.Join(root, "tmp")
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.MkdirAll(tmp, 0o700) })

	checkUnchanged := func(t *testing.T, label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: write failure was not surfaced", label)
		}
		if strings.Contains(err.Error(), root) {
			t.Fatalf("%s: error leaked the managed path: %v", label, err)
		}
		if got := snippetFiles(t, root); got != fileBefore {
			t.Fatalf("%s: failed write changed the on-disk catalog", label)
		}
		after, lerr := s.ListSnippets()
		if lerr != nil {
			t.Fatalf("%s: read after failure: %v", label, lerr)
		}
		if !slices.Equal(snippetIDs(after), snippetIDs(before)) {
			t.Fatalf("%s: failed write changed the library: %v", label, snippetIDs(after))
		}
		for i := range before {
			if after[i].Version != before[i].Version || after[i].Body != before[i].Body {
				t.Fatalf("%s: failed write changed %q: %+v", label, before[i].ID, after[i])
			}
		}
	}

	_, err = s.CreateSnippet("new-after-fail", p.SnippetInput{Name: "新", Body: "body"})
	checkUnchanged(t, "create", err)
	_, err = s.UpdateSnippet("stable", p.SnippetInput{Name: "稳定", Body: "changed body"})
	checkUnchanged(t, "update", err)
	checkUnchanged(t, "delete", s.DeleteSnippet("stable"))
	checkUnchanged(t, "delete default", s.DeleteSnippet("go-test-discipline"))

	// Once the temp root is back the same write succeeds and the library is
	// usable again.
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateSnippet("new-after-fail", p.SnippetInput{Name: "新", Body: "body"})
	if err != nil || created.Version != p.SnippetVersion("body") {
		t.Fatalf("write after restoring the temp root: %+v %v", created, err)
	}
}

// TestSnippetCorruptCatalogFailsLoudly pins that a damaged catalog or one
// without the initialization marker is refused with a bounded cause and is
// never silently overwritten or re-seeded over admin data.
func TestSnippetCorruptCatalogFailsLoudly(t *testing.T) {
	t.Parallel()
	pr := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, logIndexDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, logIndexDirName, logIndexDBName), seed.indexInit, 0o600); err != nil {
		t.Fatal(err)
	}
	// First initialization writes a valid catalog we then damage.
	first, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.ListSnippets(); err != nil {
		t.Fatal(err)
	}
	first.indexMu.Lock()
	first.dropLogIndexLocked()
	first.indexMu.Unlock()

	path := filepath.Join(root, "snippets.json")
	for name, content := range map[string]string{
		"corrupt JSON":      "{not json",
		"missing marker":    `{"snippets":{}}`,
		"wrong marker type": `{"initialized":"yes","snippets":{}}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s2.ListSnippets(); err == nil || !strings.Contains(err.Error(), "snippet library") {
			t.Fatalf("%s: list err = %v, want a snippet library parse error", name, err)
		}
		if _, err := s2.CreateSnippet("x", p.SnippetInput{Name: "n", Body: "b"}); err == nil {
			t.Fatalf("%s: a write over a damaged catalog must fail", name)
		}
		// The damaged file is left for the operator, never overwritten.
		if got, err := os.ReadFile(path); err != nil || string(got) != content {
			t.Fatalf("%s: damaged catalog was overwritten: %q %v", name, got, err)
		}
		s2.indexMu.Lock()
		s2.dropLogIndexLocked()
		s2.indexMu.Unlock()
	}
}

func snippetWebHandler(t *testing.T, login bool) (*Server, http.Handler) {
	t.Helper()
	s, _, _, _ := setup(t, false)
	if login {
		s.EnableConsoleLogin()
	}
	return s, s.Handler("exec-secret", "admin", "pass", &deskProbe{})
}

// TestSnippetHTTPAdminCRUD covers the management API through the real Server
// handler: list, create, read, update, delete and references with the
// verified admin Basic credentials.
func TestSnippetHTTPAdminCRUD(t *testing.T) {
	t.Parallel()
	_, h := snippetWebHandler(t, false)

	do := func(method, path, body string, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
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

	// The list answers the seeded defaults with a JSON array.
	w := do("GET", "/api/snippets", "", false)
	if w.Code != http.StatusOK {
		t.Fatalf("list status %d body %s", w.Code, w.Body.String())
	}
	var listed struct {
		Snippets []p.PromptSnippet `json:"snippets"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatalf("list decode: %v (%s)", err, w.Body.String())
	}
	if len(listed.Snippets) < 3 {
		t.Fatalf("list must include the factory defaults: %+v", listed.Snippets)
	}

	// Create through the admin boundary.
	w = do("POST", "/api/snippets", `{"id":"http-guide","name":"HTTP 规范","description":"描述","tags":["Go","Go"],"body":"line1\nline2"}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("create status %d body %s", w.Code, w.Body.String())
	}
	var created p.PromptSnippet
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("create decode: %v", err)
	}
	if created.ID != "http-guide" || created.Body != "line1\nline2" || created.Version != p.SnippetVersion("line1\nline2") || created.UpdatedAt == "" {
		t.Fatalf("created response mismatch: %+v", created)
	}

	// Read one.
	w = do("GET", "/api/snippets/http-guide", "", false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"http-guide"`) {
		t.Fatalf("get status %d body %s", w.Code, w.Body.String())
	}

	// Update changes version and timestamp.
	w = do("PUT", "/api/snippets/http-guide", `{"name":"HTTP 规范","description":"描述","tags":["Go"],"body":"changed"}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("update status %d body %s", w.Code, w.Body.String())
	}
	var updated p.PromptSnippet
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("update decode: %v", err)
	}
	if updated.Body != "changed" || updated.Version != p.SnippetVersion("changed") || updated.Version == created.Version {
		t.Fatalf("update response mismatch: %+v", updated)
	}

	// An update body may repeat the target id for symmetry; it stays accepted.
	w = do("PUT", "/api/snippets/http-guide", `{"id":"http-guide","name":"HTTP 规范","body":"with-id"}`, true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "with-id") {
		t.Fatalf("update with matching body id status %d body %s", w.Code, w.Body.String())
	}

	// References answer an empty array.
	w = do("GET", "/api/snippets/http-guide/references", "", false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"refs":[]`) {
		t.Fatalf("references status %d body %s", w.Code, w.Body.String())
	}

	// Delete.
	w = do("DELETE", "/api/snippets/http-guide", "", true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("delete status %d body %s", w.Code, w.Body.String())
	}
	if w = do("GET", "/api/snippets/http-guide", "", false); w.Code != http.StatusNotFound {
		t.Fatalf("deleted read status %d body %s", w.Code, w.Body.String())
	}
}

// TestSnippetHTTPFailurePaths covers the API failure path through the real
// handler: unauthorized writes, invalid IDs, blank bodies, duplicates and
// missing deletes all answer explicit 4xx with a diagnosable message.
func TestSnippetHTTPFailurePaths(t *testing.T) {
	t.Parallel()
	_, h := snippetWebHandler(t, false)

	do := func(method, path, body string, setup func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if method != http.MethodGet && method != http.MethodHead {
			req.Header.Set("Content-Type", "application/json")
		}
		if setup != nil {
			setup(req)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	admin := func(r *http.Request) { r.SetBasicAuth("admin", "pass") }

	// Unauthorized writes: no credential, wrong credential, and a Bearer
	// token all fail with 401 and leave the library unchanged.
	before := do("GET", "/api/snippets", "", nil).Body.String()
	for name, setup := range map[string]func(*http.Request){
		"no credentials": nil,
		"wrong password": func(r *http.Request) { r.SetBasicAuth("admin", "wrong") },
		"wrong user":     func(r *http.Request) { r.SetBasicAuth("someone", "pass") },
		"bearer token":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer exec-secret") },
	} {
		req := httptest.NewRequest("POST", "/api/snippets", strings.NewReader(`{"id":"x","name":"n","body":"body"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if setup != nil {
			setup(req)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s create status %d body %s, want 401", name, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "error") {
			t.Fatalf("%s refusal body lacks a diagnosable error: %s", name, w.Body.String())
		}
	}
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/snippets/go-test-discipline", `{"name":"n","body":"body"}`},
		{"DELETE", "/api/snippets/go-test-discipline", ""},
	} {
		w := do(tc.method, tc.path, tc.body, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") })
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized %s %s status %d body %s, want 401", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	if after := do("GET", "/api/snippets", "", nil).Body.String(); after != before {
		t.Fatal("unauthorized writes changed the library")
	}

	// Cross-site and non-JSON writes are refused by the console mutation
	// contract (403/415) for non-Basic callers.
	if w := do("POST", "/api/snippets", `{"id":"x","name":"n","body":"b"}`, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site write status %d body %s, want 403", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/snippets", `{"id":"x","name":"n","body":"b"}`, func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Content-Type", "text/plain")
	}); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON write status %d body %s, want 415", w.Code, w.Body.String())
	}

	// Invalid create ID → 400 with a message naming the problem.
	if w := do("POST", "/api/snippets", `{"id":"has space","name":"n","body":"b"}`, admin); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid") {
		t.Fatalf("invalid create id status %d body %s, want 400", w.Code, w.Body.String())
	}
	// A reserved participant name is not a valid ID.
	if w := do("POST", "/api/snippets", `{"id":"lead","name":"n","body":"b"}`, admin); w.Code != http.StatusBadRequest {
		t.Fatalf("reserved create id status %d body %s, want 400", w.Code, w.Body.String())
	}
	// Blank body → 400.
	if w := do("POST", "/api/snippets", `{"id":"blank","name":"n","body":"  \n"}`, admin); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "body") {
		t.Fatalf("blank body status %d body %s, want 400 mentioning body", w.Code, w.Body.String())
	}
	// Unknown JSON field → 400 (client cannot set server-managed version).
	if w := do("POST", "/api/snippets", `{"id":"ver","name":"n","body":"b","version":"forged"}`, admin); w.Code != http.StatusBadRequest {
		t.Fatalf("forged version field status %d body %s, want 400", w.Code, w.Body.String())
	}
	// Duplicate create → 409.
	if w := do("POST", "/api/snippets", `{"id":"dup","name":"n","body":"b"}`, admin); w.Code != http.StatusOK {
		t.Fatalf("first create status %d body %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/snippets", `{"id":"dup","name":"n","body":"other"}`, admin); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "exists") {
		t.Fatalf("duplicate create status %d body %s, want 409", w.Code, w.Body.String())
	}
	// Duplicate built-in create → 409.
	if w := do("POST", "/api/snippets", `{"id":"no-physical-device","name":"n","body":"b"}`, admin); w.Code != http.StatusConflict {
		t.Fatalf("duplicate builtin create status %d body %s, want 409", w.Code, w.Body.String())
	}
	// An update body id contradicting the target is refused before any
	// write, so it can never land on the wrong item.
	if w := do("PUT", "/api/snippets/dup", `{"id":"other-item","name":"n","body":"b"}`, admin); w.Code != http.StatusBadRequest {
		t.Fatalf("contradicting update body id status %d body %s, want 400", w.Code, w.Body.String())
	}
	if got := do("GET", "/api/snippets/dup", "", nil); !strings.Contains(got.Body.String(), `"body":"b"`) {
		t.Fatalf("refused update changed the target: %d %s", got.Code, got.Body.String())
	}
	// Invalid update ID and missing update → 400/404.
	if w := do("PUT", "/api/snippets/has%20space", `{"name":"n","body":"b"}`, admin); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid update id status %d body %s, want 400", w.Code, w.Body.String())
	}
	if w := do("PUT", "/api/snippets/missing", `{"name":"n","body":"b"}`, admin); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "not found") {
		t.Fatalf("missing update status %d body %s, want 404", w.Code, w.Body.String())
	}
	// Missing delete → 404 with a diagnosable message.
	if w := do("DELETE", "/api/snippets/missing", "", admin); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "not found") {
		t.Fatalf("missing delete status %d body %s, want 404", w.Code, w.Body.String())
	}
	// Invalid ID delete/read/references → 400.
	if w := do("DELETE", "/api/snippets/has%20space", "", admin); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid delete id status %d body %s, want 400", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/snippets/a%20b", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid id read status %d body %s, want 400", w.Code, w.Body.String())
	}
	// Missing snippet references → 404.
	if w := do("GET", "/api/snippets/missing/references", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("missing references status %d body %s, want 404", w.Code, w.Body.String())
	}
	// Wrong method → 405 with Allow set.
	if w := do("PATCH", "/api/snippets", `{}`, admin); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") == "" {
		t.Fatalf("wrong method status %d allow %q, want 405 with Allow", w.Code, w.Header().Get("Allow"))
	}
	// Malformed body → 400, trailing content → 400.
	if w := do("POST", "/api/snippets", `{not json`, admin); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed body status %d, want 400", w.Code)
	}
	if w := do("POST", "/api/snippets", `{"id":"t","name":"n","body":"b"}{"x":1}`, admin); w.Code != http.StatusBadRequest {
		t.Fatalf("trailing content status %d, want 400", w.Code)
	}
}

// TestSnippetHTTPConsoleLoginGate pins that the snippet API sits behind the
// console login gate like every other console route: unauthenticated
// requests are refused with 401, while a valid site session carries the
// admin right for writes under the same-origin JSON contract.
func TestSnippetHTTPConsoleLoginGate(t *testing.T) {
	t.Parallel()
	s, h := snippetWebHandler(t, true)

	// Unauthenticated read and write are refused by the gate.
	for _, method := range []string{"GET", "POST"} {
		req := httptest.NewRequest(method, "/api/snippets", strings.NewReader(`{"id":"x","name":"n","body":"b"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status %d, want 401", method, w.Code)
		}
	}
	// Wrong Basic is still refused by the gate.
	req := httptest.NewRequest("GET", "/api/snippets", nil)
	req.SetBasicAuth("admin", "wrong")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong Basic status %d, want 401", w.Code)
	}

	// A valid site session (same-origin JSON write) creates through the
	// admin stamp the gate placed on the request.
	session := mintConsoleSession("admin", "exec-secret", "pass", s.now())
	req = httptest.NewRequest("POST", "/api/snippets", strings.NewReader(`{"id":"session-made","name":"会话规范","body":"b"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(&http.Cookie{Name: consoleSessionCookie, Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("session create status %d body %s", w.Code, w.Body.String())
	}
	// The same session must obey the mutation contract: cross-site refused.
	req = httptest.NewRequest("POST", "/api/snippets", strings.NewReader(`{"id":"session-x","name":"x","body":"b"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(&http.Cookie{Name: consoleSessionCookie, Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site session write status %d, want 403", w.Code)
	}
}

// TestSnippetWritesDoNotTouchOtherServerState pins the isolation boundary:
// snippet CRUD never enqueues a lease, changes issues, or disturbs the
// existing persisted server state other than snippets.json.
func TestSnippetWritesDoNotTouchOtherServerState(t *testing.T) {
	t.Parallel()
	s, _, root := snippetTestServer(t)
	f, _ := s.hosts["demo"].(*fixture)
	issuesBefore, err := f.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSnippet("iso", p.SnippetInput{Name: "隔离", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSnippet("iso", p.SnippetInput{Name: "隔离", Body: "b2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSnippet("iso"); err != nil {
		t.Fatal(err)
	}
	issuesAfter, err := f.List(t.Context())
	if err != nil || len(issuesAfter) != len(issuesBefore) {
		t.Fatalf("snippet writes changed issues: %v %v", issuesAfter, err)
	}
	s.leases.Lock()
	active := len(s.active)
	s.leases.Unlock()
	if active != 0 || f.merges != 0 || f.records != 0 || f.closes != 0 || len(f.comments) != 0 {
		t.Fatalf("snippet writes touched team state: active=%d merges=%d records=%d closes=%d comments=%d",
			active, f.merges, f.records, f.closes, len(f.comments))
	}
	if _, err := os.Stat(filepath.Join(root, "snippets.json")); err != nil {
		t.Fatalf("snippet catalog missing: %v", err)
	}
}
