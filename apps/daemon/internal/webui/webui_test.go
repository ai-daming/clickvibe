package webui

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestEmbeddedIndex(t *testing.T) {
	ui := New()
	const title = "<title>ClickVibe Web Console</title>"
	for _, target := range []string{"/", "/index.html", "/tasks", "/attention", "/settings", "/stats", "/tasks/issue-1", "/tasks/issue-1/"} {
		t.Run(target, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				response := httptest.NewRecorder()
				ui.ServeHTTP(response, httptest.NewRequest(method, target, nil))
				if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-cache" ||
					!strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
					t.Fatalf("%s %s: status %d, headers %v", method, target, response.Code, response.Header())
				}
				if method == http.MethodGet && !strings.Contains(response.Body.String(), title) {
					t.Fatalf("missing title in %q", response.Body.String())
				}
				if method == http.MethodHead && response.Body.Len() != 0 {
					t.Fatalf("HEAD response has a body: %q", response.Body.String())
				}
			}
		})
	}
}

// TestFallbackSelection verifies the dist/fallback switch in both compile
// states: without a console build (dist carries only .gitkeep) the tracked
// stub is served; with a build, dist/index.html wins.
func TestFallbackSelection(t *testing.T) {
	const stub = "<h1>ClickVibe Web Console</h1>"
	const built = "<!doctype html><html><head><title>ClickVibe Web Console</title></head><body><div id=\"root\"></div></body></html>"
	fallback := fstest.MapFS{"index.html": {Data: []byte(stub)}}
	for _, test := range []struct {
		name string
		dist fstest.MapFS
		want string
	}{
		{"fresh checkout", fstest.MapFS{".gitkeep": {Data: []byte("")}}, stub},
		{"built console", fstest.MapFS{
			".gitkeep":               {Data: []byte("")},
			"index.html":             {Data: []byte(built)},
			"assets/app-9jYW8iu_.js": {Data: []byte("export const app = true;")},
		}, built},
	} {
		t.Run(test.name, func(t *testing.T) {
			var ui http.Handler = handler{dist: selectDist(test.dist, fallback)}
			for _, target := range []string{"/", "/tasks"} {
				response := httptest.NewRecorder()
				ui.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
					t.Fatalf("%s: status %d, body %q", target, response.Code, response.Body.String())
				}
			}
		})
	}
}

func TestStaticAssets(t *testing.T) {
	const immutable = "public, max-age=31536000, immutable"
	const bundle = "export const probe = true;"
	const stylesheet = "body { color: black; }"
	const logo = `<svg xmlns="http://www.w3.org/2000/svg"/>`
	ui := handler{dist: fstest.MapFS{
		"index.html":                   {Data: []byte("<h1>Console</h1>")},
		"assets/app.12ab34cd.css":      {Data: []byte(stylesheet)},
		"assets/app-12ab34cd5678.css":  {Data: []byte(stylesheet)},
		"assets/probe-9jYW8iu_.js":     {Data: []byte(bundle)},
		"probe-abcd-gh_.js":            {Data: []byte(bundle)},
		"assets/app-ghijklmn.css":      {Data: []byte(stylesheet)},
		"assets/logo.svg":              {Data: []byte(logo)},
		"assets/logo-illustration.svg": {Data: []byte(logo)},
		"assets/logo.standard.svg":     {Data: []byte(logo)},
	}}
	for _, test := range []struct {
		target, method string
		status         int
		mime, cache    string
		body           string
	}{
		{"/assets/app.12ab34cd.css", "GET", 200, "text/css", immutable, stylesheet},
		{"/assets/app.12ab34cd.css", "HEAD", 200, "text/css", immutable, ""},
		{"/assets/app-12ab34cd5678.css", "GET", 200, "text/css", immutable, stylesheet},
		{"/assets/probe-9jYW8iu_.js", "GET", 200, "text/javascript", immutable, bundle},
		{"/assets/probe-9jYW8iu_.js", "HEAD", 200, "text/javascript", immutable, ""},
		{"/probe-abcd-gh_.js", "GET", 200, "text/javascript", immutable, bundle},
		{"/assets/app-ghijklmn.css", "GET", 200, "text/css", immutable, stylesheet},
		{"/assets/logo.svg", "GET", 200, "image/svg+xml", "", logo},
		{"/assets/logo.svg", "HEAD", 200, "image/svg+xml", "", ""},
		{"/assets/logo-illustration.svg", "GET", 200, "image/svg+xml", "", logo},
		{"/assets/logo.standard.svg", "HEAD", 200, "image/svg+xml", "", ""},
		{"/assets/missing.css", "GET", 404, "text/plain", "", "404 page not found\n"},
		{"/assets/missing", "GET", 404, "text/plain", "", "404 page not found\n"},
		{"/favicon.ico", "GET", 404, "text/plain", "", "404 page not found\n"},
	} {
		t.Run(test.method+" "+test.target, func(t *testing.T) {
			response := httptest.NewRecorder()
			ui.ServeHTTP(response, httptest.NewRequest(test.method, test.target, nil))
			if response.Code != test.status || !strings.HasPrefix(response.Header().Get("Content-Type"), test.mime) ||
				response.Header().Get("Cache-Control") != test.cache || response.Body.String() != test.body {
				t.Fatalf("status %d, headers %v, body %q", response.Code, response.Header(), response.Body.String())
			}
		})
	}
}

func TestStaticTraversalRejected(t *testing.T) {
	ui := New()
	for _, target := range []string{
		"/../", "/../index.html", "/assets/../index.html", "/%2e%2e/index.html",
		"/assets%2f.%2E%2findex.html", "/assets/%2e%2e%5cindex.html",
	} {
		t.Run(target, func(t *testing.T) {
			response := httptest.NewRecorder()
			ui.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
			if response.Code != http.StatusBadRequest || response.Header().Get("Location") != "" ||
				!strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") {
				t.Fatalf("status %d, headers %v, body %q", response.Code, response.Header(), response.Body.String())
			}
		})
	}
	if _, err := fs.ReadFile(ui.(handler).dist, "../webui.go"); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading outside dist returned %v", err)
	}
}

func TestStaticMethod(t *testing.T) {
	response := httptest.NewRecorder()
	New().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/tasks/issue-1", nil))
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("status %d, headers %v", response.Code, response.Header())
	}
}
