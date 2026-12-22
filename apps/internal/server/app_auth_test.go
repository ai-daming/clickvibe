package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
)

// The new /app/ Web Console rides the parent server's existing console Basic
// authentication. An unauthenticated or wrongly authenticated request must
// be refused before the connector sees it; the same rules keep protecting /.
func TestAppConsoleRequiresConsoleAuth(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := s.Handler("exec", "admin", "pw", ui)

	for _, path := range []string{"/app/", "/app/assets/does-not-exist.js"} {
		for _, creds := range [][2]string{{"", ""}, {"admin", "wrong"}} {
			req := httptest.NewRequest("GET", path, nil)
			if creds[0] != "" {
				req.SetBasicAuth(creds[0], creds[1])
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated GET %s (%q): status %d, want 401", path, creds[0], w.Code)
			}
			if !strings.Contains(w.Header().Get("WWW-Authenticate"), "Basic") {
				t.Fatalf("GET %s: missing Basic challenge", path)
			}
		}

		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("admin", "pw")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		want := http.StatusOK
		if path != "/app/" {
			want = http.StatusNotFound
		}
		if w.Code != want {
			t.Fatalf("authenticated GET %s: status %d, want %d", path, w.Code, want)
		}
		if path == "/app/" && (!strings.Contains(w.Body.String(), `id="root"`) ||
			w.Header().Get("Cache-Control") != "no-store" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff") {
			t.Fatalf("authenticated GET /app/ did not serve the app shell with console headers: %s", w.Body.String())
		}
	}
}
