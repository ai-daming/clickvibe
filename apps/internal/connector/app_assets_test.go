package connector

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ai-daming/clickvibe/apps/internal/consolepath"
	webembed "github.com/ai-daming/clickvibe/apps/web/embed"
)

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
		{"/", "text/html", `id="root"`},
		{"/assets/index-a1.js", "text/javascript", `console.log`},
		{"/assets/index-b2.css", "text/css", `body{margin:0}`},
		{"/assets/logo.svg", "image/svg+xml", `<svg>`},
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
		assertAppSecurityHeaders(t, "GET "+tc.path, w.Result())
	}
	for _, path := range []string{
		"/nope",
		"/assets/",
		"/assets/missing.js",
		"/assets/../index.html",
		"/assets/./index.html",
		"/assets//index.html",
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", path, w.Code)
		}
		assertAppSecurityHeaders(t, "GET "+path, w.Result())
	}
}

// The retired /app mount is removed completely: every /app path answers a
// plain 404 with the console headers, never a redirect or the app shell.
func TestAppLegacyPathsRemoved(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<div id="root"></div>`)},
	}}
	for _, path := range []string{
		"/app",
		"/app/",
		"/app/logo.svg",
		"/app/assets/index-a1.js?v=2",
		"/app//evil.example/x",
		"/app/../evil",
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", path, w.Code)
		}
		if loc := w.Header().Get("Location"); loc != "" {
			t.Fatalf("GET %s: unexpected redirect to %q", path, loc)
		}
		assertAppSecurityHeaders(t, "GET "+path, w.Result())
	}

	// End to end through the real handler, no /app path redirects.
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	for _, path := range []string{"/app", "/app/", "/app/logo.svg", "/app/assets/app.js"} {
		res, _ := c.do("GET", path, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", path, res.StatusCode)
		}
		if res.StatusCode/100 == 3 {
			t.Fatalf("GET %s: unexpected redirect", path)
		}
		assertAppSecurityHeaders(t, "GET "+path, res)
	}
}

// Known frontend page routes fall back to index.html with the HTML content
// type; encoded segments and query strings are accepted, while unknown or
// overlong routes keep the plain 404.
func TestAppSPAFallback(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html":          &fstest.MapFile{Data: []byte(`<div id="root">console</div>`)},
		"assets/index-a1.js":  &fstest.MapFile{Data: []byte(`console.log("ok")`)},
		"assets/index-b2.css": &fstest.MapFile{Data: []byte(`body{margin:0}`)},
	}}
	okPaths := []string{
		"/",
		"/?tab=chats",
		"/projects/demo",
		"/projects/demo/workbench",
		"/projects/demo?x=1",
		"/projects/demo/chats",
		"/projects/demo/issues",
		"/projects/demo/todo",
		"/projects/demo/queue",
		"/projects/demo/config",
		"/projects/demo/logs",
		"/projects/demo/usage",
		"/projects/demo/storage",
		"/projects/demo/chats/c1",
		"/projects/demo/issues/i2",
		"/projects/%E9%A1%B9%E7%9B%AEA",
		"/projects/demo/chats/chat%2Fid-encoded",
		"/system",
		"/system/overview",
		"/system/runtime",
		"/system/runner-team",
		"/system/project-runtime",
		"/system/channels",
		"/system/audit",
		"/system/posts",
		"/system/logs",
		"/system/storage",
		"/system/usage",
	}
	for _, p := range okPaths {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", p, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", p, w.Code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("GET %s: content type %q", p, ct)
		}
		if !strings.Contains(w.Body.String(), "console") {
			t.Fatalf("GET %s: body %q, want index.html fallback", p, w.Body.String())
		}
		assertAppSecurityHeaders(t, "GET "+p, w.Result())
	}

	for _, p := range []string{
		"/projects/a%2F%2e%2e", // decoded "a/..": an encoded slash bounds a dot part
		"/projects/%2e%2e",
		"/projects/demo%2F%2e%2F%2e%2e",
		"/system/%2e",
		"/unknown",
		"/projects",
		"/projects/",
		"/projects/demo/unknown",
		"/projects/demo/chats/c1/extra",
		"/projects/demo/issues/i2/x",
		"/projects/demo/chats/",
		"/projects/demo/chats/..",
		"/projects/..",
		"/system/unknown",
		"/system/overview/extra",
		"/assets/index-a1.js/x",
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", p, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", p, w.Code)
		}
		assertAppSecurityHeaders(t, "GET "+p, w.Result())
	}

	// Encoded traversal through the handler never escapes: a decoded ".."
	// segment is not a page route and never reaches the embedded FS.
	// Decoded dot parts — even when bounded by legal %2F-encoded slashes
	// inside one segment — are not page routes and are illegal for the guard.
	if consolepath.IsPagePath(mustURL(t, "/projects/a%2F%2e%2e")) {
		t.Fatalf("a dot part bounded by an encoded slash must not be a page route")
	}
	if !consolepath.IllegalRequestPath(mustURL(t, "/projects/a%2F%2e%2e")) {
		t.Fatalf("a dot part bounded by an encoded slash must be an illegal request path")
	}
	// An encoded slash stays inside one raw segment and is a valid page route.
	if !consolepath.IsPagePath(mustURL(t, "/projects/a%2Fb")) {
		t.Fatalf("encoded characters inside one segment must be a page route")
	}
}

// A non-page route with an encoded slash never reads another embedded file
// name: /assets/a%2Fb.js must not resolve to a real assets/a/b.js entry,
// while the literal path /assets/a/b.js keeps serving it.
func TestAppAssetsEncodedSlashNotFileName(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html":         &fstest.MapFile{Data: []byte(`<div id="root"></div>`)},
		"assets/a/b.js":      &fstest.MapFile{Data: []byte(`console.log("nested")`)},
		"assets/a%2Fb.js":    &fstest.MapFile{Data: []byte(`console.log("literal-percent")`)},
	}}
	w := httptest.NewRecorder()
	a.serve(w, httptest.NewRequest("GET", "/assets/a%2Fb.js", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET /assets/a%%2Fb.js: status %d, want 404 before any fs lookup", w.Code)
	}
	assertAppSecurityHeaders(t, "GET /assets/a%2Fb.js", w.Result())

	w = httptest.NewRecorder()
	a.serve(w, httptest.NewRequest("GET", "/assets/a/b.js", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "nested") {
		t.Fatalf("GET /assets/a/b.js: status %d body %q, want the nested asset", w.Code, w.Body.String())
	}
	assertAppSecurityHeaders(t, "GET /assets/a/b.js", w.Result())

	// The literal %252F-encoded file name stays reachable under its real
	// escaped spelling.
	w = httptest.NewRecorder()
	a.serve(w, httptest.NewRequest("GET", "/assets/a%252Fb.js", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "literal-percent") {
		t.Fatalf("GET /assets/a%%252Fb.js: status %d body %q", w.Code, w.Body.String())
	}
}

// Against the real embedded build: /index.html is a real static file and
// answers 200, while /%2Findex.html must not impersonate the root shell and
// stays a plain 404.
func TestAppAssetsRealEmbeddedIndexBoundary(t *testing.T) {
	a, err := newAppAssets()
	if err != nil {
		t.Fatalf("new app assets: %v", err)
	}
	w := httptest.NewRecorder()
	a.serve(w, httptest.NewRequest("GET", "/index.html", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="root"`) {
		t.Fatalf("GET /index.html: status %d body %.60q", w.Code, w.Body.String())
	}
	assertAppSecurityHeaders(t, "GET /index.html", w.Result())

	w = httptest.NewRecorder()
	a.serve(w, httptest.NewRequest("GET", "/%2Findex.html", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET /%%2Findex.html: status %d, want 404", w.Code)
	}
	assertAppSecurityHeaders(t, "GET /%2Findex.html", w.Result())
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	return u
}

// Handler-level coverage: real embedded resources answer 200 for GET and 405
// for every other method, including the retired /app/ compatibility path,
// with the console security headers and Allow: GET still set.
func TestAppAssetsHeadRejectedOnRealResource(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html":         &fstest.MapFile{Data: []byte(`<div id="root"></div>`)},
		"assets/index-a1.js": &fstest.MapFile{Data: []byte(`console.log("ok")`)},
	}}
	for _, tc := range []struct {
		path, method string
		code         int
	}{
		{"/", "GET", http.StatusOK},
		{"/assets/index-a1.js", "GET", http.StatusOK},
		{"/", "HEAD", http.StatusMethodNotAllowed},
		{"/assets/index-a1.js", "HEAD", http.StatusMethodNotAllowed},
		{"/assets/missing.js", "HEAD", http.StatusMethodNotAllowed},
		{"/app", "HEAD", http.StatusMethodNotAllowed},
		{"/system/overview", "POST", http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code {
			t.Fatalf("%s %s: status %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
		assertAppSecurityHeaders(t, tc.method+" "+tc.path, w.Result())
		if tc.method != "GET" && w.Header().Get("Allow") != "GET" {
			t.Fatalf("%s %s: Allow header %q", tc.method, tc.path, w.Header().Get("Allow"))
		}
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
