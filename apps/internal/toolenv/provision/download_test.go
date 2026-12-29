// Failure-path tests for the download transport contract: the response
// body is bounded by the caller's deadline (and the byte limit), never by
// any extra whole-exchange client timeout that would cut off a slow but
// steadily progressing download of a large distribution.
package provision

import (
	"context"
	"errors"
	"fmt"

	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRestrictedClientHasNoWholeExchangeTimeout pins the transport
// contract: no http.Client.Timeout (a wall-clock bound covering body
// reads that would truncate a slow official download), while the stage
// timeouts that end a stalled connection stay in place and the shared
// downloadTimeout deadline remains the overall bound.
func TestRestrictedClientHasNoWholeExchangeTimeout(t *testing.T) {
	client := restrictedClient(nodeHosts)
	if client.Timeout != 0 {
		t.Fatalf("http.Client.Timeout must stay unset (got %v): a whole-exchange timeout truncates slow but progressing downloads; the shared downloadTimeout deadline bounds the overall wait", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", client.Transport)
	}
	if tr.TLSHandshakeTimeout != 30*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v, want 30s", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v, want 60s", tr.ResponseHeaderTimeout)
	}
	if tr.Proxy != nil {
		t.Errorf("Proxy must stay disabled for official downloads")
	}
	if tr.DialContext == nil {
		t.Fatalf("DialContext must stay configured (30s dial timeout)")
	}
}

// TestStreamingBodyHonoursDeadline demonstrates, on the production
// per-attempt download path with the real restricted transport, that a
// slow but steadily progressing response body streams to completion
// inside a generous deadline, and that a spent deadline cancels the body
// read instead of any client-level whole-exchange timer.
func TestStreamingBodyHonoursDeadline(t *testing.T) {
	// 8 chunks, 50ms apart: total body time ~350ms, well inside the
	// generous deadline, longer than any timer a regression reintroducing
	// a small client timeout would enforce in-test.
	const chunks = 8
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < chunks; i++ {
			fmt.Fprintf(w, "chunk%02d;", i)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer ts.Close()

	dest := t.TempDir() + "/slow.bin"

	// Slow but progressing: completes under the shared-style deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := fetchOnceToFile(ctx, restrictedClient(nodeHosts), ts.URL, dest, 1<<20)
	cancel()
	if err != nil {
		t.Fatalf("slow but progressing download must complete: %v", err)
	}
	data, rerr := os.ReadFile(dest)
	if rerr != nil {
		t.Fatalf("read staged file: %v", rerr)
	}
	for i := 0; i < chunks; i++ {
		if want := fmt.Sprintf("chunk%02d;", i); !strings.Contains(string(data), want) {
			t.Fatalf("staged file missing %q (content %q)", want, data)
		}
	}

	// Same stream, deadline spent mid-body: the body read must be cut by
	// the deadline, with no partial staging file left behind.
	ctx, cancel = context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	partial := t.TempDir() + "/partial.bin"
	err = fetchOnceToFile(ctx, restrictedClient(nodeHosts), ts.URL, partial, 1<<20)
	if err == nil {
		t.Fatal("deadline spent mid-body must fail")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("failure must carry context.DeadlineExceeded, got: %v", err)
	}
	if b, serr := os.Stat(partial); serr == nil {
		t.Fatalf("partial staging file must be removed after a deadline abort (found %s, %d bytes)", partial, b.Size())
	}
}
