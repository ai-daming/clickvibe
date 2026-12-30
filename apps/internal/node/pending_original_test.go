package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Runner's original-ID pending spool is the recovery contract: a
// logged event survives a process exit as a pending file, a replacement
// client (the drain) resends it under the same ID, the Server dedupes
// the repeat to one archive record, and a same-ID different-content
// conflict fails loudly with the file still pending — never silently
// dropped and never resent as new.
func TestPendingOriginalEventResendUnderSameID(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if !strings.HasSuffix(r.URL.Path, "/event") {
			w.WriteHeader(204)
			return
		}
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", 422)
			return
		}
		mu.Lock()
		seen[ev.ID]++
		mu.Unlock()
		// The first send attempts fail (the server is unreachable), the
		// later ones succeed: this is the disconnect the recovery covers.
		if seen[ev.ID] <= 1 {
			http.Error(w, "down", 500)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()

	dir := t.TempDir()
	first := NewClient(srv.URL, "tok", "claim48hex0000000000000000000000000000", dir)
	ev := p.Event{ID: "ev-9", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: strings.Repeat("a", 64), Text: "originals/" + strings.Repeat("a", 64)}
	if err := first.Log(context.Background(), ev); err != nil {
		t.Fatalf("log: %v", err)
	}
	mu.Lock()
	count := seen["ev-9"]
	mu.Unlock()
	if count != 1 {
		t.Fatalf("event sent %d times on first log", count)
	}
	// A "process exit": the pending file remains; a replacement client
	// drains it under the same ID.
	files, err := filepath.Glob(filepath.Join(dir, "pending-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("pending spool: %v %v", files, err)
	}
	replacement := NewClient(srv.URL, "tok", "claim48hex0000000000000000000000000000", dir)
	if err := replacement.flush(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["ev-9"] != 2 || len(seen) != 1 {
		t.Fatalf("drain sent %+v", seen)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "pending-*.json")); len(left) != 0 {
		t.Fatalf("pending not consumed: %v", left)
	}
}

func TestPendingEventConflictFailsLoudly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := NewClient(srv.URL, "tok", "claim48hex0000000000000000000000000000", dir)
	err := c.Log(context.Background(), p.Event{ID: "ev-1", Agent: "dev", Role: "worker", Kind: "talk", Text: "x"})
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	// Since #1126 the exact "event ID conflict" 422 is a permanent
	// refusal: the entry leaves the retry queue (already during Log's own
	// best-effort drain) with a bounded, redacted diagnostic — visible
	// above as err="HTTP 422" — instead of retrying every minute forever.
	if err := c.flush(context.Background()); err != nil {
		t.Fatalf("the spool drained empty at flush, got %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "pending-*.json"))
	if len(files) != 0 {
		t.Fatalf("pending spool after conflict: %v, want the refused entry retired", files)
	}
}
