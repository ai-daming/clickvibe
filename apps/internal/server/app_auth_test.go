package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
)

// The Web Console at the root rides the parent server's existing console
// Basic authentication. An unauthenticated or wrongly authenticated request
// must be refused before the connector sees it; the same rules keep
// protecting the embedded static assets and the retired /app/ redirect.
func TestAppConsoleRequiresConsoleAuth(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := s.Handler("exec", "admin", "pw", ui)

	for _, path := range []string{"/", "/?project=demo", "/?project=demo&issue=42", "/assets/does-not-exist.js", "/app/"} {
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
	}

	for _, tc := range []struct {
		path string
		want int
		loc  string
	}{
		{"/", http.StatusOK, ""},
		{"/?project=demo", http.StatusOK, ""},
		{"/?project=demo&issue=42", http.StatusOK, ""},
		{"/assets/does-not-exist.js", http.StatusNotFound, ""},
		{"/app/", http.StatusMovedPermanently, "/"},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.SetBasicAuth("admin", "pw")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("authenticated GET %s: status %d, want %d", tc.path, w.Code, tc.want)
		}
		if tc.loc != "" && w.Header().Get("Location") != tc.loc {
			t.Fatalf("authenticated GET %s: Location %q, want %q", tc.path, w.Header().Get("Location"), tc.loc)
		}
		if w.Header().Get("Cache-Control") != "no-store" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("authenticated GET %s: missing console security headers: %v", tc.path, w.Header())
		}
		if (tc.path == "/" || strings.HasPrefix(tc.path, "/?")) && !strings.Contains(w.Body.String(), `id="root"`) {
			t.Fatalf("authenticated GET / did not serve the app shell: %s", w.Body.String())
		}
	}
}
