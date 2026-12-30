package node

// Issue #1126: the spool must progress per entry. A permanently refused
// entry — the Server's ErrRevoked, or the archive endpoint's exact
// "HTTP 422: event ID conflict" diagnostic — leaves the retry queue with
// a bounded, redacted diagnostic, while every transient failure (transport
// error, 5xx, timeout) keeps its entry durably pending for the next drain.
// A mixed spool therefore retires only the refused entries and delivers
// the rest, and a dead claim's directory is left reclaimable.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestSendLogsMixedReplayThroughTheNormalEntryPath(t *testing.T) {
	dir := t.TempDir()
	dead := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	events := []p.Event{
		{ID: "ev-revoked", Kind: "worker-done"},       // 409 → ErrRevoked
		{ID: "ev-conflict", Kind: "journal-summary"},  // 422 event ID conflict
		{ID: "ev-transient", Kind: "journal-summary"}, // 503 → stays pending
		{ID: "ev-confirmed", Kind: "journal-summary"}, // delivered
	}
	ctx := context.Background()
	for _, ev := range events {
		if err := dead.Log(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", http.StatusUnprocessableEntity)
			return
		}
		switch ev.ID {
		case "ev-revoked":
			http.Error(w, "execution claim is not active", http.StatusConflict)
		case "ev-conflict":
			http.Error(w, "event ID conflict", http.StatusUnprocessableEntity)
		case "ev-transient":
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(srv.URL, "token", testClaimKey, dir)
	err := c.flush(ctx)
	if err == nil || !strings.Contains(err.Error(), "upstream unavailable") {
		t.Fatalf("flush must report the transient failure that stopped the pass, got %v", err)
	}

	// The two permanently refused entries left the retry queue; the
	// transient entry stays durably pending and the confirmed one was
	// never reached this pass (it sits behind the transient entry).
	left, err := pendingEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("spool after first pass = %v, want the transient and confirmed entries", left)
	}
	var first p.Event
	if err := load(left[0], &first); err != nil {
		t.Fatal(err)
	}
	if first.ID != "ev-transient" {
		t.Errorf("oldest remaining entry = %s, want ev-transient", first.ID)
	}

	// Second pass: the transient entry now succeeds, the confirmed entry
	// follows it, and the spool drains completely — a dead claim's
	// directory is reclaimable.
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	c2 := NewClient(srv2.URL, "token", testClaimKey, dir)
	if err := c2.flush(ctx); err != nil {
		t.Fatalf("second pass must drain cleanly, got %v", err)
	}
	left, err = pendingEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("spool after second pass = %v, want empty", left)
	}
}

func TestSendLogsTransientErrorsKeepTheirEntriesPending(t *testing.T) {
	dir := t.TempDir()
	dead := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	ctx := context.Background()
	ev := p.Event{ID: "ev-network", Kind: "journal-summary"}
	if err := dead.Log(ctx, ev); err != nil {
		t.Fatal(err)
	}
	// A transport-level failure: the Server never answered.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // port closed
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	// A single best-effort pass: Log is durable already, the entry must
	// simply survive for the next drain.
	if err := c.sendLogs(ctx, false); err == nil {
		t.Fatal("a transport failure must surface as an error")
	}
	left, err := pendingEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 {
		t.Fatalf("spool after transport failure = %v, want the entry kept pending", left)
	}
}

func TestPermanentRefusalMatchesOnlyTheExactConflict(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"revoked":              {ErrRevoked, true},
		"wrapped revoked":      {fmt.Errorf("send: %w", ErrRevoked), true},
		"typed 422 conflict":   {&serverFailure{msg: "event: HTTP 422: event ID conflict", status: http.StatusUnprocessableEntity, eventIDConflict: true}, true},
		"crafted suffix body":  {&serverFailure{msg: "event: HTTP 422: other: HTTP 422: event ID conflict", status: http.StatusUnprocessableEntity}, false},
		"422 other diagnostic": {&serverFailure{msg: "HTTP 422: event session does not match this claim", status: http.StatusUnprocessableEntity}, false},
		"422 truncated body":   {&serverFailure{msg: "HTTP 422: event ID conf", status: http.StatusUnprocessableEntity}, false},
		"500":                  {&serverFailure{msg: "HTTP 500: boom", status: http.StatusInternalServerError}, false},
		"plain error":          {errors.New("boom"), false},
		"nil":                  {nil, false},
	}
	for name, tc := range cases {
		if got := permanentRefusal(tc.err); got != tc.want {
			t.Errorf("%s: permanentRefusal = %v, want %v", name, got, tc.want)
		}
	}
}

func TestRefusalReasonIsFixedAndSanitized(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"revoked":    {ErrRevoked, "claim revoked"},
		"conflict":   {&serverFailure{status: http.StatusUnprocessableEntity, eventIDConflict: true}, "event ID conflict"},
		"other":      {errors.New("secret-cookie pending-1-token.json"), "permanent server refusal"},
	}
	for name, tc := range cases {
		if got := refusalReason(tc.err); got != tc.want {
			t.Errorf("%s: refusalReason = %q, want %q", name, got, tc.want)
		}
	}
}

func TestRetirePendingEntryRemovesPlainAndPublishEntries(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "pending-00000000000000000001.json")
	if err := store(plain, p.Event{ID: "a", Kind: "x"}); err != nil {
		t.Fatal(err)
	}
	pub := filepath.Join(dir, "pending-00000000000000000002.bin.artifact")
	if err := os.Mkdir(pub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store(filepath.Join(pub, "event.json"), p.Event{ID: "b", Kind: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := retirePendingEntry(dir, plain, false); err != nil {
		t.Fatal(err)
	}
	if err := retirePendingEntry(dir, pub, true); err != nil {
		t.Fatal(err)
	}
	if left, err := pendingEvents(dir); err != nil || len(left) != 0 {
		t.Fatalf("spool after retire = %v (%v), want empty", left, err)
	}
	// Retiring an already-gone plain entry is idempotent.
	if err := retirePendingEntry(dir, plain, false); err != nil {
		t.Fatalf("retiring a missing entry must be idempotent: %v", err)
	}
}

func TestSendLogsClassifiesExactBodyOnTheOpEvent(t *testing.T) {
	// The 422 body is classified once, from its exact trimmed bytes at the
	// op event, before formatting: a crafted suffix body that merely ends
	// with the conflict diagnostic, and a body truncated by the bound, are
	// both transient — only the exact body retires its entry.
	events := map[string]string{
		"ev-suffix":    "other: HTTP 422: event ID conflict",
		"ev-truncated": strings.Repeat("x", 600) + "event ID conflict",
		"ev-exact":     "event ID conflict\n",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", http.StatusUnprocessableEntity)
			return
		}
		body, ok := events[ev.ID]
		if !ok {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, body, http.StatusUnprocessableEntity)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	log, closer := openTeamLog(dir, "token", testClaimKey)
	c.bgLog = log
	ctx := context.Background()
	ordered := []string{"ev-suffix", "ev-truncated", "ev-exact"}
	for _, id := range ordered {
		if err := c.Log(ctx, p.Event{ID: id, Kind: "journal-summary"}); err != nil {
			t.Fatal(err)
		}
	}
	// A transient failure stops the pass at the first crafted body — with
	// the raw body staying out of the log.
	err := c.flush(ctx)
	if err == nil || !strings.Contains(err.Error(), "other: HTTP 422: event ID conflict") {
		t.Fatalf("the crafted suffix body is transient, flush must report it: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, teamLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("HTTP 422")) || bytes.Contains(b, []byte("other:")) || bytes.Contains(b, []byte(strings.Repeat("x", 50))) {
		t.Fatalf("the log keeps the status, never a raw body: %s", b)
	}
	left, err := pendingEvents(dir)
	if err != nil || len(left) != 3 {
		t.Fatalf("spool after transient pass = %v (%v), want all three kept", left, err)
	}

	// The exact body is the one permanent refusal: its entry retires with
	// a fixed sanitized reason and never the entry's own basename.
	dir2 := t.TempDir()
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "event ID conflict\n", http.StatusUnprocessableEntity)
	})
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	c2 := NewClient(srv2.URL, "token", testClaimKey, dir2)
	log2, closer2 := openTeamLog(dir2, "token", testClaimKey)
	c2.bgLog = log2
	if err := c2.Log(ctx, p.Event{ID: "ev-conflict", Kind: "journal-summary"}); err != nil {
		t.Fatal(err)
	}
	if err := c2.flush(ctx); err != nil {
		t.Fatalf("a retired conflict leaves nothing pending, flush drains clean: %v", err)
	}
	if err := closer2.Close(); err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(filepath.Join(dir2, teamLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b2, []byte(`"reason":"event ID conflict"`)) ||
		bytes.Contains(b2, []byte("pending-")) {
		t.Fatalf("retirement log must carry the fixed reason only: %s", b2)
	}
	left, err = pendingEvents(dir2)
	if err != nil || len(left) != 0 {
		t.Fatalf("spool after conflict = %v (%v), want empty", left, err)
	}
}

