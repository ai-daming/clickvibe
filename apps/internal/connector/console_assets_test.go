package connector

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var appAssetRef = regexp.MustCompile(`(?:src|href)=["'](/[^"'?#]+)["']`)

// legacyConsolePaths are the retired static console assets. They must answer
// 404 now that the embedded Vite/React Web Console is the only frontend.
var legacyConsolePaths = []string{
	"/console.css",
	"/console.js",
	"/snapshot.js",
	"/collaboration.js",
	"/status.js",
	"/storage.js",
	"/depgraph.js",
}

// The console is the embedded Vite/React app shell served at the root. Every
// asset it references must load from the same embedded build with the
// console cache and sniffing contract.
func TestRootConsoleServed(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	res, body := c.do("GET", "/", "", "", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status %d body %s", res.StatusCode, body)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET /: content type %q", ct)
	}
	assertAppSecurityHeaders(t, "GET /", res)
	if !strings.Contains(string(body), "ClickVibe") || !strings.Contains(string(body), `id="root"`) {
		t.Fatalf("GET / must serve the Web Console app shell, got %s", body)
	}
	for _, legacy := range legacyConsolePaths {
		if strings.Contains(string(body), legacy) {
			t.Fatalf("served page must not reference retired asset %s", legacy)
		}
	}

	// Every local JS/CSS/icon asset referenced by the served HTML must load
	// from the embedded build. The tracked fallback references none, while a
	// real Vite build must resolve its hashed module and stylesheet.
	refs := appAssetRef.FindAllStringSubmatch(string(body), -1)
	for _, m := range refs {
		ref := m[1]
		if strings.HasPrefix(ref, "//") {
			continue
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
		case strings.HasSuffix(ref, ".svg"):
			if !strings.Contains(ct, "image/svg+xml") {
				t.Fatalf("GET %s: content type %q", ref, ct)
			}
		}
		assertAppSecurityHeaders(t, "GET "+ref, res)
	}

	// The old static frontend has retired completely: its routes must be
	// absent even if someone kept a stale bookmark.
	for _, legacy := range legacyConsolePaths {
		res, body := c.do("GET", legacy, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", legacy, res.StatusCode)
		}
		assertAppSecurityHeaders(t, "GET "+legacy, res)
		if strings.Contains(string(body), "apps/web") || strings.Contains(string(body), "embed/dist") {
			t.Fatalf("GET %s leaked server path: %s", legacy, body)
		}
	}

	// Missing embedded paths answer a plain 404 with the console security
	// headers and never leak an embedded filesystem path or serving host path.
	for _, path := range []string{"/assets/does-not-exist.js", "/nope/style.css", "/assets/"} {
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

	// Parent keeps /api/v1/exec/: intake must not route it.
	res, _ = c.do("GET", "/api/v1/exec/tasks", "", "", "")
	if res.StatusCode != 404 {
		t.Fatalf("exec path must 404, got %d", res.StatusCode)
	}
}

// GET-only contract: HEAD is refused with 405 on the root entry, embedded
// assets and the retired /app/ compatibility path, with the console headers
// and Allow: GET still present.
func TestRootConsoleGetOnly(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, path := range []string{"/", "/index.html", "/assets/app.js", "/app", "/app/", "/app/assets/app.js"} {
		for _, method := range []string{"HEAD", "POST", "PUT", "PATCH", "DELETE"} {
			res, _ := c.do(method, path, "application/json", "{}", "")
			if res.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s must be 405, got %d", method, path, res.StatusCode)
			}
			assertAppSecurityHeaders(t, method+" "+path, res)
			if res.Header.Get("Allow") != "GET" {
				t.Fatalf("%s %s: Allow header %q", method, path, res.Header.Get("Allow"))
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

// SPA page routes served end to end through the real HTTP entry: known
// frontend paths (with encoded segments and query strings) return the
// embedded index.html with the HTML content type and console headers.
func TestRootConsoleSPARoutes(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	paths := []string{
		"/",
		"/?tab=chats",
		"/projects/demo",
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
		"/index.html",
		"/projects/a%2Fb",
		"/projects/demo/chats/chat%2Fid-encoded",
		"/projects/%2F",
		"/projects/demo/chats/chat%20one",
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
		"/system/runner-config",
		"/system/rules?project=demo",
	}
	for _, p := range paths {
		res, body := c.do("GET", p, "", "", "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d body %s", p, res.StatusCode, body)
		}
		if ct := res.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("GET %s: content type %q", p, ct)
		}
		assertAppSecurityHeaders(t, "GET "+p, res)
		if !strings.Contains(string(body), `id="root"`) {
			t.Fatalf("GET %s: body must be the app shell, got %s", p, body)
		}
	}
}

// Failure paths end to end: retired /app routes, unknown pages, overlong
// segments, missing assets and traversal attempts all stay 404 on the first
// response — the no-redirect client proves no intermediate 301 masks them.
func TestRootConsoleUnknownAndTraversalNotFound(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, p := range []string{
		"/app",
		"/app/",
		"/app/assets/app.js",
		"/unknown",
		"/projects",
		"/projects/",
		"/projects/demo/unknown",
		"/projects/demo/chats/c1/extra",
		"/projects/demo/issues/i2/x",
		"/system/unknown",
		"/system/overview/extra",
		"/assets/does-not-exist.js",
		"/assets/",
		"/assets/%2e%2e/index.html",
		"/projects/a%2F%2e%2e",
		"/projects/demo%2F%2e%2F%2e%2e",
		"/assets/a%2Fb.js",
		"/%2Findex.html",
	} {
		res, body := c.do("GET", p, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: status %d body %s, want 404", p, res.StatusCode, body)
		}
		if res.StatusCode/100 == 3 {
			t.Fatalf("GET %s: unexpected redirect", p)
		}
		assertAppSecurityHeaders(t, "GET "+p, res)
		if strings.Contains(string(body), `id="root"`) {
			t.Fatalf("GET %s must not fall back to index.html", p)
		}
	}

	// Traversal with encoded dot segments under real prefixes: the first
	// response is a plain 404 — no redirect, no app shell.
	for _, p := range []string{"/assets/%2e%2e/index.html", "/projects/%2e%2e/index.html", "/%2e%2e/%2e%2e/etc/passwd"} {
		res, _ := c.do("GET", p, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: first response status %d, want 404", p, res.StatusCode)
		}
		assertAppSecurityHeaders(t, "GET "+p, res)
	}

	// Literal dot segments, duplicate slashes and NUL bytes must be rejected
	// on the first response — a plain 404 with no Location and never the
	// index.html shell. Neither ServeMux layer may clean and redirect them
	// into a canonical console path (#1134). A %2F-encoded slash inside a
	// segment is NOT rejected: an id may contain a slash, so /projects/a%2Fb
	// and /projects/demo/chats/chat%2Fid-encoded are legal page routes (see
	// TestRootConsoleSPARoutes) and /projects/%2F is one non-empty encoded
	// project segment. /%2F itself is still 404 on the first response — it is
	// neither a page route nor a file, and no mux layer redirects it.
	for _, p := range []string{
		"/../index.html",
		"/./index.html",
		"/projects/../index.html",
		"/app/../",
		"/..",
		"/.",
		"//evil.example/x",
		"/assets//index.html",
		"/%2e%2e/index.html",
		"/%2E%2E/",
		"/%00hidden",
	} {
		res, body := c.do("GET", p, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: first response status %d body %s, want 404", p, res.StatusCode, body)
		}
		if loc := res.Header.Get("Location"); loc != "" {
			t.Fatalf("GET %s: unexpected Location %q", p, loc)
		}
		assertAppSecurityHeaders(t, "GET "+p, res)
		if strings.Contains(string(body), `id="root"`) {
			t.Fatalf("GET %s must not fall back to index.html", p)
		}
	}

	// Encoded slashes never redirect at either layer and never read another
	// embedded static file path: /%2F and an encoded-slash asset path stay a
	// plain first-response 404 with the console headers and no shell.
	for _, p := range []string{"/%2F", "/assets/a%2Fb.js"} {
		res, body := c.do("GET", p, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: first response status %d body %s, want 404", p, res.StatusCode, body)
		}
		if loc := res.Header.Get("Location"); loc != "" {
			t.Fatalf("GET %s: unexpected Location %q", p, loc)
		}
		assertAppSecurityHeaders(t, "GET "+p, res)
		if strings.Contains(string(body), `id="root"`) {
			t.Fatalf("GET %s must not fall back to index.html", p)
		}
	}
}
