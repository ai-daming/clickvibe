package node

// The pending spool is drained oldest first (the entry name carries a
// zero-padded timestamp). When the Server refuses one entry's archive —
// an old claim's PUT for evidence it has not registered as pending — the
// drain must still retire the entries behind it, because a head-of-line
// refusal would otherwise keep every later bound original undelivered
// forever. Since #1126 the refused entry — a final ErrRevoked — itself
// leaves the retry queue and the flush still reports the refusal.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestFlushRetiresEntriesBehindARefusedOriginal(t *testing.T) {
	dir := t.TempDir()
	first, _ := spoolPendingOriginal(t, dir, "first original body\n")
	_ = first
	second, _ := spoolPendingOriginal(t, dir, "second original body\n")
	_ = second
	names := pendingArtifacts(t, dir)
	sort.Strings(names)
	if len(names) != 2 {
		t.Fatalf("unexpected spool layout: %v", names)
	}
	// Roles follow the actual spool order: the head entry is the refused
	// original, the entry behind it is the bound original.
	digestOf, idOf := map[string]string{}, map[string]string{} // entry name -> digest / event ID
	for _, n := range names {
		var ev p.Event
		if err := load(filepath.Join(n, "event.json"), &ev); err != nil {
			t.Fatal(err)
		}
		digestOf[filepath.Base(n)] = ev.To
		idOf[filepath.Base(n)] = ev.ID
	}
	refusedName := filepath.Base(names[0])
	boundName := filepath.Base(names[1])
	refDigest, boundDigest := digestOf[refusedName], digestOf[boundName]
	boundID := idOf[boundName]
	if refDigest == "" || boundDigest == "" || boundID == "" {
		t.Fatalf("missing event digests: %v", digestOf)
	}

	var putRefused, putBound int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Query().Get("digest") {
		case refDigest:
			putRefused++
			// The Server refuses an old claim's unregistered evidence
			// before dispatch: a stale-claim conflict, never a write.
			http.Error(w, "execution claim is not active", http.StatusConflict)
		case boundDigest:
			putBound++
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unknown", http.StatusBadRequest)
		}
	})
	var published []string
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", http.StatusUnprocessableEntity)
			return
		}
		published = append(published, ev.ID)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(srv.URL, "token", testClaimKey, dir)
	err := c.flush(context.Background())
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("flush must report the refused entry as revoked, got %v", err)
	}

	if putBound != 1 {
		t.Errorf("bound original behind the refusal: content PUTs = %d, want 1", putBound)
	}
	if putRefused != 1 {
		t.Errorf("refused original: content PUTs = %d, want exactly 1 (no blind replay)", putRefused)
	}
	if left := pendingArtifacts(t, dir); len(left) != 0 {
		t.Errorf("spool after flush = %v, want the refused entry %s retired", left, refusedName)
	}
	if len(published) != 1 || published[0] != boundID {
		t.Errorf("published events = %v, want exactly %s", published, boundID)
	}
}
