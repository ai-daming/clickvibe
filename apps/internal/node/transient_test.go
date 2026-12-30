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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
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
		if !strings.Contains(msg, "upstream read failed") || strings.Count(msg, "[redacted]")+strings.Count(msg, "[claim]") < 2 {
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

// --- #1110: a single attempt's own client-side deadline — the child
// context doOnce builds — on the idempotent project-state reads retries
// within the bounded window and, once exhausted, carries the typed
// transient marker into the Team's auto-wait. Parent cancellation and
// deadline keep their own semantics; a foreign transport deadline under
// a live child context is never misread as the attempt deadline; a
// timed-out write, tick or other operation is never replayed.

// readSeam sets the per-Client private test seams: a 50 ms per-attempt
// bound and the given send-loop window; heartbeatGrace keeps the
// production constant. Production code never writes these fields.
func readSeam(c *Client, window time.Duration) *Client {
	c.attemptTimeout = 50 * time.Millisecond
	c.retryWindow = window
	return c
}

// closeServer releases any still-active handlers immediately.
func closeServer(srv *httptest.Server) {
	srv.CloseClientConnections()
	srv.Close()
}

// slowOnceServer serves /api/v1/exec/<op>; request number slowN (1-based,
// any request when slowN <= 0) stalls until the request's context ends —
// the attempt deadline or the caller — or until the test's own 2s bound
// releases it, so a handler never outlives the test even when the client
// abandons the socket without a close.
func slowOnceServer(t *testing.T, slowN int64, body string, requests *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if slowN <= 0 || n == slowN {
			// The client abandons its attempt on the per-attempt deadline
			// without the server seeing a close while the POST body stays
			// unread: consuming the body first is what lets the server
			// observe the cancellation immediately instead of stalling for
			// the full fallback bound.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
}

// Each read retries its first attempt deadline and the caller gets the
// op's own valid result — no failure ever surfaces.
func TestTimeoutReadRetriesThenSucceeds(t *testing.T) {
	for name, run := range map[string]struct {
		body string
		call func(*Client) (bool, error)
	}{
		"comments": {"[]", func(c *Client) (bool, error) {
			cs, err := c.Comments(t.Context())
			return err == nil && cs != nil && len(cs) == 0, err
		}},
		"issue": {`{"id":"i1","title":"the issue"}`, func(c *Client) (bool, error) {
			iss, err := c.Issue(t.Context())
			return err == nil && iss.ID == "i1" && iss.Title == "the issue", err
		}},
		"base": {`"base-tip"`, func(c *Client) (bool, error) {
			tip, err := c.Base(t.Context())
			return err == nil && tip == "base-tip", err
		}},
	} {
		var requests atomic.Int64
		srv := slowOnceServer(t, 1, run.body, &requests)
		c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), heartbeatGrace)
		valid, err := run.call(c)
		closeServer(srv)
		if err != nil || !valid {
			t.Fatalf("%s: a first attempt deadline followed by a success must return the op's valid result: %v", name, err)
		}
		if requests.Load() != 2 {
			t.Fatalf("%s: one timed-out attempt plus one retry = 2 requests, got %d", name, requests.Load())
		}
	}
}

// A 200 whose body read hits this attempt's own deadline is the second
// source of an attempt deadline: it retries and the caller gets the
// valid result.
func TestBodyReadAttemptDeadlineRetriesThenSucceeds(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		// Drain the request body so the server observes the client's
		// attempt deadline immediately (see slowOnceServer).
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		if n == 1 {
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), heartbeatGrace)
	cs, err := c.Comments(t.Context())
	closeServer(srv)
	if err != nil || len(cs) != 0 {
		t.Fatalf("a body-read attempt deadline followed by a success must not fail: %v (%v)", err, cs)
	}
	if requests.Load() != 2 {
		t.Fatalf("one timed-out body read plus one retry = 2 requests, got %d", requests.Load())
	}
}

// A read that keeps hitting its own attempt deadline exhausts the bounded
// window into the typed transient marker: non-write, sanitized, bounded.
func TestTimeoutReadExhaustionCarriesTypedTransient(t *testing.T) {
	for name, call := range map[string]func(*Client) error{
		"comments": func(c *Client) error { _, err := c.Comments(t.Context()); return err },
		"issue":    func(c *Client) error { _, err := c.Issue(t.Context()); return err },
		"base":     func(c *Client) error { _, err := c.Base(t.Context()); return err },
	} {
		var requests atomic.Int64
		srv := slowOnceServer(t, 0, `[]`, &requests)
		c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), 300*time.Millisecond)
		err := call(c)
		closeServer(srv)
		if err == nil || !p.IsTransient(err) {
			t.Fatalf("%s: an exhausted attempt deadline must carry the typed transient marker: %v", name, err)
		}
		if p.WriteWasAttempted(err) {
			t.Fatalf("%s: a read timeout never claims a write: %v", name, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "context deadline exceeded") {
			t.Fatalf("%s: the sanitized cause must stay in the message: %s", name, msg)
		}
		if strings.Contains(msg, transientToken) || strings.Contains(msg, transientClaim) {
			t.Fatalf("%s: the failure must not leak the token or the claim: %s", name, msg)
		}
		if len(msg) > 420 || strings.ContainsAny(msg, "\n\r") {
			t.Fatalf("%s: the cause must stay one bounded line: %q", name, msg)
		}
		if requests.Load() < 2 {
			t.Fatalf("%s: the window must retry before exhausting, got %d attempts", name, requests.Load())
		}
	}
}

// The exhausted read's failing cause itself carries the credentials: the
// single bounded line redacts both and keeps the real cause at the tail,
// and the marker is reachable without any wording re-guessing.
func TestTimeoutReadCauseRedactsCredentialsKeepingTheTail(t *testing.T) {
	c := readSeam(NewClient("http://127.0.0.1:1/x", transientToken, transientClaim, t.TempDir()), heartbeatGrace)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done() // this attempt's own deadline ends it
		return nil, errors.New("upstream read with token " + transientToken +
			" claim " + transientClaim + ": " + context.DeadlineExceeded.Error())
	})}
	err := c.send(t.Context(), "comments", nil, new([][]p.Comment), false)
	if err == nil || !p.IsTransient(err) {
		t.Fatalf("an exhausted read attempt deadline must carry the typed marker: %v", err)
	}
	if p.WriteWasAttempted(err) {
		t.Fatalf("a read timeout never claims a write: %v", err)
	}
	msg := err.Error()
	if strings.Contains(msg, transientToken) || strings.Contains(msg, transientClaim) {
		t.Fatalf("the failure must not leak the token or the claim: %s", msg)
	}
	if strings.Count(msg, "[redacted]")+strings.Count(msg, "[claim]") < 2 {
		t.Fatalf("both credentials must be redacted in place: %s", msg)
	}
	if strings.ContainsAny(msg, "\n\r") || len(msg) > 420 {
		t.Fatalf("the failure must stay one bounded line: %q", msg)
	}
	if !strings.HasSuffix(msg, "context deadline exceeded") {
		t.Fatalf("the bounded line must keep the real cause at the tail: %q", msg)
	}
}

// A parent context cancelled before the call returns at once as the
// context error: no retry, no attempt, no transient marker.
func TestCanceledParentNeverRetriesNorMarks(t *testing.T) {
	var requests atomic.Int64
	srv := slowOnceServer(t, 0, `[]`, &requests)
	defer closeServer(srv)
	c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), heartbeatGrace)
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

// A parent cancelled while the read is in flight surfaces its own
// cancellation: no retry, no marker — the child deadline never fired.
func TestInFlightParentCancellationReturnsTheContextError(t *testing.T) {
	var requests atomic.Int64
	srv := slowOnceServer(t, 0, `[]`, &requests)
	defer closeServer(srv)
	c := NewClient(srv.URL, transientToken, transientClaim, t.TempDir())
	c.attemptTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	go func() { time.Sleep(80 * time.Millisecond); cancel() }()
	_, err := c.Comments(ctx)
	closeServer(srv)
	if !errors.Is(err, context.Canceled) || p.IsTransient(err) {
		t.Fatalf("an in-flight cancellation must return the context error without the marker: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("a cancelled parent must not start another attempt, got %d requests", requests.Load())
	}
}

// A parent deadline that expires while the read is slow returns the
// parent's own context error — the per-attempt timeout is never allowed
// to misread an expired parent as a retryable, transient attempt.
func TestParentDeadlineBeatsAttemptTimeout(t *testing.T) {
	var requests atomic.Int64
	srv := slowOnceServer(t, 0, `[]`, &requests)
	defer closeServer(srv)
	c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), heartbeatGrace)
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
	srv := slowOnceServer(t, 0, `[]`, &requests)
	defer closeServer(srv)
	c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), heartbeatGrace)
	err := c.Comment(t.Context(), p.Comment{ID: "c1", Text: "hello"})
	if err == nil || p.IsTransient(err) || p.WriteWasAttempted(err) {
		t.Fatalf("a timed-out write must keep the plain failure semantics: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("a timed-out write must never be replayed, got %d requests", requests.Load())
	}
}

// The attempt deadline adds no replay anywhere else: a timed-out tick
// fails plain after its single attempt, even though the tick op is
// otherwise transport-retryable.
func TestTickAttemptTimeoutNeverReplays(t *testing.T) {
	var requests atomic.Int64
	srv := slowOnceServer(t, 0, `null`, &requests)
	defer closeServer(srv)
	c := readSeam(NewClient(srv.URL, transientToken, transientClaim, t.TempDir()), heartbeatGrace)
	err := c.send(t.Context(), "tick", nil, nil, true)
	if err == nil || p.IsTransient(err) || p.WriteWasAttempted(err) {
		t.Fatalf("a timed-out tick must keep the plain failure semantics: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("a timed-out tick must never be replayed, got %d requests", requests.Load())
	}
}

// A foreign os.ErrDeadlineExceeded under a still-live child context is
// never the attempt deadline: a dial-shaped one keeps the existing dial
// handling (retried, plain failure on exhaustion, no marker), and a
// non-dial one is not transport-retryable at all.
func TestForeignDeadlineIsNeverTheAttemptTimeout(t *testing.T) {
	dialShaped := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	c := readSeam(NewClient("http://127.0.0.1:1/x", transientToken, transientClaim, t.TempDir()), 200*time.Millisecond)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, dialShaped
	})}
	var attempts atomic.Int64
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return nil, dialShaped
	})}
	c.attemptTimeout = time.Hour // the child context never fires: the deadline is foreign
	err := c.send(t.Context(), "comments", nil, new([][]p.Comment), true)
	if err == nil || p.IsTransient(err) || strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("a foreign dial deadline must keep the plain transport semantics, no marker: %v", err)
	}
	// It is not the transport classes of the existing dial handling either:
	// one attempt, plain failure, no wait.
	if attempts.Load() != 1 {
		t.Fatalf("a foreign deadline must not join the retry classes, got %d attempts", attempts.Load())
	}

	c2 := readSeam(NewClient("http://127.0.0.1:1/x", transientToken, transientClaim, t.TempDir()), heartbeatGrace)
	c2.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, os.ErrDeadlineExceeded
	})}
	if _, err := c2.Comments(t.Context()); err == nil || p.IsTransient(err) {
		t.Fatalf("a non-dial foreign deadline must fail plain without the marker: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An observed attempt deadline is exclusive of the legacy transport
// replay (#1110): when this attempt's own child deadline ends a request
// whose transport cause is EOF/reset/refused/dial-shaped — all legacy
// retry classes via Unwrap — the send loop must not enter the legacy
// replay on a retry-safe op like tick. The transport waits for the child
// deadline, the loop makes exactly one attempt, and the returned failure
// keeps the legacy-retryable cause in its text without any marker.
func TestAttemptDeadlineIsExclusiveOfLegacyTransportRetry(t *testing.T) {
	cases := map[string]error{
		"reset":   &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
		"refused": &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		"eof":     io.EOF,
	}
	for name, cause := range cases {
		var attempts atomic.Int64
		c := readSeam(NewClient("http://127.0.0.1:1/x", transientToken, transientClaim, t.TempDir()), heartbeatGrace)
		c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			<-r.Context().Done() // this attempt's own deadline ends it
			return nil, cause
		})}
		err := c.send(t.Context(), "tick", nil, nil, true)
		if err == nil || p.IsTransient(err) || p.WriteWasAttempted(err) {
			t.Fatalf("%s: a timed-out tick keeps the plain failure semantics: %v", name, err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("%s: the observed attempt deadline must never join the legacy transport replay, got %d attempts", name, attempts.Load())
		}
		if !strings.Contains(err.Error(), cause.Error()) {
			t.Fatalf("%s: the legacy-retryable cause must stay reachable in the failure: %v", name, err)
		}
	}
}

// An oversize single-line send failure carrying the real token and claim
// keeps exactly one bounded line: both configured secrets are redacted
// before the shared clipping — so no claim prefix survives the cutoff —
// an unrecognized claim-shaped path still becomes [claim], and the real
// cause stays at the tail.
func TestOversizeFailureRedactsRealSecretsBeforeClippingAndKeepsTheTail(t *testing.T) {
	c := readSeam(NewClient("http://127.0.0.1:1/x", transientToken, transientClaim, t.TempDir()), heartbeatGrace)
	otherClaim := strings.Repeat("cd", 24)
	cause := "upstream refused claim " + transientClaim + " other " + otherClaim +
		" with token " + transientToken + ": " +
		strings.Repeat("padding ", 400) + "root cause: connection refused"
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New(cause)
	})}
	err := c.send(t.Context(), "comments", nil, new([][]p.Comment), false)
	if err == nil {
		t.Fatal("the transport failure must surface")
	}
	msg := err.Error()
	for _, forbidden := range []string{transientToken, transientClaim, transientClaim[:24], otherClaim, otherClaim[:24]} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("the bounded failure must never leak the token or any claim prefix %q: %s", forbidden, msg)
		}
	}
	if !strings.Contains(msg, "[redacted]") || !strings.Contains(msg, "[claim]") {
		t.Fatalf("configured secrets must be [redacted] and the unrecognized claim-shaped path [claim]: %s", msg)
	}
	if strings.ContainsAny(msg, "\n\r") || len(msg) > 420 {
		t.Fatalf("the failure must stay one bounded line: %q", msg)
	}
	if !strings.HasSuffix(msg, "connection refused") {
		t.Fatalf("the bounded line must keep the real cause at the tail: %q", msg)
	}
}

// hexSharedToken is a synthetic valid shared CV_SERVER_TOKEN: 64 lowercase
// hex characters. Its first 48 characters match the 48-hex claim run in
// the shared claim pattern, so this shape is the one that used to leak a
// 16-character suffix when the claim pattern ran before explicit secrets
// (#1110 review round 1).
var hexSharedToken = strings.Repeat("0123456789abcdef", 4)

// verifyNoHexTokenFragment fails when any part of the 64-hex token — the
// whole value, its 48-hex claim-shaped prefix or the final 16 characters —
// survives in msg.
func verifyNoHexTokenFragment(t *testing.T, path string, msg string) {
	t.Helper()
	prefix, suffix := hexSharedToken[:48], hexSharedToken[48:]
	for _, fragment := range []string{hexSharedToken, prefix, suffix} {
		if strings.Contains(msg, fragment) {
			t.Fatalf("%s leaked a hex token fragment %q: %s", path, fragment, msg)
		}
	}
}

// The exhausted read timeout's real Client.Comments error path with an
// unlabeled 64-hex token in the failing cause: the typed transient marker
// and the cause tail stay, and neither the 48-hex prefix nor the final 16
// characters survive (the claim pattern used to consume the prefix and
// leave the suffix behind).
func TestTimeoutReadHexTokenSuffixNeverLeaksThroughClientComments(t *testing.T) {
	c := readSeam(NewClient("http://127.0.0.1:1/x", hexSharedToken, transientClaim, t.TempDir()), 300*time.Millisecond)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done() // this attempt's own deadline ends it
		return nil, errors.New("upstream read with " + hexSharedToken + ": " + context.DeadlineExceeded.Error())
	})}
	_, err := c.Comments(t.Context())
	if err == nil || !p.IsTransient(err) {
		t.Fatalf("an exhausted read attempt deadline must carry the typed transient marker: %v", err)
	}
	if p.WriteWasAttempted(err) {
		t.Fatalf("a read timeout never claims a write: %v", err)
	}
	msg := err.Error()
	verifyNoHexTokenFragment(t, "timeout path", msg)
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("the unlabeled hex token must be redacted in place: %s", msg)
	}
	if !strings.HasSuffix(msg, "context deadline exceeded") {
		t.Fatalf("the bounded line must keep the real cause at the tail: %q", msg)
	}
	if strings.ContainsAny(msg, "\n\r") || len(msg) > 420 {
		t.Fatalf("the failure must stay one bounded single line: %q", msg)
	}
}

// The ordinary HTTP 502 path through the real Client.Comments against an
// httptest Server whose body carries the unlabeled 64-hex token and a
// claim-shaped key: the plain 502 classification stays, the status and
// cause text stay, and no fragment of the token or the claim survives.
func TestHTTP502HexTokenSuffixNeverLeaksThroughClientComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+hexSharedToken || r.Header.Get("X-ClickVibe-Claim") != transientClaim {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad gateway " + hexSharedToken + " path /runtime/" + transientClaim + "/wt"))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, hexSharedToken, transientClaim, t.TempDir())
	_, err := c.Comments(t.Context())
	if err == nil {
		t.Fatal("an HTTP 502 must surface as a failure")
	}
	if p.IsTransient(err) || p.WriteWasAttempted(err) {
		t.Fatalf("a plain HTTP 502 keeps the plain failure semantics: %v", err)
	}
	msg := err.Error()
	verifyNoHexTokenFragment(t, "502 path", msg)
	if strings.Contains(msg, transientClaim) || strings.Contains(msg, transientClaim[:24]) {
		t.Fatalf("the claim key or its prefix must never survive: %s", msg)
	}
	if !strings.HasPrefix(msg, "comments: HTTP 502: ") || !strings.Contains(msg, "bad gateway") {
		t.Fatalf("the 502 classification and cause must stay: %s", msg)
	}
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("the unlabeled hex token must be redacted in place: %s", msg)
	}
	if strings.ContainsAny(msg, "\n\r") || len(msg) > 420 {
		t.Fatalf("the failure must stay one bounded single line: %q", msg)
	}
}

// Synthetic mixed-shape tokens the shared helper's own passes would only
// partly consume: a 48-hex segment next to a non-hex character (the claim
// run would mask the 48 hex and leave the tail), and a value that carries
// a generic credential marker inside it (the credential regexp would mask
// only the marked part and leave the prefix). The node boundary redacts
// the exact configured token before the shared helper sees any text, so
// neither shape leaves a fragment on the exhausted read timeout path and
// the claim path stays generically masked.
func TestMixedShapeTokenNeverLeaksThroughClientComments(t *testing.T) {
	hex48 := strings.Repeat("0123456789abcdef", 3)
	for _, tc := range []struct {
		name      string
		token     string
		fragments []string
	}{
		{
			name:      "hex segment next to non-hex",
			token:     hex48 + "!x9",
			fragments: []string{hex48 + "!x9", hex48, "!x9"},
		},
		{
			name:      "generic credential marker inside",
			token:     "prefix token=" + strings.Repeat("0123456789abcdef", 4),
			fragments: []string{"prefix token=", "prefix"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := readSeam(NewClient("http://127.0.0.1:1/x", tc.token, transientClaim, t.TempDir()), 300*time.Millisecond)
			c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, errors.New("upstream read with " + tc.token + " next to /runtime/" + transientClaim + "/wt: " + context.DeadlineExceeded.Error())
			})}
			_, err := c.Comments(t.Context())
			if err == nil || !p.IsTransient(err) {
				t.Fatalf("an exhausted read attempt deadline must carry the typed transient marker: %v", err)
			}
			msg := err.Error()
			for _, fragment := range tc.fragments {
				if strings.Contains(msg, fragment) {
					t.Fatalf("the mixed-shape token fragment %q leaked: %s", fragment, msg)
				}
			}
			if strings.Contains(msg, transientClaim) {
				t.Fatalf("the claim key must never survive: %s", msg)
			}
			if !strings.Contains(msg, "[claim]") || !strings.Contains(msg, "[redacted]") || !strings.HasSuffix(msg, "context deadline exceeded") {
				t.Fatalf("the token must be redacted in place, the claim path masked, and the cause tail kept: %q", msg)
			}
			if strings.ContainsAny(msg, "\n\r") || len(msg) > 420 {
				t.Fatalf("the failure must stay one bounded single line: %q", msg)
			}
		})
	}
}
