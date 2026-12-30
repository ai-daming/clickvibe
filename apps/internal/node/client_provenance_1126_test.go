package node

// Issue #1126: the typed 422 "event ID conflict" fact belongs to the event
// endpoint alone. A lease-expired event or artifact transfer recovers by
// ticking first; if that tick answers the same 422 text — for an unrelated
// route or a later event — the replayed pending entry was never refused by
// the archive endpoint and must stay durably pending, then succeed on the
// next drain. A genuine event-endpoint conflict still retires its entry.

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// conflictingTickServer answers the recovery tick — and every subsequent
// event write — with the exact conflict text: precisely the shape that
// used to retire an entry the event endpoint never refused.
func conflictingTickServer(t *testing.T, eventOK *atomic.Bool, artifactOK *atomic.Bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
	})
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		if eventOK.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		http.Error(w, "execution claim is not active", http.StatusConflict)
	})
	mux.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) {
		if artifactOK.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		http.Error(w, "execution claim is not active", http.StatusConflict)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestSendLogsLeaseExpiredEventKeepsPendingWhenRecoveryTickConflicts(t *testing.T) {
	dir := t.TempDir()
	seed := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	ctx := t.Context()
	if err := seed.Log(ctx, p.Event{ID: "ev-lease", Kind: "journal-summary"}); err != nil {
		t.Fatal(err)
	}

	var eventOK, artifactOK atomic.Bool
	srv := conflictingTickServer(t, &eventOK, &artifactOK)
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	c.runnerID = "runner-provenance"

	// The event write hits the lease-expired refusal, the recovery tick
	// answers the matching 422 text: without endpoint-scoped typing this
	// retired the pending entry as a conflict. The entry must instead stay
	// durably pending and the pass must surface the tick failure.
	if err := c.sendLogs(ctx, true); err == nil {
		t.Fatal("the recovery tick's failure must surface as an error")
	}
	left, err := pendingEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 {
		t.Fatalf("spool after conflicting recovery tick = %v, want the entry kept pending", left)
	}
	var ev p.Event
	if err := load(left[0], &ev); err != nil {
		t.Fatal(err)
	}
	if ev.ID != "ev-lease" {
		t.Errorf("remaining entry = %s, want ev-lease", ev.ID)
	}

	// Successful retry: the lease is renewed, the same pending entry is
	// delivered and the spool drains.
	eventOK.Store(true)
	if err := c.sendLogs(ctx, true); err != nil {
		t.Fatalf("retry after the tick recovered must deliver the entry: %v", err)
	}
	if left, err = pendingEvents(dir); err != nil || len(left) != 0 {
		t.Fatalf("spool after successful retry = %v (%v), want empty", left, err)
	}
}

func pendingPublishEntries(t *testing.T, dir string) []string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		if pendingEntry(f.Name()) && f.IsDir() {
			out = append(out, filepath.Join(dir, f.Name()))
		}
	}
	return out
}

func TestSendLogsLeaseExpiredArtifactKeepsPendingWhenRecoveryTickConflicts(t *testing.T) {
	dir := t.TempDir()
	content := []byte("artifact payload for the pending publish entry")
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	entry := filepath.Join(dir, "pending-00000000000000000001-x.artifact")
	if err := os.Mkdir(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store(filepath.Join(entry, "event.json"), p.Event{ID: "ev-publish", Kind: p.OriginalKind, To: digest}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "content"), content, 0o600); err != nil {
		t.Fatal(err)
	}

	var eventOK, artifactOK atomic.Bool
	srv := conflictingTickServer(t, &eventOK, &artifactOK)
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	c.runnerID = "runner-provenance"

	// The artifact PUT hits the lease-expired refusal, the recovery tick
	// answers the matching 422 text: the publish entry was never refused
	// by an archive endpoint and must stay durably pending.
	ctx := t.Context()
	if err := c.sendLogs(ctx, true); err == nil {
		t.Fatal("the recovery tick's failure must surface as an error")
	}
	if left := pendingPublishEntries(t, dir); len(left) != 1 {
		t.Fatalf("spool after conflicting recovery tick = %v, want the publish entry kept", left)
	}

	// Successful retry: the artifact uploads, the event is delivered and
	// the publish entry leaves the queue.
	artifactOK.Store(true)
	eventOK.Store(true)
	if err := c.sendLogs(ctx, true); err != nil {
		t.Fatalf("retry after the tick recovered must deliver the entry: %v", err)
	}
	if left := pendingPublishEntries(t, dir); len(left) != 0 {
		t.Fatalf("spool after successful retry = %v, want empty", left)
	}
}

func TestSendLogsGenuineEventConflictStillRetires(t *testing.T) {
	// The sibling guard: an exact conflict answered by the event endpoint
	// itself keeps its retirement semantics, including after a lease
	// renewal failed on an earlier attempt.
	mux := http.NewServeMux()
	var seen atomic.Bool
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
	})
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		if !seen.Swap(true) {
			w.Header().Set("X-ClickVibe-Lease-Expired", "1")
			http.Error(w, "execution claim is not active", http.StatusConflict)
			return
		}
		http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	seed := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	ctx := t.Context()
	if err := seed.Log(ctx, p.Event{ID: "ev-genuine", Kind: "journal-summary"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	c.runnerID = "runner-provenance"
	if err := c.sendLogs(ctx, true); err == nil {
		t.Fatal("the conflicting recovery tick's failure must surface")
	}
	if left, err := pendingEvents(dir); err != nil || len(left) != 1 {
		t.Fatalf("spool after conflicting tick = %v (%v), want kept", left, err)
	}
	// Now the event endpoint itself answers the exact conflict text: the
	// entry retires for the real reason.
	if err := c.sendLogs(ctx, true); err != nil {
		t.Fatalf("a retired conflict leaves nothing pending: %v", err)
	}
	if left, err := pendingEvents(dir); err != nil || len(left) != 0 {
		t.Fatalf("spool after genuine conflict = %v (%v), want empty", left, err)
	}
}

// The typed fact never forms on a foreign op: doOnce builds the typed
// value only at the event endpoint.
func TestDoOnceDoesNotTypeConflictOutsideTheEventEndpoint(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	c.runnerID = "runner-provenance"
	err := c.doOnce(t.Context(), "tick", []byte("null"), nil, false)
	var failure *serverFailure
	if !errors.As(err, &failure) {
		t.Fatalf("tick failure = %v, want a serverFailure", err)
	}
	if failure.eventIDConflict {
		t.Error("a tick 422 with the conflict text must not carry the typed conflict fact")
	}
}
