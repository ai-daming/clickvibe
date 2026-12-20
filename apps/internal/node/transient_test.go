package node

// The Server can signal a momentarily unavailable external read: an HTTP
// 503 carrying X-ClickVibe-Transient: 1 on the three project-state reads
// (issue, base, comments). The client attaches the typed transient marker
// to exactly those failures — never to any other op, status or header
// combination — and send's sanitized failure keeps the marker reachable,
// so the Team keys on the type alone and never re-guesses from wording.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var (
	transientToken = "tok-secret-value-1"
	// The Server mints 48-hex claims; the client redacts claim-shaped keys
	// only, so the fixture uses the real shape.
	transientClaim = strings.Repeat("ab", 24)
)

// transientServer serves /api/v1/exec/<op> with the given status, headers
// and body, and records that the request carried the client's credentials.
func transientServer(t *testing.T, status int, headers map[string]string, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+transientToken || r.Header.Get("X-ClickVibe-Claim") != transientClaim {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestTransientReadsCarryTheTypedMarker(t *testing.T) {
	body := "upstream read failed for claim " + transientClaim + " (token " + transientToken + ")"
	srv := transientServer(t, http.StatusServiceUnavailable,
		map[string]string{"X-ClickVibe-Transient": "1"}, body)
	defer srv.Close()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	for name, call := range map[string]func() error{
		"issue":    func() error { _, err := c.Issue(t.Context()); return err },
		"base":     func() error { _, err := c.Base(t.Context()); return err },
		"comments": func() error { _, err := c.Comments(t.Context()); return err },
	} {
		err := call()
		if err == nil || !p.IsTransient(err) {
			t.Fatalf("%s: a 503 with the transient signal must carry the typed marker: %v", name, err)
		}
		msg := err.Error()
		if strings.Contains(msg, transientToken) || strings.Contains(msg, transientClaim) {
			t.Fatalf("%s: the failure must not leak the token or the claim: %s", name, msg)
		}
		if !strings.Contains(msg, "upstream read failed") || strings.Count(msg, "[redacted]") < 2 {
			t.Fatalf("%s: the sanitized cause must stay in the message with both credentials redacted: %s", name, msg)
		}
		if len(msg) > 600 {
			t.Fatalf("%s: the cause stays bounded: %s", name, msg)
		}
		if p.WriteWasAttempted(err) {
			t.Fatalf("%s: a read never claims a write", name)
		}
	}
}

// The restart marker keeps its priority: a 503 carrying both headers is a
// restart, never a transient read failure.
func TestRestartMarkerBeatsTheTransientSignal(t *testing.T) {
	srv := transientServer(t, http.StatusServiceUnavailable,
		map[string]string{"X-ClickVibe-Restart": "1", "X-ClickVibe-Transient": "1"}, "restarting")
	defer srv.Close()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	err := c.send(t.Context(), "comments", nil, new([][]p.Comment), false)
	if err == nil || p.IsTransient(err) {
		t.Fatalf("both headers mean a restart marker, never a typed transient: %v", err)
	}
	if !strings.Contains(err.Error(), "restart marker") {
		t.Fatalf("the restart marker must keep its own failure text: %v", err)
	}
}

// Only the three project-state reads, only on this exact signal. A 503
// with the header on any other op, or any other status on these reads,
// keeps the plain failure semantics.
func TestTransientSignalStaysScoped(t *testing.T) {
	body := "upstream busy"
	newCases := func(status int, header string) func() *httptest.Server {
		return func() *httptest.Server {
			headers := map[string]string{}
			if header != "" {
				headers["X-ClickVibe-Transient"] = header
			}
			return transientServer(t, status, headers, body)
		}
	}
	for name, build := range map[string]func() *httptest.Server{
		"503+header on the comment write": newCases(http.StatusServiceUnavailable, "1"),
		"plain 503 on the issue read":     newCases(http.StatusServiceUnavailable, ""),
		"500 with the header on base":     newCases(http.StatusInternalServerError, "1"),
	} {
		srv := build()
		c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
		var err error
		switch name {
		case "503+header on the comment write":
			err = c.Comment(t.Context(), p.Comment{ID: "c1", Text: "hello"})
		case "plain 503 on the issue read":
			_, err = c.Issue(t.Context())
		case "500 with the header on base":
			_, err = c.Base(t.Context())
		}
		srv.Close()
		if err == nil || p.IsTransient(err) {
			t.Fatalf("%s must keep the plain failure semantics: %v", name, err)
		}
		if strings.Contains(err.Error(), transientToken) || strings.Contains(err.Error(), transientClaim) {
			t.Fatalf("%s: the sanitized failure must not leak credentials: %v", name, err)
		}
	}
}
