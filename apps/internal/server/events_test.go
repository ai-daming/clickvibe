package server

// The single-issue SSE progress stream: console-authenticated, read-only,
// non-blocking on both sides. Timing constants stay untouched by tests:
// every assertion here is deterministic — a channel pins the fake writer
// at the blocked point, and deadlines reap readers instead of leaking
// goroutines or trusting socket buffers.

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// totalSubs counts every live SSE subscription across all issues.
func totalSubs(s *Server) int {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	n := 0
	for _, m := range s.subs {
		n += len(m)
	}
	return n
}

// pendingWakes counts the coalesced wakes an issue's subscribers hold.
func pendingWakes(s *Server, project, issue string) int {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	n := 0
	for _, sub := range s.subs[[2]string{project, issue}] {
		n += len(sub.wake)
	}
	return n
}

// streamServer starts a real HTTP server for the stream endpoint.
func streamServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	s.EnableConsoleLogin()
	ts := httptest.NewServer(s.Handler("private", "admin", "pass",
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })))
	t.Cleanup(ts.Close)
	return ts
}

// streamGet opens one authenticated stream. The returned cancel always
// belongs to the caller: it unblocks the body reader on every path, so a
// silence assertion can reap its reader instead of leaking it.
func streamGet(ts *httptest.Server, user, pass, query string) (*http.Response, *bufio.Reader, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events/stream"+query, nil)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	return resp, bufio.NewReader(resp.Body), cancel, nil
}

// readFrame reads the next SSE data frame with a deadline. On timeout the
// request is cancelled and the reader goroutine reaped before failing.
func readFrame(t *testing.T, cancel context.CancelFunc, br *bufio.Reader, timeout time.Duration) string {
	t.Helper()
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				ch <- result{"", err}
				return
			}
			if strings.HasPrefix(line, "data: ") {
				ch <- result{strings.TrimSpace(strings.TrimPrefix(line, "data: ")), nil}
				return
			}
		}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("stream read: %v", r.err)
		}
		return r.line
	case <-time.After(timeout):
		cancel() // unblock the reader, then reap it — no leaks
		<-ch
		t.Fatalf("no SSE frame within %s", timeout)
	}
	return ""
}

// expectSilence asserts no SSE frame arrives for d: an idempotent replay
// or another issue's fact must never wake this subscriber. Blank
// separator lines are not frames; the reader is always cancelled and
// reaped.
func expectSilence(t *testing.T, cancel context.CancelFunc, br *bufio.Reader, d time.Duration) {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		for {
			line, err := br.ReadString('\n')
			if err != nil || strings.HasPrefix(line, "data: ") {
				got <- line
				return
			}
		}
	}()
	select {
	case line := <-got:
		t.Fatalf("an unexpected frame must not arrive here: %s", line)
	case <-time.After(d):
		cancel()
		<-got
	}
}

// blockingWriter pins every Write on a channel: the stream handler blocks
// at a deterministic point, exactly like a client that stopped reading.
// release is idempotent and runs at cleanup, so the handler can always
// finish and release its subscription.
type blockingWriter struct {
	mu      sync.Mutex
	frames  []string
	release chan struct{}
	entered chan struct{}
	first   sync.Once
}

func (w *blockingWriter) Header() http.Header { return http.Header{} }

func (w *blockingWriter) WriteHeader(int) {}

func (w *blockingWriter) Write(b []byte) (int, error) {
	w.first.Do(func() { close(w.entered) })
	<-w.release
	w.mu.Lock()
	w.frames = append(w.frames, string(b))
	w.mu.Unlock()
	return len(b), nil
}

func (w *blockingWriter) Flush() {}

func (w *blockingWriter) written() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.frames...)
}

func TestEventsStreamAuthScopeAndShape(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	ts := streamServer(t, s)

	// The console gate answers before the stream exists.
	resp, err := http.Get(ts.URL + "/api/events/stream?project=demo&issue=opaque")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated stream must be refused: %d", resp.StatusCode)
	}

	// Scope validation reuses the collaboration view's rules.
	for _, q := range []string{"?project=nope&issue=x", "?project=demo", "?project=demo&issue="} {
		resp, _, cancel, err := streamGet(ts, "admin", "pass", q)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("bad scope must 404 (%s): %d", q, resp.StatusCode)
		}
	}

	// The happy shape: event-stream headers and the immediate update that
	// bridges the window between the last poll and the subscription.
	resp, br, cancel, err := streamGet(ts, "admin", "pass", "?project=demo&issue=opaque")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { resp.Body.Close(); cancel() }()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream headers wrong: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if frame := readFrame(t, cancel, br, 2*time.Second); frame != `{"type":"update"}` {
		t.Fatalf("the first frame must bridge with an update: %s", frame)
	}
	if totalSubs(s) != 1 {
		t.Fatalf("exactly one subscription expected: %d", totalSubs(s))
	}
}

func TestEventsStreamPushesAndReclaim(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	ts := streamServer(t, s)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}

	resp, br, cancel, err := streamGet(ts, "admin", "pass", "?project=demo&issue=opaque")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { resp.Body.Close(); cancel() }()
	if frame := readFrame(t, cancel, br, 2*time.Second); frame != `{"type":"update"}` {
		t.Fatalf("bridge update missing: %s", frame)
	}

	// A new archived event pushes one update.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "e1", Agent: "dev", Role: "worker", Kind: "talk", Text: "progress"}); err != nil {
		t.Fatal(err)
	}
	if frame := readFrame(t, cancel, br, 2*time.Second); frame != `{"type":"update"}` {
		t.Fatalf("a new archived event must push an update: %s", frame)
	}

	// A tick snapshot pushes one update.
	if w := tickPost(execH(s), "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if frame := readFrame(t, cancel, br, 2*time.Second); frame != `{"type":"update"}` {
		t.Fatalf("a tick snapshot must push an update: %s", frame)
	}

	// An idempotent replay is a receipt, not news: nothing arrives, the
	// subscriber is cancelled and reaped afterwards.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "e1", Agent: "dev", Role: "worker", Kind: "talk", Text: "progress"}); err != nil {
		t.Fatal(err)
	}
	expectSilence(t, cancel, br, 300*time.Millisecond)

	// Disconnect cleanup: the subscription is gone promptly.
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for totalSubs(s) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("a disconnected stream must be reclaimed, still %d", totalSubs(s))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestEventsHubBlockedWriter: with the stream pinned at its write by a
// deterministic blocking fake, the archive and tick paths stay responsive,
// a flood of notifications coalesces into exactly one pending wake, a
// foreign issue never wakes this subscriber, and releasing the writer
// delivers exactly one update before the cancelled stream is reclaimed.
func TestEventsHubBlockedWriter(t *testing.T) {
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}
	// A subscriber of another issue: its wakes must never cross over.
	other := s.subscribe("demo", "other-issue")
	defer s.unsubscribe(other)

	w := &blockingWriter{release: make(chan struct{}), entered: make(chan struct{})}
	release := sync.OnceFunc(func() { close(w.release) })
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("GET", "/api/events/stream?project=demo&issue=opaque", nil).WithContext(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		s.serveEvents(w, r)
	}()
	select {
	case <-w.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream never entered its first write")
	}

	// While the write is pinned, real Log and a real tick must both stay
	// responsive — the hub never blocks its producers.
	start := time.Now()
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "e1", Agent: "dev", Role: "worker", Kind: "talk", Text: "progress"}); err != nil {
		t.Fatal(err)
	}
	if code := tickPost(execH(s), "private", j.Claim, snapFixture).Code; code != 200 {
		t.Fatalf("a pinned stream must not block the tick path: %d", code)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a pinned stream must not block Log or tick: %s", elapsed)
	}

	// The notify flood coalesces: Log and the tick each woke once, the
	// wake slot holds exactly one pending signal no matter how many more
	// arrive, and a foreign issue's notification reaches only its own
	// subscriber — never this one.
	for i := 0; i < 50; i++ {
		s.notifyEvents("demo", "opaque")
	}
	if len(other.wake) != 0 {
		t.Fatal("foreign subscriber woke for another issue")
	}
	s.notifyEvents("demo", "other-issue")
	if n := pendingWakes(s, "demo", "opaque"); n != 1 {
		t.Fatalf("a flood must coalesce to one pending wake, got %d", n)
	}
	if len(other.wake) != 1 {
		t.Fatalf("a foreign notification must reach only its own subscriber: %d", len(other.wake))
	}

	// Releasing the writer delivers the initial frame plus exactly one
	// coalesced update — never a frame per notification. Once the update
	// is out, cancellation ends the stream and reclaims the subscription.
	release()
	deadline := time.Now().Add(2 * time.Second)
	for len(w.written()) != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("one initial frame plus one coalesced update expected: %q", w.written())
		}
		time.Sleep(5 * time.Millisecond)
	}
	frames := w.written()
	if !strings.Contains(frames[0], `"update"`) || !strings.Contains(frames[1], `"update"`) {
		t.Fatalf("one initial frame plus one coalesced update expected: %q", frames)
	}
	cancel()
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream never finished")
	}
	deadline = time.Now().Add(2 * time.Second)
	for totalSubs(s) != 1 { // only the foreign subscriber remains
		if time.Now().After(deadline) {
			t.Fatalf("a cancelled stream must be reclaimed, still %d", totalSubs(s))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// deadlineWriter simulates a socket whose write only a deadline can unblock.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	expired chan struct{}
}

func (w *deadlineWriter) SetWriteDeadline(at time.Time) error {
	if !at.IsZero() && !at.After(time.Now()) {
		close(w.expired)
	}
	return nil
}

func (w *deadlineWriter) Write([]byte) (int, error) {
	close(w.entered)
	<-w.expired
	return 0, context.DeadlineExceeded
}

func TestEventsDrainInterruptsBlockedWrite(t *testing.T) {
	s, _, _, _ := setup(t, false)
	w := &deadlineWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/events/stream?project=demo&issue=opaque", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveEvents(w, req)
	}()
	select {
	case <-w.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not write")
	}
	cancel()
	select {
	case <-done:
		if len(s.subs) != 0 {
			t.Fatalf("retained stream keys: %d", len(s.subs))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked write survived cancellation")
	}
}
