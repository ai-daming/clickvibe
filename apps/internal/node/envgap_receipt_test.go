package node

// Bounded reconciliation for the task-scoped EnvMissing result receipt:
// when the result write's outcome is unknown, the lease facts are read
// back before any resend — exactly one resend on a live lease, never a
// replay when the lease is gone, and the scene kept with the bounded
// diagnostic when the answer stays unknown.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

func receiptServer(t *testing.T, tick http.HandlerFunc) (*httptest.Server, *int) {
	t.Helper()
	posts := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/result", func(w http.ResponseWriter, r *http.Request) {
		posts++
		if posts == 1 {
			dropConn(t, w)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	mux.HandleFunc("/api/v1/exec/tick", tick)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &posts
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

// A live lease proves the result was never executed, so the single
// reconciliation resend is what delivers the receipt.
func TestEnvGapReceiptTruncatedResendsOnceOnLiveLease(t *testing.T) {
	srv, posts := receiptServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{}"))
	})
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic})); err != nil {
		t.Fatalf("the reconciled resend must deliver the receipt: %v", err)
	}
	if *posts != 2 {
		t.Fatalf("exactly one resend may follow the live-lease readback, got %d posts", *posts)
	}
}

// An expired lease refused to resume: the send layer's own recovery tick
// also fails, the claim is definitively gone, and the result is never
// replayed — the scene ends with the claim, not with a duplicate write.
func TestEnvGapReceiptTruncatedExpiredLeaseKeepsScene(t *testing.T) {
	srv, posts := receiptServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		http.Error(w, "lease expired", http.StatusConflict)
	})
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic})); err != nil {
		t.Fatalf("a dead claim leaves nothing to write: %v", err)
	}
	if *posts != 1 {
		t.Fatalf("an expired lease must never be replayed, got %d posts", *posts)
	}
}

// An unreadable lease answer stays unknown: the scene is kept and the
// single resend never happens on a read that failed.
func TestEnvGapReceiptUnreadableLeaseKeepsScene(t *testing.T) {
	srv, posts := receiptServer(t, func(w http.ResponseWriter, r *http.Request) {
		dropConn(t, w)
	})
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic})); err == nil {
		t.Fatal("a failed readback must keep the scene, not declare success")
	}
	if *posts != 1 {
		t.Fatalf("a failed readback must not authorize the resend, got %d posts", *posts)
	}
}

// A definitive 409 on the write itself answers the question: this holder
// no longer owns the lease, so nothing is replayed and no read is needed.
func TestEnvGapReceiptRevokedWriteIsFinal(t *testing.T) {
	ticks := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/result", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "stale claim", http.StatusConflict)
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		ticks++
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client, j := gapReceiptClient(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postEnvGapResult(ctx, client, envGapResult(j, &prestartGap{stage: "git", tool: "git", err: errStatic})); err != nil {
		t.Fatalf("a revoked lease leaves nothing to write: %v", err)
	}
	if ticks != 0 {
		t.Fatalf("a definitive answer must not spend a readback, got %d ticks", ticks)
	}
}

type staticError struct{}

func (staticError) Error() string { return "temp directory not writable" }

var errStatic error = staticError{}
