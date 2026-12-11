package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
)

func TestControlServerWebUI(t *testing.T) {
	handler := newControlHandler(config.Config{ControlToken: "fixture-token"}, service.Repos{}, &service.Runtime{}, nil, nil, func() {})
	const consoleTitle = "<title>ClickVibe Web Console</title>"
	for _, test := range []struct {
		target string
		status int
		mime   string
		body   string
	}{
		{"/", 200, "text/html", consoleTitle},
		{"/tasks/issue-1", 200, "text/html", consoleTitle},
		{"/../index.html", 400, "text/plain", "invalid path"},
		{"/%2e%2e%2findex.html", 400, "text/plain", "invalid path"},
		{"/api/v1/node/info", 401, "application/json", "unauthorized"},
	} {
		t.Run(test.target, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.target, nil))
			if response.Code != test.status || !strings.HasPrefix(response.Header().Get("Content-Type"), test.mime) ||
				!strings.Contains(response.Body.String(), test.body) || response.Header().Get("Location") != "" {
				t.Fatalf("status %d, headers %v, body %q", response.Code, response.Header(), response.Body.String())
			}
		})
	}
}

func TestControlHandlerAPIBoundary(t *testing.T) {
	for _, target := range []string{"/api", "/api/", "/api/v1/missing%2Ftask?view=full"} {
		t.Run(target, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, target, nil)
			originalURL := *request.URL
			const body = `{"error":"not found"}`
			handler := controlHandler(http.HandlerFunc(func(w http.ResponseWriter, got *http.Request) {
				if got != request || *got.URL != originalURL || got.RequestURI != target || got.Method != http.MethodPost {
					t.Fatalf("API received changed request: %s %s (%s)", got.Method, got.URL, got.RequestURI)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(body))
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound || response.Header().Get("Content-Type") != "application/json" ||
				response.Header().Get("Cache-Control") != "" || response.Body.String() != body {
				t.Fatalf("status %d, headers %v, body %q", response.Code, response.Header(), response.Body.String())
			}
		})
	}

	handler := controlHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("non-API path delegated to API")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/apiary", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "<title>ClickVibe Web Console</title>") {
		t.Fatalf("status %d, body %q", response.Code, response.Body.String())
	}
}
