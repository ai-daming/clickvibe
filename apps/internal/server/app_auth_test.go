package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
)

func consoleHandler(t *testing.T, login bool) http.Handler {
	t.Helper()
	s, _, _, _ := setup(t, false)
	if login {
		s.EnableConsoleLogin()
	}
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	return s.Handler("exec", "admin", "pw", ui)
}

// With the login switch unset or off (the deliberate default), the Web
// Console is open: no credentials are required, no browser Basic
// authentication popup may appear, and console actions that rely on the
// admin identity keep working under the configured admin name.
func TestAppConsoleOpenByDefault(t *testing.T) {
	t.Parallel()
	h := consoleHandler(t, false)

	for _, path := range []string{"/", "/?project=demo", "/?project=demo&issue=42", "/assets/does-not-exist.js", "/app/", "/system/overview"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code == http.StatusUnauthorized {
			t.Fatalf("open console GET %s: status %d, want open access", path, w.Code)
		}
		if w.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("open console GET %s: unexpected Basic challenge %q", path, w.Header().Get("WWW-Authenticate"))
		}
	}
	// Wrong credentials still never block the open console.
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.SetBasicAuth("admin", "wrong")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("open console GET / with wrong credentials: status %d, want 200", w.Code)
	}

	// The same open access covers a data route and the app shell.
	for _, tc := range []struct {
		path string
		want int
		loc  string
	}{
		{"/", http.StatusOK, ""},
		{"/?project=demo", http.StatusOK, ""},
		{"/?project=demo&issue=42", http.StatusOK, ""},
		{"/assets/does-not-exist.js", http.StatusNotFound, ""},
		{"/app/", http.StatusNotFound, ""},
		{"/system/overview", http.StatusOK, ""},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.want {
			t.Fatalf("open console GET %s: status %d, want %d", tc.path, w.Code, tc.want)
		}
		if tc.loc != "" && w.Header().Get("Location") != tc.loc {
			t.Fatalf("open console GET %s: Location %q, want %q", tc.path, w.Header().Get("Location"), tc.loc)
		}
		if w.Header().Get("Cache-Control") != "no-store" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("open console GET %s: missing console security headers: %v", tc.path, w.Header())
		}
		if (tc.path == "/" || strings.HasPrefix(tc.path, "/?") || tc.path == "/system/overview") && !strings.Contains(w.Body.String(), `id="root"`) {
			t.Fatalf("open console GET / did not serve the app shell: %s", w.Body.String())
		}
	}
}

// With the login switch enabled, an unauthenticated or wrongly
// authenticated request must be refused before the connector sees it —
// without a Basic challenge — while the same rules keep protecting the
// embedded static assets and the retired /app/ path (which stays 404 for an
// authenticated caller as well). Valid Basic credentials stay accepted
// alongside the in-site session.
func TestAppConsoleRequiresConsoleLogin(t *testing.T) {
	t.Parallel()
	h := consoleHandler(t, true)

	for _, path := range []string{"/api/diagnostics", "/api/logs/artifact", "/api/status"} {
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
			if w.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("GET %s: unexpected Basic challenge", path)
			}
		}
	}
	// Unauthenticated console navigation is gated to the in-site login
	// page, never a Basic popup.
	for _, path := range []string{"/", "/?project=demo", "/?project=demo&issue=42", "/assets/does-not-exist.js", "/app/", "/system/overview"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if !strings.Contains(w.Body.String(), `action="/api/console/login"`) {
			t.Fatalf("unauthenticated GET %s did not serve the login page: %d %s", path, w.Code, w.Body.String())
		}
		if w.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("GET %s: unexpected Basic challenge", path)
		}
	}
	// The execution token is not a console credential.
	for _, path := range []string{"/api/diagnostics", "/api/status"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer exec")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("execution token GET %s: status %d, want 401", path, w.Code)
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
		{"/app/", http.StatusNotFound, ""},
		{"/system/overview", http.StatusOK, ""},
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
		if (tc.path == "/" || strings.HasPrefix(tc.path, "/?") || tc.path == "/system/overview") && !strings.Contains(w.Body.String(), `id="root"`) {
			t.Fatalf("authenticated GET / did not serve the app shell: %s", w.Body.String())
		}
	}
}

// The in-site login page answers an unauthenticated console navigation, and
// a correct same-site form POST exchanges the credentials for a bounded,
// HttpOnly session cookie that then opens the console. Wrong credentials
// and cross-site posts are refused without a Basic challenge.
func TestAppConsoleSiteLogin(t *testing.T) {
	t.Parallel()
	h := consoleHandler(t, true)

	// Unauthenticated navigation lands on the built-in login page.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/api/console/login"`) {
		t.Fatalf("unauthenticated GET / did not serve the login page: %d %s", w.Code, w.Body.String())
	}

	// Wrong credentials: 401, no cookie, no Basic challenge.
	w = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/console/login", strings.NewReader("username=admin&password=nope"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("wrong login: status %d challenge %q cookies %v", w.Code, w.Header().Get("WWW-Authenticate"), w.Result().Cookies())
	}

	// Cross-site login is refused.
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/console/login", strings.NewReader("username=admin&password=pw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site login: status %d, want 403", w.Code)
	}

	// Correct same-site form login sets the session cookie and redirects.
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/console/login", strings.NewReader("username=admin&password=pw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Accept", "text/html")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("form login: status %d location %q", w.Code, w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "cv_console_session" || !cookies[0].HttpOnly ||
		cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].MaxAge <= 0 {
		t.Fatalf("form login cookies: %+v", cookies)
	}
	session := cookies[0].Value

	// The session cookie opens the console without Basic credentials.
	req = httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: "cv_console_session", Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="root"`) {
		t.Fatalf("session GET /: status %d, want app shell", w.Code)
	}
	// The session also opens a data route.
	req = httptest.NewRequest("GET", "/api/diagnostics", nil)
	req.AddCookie(&http.Cookie{Name: "cv_console_session", Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("session GET /api/diagnostics: status %d, want authorized", w.Code)
	}

	// A forged or tampered session never opens anything.
	for _, value := range []string{session + "x", "garbage", ""} {
		req = httptest.NewRequest("GET", "/", nil)
		if value != "" {
			req.AddCookie(&http.Cookie{Name: "cv_console_session", Value: value})
		}
		w = httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/api/console/login"`) {
			t.Fatalf("tampered session %q GET /: status %d, want login page", value, w.Code)
		}
	}

	// A JSON login works for programmatic callers and returns ok.
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/console/login", strings.NewReader(`{"username":"admin","password":"pw"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	req.Host = "example.com"
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("json login: status %d body %s", w.Code, w.Body.String())
	}
}

// GET on the login endpoint is never the login exchange.
func TestAppConsoleLoginMethodGuard(t *testing.T) {
	t.Parallel()
	h := consoleHandler(t, true)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/console/login", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET login endpoint: status %d, want 405", w.Code)
	}
}
