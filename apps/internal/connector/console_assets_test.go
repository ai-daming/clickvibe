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
