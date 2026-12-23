package connector

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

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

// The retired /app/ mount redirects to the canonical root, preserving the
// remaining path and query for old asset links. A crafted path never leaves
// the host as a protocol-relative redirect.
func TestAppLegacyRedirects(t *testing.T) {
	a := &appAssets{files: fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<div id="root"></div>`)},
	}}
	for _, tc := range []struct{ path, loc string }{
		{"/app", "/"},
		{"/app/", "/"},
		{"/app/logo.svg", "/logo.svg"},
		{"/app/assets/index-a1.js?v=2", "/assets/index-a1.js?v=2"},
		{"/app//evil.example/x", "/evil.example/x"},
		{"/app/../evil", "/evil"},
	} {
		w := httptest.NewRecorder()
		a.serve(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != http.StatusMovedPermanently {
			t.Fatalf("GET %s: status %d, want 301", tc.path, w.Code)
		}
		if got := w.Header().Get("Location"); got != tc.loc {
			t.Fatalf("GET %s: Location %q, want %q", tc.path, got, tc.loc)
		}
		assertAppSecurityHeaders(t, "GET "+tc.path, w.Result())
	}

	// End to end through the real handler, the compatibility mount answers
	// the redirect with the console headers instead of the old static shell.
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	for _, tc := range []struct{ path, loc string }{
		{"/app", "/"},
		{"/app/", "/"},
		{"/app/logo.svg", "/logo.svg"},
	} {
		res, _ := c.do("GET", tc.path, "", "", "")
		if res.StatusCode != http.StatusMovedPermanently || res.Header.Get("Location") != tc.loc {
			t.Fatalf("GET %s: status %d location %q, want 301 %q", tc.path, res.StatusCode, res.Header.Get("Location"), tc.loc)
		}
		assertAppSecurityHeaders(t, "GET "+tc.path, res)
	}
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
		{"/app/", "POST", http.StatusMethodNotAllowed},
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
