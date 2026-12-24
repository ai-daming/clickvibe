package node

// Regression test for review finding F3 (#828): a receipt whose HTTP
// response was interrupted after the Server may have accepted it must be
// retried idempotently with the original receipt inside the lease window.
// The Server answers an exact replay with the duplicate outcome, so the
// retry never double-delivers; before the fix the truncated echo surfaced
// as an unexpected EOF, canRetry had no receipt operation in its
// retry-safe table, and the lease window's ready result was dropped.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestPlatformVerifyReceiptTruncatedEchoRetriesIdempotently(t *testing.T) {
	ref, refErr := p.ProgressRef("1")
	if refErr != nil {
		t.Fatalf("progress ref: %v", refErr)
	}
	binding := p.PlatformVerifyBinding{
		Project: "proj", Issue: "1", OriginSession: "0123456789abcdef0123456789abcdef",
		Head:        "0123456789012345678901234567890123456789",
		Base:        "012345678901234567890123456789012345678a",
		ProgressRef: ref, ProgressVersion: "012345678901234567890123456789012345678b",
		Digest: "digest-1",
	}
	req := p.PlatformVerifyRequest{
		RequestID: "pv-1", Binding: binding,
		Target:   p.PlatformTarget{HostOS: "darwin", HostArch: "arm64"},
		Scope:    "scope",
		Commands: []p.PlatformVerifyCommand{{Name: "cmd1", Argv: []string{"go", "version"}}},
	}
	now := time.Now()
	receipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   binding,
		Attempt:   1,
		Actual:    p.PlatformTarget{HostOS: "darwin", HostArch: "arm64"},
		Entry:     p.PlatformVerifyEntry,
		Scope:     "scope",
		Outcome:   p.PlatformVerifyPassed,
		StartedAt: now.Add(-time.Minute), EndedAt: now,
		Commands: []p.PlatformVerifyCommandResult{{Name: "cmd1", Argv: []string{"go", "version"}, Outcome: p.PlatformVerifyPassed, StartedAt: now.Add(-time.Minute), EndedAt: now}},
	}
	ackStatus := func() p.PlatformVerifyStatus {
		return p.PlatformVerifyStatus{Request: req, State: p.PlatformVerifyPassed, Attempt: 1, Deadline: time.Now().Add(time.Minute), Applicable: true, Receipt: &receipt}
	}
	var mu sync.Mutex
	attempts := 0
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/exec/"+p.PlatformVerifyReceiptPath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test" {
			http.Error(w, "unexpected authentication", http.StatusUnauthorized)
			return
		}
		if r.Header.Get(p.PlatformVerifyLeaseHeader) != "lease-1" {
			http.Error(w, "missing verification lease", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read receipt body: %v", err)
			return
		}
		mu.Lock()
		attempts++
		n := attempts
		bodies = append(bodies, string(body))
		mu.Unlock()
		if n == 1 {
			// The request landed, but the response is cut off: a declared
			// Content-Length longer than what is written makes the client
			// read an unexpected EOF without knowing the Server's answer.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outc`))
			return
		}
		// The exact replay: the Server deduplicates an accepted receipt.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.PlatformVerifyReceiptAck{Outcome: p.PlatformVerifyReceiptDuplicate, Status: ackStatus()})
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "test", "", t.TempDir())
	claim := &p.PlatformVerifyClaim{
		Request:    req,
		Attempt:    1,
		Lease:      "lease-1",
		LeaseUntil: time.Now().Add(time.Minute),
	}
	outcome, err := c.postPlatformVerifyReceipt(context.Background(), claim, receipt)
	if err != nil {
		t.Fatalf("receipt after truncated echo: %v", err)
	}
	if outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("receipt outcome: %s", outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("receipt attempts: %d, want the truncated echo retried once", attempts)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("replay must carry the exact original receipt: %q vs %q", bodies[0], bodies[1])
	}
	if !bytes.Contains([]byte(bodies[0]), []byte(`"request_id":"pv-1"`)) {
		t.Fatalf("posted body is not the receipt: %q", bodies[0])
	}
}
