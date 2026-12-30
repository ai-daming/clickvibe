package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

func (s *realConsoleServer) Get(t *testing.T, path string) (*http.Response, []byte) {
	t.Helper()
	res, err := s.client.Get(s.url + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("GET %s: read body: %v", path, err)
	}
	return res, body
}

// The production two-layer entry (Server.Handler mux over the connector mux)
// must reject illegal console paths on the first real HTTP response with a
// plain 404 — no ServeMux path cleaning redirect, no Location, no index.html
// shell (#1134). With the login switch unset (the default) the console is
// open, so legal paths and healthz keep their existing behaviour.
func TestConsoleIllegalPathRejectedAtProductionEntry(t *testing.T) {
	h := consoleHandler(t, false)
	srv := newRealConsoleServer(t, h)

	legal := []string{
		"/",
		"/projects/demo",
		"/projects/demo/chats/c1",
		"/system/overview",
		"/projects/demo/chats/chat%20one",
	}
	for _, p := range legal {
		res, body := srv.Get(t, p)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", p, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("GET %s: content type %q", p, ct)
		}
		if !strings.Contains(string(body), `id="root"`) {
			t.Fatalf("GET %s: body must be the app shell", p)
		}
	}

	if res, _ := srv.Get(t, "/healthz"); res.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: status %d, want 200", res.StatusCode)
	}

	for _, p := range []string{
		"/../index.html",
		"/./index.html",
		"/projects/../index.html",
		"/app/../",
		"/..",
		"//evil.example/x",
		"/assets//index.html",
		"/%2e%2e/index.html",
		"/projects/a%2F%2e%2e", // decoded "a/..": dot part bounded by an encoded slash
		"/%2Findex.html",        // an encoded slash must not impersonate the root shell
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
		if strings.Contains(string(body), `id="root"`) {
			t.Fatalf("GET %s must not fall back to index.html", p)
		}
		if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s: Cache-Control %q", p, cc)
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
		if strings.Contains(string(body), `id="root"`) {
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
