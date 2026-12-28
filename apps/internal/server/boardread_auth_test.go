package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The board-read query and export are admin-only observation routes. They
// ride the parent server's console login gate like /api/posts: with the
// optional login enabled (#995), no credentials, the runner execution
// Bearer token and wrong Basic credentials must never reach the desk, and
// only valid console Basic credentials pass through — with no Basic
// challenge header, so no browser popup can appear.
func TestBoardReadRoutesRequireConsoleAuth(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	s.EnableConsoleLogin()
	served := false
	desk := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/board/reads" || r.URL.Path == "/api/board/reads/export" {
			served = true
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	})
	h := s.Handler("exec-secret", "admin", "pw", desk)

	for _, path := range []string{"/api/board/reads", "/api/board/reads/export"} {
		for _, creds := range [][3]string{{"", "", ""}, {"bearer", "exec-secret", ""}, {"wrong", "admin", "nope"}} {
			req := httptest.NewRequest("GET", path, nil)
			switch creds[0] {
			case "bearer":
				req.Header.Set("Authorization", "Bearer "+creds[1])
			case "wrong":
				req.SetBasicAuth(creds[1], creds[2])
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s credentials GET %s: status %d, want 401", creds[0], path, w.Code)
			}
			if served {
				t.Fatalf("%s credentials GET %s reached the desk", creds[0], path)
			}
			if strings.Contains(w.Header().Get("WWW-Authenticate"), "Basic") {
				t.Fatalf("%s credentials GET %s: unexpected Basic challenge", creds[0], path)
			}
		}
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("admin", "pw")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !served {
			t.Fatalf("console Basic GET %s: status %d, served=%v", path, w.Code, served)
		}
		served = false
	}
}
