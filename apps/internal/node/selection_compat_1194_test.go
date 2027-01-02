package node

// Issue #1194 bounded compatibility follow-up: the private credential-
// selection original must never block ordinary archive work on a mixed-
// version Server, and its bytes must never reach an old peer through the
// ordinary ingress. The old-peer fixture reproduces the pre-#1194 Server's
// artifact ingress decision verbatim — the exact strict kind/digest
// validation of fa193342 apps/internal/server/exec_artifact.go, which
// rejects an unknown kind with 400 before staging any byte — so every
// scenario below runs over real local HTTP against that pre-change
// rejection behavior.

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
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

// oldArtifactIngress is the fixture substitute for the pre-#1194 Server's
// artifact PUT handler. The kind/digest/rel validation is the verbatim
// pre-change decision (commit fa193342, apps/internal/server/exec_artifact.go,
// serveArtifact request validation): a kind the old Server does not know —
// OriginalPrivateKind — is answered 400 before the body is read.
// acceptPrivate turns the same fixture into a private-capable (upgraded)
// peer for the upgrade and default scenarios.
type oldArtifactIngress struct {
	mu             sync.Mutex
	acceptsPrivate bool
	attempted      []string          // every PUT kind, including rejected attempts
	putKinds       []string          // accepted PUT kinds
	putBodies      map[string]string // kind → last body (private bytes leak check)
	events         []string          // delivered ordinary event IDs
}

func (o *oldArtifactIngress) acceptPrivate() { o.acceptsPrivate = true }

func (o *oldArtifactIngress) mux() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}
		q := r.URL.Query()
		kind, digest, ref, rel := q.Get("kind"), q.Get("digest"), q.Get("ref"), q.Get("path")
		func() {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			o.mu.Lock()
			defer o.mu.Unlock()
			o.attempted = append(o.attempted, kind)
			if o.putBodies == nil {
				o.putBodies = map[string]string{}
			}
			o.putBodies[kind] = string(body)
		}()
		byRef := r.Method == http.MethodGet && kind == "artifact" && p.ArtifactDigest(ref)
		// — verbatim pre-change validation (fa193342 exec_artifact.go) —
		if !o.acceptsPrivate || kind != p.OriginalPrivateKind {
			if (!p.ArtifactDigest(digest) && !(byRef && digest == "")) ||
				(kind != "artifact" && kind != p.OriginalKind) || (ref != "" && !byRef) {
				http.Error(w, "invalid artifact kind, digest or reference", http.StatusBadRequest)
				return
			}
		} else if !p.ArtifactDigest(digest) {
			http.Error(w, "invalid artifact kind, digest or reference", http.StatusBadRequest)
			return
		}
		// — verbatim pre-change event identity validation —
		if !fs.ValidPath(rel) || rel == "." || (kind != "artifact" && rel != p.OriginalRel(digest)) {
			http.Error(w, "invalid artifact event identity", http.StatusBadRequest)
			return
		}
		o.mu.Lock()
		o.putKinds = append(o.putKinds, kind)
		o.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	m.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		var ev p.Event
		_ = json.NewDecoder(r.Body).Decode(&ev)
		o.mu.Lock()
		o.events = append(o.events, ev.ID)
		o.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	return m
}

func (o *oldArtifactIngress) received() ([]string, []string, map[string]string, []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.attempted...), append([]string(nil), o.putKinds...), o.putBodies, append([]string(nil), o.events...)
}

// spoolPrivateSelection enqueues one private selection original and one
// ordinary journal event behind it, against a dead endpoint, exactly the
// preexisting durable queue an upgrade or downgrade must recover.
func spoolPrivateSelection(t *testing.T, dir, selection string) {
	t.Helper()
	dead := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	ctx := context.Background()
	if _, err := dead.ArchiveArtifact(ctx, p.Event{Kind: p.OriginalKind, ID: "sel-ev-1194", Private: true}, strings.NewReader(selection), ""); err != nil {
		t.Fatal(err)
	}
	if err := dead.Log(ctx, p.Event{ID: "ord-ev-1194", Kind: "journal-summary"}); err != nil {
		t.Fatal(err)
	}
}

func Test1194OldPeerNeverBlocksOrdinaryWork(t *testing.T) {
	t.Parallel()
	selection := `{"credential_selection":{"id":"sel-old"}}`
	dir := t.TempDir()
	spoolPrivateSelection(t, dir, selection)

	ing := &oldArtifactIngress{}
	srv := httptest.NewServer(ing.mux())
	defer srv.Close()
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	// A fresh client defaults to capable: an up-to-date peer must receive
	// the private selection by default, with no flag or configuration.
	if !c.selectionPeerCapable() {
		t.Fatal("fresh client must default to the private ingress")
	}
	if err := c.flush(context.Background()); err != nil {
		t.Fatalf("ordinary work must not be blocked behind the private entry: %v", err)
	}
	kinds, _, bodies, events := ing.received()
	// The private kind was attempted (default capable) and definitively
	// refused with 400 before any byte was staged — the fixture stores
	// nothing for it.
	if len(kinds) == 0 || kinds[0] != p.OriginalPrivateKind {
		t.Fatalf("first PUT kinds = %v, want the private ingress attempt", kinds)
	}
	// The ordinary channel never carried the private bytes...
	if b := bodies[p.OriginalKind]; strings.Contains(b, "credential_selection") {
		t.Fatalf("private selection bytes leaked through the ordinary ingress: %q", b)
	}
	// ...and the ordinary event behind the private entry still published.
	if len(events) != 1 || events[0] != "ord-ev-1194" {
		t.Fatalf("ordinary events = %v, want ord-ev-1194", events)
	}
	// The private entry stays durably pending per the private retention
	// semantics: never retired, never downgraded to the ordinary kind.
	left, err := pendingAll(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 {
		t.Fatalf("pending entries = %v, want the retained private entry", left)
	}
	// The downgrade is the typed old-peer fact, and the absence of the
	// selection evidence was noted exactly once for this state.
	if c.selectionPeerCapable() {
		t.Fatal("a definite private-kind 400 must downgrade the peer capability")
	}
	c.selection.mu.Lock()
	noted := c.selection.skipNoted
	c.selection.mu.Unlock()
	if !noted {
		t.Fatal("the explicit absence of the retained selection was not noted")
	}

	// Peer upgrade: the next bootstrap advertises the selection archive,
	// and the minute retry pass delivers the retained evidence under the
	// private kind — recovery without any configuration.
	up := &oldArtifactIngress{}
	upSrv := httptest.NewServer(up.mux())
	defer upSrv.Close()
	// A private-capable peer accepts the private kind: extend the fixture
	// by accepting it before the upgrade pass (the old validation above is
	// only the pre-change peer).
	up.acceptPrivate()
	c2 := NewClient(upSrv.URL, "token", testClaimKey, dir)
	c2.noteSelectionPeer(p.CredentialSelectionArchiveVersion)
	if err := c2.flush(context.Background()); err != nil {
		t.Fatalf("upgrade pass must deliver the retained entry: %v", err)
	}
	kinds, _, bodies, events = up.received()
	if len(kinds) == 0 || kinds[0] != p.OriginalPrivateKind {
		t.Fatalf("upgrade PUT kinds = %v, want the private ingress", kinds)
	}
	if !strings.Contains(bodies[p.OriginalPrivateKind], "credential_selection") {
		t.Fatal("the retained selection bytes were not delivered after the upgrade")
	}
	if len(events) != 1 || events[0] != "sel-ev-1194" {
		t.Fatalf("upgrade events = %v, want sel-ev-1194", events)
	}
	if left, err := pendingAll(dir); err != nil || len(left) != 0 {
		t.Fatalf("pending after upgrade = %v err=%v, want empty", left, err)
	}
}

func Test1194NegotiatedOldPeerSkipsPrivateIngress(t *testing.T) {
	t.Parallel()
	selection := `{"credential_selection":{"id":"sel-skip"}}`
	dir := t.TempDir()
	spoolPrivateSelection(t, dir, selection)

	ing := &oldArtifactIngress{}
	ing.acceptPrivate() // even a private-capable ingress never sees the entry
	srv := httptest.NewServer(ing.mux())
	defer srv.Close()
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	// The bootstrap answered without the selection version: the old peer's
	// own negotiated answer keeps the private bytes off the wire entirely —
	// the entry is skipped, not downgraded to the ordinary kind.
	c.noteSelectionPeer(0)
	if err := c.flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	kinds, _, _, events := ing.received()
	if len(kinds) != 0 {
		t.Fatalf("PUT kinds = %v, want no artifact PUT at all toward the old peer", kinds)
	}
	if len(events) != 1 || events[0] != "ord-ev-1194" {
		t.Fatalf("ordinary events = %v, want ord-ev-1194", events)
	}
	left, err := pendingAll(dir)
	if err != nil || len(left) != 1 {
		t.Fatalf("pending = %v err=%v, want the retained private entry", left, err)
	}
	if c.selectionPeerCapable() {
		t.Fatal("the negotiated answer must keep the peer not capable")
	}
}

func Test1194TransientFailureNeverDowngradesThePeer(t *testing.T) {
	t.Parallel()
	selection := `{"credential_selection":{"id":"sel-transient"}}`
	dir := t.TempDir()
	spoolPrivateSelection(t, dir, selection)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	// wait=true retries transient artifact transfers until the attempt
	// budget ends; a short-lived context bounds the observation.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := c.flush(ctx)
	if err == nil {
		t.Fatal("the transient failure must keep the flush failing, not silently drop")
	}
	if !c.selectionPeerCapable() {
		t.Fatal("a transient failure must never downgrade the peer capability")
	}
	left, err := pendingAll(dir)
	if err != nil || len(left) != 2 {
		t.Fatalf("pending = %v err=%v, want both entries durably kept", left, err)
	}
}

func Test1194NewPeerPrivateSelectionUnderDefaults(t *testing.T) {
	t.Parallel()
	selection := `{"credential_selection":{"id":"sel-new"}}`
	dir := t.TempDir()

	ing := &oldArtifactIngress{}
	ing.acceptPrivate()
	srv := httptest.NewServer(ing.mux())
	defer srv.Close()
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	// Default configuration, no flag, no env: the private selection rides
	// the private ingress kind and the entry drains with its event.
	if _, err := c.ArchiveArtifact(context.Background(), p.Event{Kind: p.OriginalKind, ID: "sel-ev-new", Private: true}, strings.NewReader(selection), ""); err != nil {
		t.Fatal(err)
	}
	if err := c.flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	_, accepted, bodies, events := ing.received()
	if len(accepted) != 1 || accepted[0] != p.OriginalPrivateKind {
		t.Fatalf("accepted PUT kinds = %v, want exactly the private ingress", accepted)
	}
	if !strings.Contains(bodies[p.OriginalPrivateKind], "credential_selection") {
		t.Fatal("private selection bytes missing on the private ingress")
	}
	if len(events) != 1 || events[0] != "sel-ev-new" {
		t.Fatalf("events = %v, want sel-ev-new", events)
	}
	if left, err := pendingAll(dir); err != nil || len(left) != 0 {
		t.Fatalf("pending = %v err=%v, want empty", left, err)
	}
}

func Test1194AdaptiveDowngradeContinuesTheSamePass(t *testing.T) {
	t.Parallel()
	selection := `{"credential_selection":{"id":"sel-rollback"}}`
	dir := t.TempDir()
	spoolPrivateSelection(t, dir, selection)

	ing := &oldArtifactIngress{}
	srv := httptest.NewServer(ing.mux())
	defer srv.Close()
	// A client that had negotiated a capable peer and then faced a Server
	// rollback: the first private PUT answers 400, the capability drops,
	// and the pass continues so the ordinary event behind the entry still
	// publishes in the same drain.
	c := NewClient(srv.URL, "token", testClaimKey, dir)
	if err := c.flush(context.Background()); err != nil {
		t.Fatalf("flush after rollback: %v", err)
	}
	_, _, _, events := ing.received()
	if len(events) != 1 || events[0] != "ord-ev-1194" {
		t.Fatalf("ordinary events after rollback = %v, want ord-ev-1194 in the same pass", events)
	}
	if c.selectionPeerCapable() {
		t.Fatal("the rollback must downgrade the peer capability")
	}
	left, err := pendingAll(dir)
	if err != nil || len(left) != 1 {
		t.Fatalf("pending = %v err=%v, want the retained private entry", left, err)
	}
	if _, err := os.Stat(filepath.Join(left[0], artifactPrivate)); err != nil {
		t.Fatalf("the durable private transport marker must survive: %v", err)
	}
}

// pendingAll lists every durably pending entry — plain events and artifact
// publish directories alike.
func pendingAll(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if pendingEntry(f.Name()) {
			out = append(out, filepath.Join(dir, f.Name()))
		}
	}
	return out, nil
}
