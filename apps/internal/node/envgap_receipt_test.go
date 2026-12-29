package node

// Bounded delivery for the task-scoped EnvMissing result: only a receipt
// is success. A definitive refusal (revoked, expired, a 4xx rejection)
// never returns apparent success, and an unknown outcome (timeout,
// disconnect, 5xx) is never replayed — the only runner-visible lease read
// is the heartbeat, whose fast path renews a live lease without the issue
// lock or the settlement read, so a live heartbeat cannot prove the write
// was never executed. The diagnostic readback keeps its own bounded
// window, and the scene stays with the bounded diagnostic: the gap
// re-proves itself on the issue's next claim.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// dropConn closes the connection without a receipt: the client's write
// outcome is unknown, exactly as a timeout or a mid-response disconnect.
func dropConn(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("the test transport must support connection hijacking")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

type receiptCounters struct {
	mu    sync.Mutex
	posts int
	ticks int
}

func (c *receiptCounters) addPosts() { c.mu.Lock(); c.posts++; c.mu.Unlock() }
func (c *receiptCounters) addTicks() { c.mu.Lock(); c.ticks++; c.mu.Unlock() }
func (c *receiptCounters) count() (posts, ticks int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.posts, c.ticks
}

// receiptServer builds a client-side transport double: the first result
// POST is received but its receipt is dropped; later result POSTs (which
// would be a resend) answer "{}" so a forbidden replay would look
// successful to the caller. The tick handler is fully caller-controlled,
// so every lease answer a real Server can give is reproducible.
func receiptServer(t *testing.T, tick http.HandlerFunc) (*httptest.Server, *receiptCounters) {
	t.Helper()
	ctr := &receiptCounters{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/result", func(w http.ResponseWriter, r *http.Request) {
		ctr.addPosts()
		posts, _ := ctr.count()
		if posts == 1 {
			dropConn(t, w)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		ctr.addTicks()
		tick(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, ctr
}

func gapReceiptClient(t *testing.T, url string) (*Client, p.Job) {
	t.Helper()
	j := p.Job{
		Claim:   strings.Repeat("ab", 24),
		Base:    strings.Repeat("a", 40),
		Project: p.Project{Name: "demo"},
		Issue:   p.Issue{ID: "1024"},
	}
	client := NewClient(url, "tok", j.Claim, t.TempDir())
	// The expired-lease header is honored only for an identified Runner,
	// exactly as the production Execute client identifies itself.
	client.runnerID, client.runnerName = "runner-receipt", "runner-receipt"
	return client, j
}

// A dropped receipt is an unknown outcome even when the heartbeat
// afterwards answers live: the heartbeat fast path renews without the
// issue lock or the settlement read, so liveness never proves the write
// was not applied. The result is therefore never resent, and the scene
// ends with the bounded diagnostic rather than apparent success.
func TestEnvGapReceiptUnknownOutcomeNeverResendsOnLiveHeartbeat(t *testing.T) {
	srv, ctr := receiptServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{}"))
	})
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic}))
	if err == nil {
		t.Fatal("an unknown outcome must never return apparent success")
	}
	posts, _ := ctr.count()
	if posts != 1 {
		t.Fatalf("a live heartbeat must not authorize a resend, got %d posts", posts)
	}
}

// A withheld completion: the Server never answers the result POST at all
// within the write's own bounded window. The delivery must still finish
// bounded — the readback runs in its own reserved window — and the
// withheld write is never replayed, because the in-flight window means
// the Server may apply it at any moment.
func TestEnvGapReceiptWithheldCompletionStaysBoundedAndNeverResends(t *testing.T) {
	ctr := &receiptCounters{}
	block := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/result", func(w http.ResponseWriter, r *http.Request) {
		ctr.addPosts()
		<-block // deterministic withheld completion: no receipt, ever
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		ctr.addTicks()
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(block) })
	client, j := gapReceiptClient(t, srv.URL)
	start := time.Now()
	err := postEnvGapResult(context.Background(), client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic}))
	if err == nil {
		t.Fatal("a withheld completion must never return apparent success")
	}
	if elapsed := time.Since(start); elapsed > envGapPostWindow+envGapReadbackWindow+5*time.Second {
		t.Fatalf("the delivery must stay inside its own bounded windows, took %v", elapsed)
	}
	posts, ticks := ctr.count()
	if posts != 1 {
		t.Fatalf("a withheld completion must never be replayed, got %d posts", posts)
	}
	if ticks != 1 {
		t.Fatalf("the diagnostic readback must keep its own reserved window, got %d ticks", ticks)
	}
}

// An expired lease refused to resume: the send layer recovers once with
// its own tick and then reports the claim definitively gone. The result
// is never replayed — but the refusal alone does not prove how the write
// settled, so the delivery reports the refusal instead of apparent
// success.
func TestEnvGapReceiptExpiredLeaseKeepsScene(t *testing.T) {
	ctr := &receiptCounters{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/result", func(w http.ResponseWriter, r *http.Request) {
		ctr.addPosts()
		w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		http.Error(w, "lease expired", http.StatusConflict)
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		ctr.addTicks()
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic}))
	if err == nil || (!errors.Is(err, ErrRevoked) && !errors.Is(err, errLeaseExpired)) {
		t.Fatalf("a refusal without the settlement fact must report the refusal: %v", err)
	}
	// At most the send layer's own single recovery tick and its exact-payload
	// repeat (the Server refused before executing, so the repeat is safe by
	// the transport's own contract); the delivery adds no reconciliation
	// resend of its own.
	if posts, ticks := ctr.count(); posts > 2 || ticks > 1 {
		t.Fatalf("an expired lease must never be replayed, got %d posts, %d ticks", posts, ticks)
	}
}

// An unreadable lease answer stays unknown: the scene is kept and the
// resend never happens on a read that failed.
func TestEnvGapReceiptUnreadableLeaseKeepsScene(t *testing.T) {
	srv, ctr := receiptServer(t, func(w http.ResponseWriter, r *http.Request) {
		dropConn(t, w)
	})
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic})); err == nil {
		t.Fatal("a failed readback must keep the scene, not declare success")
	}
	posts, _ := ctr.count()
	if posts != 1 {
		t.Fatalf("a failed readback must not authorize a resend, got %d posts", posts)
	}
}

// A definitive 409 on the write itself answers delivery: this holder no
// longer owns the lease and nothing was written by it. But the revoke
// alone says nothing about how the lease settled, so the delivery reports
// the refusal and spends no readback — it never returns apparent success.
func TestEnvGapReceiptRevokedWriteIsFinal(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/result", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "stale claim", http.StatusConflict)
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("a definitive refusal must not spend a readback")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic})); err == nil || !errors.Is(err, ErrRevoked) {
		t.Fatalf("a revoked write must report the refusal, not apparent success: %v", err)
	}
}

type staticError struct{}

func (staticError) Error() string { return "temp directory not writable" }

var errStatic error = staticError{}
