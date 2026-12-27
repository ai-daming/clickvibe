package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRunnerHandoffLock(t *testing.T) {
	dir := t.TempDir()
	lock, e := Lock(filepath.Join(dir, "owner"))
	if e != nil {
		t.Fatal(e)
	}
	if b, e := Lock(filepath.Join(dir, "owner")); e == nil {
		b.Close()
		t.Fatal("duplicated owner")
	}
	lock.Close()
	a, e := Lock(filepath.Join(dir, "owner"))
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
}
func TestClientAndSpool(t *testing.T) {
	var fail = true
	var saved p.Event
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-ClickVibe-Claim") != "claim" {
			w.WriteHeader(401)
			return
		}
		if fail {
			http.Error(w, "unavailable", 500)
			return
		}
		json.NewDecoder(r.Body).Decode(&saved)
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(409) })
	mux.HandleFunc("/api/v1/exec/claim", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("/api/v1/exec/issue", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"7","title":"work","body":"current body"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	c := NewClient(srv.URL, "key", "claim", dir)
	j, e := c.claim(t.Context(), p.ClaimAny)
	if j.Claim != "" || e != nil {
		t.Fatal(e)
	}
	iss, err := c.Issue(t.Context())
	if err != nil || iss.ID != "7" || iss.Body != "current body" {
		t.Fatalf("issue read: %v %+v", err, iss)
	}
	if err := c.Log(t.Context(), p.Event{ID: "1", Text: "buffered", Kind: "test"}); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) == 0 {
		t.Fatal("lost durable spool")
	}
	fail = false
	if err := c.flush(t.Context()); err != nil || saved.Text != "buffered" {
		t.Fatal(saved, err)
	}
	if err := c.tick(t.Context()); err != ErrRevoked {
		t.Fatal(err)
	}
}

// A Server 422 whose diagnostic quotes an upstream "HTTP 404" must never
// pass for the endpoint's own 404: only a real 404 from the issue endpoint
// lets the Team skip the check, any other status keeps the run from
// continuing on a stale issue version.
func TestIssueServer422DiagnosticIsNotOldServer404(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/issue", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gh: Not Found (HTTP 404)", http.StatusUnprocessableEntity)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	iss, err := c.Issue(t.Context())
	if errors.Is(err, p.ErrIssueUnavailable) {
		t.Fatal("a Server 422 quoting an upstream HTTP 404 must not read as an old server without the endpoint")
	}
	if iss.ID != "" {
		t.Fatalf("no issue may be adopted: %+v", iss)
	}
	if err == nil || !strings.Contains(err.Error(), "HTTP 422") || !strings.Contains(err.Error(), "gh: Not Found (HTTP 404)") {
		t.Fatalf("the original failure with its diagnostic must be preserved: %v", err)
	}
}

// A server without the issue endpoint (a rolling upgrade) answers 404: the
// client reports the state unavailable instead of failing the run.
func TestIssueEndpointOptionalOnOldServer(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux) // no /api/v1/exec/issue route at all
	defer srv.Close()
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	iss, err := c.Issue(t.Context())
	if !errors.Is(err, p.ErrIssueUnavailable) || iss.ID != "" {
		t.Fatalf("an old server must report the state unavailable: %v %+v", err, iss)
	}
}
func TestRejectedRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/stolen", 307) }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if e := NewClient(srv.URL, "key", "claim", t.TempDir()).tick(ctx); e == nil {
		t.Fatal("redirect accepted")
	}
}

// The versioned spec travels as a query parameter beside the plain spec
// body: a current Server verifies the version, and an older Server that
// ignores query parameters still decodes the plain string.
func TestSpecCarriesIssueVersion(t *testing.T) {
	var gotQuery, gotBody string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/spec", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	if err := c.Spec(t.Context(), "digest-1", "plan v1"); err != nil {
		t.Fatal(err)
	}
	if gotQuery != "digest=digest-1" || gotBody != `"plan v1"` {
		t.Fatalf("spec wire format: query %q body %q", gotQuery, gotBody)
	}
}

// A Server without versioned specs (a rolling upgrade) ignores the query
// parameter and decodes the plain spec body, so a new Runner can still
// record a plan against it.
func TestSpecCompatibleWithOldServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var spec string
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec != "plan v1" {
			http.Error(w, "rejected by old Server", 422)
			return
		}
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "claim", t.TempDir())
	if err := c.Spec(t.Context(), "digest-1", "plan v1"); err != nil {
		t.Fatal(err)
	}
}

// TestReviewWriteUnknownOutcomeReadsAuthoritativeHistory: a review write whose
// response is lost after the Server committed is not replayed. The client
// reads the recorded history instead, retrying that read-only request on a
// transport failure, and sees the exact record that landed.
func TestReviewWriteUnknownOutcomeReadsAuthoritativeHistory(t *testing.T) {
	var mu sync.Mutex
	var rounds []p.Review
	reviewCalls, readCalls := 0, 0
	drop := func(w http.ResponseWriter) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("test server cannot hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			conn.Close()
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/review", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-ClickVibe-Claim") != "claim" {
			w.WriteHeader(401)
			return
		}
		var rec p.Review
		if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
			http.Error(w, "bad", 422)
			return
		}
		mu.Lock()
		reviewCalls++
		rounds = append(rounds, rec)
		mu.Unlock()
		drop(w) // committed, but the response is lost
	})
	mux.HandleFunc("/api/v1/exec/reviews", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-ClickVibe-Claim") != "claim" {
			w.WriteHeader(401)
			return
		}
		mu.Lock()
		readCalls++
		fail := readCalls == 1
		out := append([]p.Review(nil), rounds...)
		mu.Unlock()
		if fail {
			drop(w) // the read retries safely
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "claim", t.TempDir())
	rec := p.Review{Round: 1, Decision: "approve", Message: "ok", Head: "cand", Base: "base", Digest: "d1",
		Reviewer: "builtin", Guidance: "g1"}
	if err := c.RecordReview(t.Context(), rec); err == nil {
		t.Fatal("a lost write response must be reported, not treated as confirmed")
	}
	mu.Lock()
	if reviewCalls != 1 {
		t.Fatalf("an ambiguous review write must never be replayed: %d calls", reviewCalls)
	}
	mu.Unlock()
	got, err := c.ReviewRounds(t.Context())
	if err != nil {
		t.Fatalf("reading the recorded history: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if readCalls != 2 {
		t.Fatalf("the read-only history request retried after its lost response: %d calls", readCalls)
	}
	if len(got) != 1 || got[0].Round != rec.Round || got[0].Message != rec.Message {
		t.Fatalf("the committed record is the authoritative fact: %+v", got)
	}
}

// TestReviewWriteDefinitiveRejection: a 4xx response from the review endpoint
// is a definitive refusal the caller can classify as not written, not an
// unknown transport outcome.
func TestReviewWriteDefinitiveRejection(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "review round 1 is out of order", http.StatusUnprocessableEntity)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "claim", t.TempDir())
	err := c.RecordReview(t.Context(), p.Review{Round: 1, Decision: "approve", Message: "ok"})
	if err == nil || calls != 1 {
		t.Fatalf("a refused write is reported once: err=%v calls=%d", err, calls)
	}
	var rejected p.WriteRejectedError
	if !errors.As(err, &rejected) || !rejected.WriteRejected() {
		t.Fatalf("a 422 response must classify as definitively rejected: %v", err)
	}
}

func TestProposalReadAndWithdrawalTransport(t *testing.T) {
	if canRetry("withdraw-proposal", io.EOF) || !canRetry("proposal", io.EOF) {
		t.Fatal("ambiguous withdrawal must not be replayed")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	if prop, err := c.PendingProposal(t.Context()); err != nil || prop.ID != "" {
		t.Fatalf("legacy server: %+v %v", prop, err)
	}
	if err := c.WithdrawProposal(t.Context(), "id"); err == nil {
		t.Fatal("missing endpoint cannot confirm withdrawal")
	}
}
