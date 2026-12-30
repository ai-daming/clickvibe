package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The read-only verify endpoint (#1026) answers the shared execution token
// with counts only and accepts no other method or credential.
func TestExecVerifyReadOnlyCounts(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	h := s.Handler("exec-secret", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	call := func(method, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1/exec/verify", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := call("GET", "exec-secret")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var view p.VerifyAccess
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Projects != 1 {
		t.Fatalf("projects = %d, want 1", view.Projects)
	}
	if view.Issues == nil || *view.Issues != 1 {
		t.Fatalf("issues = %v, want 1", view.Issues)
	}
	// The answer carries no project detail: not the name, not the path.
	if strings.Contains(w.Body.String(), pr.Name) || strings.Contains(w.Body.String(), pr.Path) {
		t.Fatalf("answer leaks project detail: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("verify answer must not be cached")
	}
	if w := call("POST", "exec-secret"); w.Code != 405 {
		t.Fatalf("POST must stay refused, got %d", w.Code)
	}
	if w := call("GET", ""); w.Code != 401 {
		t.Fatalf("unauthenticated verify must stay refused, got %d", w.Code)
	}
	if w := call("GET", "wrong"); w.Code != 401 {
		t.Fatalf("wrong-token verify must stay refused, got %d", w.Code)
	}
}

// Issue numbers are only ever combined in project+issue scope: the same
// issue number in two projects counts twice, never collapses, and a
// counting failure keeps the count unknown instead of blocking identity.
func TestExecVerifyCountsProjectScopedIssueNumbers(t *testing.T) {
	project := func(name, dir string) (p.Project, *fixture) {
		return p.Project{Name: name, Kind: "local", Path: dir, Base: "main"},
			&fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}, {ID: "same", Title: "dup"}}}
	}
	p1, f1 := project("demo", testRepo(t))
	p2, f2 := project("other", testRepo(t))
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, logIndexDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, logIndexDirName, logIndexDBName), seed.indexInit, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(root, []p.Project{p1, p2}, map[string]p.Host{"demo": f1, "other": f2}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	h := s.Handler("exec-secret", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	req := httptest.NewRequest("GET", "/api/v1/exec/verify", nil)
	req.Header.Set("Authorization", "Bearer exec-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var view p.VerifyAccess
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Projects != 2 {
		t.Fatalf("projects = %d, want 2", view.Projects)
	}
	if view.Issues == nil || *view.Issues != 4 {
		t.Fatalf("issues = %v, want 4 (same number in two projects counts twice)", view.Issues)
	}
	// An unavailable project list must never block identity or produce a
	// partial count: the count stays unknown.
	if count, ok := s.verifyIssueCount(t.Context()); !ok || count != 4 {
		t.Fatalf("verifyIssueCount = %d, %v", count, ok)
	}
	delete(s.hosts, "other")
	if _, ok := s.verifyIssueCount(t.Context()); ok {
		t.Fatal("a missing host must leave the count unknown")
	}
}
