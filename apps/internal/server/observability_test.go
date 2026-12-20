package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRequestDiagnostics(t *testing.T) {
	s, _, _, _ := setup(t, false)
	job, err := s.Claim(t.Context())
	if err != nil || job.Claim == "" {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(obs.New(&buf, "server", "execSecret", "adminSecret"))
	h := s.Handler("execSecret", "admin", "adminSecret", http.NotFoundHandler())
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"POST", "/api/v1/exec/tick", 200},
		{"POST", "/api/v1/exec/event", 422},
		{"GET", "/api/logs/collaboration?project=demo&issue=opaque&text=private-query", 200},
		{"GET", "/api/conversations/private-id", 404},
	} {
		buf.Reset()
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("private-body"))
		if tc.method == "POST" {
			r.Header.Set("Authorization", "Bearer execSecret")
			r.Header.Set("X-ClickVibe-Claim", job.Claim)
		} else {
			r.SetBasicAuth("admin", "adminSecret")
		}
		r.Header.Set("Cookie", "sid=private-cookie")
		r.Header.Set("X-Request-ID", "private-request")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		for _, v := range []string{"execSecret", "adminSecret", "private-", job.Claim} {
			if strings.Contains(buf.String()+w.Body.String(), v) {
				t.Fatalf("secret leaked %q: %s", v, buf.String())
			}
		}
		var row map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			row = nil
			if json.Unmarshal([]byte(line), &row) != nil {
				t.Fatalf("bad JSON: %s", line)
			}
		}
		if w.Code != tc.status || row["status"] != float64(tc.status) || row["req_id"] == nil || row["req_id"] != w.Header().Get("X-Request-ID") || row["duration_ms"] == nil || row["component"] != "server" || row["route"] == nil || (tc.status >= 400 && row["err"] == nil) {
			t.Fatalf("%s: %d %s", tc.path, w.Code, buf.String())
		}
		if tc.method == "POST" && (row["session"] != p.RunSession(job.Claim) || row["issue"] != job.Issue.ID || row["project"] != job.Project.Name) {
			t.Fatalf("missing execution identity %s", buf.String())
		}
	}
}

func TestExternalErrorCredentialsDoNotReachHTTPOrLogs(t *testing.T) {
	s, host, _, _ := setup(t, false)
	job, err := s.Claim(t.Context())
	if err != nil || job.Claim == "" {
		t.Fatal(err)
	}
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(obs.New(&logs, "server", "execSecret", "adminSecret", "feishuSecret", "intakeSecret"))
	h := s.Handler("execSecret", "admin", "adminSecret", ui, "feishuSecret", "intakeSecret")
	host.commentErr = errors.New("read comments failed: execSecret adminSecret feishuSecret intakeSecret " + job.Claim + " https://a:pw@host/details?x=hidden Basic YWJjZA== Cookie: sid=cookieOne; auth=cookieTwo")
	for _, path := range []string{"/api/v1/exec/comments", "/api/issues/discussion?project=demo&issue=opaque"} {
		req := httptest.NewRequest("GET", path, nil)
		if strings.HasPrefix(path, execPath) {
			req.Method = "POST"
			req.Header.Set("Authorization", "Bearer execSecret")
			req.Header.Set("X-ClickVibe-Claim", job.Claim)
		} else {
			req.SetBasicAuth("admin", "adminSecret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code < 400 || !strings.Contains(w.Body.String(), "read comments failed") {
			t.Fatalf("missing cause %d %s", w.Code, w.Body)
		}
		for _, secret := range []string{"execSecret", "adminSecret", "feishuSecret", "intakeSecret", job.Claim, "a:pw", "hidden", "YWJjZA", "cookieOne", "cookieTwo"} {
			if strings.Contains(logs.String()+w.Body.String(), secret) {
				t.Fatalf("%s leaked %s in %s or %s", path, secret, logs.String(), w.Body)
			}
		}
	}
}
