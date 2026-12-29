package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
