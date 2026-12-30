package node

// The Server can signal a momentarily unavailable external read: an HTTP
// 503 carrying X-ClickVibe-Transient: 1 on the three project-state reads
// (issue, base, comments). The client attaches the typed transient marker
// to exactly those failures — never to any other op, status or header
// combination — and send's sanitized failure keeps the marker reachable,
// so the Team keys on the type alone and never re-guesses from wording.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// --- #1110: a single attempt's client-side timeout on the idempotent
// project-state reads retries within the bounded window and, once
// exhausted, carries the typed transient marker into the Team's
// auto-wait. Parent cancellation and timed-out writes keep their own
// semantics; a dial-shaped timeout is a timeout, never an excuse to
// replay a write.

// hangingServer answers /api/v1/exec/<op> after a fixed delay with a
// 200 body. With hangOnlyFirst, only the first request is slow — later
// requests return at once — so a short attempt timeout makes exactly the
// first attempt fail. closeServer releases any still-active handler.
func hangingServer(t *testing.T, delay time.Duration, requests *atomic.Int64, hangOnlyFirst bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if !hangOnlyFirst || n == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(delay):
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
}

func closeServer(srv *httptest.Server) {
	srv.CloseClientConnections()
	srv.Close()
}

// The comments read retries a first client-side timeout and the caller
// gets the result — no failure ever surfaces.
func TestTimeoutReadRetriesThenSucceeds(t *testing.T) {
	var requests atomic.Int64
	srv := hangingServer(t, 200*time.Millisecond, &requests, true)
	defer closeServer(srv)
	restore := ShortenTimeoutsForTest(50*time.Millisecond, heartbeatGrace)
	defer restore()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	if _, err := c.Comments(t.Context()); err != nil {
		t.Fatalf("a first timeout followed by a success must not fail: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("one timed-out attempt plus one retry = 2 requests, got %d", requests.Load())
	}
}

// The comments read keeps timing out: the bounded window exhausts and the
// returned failure carries the typed transient marker, keeps the
// sanitized cause with both credentials redacted, and never claims a
// write was attempted.
func TestTimeoutReadExhaustionCarriesTypedTransient(t *testing.T) {
	var requests atomic.Int64
	srv := hangingServer(t, 500*time.Millisecond, &requests, false)
	defer closeServer(srv)
	restore := ShortenTimeoutsForTest(50*time.Millisecond, 300*time.Millisecond)
	defer restore()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	_, err := c.Comments(t.Context())
	if err == nil || !p.IsTransient(err) {
		t.Fatalf("an exhausted read timeout must carry the typed transient marker: %v", err)
	}
	if p.WriteWasAttempted(err) {
		t.Fatalf("a read timeout never claims a write: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "context deadline exceeded") {
		t.Fatalf("the sanitized cause must stay in the message: %s", msg)
	}
	if strings.Contains(msg, transientToken) || strings.Contains(msg, transientClaim) {
		t.Fatalf("the failure must not leak the token or the claim: %s", msg)
	}
	if len(msg) > 600 {
		t.Fatalf("the cause must stay bounded: %s", msg)
	}
	if requests.Load() < 2 {
		t.Fatalf("the window must retry before exhausting, got %d attempts", requests.Load())
	}
}

// The same exhaustion contract holds for the issue and base reads.
func TestTimeoutExhaustionCoversIssueAndBaseReads(t *testing.T) {
	for name, call := range map[string]func(*Client) error{
		"issue": func(c *Client) error { _, err := c.Issue(t.Context()); return err },
		"base":  func(c *Client) error { _, err := c.Base(t.Context()); return err },
	} {
		var requests atomic.Int64
		srv := hangingServer(t, 500*time.Millisecond, &requests, false)
		restore := ShortenTimeoutsForTest(50*time.Millisecond, 300*time.Millisecond)
		c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
		err := call(c)
		restore()
		srv.Close()
		if err == nil || !p.IsTransient(err) || p.WriteWasAttempted(err) {
			t.Fatalf("%s: an exhausted read timeout must be a transient, non-write marker: %v", name, err)
		}
		if requests.Load() < 2 {
			t.Fatalf("%s: the window must retry before exhausting, got %d attempts", name, requests.Load())
		}
	}
}

// A parent context cancelled before the call returns at once as the
// context error: no retry, no attempt, no transient marker.
func TestCanceledParentNeverRetriesNorMarks(t *testing.T) {
	var requests atomic.Int64
	srv := hangingServer(t, 10*time.Second, &requests, false)
	defer closeServer(srv)
	restore := ShortenTimeoutsForTest(50*time.Millisecond, heartbeatGrace)
	defer restore()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.Comments(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled parent must return the context error: %v", err)
	}
	if p.IsTransient(err) {
		t.Fatalf("a cancellation is never a transient read failure: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("a cancelled parent must not reach the server, got %d requests", requests.Load())
	}
}

// A parent deadline that expires while the read is slow returns the
// parent's own context error — the per-attempt timeout is never allowed
// to misread an expired parent as a retryable, transient attempt.
func TestParentDeadlineBeatsAttemptTimeout(t *testing.T) {
	var requests atomic.Int64
	srv := hangingServer(t, 10*time.Second, &requests, false)
	defer closeServer(srv)
	restore := ShortenTimeoutsForTest(50*time.Millisecond, heartbeatGrace)
	defer restore()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	_, err := c.Comments(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || p.IsTransient(err) {
		t.Fatalf("an expired parent must return its own deadline error without the transient marker: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("an expired parent must not start another attempt, got %d requests", requests.Load())
	}
}

// A timed-out write is never replayed and never carries the read
// transient marker.
func TestTimeoutWriteNeverReplayed(t *testing.T) {
	var requests atomic.Int64
	srv := hangingServer(t, 10*time.Second, &requests, false)
	defer closeServer(srv)
	restore := ShortenTimeoutsForTest(50*time.Millisecond, heartbeatGrace)
	defer restore()
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	err := c.Comment(t.Context(), p.Comment{ID: "c1", Text: "hello"})
	if err == nil || p.IsTransient(err) || p.WriteWasAttempted(err) {
		t.Fatalf("a timed-out write must keep the plain failure semantics: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("a timed-out write must never be replayed, got %d requests", requests.Load())
	}
}

// A dial-shaped timeout is still a timeout: the write keeps its
// no-replay rule while the read retries inside the bounded window and
// exhausts into the typed transient marker.
func TestDialTimeoutClassificationFollowsTheOperationClass(t *testing.T) {
	restore := ShortenTimeoutsForTest(50*time.Millisecond, 200*time.Millisecond)
	defer restore()
	c := NewClient("http://127.0.0.1:1/x", transientToken, transientClaim, t.TempDir())
	c.http = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
		}),
	}
	if err := c.Comment(t.Context(), p.Comment{ID: "c1", Text: "hello"}); err == nil || p.IsTransient(err) {
		t.Fatalf("a dial-shaped timeout must not turn the write into a retryable transient: %v", err)
	}
	if _, err := c.Comments(t.Context()); err == nil || !p.IsTransient(err) || p.WriteWasAttempted(err) {
		t.Fatalf("a dial-shaped timeout on the read must exhaust into the typed transient: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
