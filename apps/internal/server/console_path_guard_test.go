package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	webembed "github.com/ai-daming/clickvibe/apps/web/embed"
)

// realConsoleServer is a real HTTP listener over the production handler whose
// client never follows redirects, so every assertion sees the first response.
type realConsoleServer struct {
	client *http.Client
	url    string
}

func newRealConsoleServer(t *testing.T, h http.Handler) *realConsoleServer {
	t.Helper()
	httpd := httptest.NewServer(h)
	t.Cleanup(httpd.Close)
	return &realConsoleServer{
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		url:    httpd.URL,
	}
}

func (s *realConsoleServer) do(t *testing.T, method, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, s.url+path, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	res, err := s.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return res, body
}

func (s *realConsoleServer) Get(t *testing.T, path string) (*http.Response, []byte) {
	t.Helper()
	return s.do(t, http.MethodGet, path)
}

// The production two-layer entry (Server.Handler mux over the connector mux)
// serves every known console page from the exact embedded index.html with the
// console headers, including encoded slashes inside a single segment and
// query strings; known pages stay GET-only, and illegal console paths are
// rejected on the first real HTTP response with a plain 404 — no ServeMux
// path cleaning redirect, no Location, no index.html shell (#1134). With the
// login switch unset (the default) the console is open, so legal paths and
// healthz keep their existing behaviour.
func TestConsoleIllegalPathRejectedAtProductionEntry(t *testing.T) {
	h := consoleHandler(t, false)
	srv := newRealConsoleServer(t, h)

	wantIndex, err := webembed.Dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}

	legal := []string{
		"/",
		"/projects/demo",
		"/projects/demo/workbench",
		"/projects/a%2Fb",
		"/projects/%2F",
		"/projects/demo/chats/c1",
		"/projects/demo/chats/chat%20one",
		"/projects/demo/chats/chat%2Fid-encoded?project=demo&issue=42",
		"/projects/demo/issues/issue%2Fid-encoded?project=demo&issue=42",
		"/system/overview",
	}
	for _, p := range legal {
		res, body := srv.Get(t, p)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", p, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("GET %s: Content-Type %q, want text/html; charset=utf-8", p, ct)
		}
		if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s: Cache-Control %q, want no-store", p, cc)
		}
		if xcto := res.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Fatalf("GET %s: X-Content-Type-Options %q, want nosniff", p, xcto)
		}
		if !bytes.Equal(body, wantIndex) {
			t.Fatalf("GET %s: body (%d bytes) differs from embedded index.html (%d bytes)", p, len(body), len(wantIndex))
		}
	}

	// Known page routes remain GET-only at the production entry: HEAD and
	// POST answer 405 with Allow: GET, the console headers, and no app shell.
	for _, p := range []string{
		"/",
		"/projects/a%2Fb",
		"/projects/%2F",
		"/projects/demo/chats/chat%2Fid-encoded?project=demo&issue=42",
		"/system/overview",
	} {
		for _, method := range []string{http.MethodHead, http.MethodPost} {
			res, body := srv.do(t, method, p)
			if res.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: status %d body %.100q, want 405", method, p, res.StatusCode, body)
			}
			if allow := res.Header.Get("Allow"); allow != "GET" {
				t.Fatalf("%s %s: Allow %q, want GET", method, p, allow)
			}
			if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("%s %s: Cache-Control %q, want no-store", method, p, cc)
			}
			if xcto := res.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
				t.Fatalf("%s %s: X-Content-Type-Options %q, want nosniff", method, p, xcto)
			}
			if bytes.Equal(body, wantIndex) || bytes.Contains(body, []byte(`id="root"`)) {
				t.Fatalf("%s %s must not fall back to index.html", method, p)
			}
		}
	}

	if res, _ := srv.Get(t, "/healthz"); res.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: status %d, want 200", res.StatusCode)
	}

	for _, p := range []string{
		"/app",
		"/app/",
		"/app/assets/app.js",
		"/unknown",
		"/projects/demo/unknown",
		"/system/unknown",
		"/assets/does-not-exist.js",
		"/../index.html",
		"/./index.html",
		"/projects/../index.html",
		"/app/../",
		"/..",
		"//evil.example/x",
		"/assets//index.html",
		"/%2e%2e/index.html",
		"/projects/a%2F%2e%2e", // decoded "a/..": dot part bounded by an encoded slash
		"/%2Findex.html",       // an encoded slash must not impersonate the root shell
		"/%00hidden",
		// /%2F stays a plain first-response 404: neither a page route nor a
		// file, and neither mux layer redirects it. Legal encoded-slash ids
		// (a%2Fb, chat%2Fid-encoded, /projects/%2F) are asserted 200 above.
		"/%2F",
	} {
		res, body := srv.Get(t, p)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: first response status %d body %.100s, want 404", p, res.StatusCode, body)
		}
		if loc := res.Header.Get("Location"); loc != "" {
			t.Fatalf("GET %s: unexpected Location %q", p, loc)
		}
		if bytes.Equal(body, wantIndex) || bytes.Contains(body, []byte(`id="root"`)) {
			t.Fatalf("GET %s must not fall back to index.html", p)
		}
		if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s: Cache-Control %q", p, cc)
		}
		if xcto := res.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Fatalf("GET %s: X-Content-Type-Options %q", p, xcto)
		}
	}

	// The service namespaces are matched on the exact first path segment,
	// never a raw prefix: look-alike console paths such as /apiary and
	// /feishux belong to the console, stay guarded, and must not receive the
	// API or webhook response (#1134).
	for _, p := range []string{"/apiary/projects", "/feishux/webhook", "/apiary"} {
		res, body := srv.Get(t, p)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: status %d body %.100s, want console 404", p, res.StatusCode, body)
		}
		if loc := res.Header.Get("Location"); loc != "" {
			t.Fatalf("GET %s: unexpected Location %q", p, loc)
		}
		if bytes.Contains(body, []byte(`id="root"`)) {
			t.Fatalf("GET %s must not fall back to index.html", p)
		}
	}

	// Before/after contrast over the same real entry: the true /api and
	// /feishu namespaces keep their own JSON dispatch, untouched by the
	// console guard.
	res, body := srv.Get(t, "/api/projects")
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /api/projects: content type %q body %.100s, want the API JSON response", ct, body)
	}
	req, err := http.NewRequest(http.MethodPost, srv.url+"/feishu/webhook", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST /feishu/webhook: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	res2, err := srv.client.Do(req)
	if err != nil {
		t.Fatalf("POST /feishu/webhook: %v", err)
	}
	defer res2.Body.Close()
	body2, err := io.ReadAll(res2.Body)
	if err != nil {
		t.Fatalf("POST /feishu/webhook: read body: %v", err)
	}
	if ct := res2.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("POST /feishu/webhook: content type %q body %.100s, want the webhook JSON response", ct, body2)
	}
}
