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

	// Traversal with encoded dot segments: ServeMux leaves %2e%2e untouched,
	// so the first response from the console handler itself must be a plain
	// 404 — no redirect, no app shell.
	for _, p := range []string{"/assets/%2e%2e/index.html", "/projects/%2e%2e/index.html", "/%2e%2e/index.html", "/%2e%2e/%2e%2e/etc/passwd"} {
		res, _ := c.do("GET", p, "", "", "")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: first response status %d, want 404", p, res.StatusCode)
		}
		assertAppSecurityHeaders(t, "GET "+p, res)
	}

	// Unencoded dot segments and duplicate slashes are cleaned by the
	// top-level ServeMux before the console handler runs; the pre-existing
	// mux contract answers a single redirect (301 historically, 307 on Go
	// toolchains that preserve the method) to the canonical path. The
	// no-redirect client pins the first response so the console handler can
	// never serve traversal content behind a followed redirect: the target
	// of the mux clean-up is always a canonical root or asset path, never an
	// escaping path outside the embedded subtree.
	for _, tc := range []struct{ path, loc string }{
		{"/../index.html", "/index.html"},
		{"/./index.html", "/index.html"},
		{"/projects/../index.html", "/index.html"},
		{"//evil.example/x", "/evil.example/x"},
		{"/assets//index.html", "/assets/index.html"},
	} {
		res, _ := c.do("GET", tc.path, "", "", "")
		if res.StatusCode < 300 || res.StatusCode > 399 {
			t.Fatalf("GET %s: first response status %d, want the mux redirect to %s", tc.path, res.StatusCode, tc.loc)
		}
		got := res.Header.Get("Location")
		if got != tc.loc {
			t.Fatalf("GET %s: Location %q, want %q", tc.path, got, tc.loc)
		}
		// The redirect target stays inside the console subtree.
		if strings.Contains(got, "..") || strings.Contains(got, "//") {
			t.Fatalf("GET %s: mux target %q escapes the console subtree", tc.path, got)
		}
	}
}
