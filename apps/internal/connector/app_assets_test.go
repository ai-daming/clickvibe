package connector

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	webembed "github.com/ai-daming/clickvibe/apps/web/embed"
)

var appAssetRef = regexp.MustCompile(`(?:src|href)=["'](/app/[^"'?#]+)["']`)

// The new Web Console is mounted under /app/ beside the untouched root
// console. /app/ serves the embedded Vite/React HTML (fallback before a
// frontend build, real hashed assets after one), and every asset it
// references is served with the console security headers.
func TestAppConsoleServed(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	res, body := c.do("GET", "/app/", "", "", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /app/: status %d body %s", res.StatusCode, body)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET /app/: content type %q", ct)
	}
	assertAppSecurityHeaders(t, "GET /app/", res)
	if !strings.Contains(string(body), "ClickVibe") || !strings.Contains(string(body), `id="root"`) {
		t.Fatalf("GET /app/ must serve the Web Console app shell, got %s", body)
	}

	// Every local JS/CSS asset referenced by the served HTML must load from
	// the embedded build. The tracked fallback references none, while a real
	// Vite build must resolve its hashed module and stylesheet.
	refs := appAssetRef.FindAllStringSubmatch(string(body), -1)
	for _, m := range refs {
		ref := m[1]
		if !strings.HasPrefix(ref, "/app/") {
			t.Fatalf("app asset %q must stay under /app/", ref)
		}
		res, assetBody := c.do("GET", ref, "", "", "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d body %s", ref, res.StatusCode, assetBody)
		}
		if len(assetBody) == 0 {
			t.Fatalf("GET %s: empty asset", ref)
		}
		ct := res.Header.Get("Content-Type")
		switch {
		case strings.HasSuffix(ref, ".js"):
			if !strings.Contains(ct, "javascript") {
				t.Fatalf("GET %s: content type %q", ref, ct)
			}
		case strings.HasSuffix(ref, ".css"):
			if !strings.Contains(ct, "text/css") {
				t.Fatalf("GET %s: content type %q", ref, ct)
			}
		}
		assertAppSecurityHeaders(t, "GET "+ref, res)
	}

	// /app without the trailing slash redirects to the canonical mount with
	// the console security headers intact.
	res, _ = c.do("GET", "/app", "", "", "")
	if res.StatusCode != http.StatusMovedPermanently || res.Header.Get("Location") != "/app/" {
		t.Fatalf("GET /app: status %d location %q", res.StatusCode, res.Header.Get("Location"))
	}
	assertAppSecurityHeaders(t, "GET /app", res)

	// The new mount never shadows the legacy root console.
	res, oldBody := c.do("GET", "/", "", "", "")
	if res.StatusCode != http.StatusOK || !strings.Contains(string(oldBody), "ClickVibe 控制台") {
		t.Fatalf("legacy console regressed: %d %s", res.StatusCode, oldBody)
	}
}

// The embedded FS lookup works for nested hashed assets, pins their MIME
// types, and rejects traversal paths even when the handler is called without
// the ServeMux path cleaner.
func TestAppAssetsServeEmbeddedFiles(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html":          &fstest.MapFile{Data: []byte(`<div id="root"></div>`)},
		"assets/index-a1.js":  &fstest.MapFile{Data: []byte(`console.log("ok")`)},
		"assets/index-b2.css": &fstest.MapFile{Data: []byte(`body{margin:0}`)},
		"assets/logo.svg":     &fstest.MapFile{Data: []byte(`<svg></svg>`)},
	}}
	for _, tc := range []struct {
		path, ct, body string
	}{
		{"/app/", "text/html", `id="root"`},
		{"/app/assets/index-a1.js", "text/javascript", `console.log`},
		{"/app/assets/index-b2.css", "text/css", `body{margin:0}`},
		{"/app/assets/logo.svg", "image/svg+xml", `<svg>`},
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", tc.path, w.Code)
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, tc.ct) {
			t.Fatalf("GET %s: content type %q, want %s", tc.path, ct, tc.ct)
		}
		if !strings.Contains(w.Body.String(), tc.body) {
			t.Fatalf("GET %s: body %q", tc.path, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s: missing console security headers: %v", tc.path, w.Header())
		}
	}
	for _, path := range []string{
		"/app/nope",
		"/app/assets/",
		"/app/assets/missing.js",
		"/app/assets/../index.html",
		"/app/./index.html",
		"/app//index.html",
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", path, w.Code)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s: 404 missing console security headers: %v", path, w.Header())
		}
	}
}

// Handler-level coverage: a real embedded asset answers 200 for GET and
// 405 for HEAD with the console security headers still set.
func TestAppAssetsHeadRejectedOnRealResource(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html":         &fstest.MapFile{Data: []byte(`<div id="root"></div>`)},
		"assets/index-a1.js": &fstest.MapFile{Data: []byte(`console.log("ok")`)},
	}}
	for _, tc := range []struct {
		path, method string
		code         int
	}{
		{"/app/", "GET", http.StatusOK},
		{"/app/assets/index-a1.js", "GET", http.StatusOK},
		{"/app/", "HEAD", http.StatusMethodNotAllowed},
		{"/app/assets/index-a1.js", "HEAD", http.StatusMethodNotAllowed},
		{"/app/assets/missing.js", "HEAD", http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code {
			t.Fatalf("%s %s: status %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s %s: missing console security headers: %v", tc.method, tc.path, w.Header())
		}
		if tc.method == "HEAD" && w.Header().Get("Allow") != "GET" {
			t.Fatalf("%s %s: Allow header %q", tc.method, tc.path, w.Header().Get("Allow"))
		}
	}
	w := httptest.NewRecorder()
	a.redirectRoot(w, httptest.NewRequest("HEAD", "/app", nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET" {
		t.Fatalf("HEAD /app: status %d allow %q", w.Code, w.Header().Get("Allow"))
	}
}

// The embed FS must always carry the app shell: the tracked fallback is what
// keeps `go test ./...` and `go build` working before the frontend is built.
func TestAppFallbackEmbedded(t *testing.T) {
	sub, err := fs.Sub(webembed.Dist, "dist")
	if err != nil {
		t.Fatalf("sub embed dist: %v", err)
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		t.Fatalf("embedded app shell index.html missing: %v", err)
	}
}

// GET-only contract: HEAD is refused with 405 on the entry, the redirect
// mount and every embedded asset path, exactly like the write verbs.
func TestAppConsoleGetOnly(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, path := range []string{"/app/", "/app", "/app/index.html", "/app/assets/app.js"} {
		for _, method := range []string{"HEAD", "POST", "PUT", "PATCH", "DELETE"} {
			res, _ := c.do(method, path, "application/json", "{}", "")
			if res.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s must be 405, got %d", method, path, res.StatusCode)
			}
			// Every non-GET method reaches the console handler itself, so all
			// 405 refusals carry the console security headers.
			assertAppSecurityHeaders(t, method+" "+path, res)
			if res.Header.Get("Allow") != "GET" {
				t.Fatalf("%s %s: Allow header %q", method, path, res.Header.Get("Allow"))
			}
		}
	}
}

// Missing embedded paths answer a plain 404 with the console security headers
// and never leak an embedded filesystem path or the serving host's paths.
func TestAppConsoleMissingAsset404(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, path := range []string{"/app/assets/does-not-exist.js", "/app/nope/style.css", "/app/assets/"} {
		res, body := c.do("GET", path, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", path, res.StatusCode)
		}
		assertAppSecurityHeaders(t, "GET "+path, res)
		s := string(body)
		for _, leak := range []string{"apps/web", "embed/dist", "dist/", "/home/", "/Users/", srv.URL} {
			if strings.Contains(s, leak) {
				t.Fatalf("GET %s leaked %q in %q", path, leak, s)
			}
		}
	}
}

func assertAppSecurityHeaders(t *testing.T, what string, res *http.Response) {
	t.Helper()
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("%s: Cache-Control %q, want no-store", what, got)
	}
	if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("%s: got X-Content-Type-Options %q, want nosniff", what, got)
	}
}
