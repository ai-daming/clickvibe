package server

// The execution boundary marks typed transient failures of its read-only
// operations so the Runner can wait and retry them automatically: HTTP 503
// with X-ClickVibe-Transient on issue, base and comments. The stale-claim
// conflict keeps its 409, and no write operation is ever marked retryable.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestExecTransientReadsAreMarked(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	s.hosts[pr.Name] = &transientLookup{fixture: f, failNext: 0}
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	call := func(path, claim string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer private")
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	transient := func(host p.Host) {
		s.hosts[pr.Name] = host
	}
	// A stale claim keeps its 409 ahead of anything else.
	if w := call("/api/v1/exec/base", "bad"); w.Code != http.StatusConflict {
		t.Fatalf("a stale claim conflicts: %d", w.Code)
	}
	// The three read-only operations mark typed transient failures.
	transient(&flakyBase{fixture: f, failNext: 1})
	if w := call("/api/v1/exec/base", j.Claim); w.Code != http.StatusServiceUnavailable ||
		w.Header().Get("X-ClickVibe-Transient") != "1" {
		t.Fatalf("a transient target read is marked retryable: %d %q", w.Code, w.Header().Get("X-ClickVibe-Transient"))
	}
	transient(&waitGet{fixture: f, failNext: 1})
	if w := call("/api/v1/exec/issue", j.Claim); w.Code != http.StatusServiceUnavailable ||
		w.Header().Get("X-ClickVibe-Transient") != "1" {
		t.Fatalf("a transient issue read is marked retryable: %d %q", w.Code, w.Header().Get("X-ClickVibe-Transient"))
	}
	transient(&flakyComments{fixture: f, failNext: 1})
	if w := call("/api/v1/exec/comments", j.Claim); w.Code != http.StatusServiceUnavailable ||
		w.Header().Get("X-ClickVibe-Transient") != "1" {
		t.Fatalf("a transient comment read is marked retryable: %d %q", w.Code, w.Header().Get("X-ClickVibe-Transient"))
	}
	// Write operations are never marked retryable, whatever their cause.
	transient(&flakyComments{fixture: f, failNext: 0})
	r := httptest.NewRequest("POST", "/api/v1/exec/comment", strings.NewReader(`{"request_id":"x","text":"hi"}`))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", "bad")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusConflict {
		t.Fatalf("a stale write stays a conflict: %d", w.Code)
	}
	// A permanent read failure stays unprocessable without the marker.
	transient(&waitGet{fixture: f, failNext: 0})
	if w := call("/api/v1/exec/issue", j.Claim); w.Code == http.StatusServiceUnavailable ||
		w.Header().Get("X-ClickVibe-Transient") == "1" {
		t.Fatalf("a permanent read failure is not marked retryable: %d", w.Code)
	}
}
