package node

// A plain event the Server declines — e.g. a worker-done event rejected by
// validateWorkerProgressEvent after a cross-machine takeover has taken the
// claim — must not hold the queue either. Before this fix the drain
// returned on the first event 409, so every later entry (reviewer journal
// summaries, originals) stayed undelivered forever. Since #1126 the
// refused entry itself leaves the retry queue — a final ErrRevoked is
// never retryable — with the refusal still reported, so the entries
// behind it are retired once and the dead claim's directory can be
// reclaimed.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestFlushRetiresEventsBehindARefusedEvent(t *testing.T) {
	dir := t.TempDir()
	// Enqueue against an unreachable endpoint: the entries stay durably
	// pending because Log's own try is best-effort.
	dead := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	refused := p.Event{ID: "ev-refused-worker-done", Kind: "worker-done"}
	confirmed := p.Event{ID: "ev-confirmed-journal", Kind: "journal-summary"}
	ctx := context.Background()
	for _, ev := range []p.Event{refused, confirmed} {
		if err := dead.Log(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := pendingEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("spool after enqueue = %v, want both entries", entries)
	}

	var published []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", http.StatusUnprocessableEntity)
			return
		}
		if ev.ID == refused.ID {
			// The Server declines the stale claim's event: a conflict,
			// never an accepted write.
			http.Error(w, "execution claim is not active", http.StatusConflict)
			return
		}
		published = append(published, ev.ID)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(srv.URL, "token", testClaimKey, dir)
	err = c.flush(ctx)
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("flush must report the refused event as revoked, got %v", err)
	}
	if len(published) != 1 || published[0] != confirmed.ID {
		t.Errorf("published = %v, want exactly %s behind the refusal", published, confirmed.ID)
	}
	left, err := pendingEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("spool after flush = %v, want the permanently refused entry retired", left)
	}

	// A consecutive drain has nothing left to send: the refused entry left
	// the queue and the confirmed one was acknowledged once.
	err = c.flush(ctx)
	if err != nil {
		t.Fatalf("second flush has an empty spool, got %v", err)
	}
	if published := confirmedPublished(published, confirmed.ID); published != 1 {
		t.Errorf("confirmed event publishes = %d, want exactly 1", published)
	}
}

func pendingEvents(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if pendingEntry(f.Name()) && !f.IsDir() {
			out = append(out, filepath.Join(dir, f.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

func confirmedPublished(published []string, id string) int {
	n := 0
	for _, p := range published {
		if p == id {
			n++
		}
	}
	return n
}
