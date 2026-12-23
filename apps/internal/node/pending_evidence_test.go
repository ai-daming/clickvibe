package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const testClaimKey = "claim48hex0000000000000000000000000000"

// evidenceServer counts archive-event and artifact-content writes. When
// down, every write fails before applying, so the spool keeps its entries.
type evidenceServer struct {
	mu      sync.Mutex
	down    bool
	events  map[string]int
	content map[string]int
	srv     *httptest.Server
}

func newEvidenceServer(t *testing.T) *evidenceServer {
	t.Helper()
	e := &evidenceServer{events: map[string]int{}, content: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		e.mu.Lock()
		down := e.down
		e.mu.Unlock()
		if down {
			http.Error(w, "unavailable", 500)
			return
		}
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", 422)
			return
		}
		e.mu.Lock()
		e.events[ev.ID]++
		e.mu.Unlock()
		w.WriteHeader(200)
	})
	mux.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		down := e.down
		e.mu.Unlock()
		if down || r.Method != http.MethodPut {
			http.Error(w, "unavailable", 503)
			return
		}
		digest := r.URL.Query().Get("digest")
		e.mu.Lock()
		e.content[digest]++
		e.mu.Unlock()
		w.WriteHeader(200)
	})
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

func (e *evidenceServer) counts() (events, content map[string]int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	events = map[string]int{}
	for k, v := range e.events {
		events[k] = v
	}
	content = map[string]int{}
	for k, v := range e.content {
		content[k] = v
	}
	return events, content
}

// spoolPendingOriginal leaves one pending original in the spool without
// any network traffic, the durable state an interrupted run leaves behind.
func spoolPendingOriginal(t *testing.T, dir, body string) (ev p.Event, digest string) {
	t.Helper()
	digest = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	ev = p.Event{ID: "orig-" + digest[:8], Agent: "dev", Role: "worker", Kind: p.OriginalKind}
	if _, err := spoolArtifact(context.Background(), dir, ev, strings.NewReader(body), ""); err != nil {
		t.Fatalf("spool original: %v", err)
	}
	return ev, digest
}

func pendingArtifacts(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "pending-*.artifact"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// fillCtx bounds the in-method fill attempt: a bounded flush against a
// down server is the outage path the snapshot must survive.
func fillCtx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	time.AfterFunc(2*time.Second, cancel)
	return ctx
}

func TestPendingEvidenceFillsThenReportsOnlyMissing(t *testing.T) {
	e := newEvidenceServer(t)
	dir := t.TempDir()
	c := NewClient(e.srv.URL, "tok", testClaimKey, dir)
	e.mu.Lock()
	e.down = true
	e.mu.Unlock()
	ev, digest := spoolPendingOriginal(t, dir, "byte-exact original body")

	// Server down: the fill cannot land, but the snapshot still names the
	// unconfirmed original — never claims it saved.
	items, err := c.PendingEvidence(fillCtx())
	if err != nil {
		t.Fatalf("pending evidence under outage: %v", err)
	}
	if len(items) != 1 || items[0].Kind != p.OriginalKind || items[0].Digest != digest {
		t.Fatalf("snapshot under outage: %+v", items)
	}
	if items[0].Event != p.ArchiveEventID(testClaimKey, ev.ID) {
		t.Fatalf("snapshot must anchor the archived event: %+v", items[0])
	}
	if left := pendingArtifacts(t, dir); len(left) != 1 {
		t.Fatalf("spool consumed during outage: %v", left)
	}

	// Server back: the same call fills the gap; a second call reports a
	// collected empty checklist and sends nothing again — no duplicate
	// upload or publish on a re-claim over already-archived material.
	e.mu.Lock()
	e.down = false
	e.mu.Unlock()
	if items, err = c.PendingEvidence(fillCtx()); err != nil || len(items) != 0 {
		t.Fatalf("after fill: %v (%v)", items, err)
	}
	if items, err = c.PendingEvidence(fillCtx()); err != nil || len(items) != 0 || items == nil {
		t.Fatalf("collected empty checklist: %v (%v)", items, err)
	}
	gotEvents, gotContent := e.counts()
	if gotContent[digest] != 1 || len(gotContent) != 1 {
		t.Fatalf("original content uploaded more than once: %v", gotContent)
	}
	if n := gotEvents[ev.ID]; n != 1 || len(gotEvents) != 1 {
		t.Fatalf("archive event sent more than once: %v", gotEvents)
	}
}

// Under a sustained outage the snapshot must make one best-effort fill
// attempt and return: the caller's context is what records the approval
// carrying this checklist, so a blocking retry loop would consume its
// deadline before the write is ever sent. The unconfirmed original stays
// durably pending for the normal drain.
func TestPendingEvidenceOutageAttemptsOnceAndKeepsContext(t *testing.T) {
	var mu sync.Mutex
	puts, events := 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		puts++
		mu.Unlock()
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		events++
		mu.Unlock()
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	c := NewClient(srv.URL, "tok", testClaimKey, dir)
	ev, digest := spoolPendingOriginal(t, dir, "original under a sustained outage")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	items, err := c.PendingEvidence(ctx)
	if err != nil {
		t.Fatalf("pending evidence under sustained outage: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("snapshot consumed the caller's context: %v", ctx.Err())
	}
	if len(items) != 1 || items[0].Kind != p.OriginalKind || items[0].Digest != digest ||
		items[0].Event != p.ArchiveEventID(testClaimKey, ev.ID) {
		t.Fatalf("snapshot under sustained outage: %+v", items)
	}
	if left := pendingArtifacts(t, dir); len(left) != 1 {
		t.Fatalf("spool retired an unconfirmed original: %v", left)
	}
	mu.Lock()
	gotPuts, gotEvents := puts, events
	mu.Unlock()
	if gotPuts != 1 || gotEvents != 0 {
		t.Fatalf("outage fill requests: artifact PUT %d, archive event %d; want 1 and 0", gotPuts, gotEvents)
	}
}

func TestPendingEvidenceRepeatedSnapshotIsStable(t *testing.T) {
	e := newEvidenceServer(t)
	dir := t.TempDir()
	c := NewClient(e.srv.URL, "tok", testClaimKey, dir)
	e.mu.Lock()
	e.down = true
	e.mu.Unlock()
	spoolPendingOriginal(t, dir, "first body")
	spoolPendingOriginal(t, dir, "second body")
	a, err := c.PendingEvidence(fillCtx())
	if err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	b, err := c.PendingEvidence(fillCtx())
	if err != nil {
		t.Fatalf("second snapshot: %v", err)
	}
	if !p.EqualEvidenceItems(a, b) {
		t.Fatalf("retry snapshots of one spool differ: %+v vs %+v", a, b)
	}
	if len(a) != 2 {
		t.Fatalf("snapshot must list every unconfirmed original: %+v", a)
	}
}

func TestPendingEvidenceNotesConfirmedContent(t *testing.T) {
	e := newEvidenceServer(t)
	dir := t.TempDir()
	c := NewClient(e.srv.URL, "tok", testClaimKey, dir)
	e.mu.Lock()
	e.down = true
	e.mu.Unlock()
	ev, _ := spoolPendingOriginal(t, dir, "body with content already archived")

	// Reproduce the mid-interruption state: the artifact content was
	// accepted (the receipt exists) but the archive event did not land.
	entry := pendingArtifacts(t, dir)
	if len(entry) != 1 {
		t.Fatalf("spool entries: %v", entry)
	}
	if err := tempwrite.Save(filepath.Join(entry[0], artifactUploaded), entry[0], 0600, func(io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	items, err := c.PendingEvidence(fillCtx())
	if err != nil {
		t.Fatalf("snapshot with receipt: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("snapshot: %+v", items)
	}
	if !strings.Contains(items[0].Note, "content archived") || strings.ContainsAny(items[0].Note, "\n\r") {
		t.Fatalf("note must name the confirmed content on one line: %+v", items[0])
	}
	// The receipt short-circuits the content upload: only the event is retried.
	e.mu.Lock()
	e.down = false
	e.mu.Unlock()
	if items, err = c.PendingEvidence(fillCtx()); err != nil || len(items) != 0 {
		t.Fatalf("resume after fill: %v (%v)", items, err)
	}
	gotEvents, gotContent := e.counts()
	if len(gotContent) != 0 {
		t.Fatalf("confirmed content re-uploaded: %v", gotContent)
	}
	if n := gotEvents[ev.ID]; n != 1 {
		t.Fatalf("archive event not retried exactly once: %v", gotEvents)
	}
	if left := pendingArtifacts(t, dir); len(left) != 0 {
		t.Fatalf("completed entry not retired: %v", left)
	}
}

func TestPendingEvidenceSkipsOrdinaryEventsAndRejectsCorruptMaterial(t *testing.T) {
	e := newEvidenceServer(t)
	dir := t.TempDir()
	c := NewClient(e.srv.URL, "tok", testClaimKey, dir)
	e.mu.Lock()
	e.down = true
	e.mu.Unlock()
	// An ordinary collaboration event stays pending but is not material.
	if err := c.Log(context.Background(), p.Event{ID: "talk-1", Agent: "dev", Role: "worker", Kind: "talk", Text: "hello"}); err != nil {
		t.Fatalf("log talk: %v", err)
	}
	items, err := c.PendingEvidence(fillCtx())
	if err != nil || len(items) != 0 || items == nil {
		t.Fatalf("ordinary events are not evidence: %v (%v)", items, err)
	}

	// A material entry the Runner cannot even parse is a loud failure.
	bad := filepath.Join(dir, "pending-00000000000000000001-bad"+pendingArtifactSuffix)
	if err := os.Mkdir(bad, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "event.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PendingEvidence(fillCtx()); err == nil || !strings.Contains(err.Error(), "00000000000000000001-bad") {
		t.Fatalf("corrupt material must fail loudly: %v", err)
	}
}

func TestPendingEvidenceRefusedUnderRevokedClaim(t *testing.T) {
	mux := http.NewServeMux()
	// A stale claim: the content upload succeeds but the archive event and
	// even the lease renewal are refused before the write, so the snapshot
	// must abort — no basis is recorded under a claim the Server no longer
	// honours.
	mux.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	revoked := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		w.WriteHeader(409)
	}
	mux.HandleFunc("/api/v1/exec/event", revoked)
	mux.HandleFunc("/api/v1/exec/tick", revoked)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	c := NewClient(srv.URL, "tok", testClaimKey, dir)
	spoolPendingOriginal(t, dir, "body")
	_, err := c.PendingEvidence(fillCtx())
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked claim must abort the snapshot: %v", err)
	}
}
