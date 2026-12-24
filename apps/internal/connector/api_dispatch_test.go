package connector

import (
	"net/http"
	"strings"
	"testing"
)

// Registered API routes keep ServeMux's native wrong-method dispatch now
// that the embedded console is served from root "/": a wrong method answers
// 405 with the route's Allow set instead of falling through to the console.
func TestAPIWrongMethodDispatch(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, tc := range []struct{ method, path, allow string }{
		{"POST", "/api/projects", "GET, HEAD"},
		{"POST", "/api/items", "GET, HEAD"},
		{"POST", "/api/items/history", "GET, HEAD"},
		{"POST", "/api/conversations", "GET, HEAD"},
		{"POST", "/api/conversations/c1", "GET, HEAD"},
		{"POST", "/api/conversations/c1/materials/m1", "GET, HEAD"},
		{"POST", "/api/issues/discussion", "GET, HEAD"},
		{"POST", "/api/logs", "GET, HEAD"},
		{"POST", "/api/logs/event", "GET, HEAD"},
		{"POST", "/api/logs/export", "GET, HEAD"},
		{"POST", "/api/logs/export/manifest", "GET, HEAD"},
		{"POST", "/api/logs/export/bundle", "GET, HEAD"},
		{"POST", "/api/logs/index/status", "GET, HEAD"},
		{"POST", "/api/posts", "GET, HEAD"},
		{"GET", "/api/posts/pin", "POST"},
		{"HEAD", "/api/posts/pin", "POST"},
		{"POST", "/api/board-reads", "GET, HEAD"},
		{"POST", "/api/board-reads/export", "GET, HEAD"},
		{"GET", "/api/issues/body", "POST"},
		{"HEAD", "/api/issues/body", "POST"},
		{"PUT", "/api/issues/body", "POST"},
		{"GET", "/api/actions", "POST"},
		{"GET", "/api/logs/index/rebuild", "POST"},
		{"PUT", "/api/logs/index/rebuild", "POST"},
		{"GET", "/api/logs/artifact/pin", "POST"},
		{"HEAD", "/api/logs/artifact/pin", "POST"},
		// A path shared by GET /{id} and a POST action combines both methods
		// in the Allow set for a third method.
		{"PUT", "/api/conversations/talk", "GET, HEAD, POST"},
		{"DELETE", "/api/conversations/confirm", "GET, HEAD, POST"},
	} {
		res, body := c.do(tc.method, tc.path, "application/json", "{}", "alice")
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status %d, want 405 (body %s)", tc.method, tc.path, res.StatusCode, body)
		}
		if got := res.Header.Get("Allow"); got != tc.allow {
			t.Fatalf("%s %s: Allow %q, want %q", tc.method, tc.path, got, tc.allow)
		}
		if ct := res.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
			t.Fatalf("%s %s: content type %q, want ServeMux 405", tc.method, tc.path, ct)
		}
	}
}

// GET and HEAD keep matching the GET /api/conversations/{id} route even when
// a POST action shares the same path; a GET route keeps matching HEAD.
func TestAPIGetHeadMethodMatching(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, path := range []string{"/api/conversations/talk", "/api/conversations/confirm", "/api/conversations/start"} {
		for _, method := range []string{"GET", "HEAD"} {
			res, body := c.do(method, path, "", "", "alice")
			if res.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s: status %d, want 403 from GET /api/conversations/{id} (body %s)", method, path, res.StatusCode, body)
			}
			if ct := res.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Fatalf("%s %s: content type %q, want API JSON", method, path, ct)
			}
		}
	}
	for _, method := range []string{"GET", "HEAD"} {
		res, body := c.do(method, "/api/projects", "", "", "alice")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s /api/projects: status %d, want 200 (body %s)", method, res.StatusCode, body)
		}
		if ct := res.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("%s /api/projects: content type %q, want API JSON", method, ct)
		}
	}
}

// Unknown /api and /feishu paths keep ServeMux's plain 404, including the
// bare prefixes that must not redirect to a trailing-slash path or be served
// the console shell.
func TestAPIUnknownPathsStill404(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/not-a-route"},
		{"POST", "/api/not-a-route"},
		{"POST", "/api/v1/exec/tasks"},
		{"GET", "/api"},
		{"POST", "/api"},
		{"GET", "/api/"},
		{"POST", "/api/"},
		{"GET", "/feishu"},
		{"POST", "/feishu"},
		{"GET", "/feishu/not-a-route"},
		{"POST", "/feishu/not-a-route"},
	} {
		res, body := c.do(tc.method, tc.path, "application/json", "{}", "alice")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s: status %d, want 404 (body %s)", tc.method, tc.path, res.StatusCode, body)
		}
		if loc := res.Header.Get("Location"); loc != "" {
			t.Fatalf("%s %s: unexpected redirect to %q", tc.method, tc.path, loc)
		}
		if strings.Contains(string(body), `id="root"`) {
			t.Fatalf("%s %s: served console shell instead of 404", tc.method, tc.path)
		}
	}
}

// The Feishu webhook keeps its exact method contract: GET/HEAD hit the
// explicit GET route returning 405 Allow: POST, while every other method
// falls to ServeMux's 405 listing all registered methods.
func TestFeishuWebhookMethodDispatch(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)

	for _, method := range []string{"GET", "HEAD"} {
		res, body := c.do(method, "/feishu/webhook", "", "", "")
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /feishu/webhook: status %d, want 405 (body %s)", method, res.StatusCode, body)
		}
		if got := res.Header.Get("Allow"); got != "POST" {
			t.Fatalf("%s /feishu/webhook: Allow %q, want POST", method, got)
		}
		if ct := res.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("%s /feishu/webhook: content type %q, want webhook JSON error", method, ct)
		}
		if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("%s /feishu/webhook: Cache-Control %q, want no-store", method, cc)
		}
		if method == "GET" && !strings.Contains(string(body), `"error"`) {
			t.Fatalf("GET /feishu/webhook: body %s, want JSON error", body)
		}
	}
	for _, method := range []string{"PUT", "PATCH", "DELETE", "OPTIONS"} {
		res, body := c.do(method, "/feishu/webhook", "application/json", "{}", "")
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /feishu/webhook: status %d, want 405 (body %s)", method, res.StatusCode, body)
		}
		if got := res.Header.Get("Allow"); got != "GET, HEAD, POST" {
			t.Fatalf("%s /feishu/webhook: Allow %q, want GET, HEAD, POST", method, got)
		}
		if ct := res.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
			t.Fatalf("%s /feishu/webhook: content type %q, want ServeMux 405", method, ct)
		}
	}
}
