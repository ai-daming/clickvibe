package node

// Issue #1126: the combined replay -> sweep path. A dead claim holds a mixed
// pending spool — a revoked event (409), an event ID conflict (422), a
// transient 503 that must stay durably pending, and a later deliverable
// event — plus heavy execution-only scratch. The drain retires only the
// permanent refusals, the sweep releases the heavy scratch while pending
// evidence keeps the claim, and once the transient failure clears the next
// drain delivers the rest and the next sweep reclaims the whole claim.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDrainPermanentRefusalsThenSweepReclaimsClaim(t *testing.T) {
	runtime := t.TempDir()
	claim := strings.Repeat("71", 24)
	dir := oldClaim(t, runtime, claim, 2*time.Hour)
	// Read-only Go module cache scratch this user owns: the sweep must
	// release it along with the other execution-only directories.
	buildCache(t, filepath.Join(dir, "tmp", "lead", "go-mod"))
	writableAtCleanup(t, dir)
	for _, sub := range []string{"home/lead/.claude", "cli-state-1/state"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "state"), []byte("scratch"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	events := []p.Event{
		{ID: "ev-revoked", Kind: "worker-done"},
		{ID: "ev-conflict", Kind: "journal-summary"},
		{ID: "ev-transient", Kind: "journal-summary"},
		{ID: "ev-confirmed", Kind: "original"},
	}
	pendingName := func(i int) string {
		return filepath.Join(dir, fmt.Sprintf("pending-%020d.json", i))
	}
	for i, ev := range events {
		if err := store(pendingName(i+1), ev); err != nil {
			t.Fatal(err)
		}
	}

	var reject atomic.Bool
	reject.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", http.StatusUnprocessableEntity)
			return
		}
		if reject.Load() {
			switch ev.ID {
			case "ev-revoked":
				http.Error(w, "execution claim is not active", http.StatusConflict)
				return
			case "ev-conflict":
				http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
				return
			case "ev-transient":
				http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(srv.URL, "token-secret", claim, runtime)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := c.drain(ctx)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("first drain must report the transient 503, got %v", err)
	}
	if msg := err.Error(); strings.Contains(msg, claim) || strings.Contains(msg, dir) || strings.Contains(msg, "token-secret") || len([]rune(msg)) > 400 {
		t.Fatalf("drain failure must stay bounded and redacted: %q", msg)
	}
	// The revoked and conflicting entries are retired; the transient entry
	// and the entry behind it stay durably pending.
	if _, err := os.Lstat(pendingName(1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked pending entry must be retired: %v", err)
	}
	if _, err := os.Lstat(pendingName(2)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflicting pending entry must be retired: %v", err)
	}
	for _, i := range []int{3, 4} {
		if _, err := os.Lstat(pendingName(i)); err != nil {
			t.Fatalf("transient/later pending entry %d must stay for the next drain: %v", i, err)
		}
	}

	// The sweep keeps the claim for its pending evidence but releases every
	// heavy execution-only directory, including the read-only module cache.
	ageDir(t, dir, 2*time.Hour)
	sweepCfg := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	var notes []string
	sweepRuntime(sweepCfg, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("pending evidence must keep the claim for the drain: %v", err)
	}
	for _, i := range []int{3, 4} {
		if _, err := os.Lstat(pendingName(i)); err != nil {
			t.Fatalf("sweep must keep pending evidence %d: %v", i, err)
		}
	}
	for _, sub := range []string{"tmp", "wt", "home", "cli-state-1"} {
		if _, err := os.Lstat(filepath.Join(dir, sub)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sweep must release heavy execution dir %s: %v", sub, err)
		}
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("scratch release is not a failure: %v", got)
	}

	// The transient failure clears: the next drain delivers the remaining
	// evidence and the next sweep reclaims the whole claim.
	reject.Store(false)
	if err := c.drain(ctx); err != nil {
		t.Fatalf("second drain must deliver the remaining evidence: %v", err)
	}
	for i := 1; i <= len(events); i++ {
		if _, err := os.Lstat(pendingName(i)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pending entry %d must be gone after delivery: %v", i, err)
		}
	}
	ageDir(t, dir, 2*time.Hour)
	notes = nil
	sweepRuntime(sweepCfg, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the fully archived dead claim must be reclaimed: %v (notes %v)", err, notes)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("final reclamation must not report failures: %v", got)
	}
}
