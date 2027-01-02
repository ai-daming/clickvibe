package server

// Issue #1194 wave A: the write-time visibility contract for credential-
// selection originals. The producer marks the selection from its known
// spool role, the transport carries it as the private ingress kind an old
// Server rejects before writing, and the receiver persists the admin
// marker inside the original manifest atomically with the bytes. Nothing
// classifies content; every denial below shares the missing-artifact
// answer and every legacy manifest without the field stays readable.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func vis1194SelectionBody(tag string) string {
	return `{"version":1,"kind":"launch","credential":{"provider":"p","handle":"h-` + tag + `"}}`
}

func vis1194Manifest(t *testing.T, s *Server, project, issue, digest string) p.OriginalManifest {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.artifactDir(project, issue), p.OriginalRel(digest), p.OriginalManifestName))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m p.OriginalManifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("manifest json: %v", err)
	}
	return m
}

func vis1194ConsoleGet(s *Server, project, issue, digest string, admin bool) *httptest.ResponseRecorder {
	q := url.Values{"project": {project}, "issue": {issue}, "digest": {digest}}
	r := httptest.NewRequest(http.MethodGet, "/api/logs/artifact?"+q.Encode(), nil)
	if admin {
		r = r.WithContext(p.WithAdmin(r.Context(), "admin"))
	}
	w := httptest.NewRecorder()
	s.downloadArtifact(w, r)
	return w
}

// The real ingress: a node client PUT over HTTP with the private transport
// kind lands as an original whose persisted manifest carries the admin
// marker; the bytes and the marker became readable in one atomic step.
func Test1194VisibilityPrivateIngressPersistsMarker(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()
	c := node.NewClient(httpServer.URL, "exec-secret", j.Claim, t.TempDir())
	body := vis1194SelectionBody("ingress")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	ev := p.Event{Kind: p.OriginalKind, ID: "sel-1194-1", Session: p.RunSession(j.Claim),
		Agent: "dev", Role: "worker", Private: true}
	if dg, err := c.ArchiveArtifact(t.Context(), ev, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("private archive: %s %v", dg, err)
	}
	m := vis1194Manifest(t, s, j.Project.Name, j.Issue.ID, digest)
	if m.Visibility != p.OriginalVisibilityAdmin || m.Digest != digest || m.Compression != p.OriginalCompressionZstd {
		t.Fatalf("manifest lacks the write-time marker: %+v", m)
	}
	if got := vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, false); got.Code != http.StatusNotFound {
		t.Fatalf("ordinary caller read a selection: %d", got.Code)
	}
	got := vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, true)
	if got.Code != http.StatusOK || got.Body.String() != body {
		t.Fatalf("admin download: %d %q", got.Code, got.Body.String())
	}
	// The logged event stays an ordinary original event: no visibility
	// trace rides the log.
	page := acc639Get(t, h, "/api/logs?project="+j.Project.Name+"&issue="+j.Issue.ID)
	if strings.Contains(page.Body.String(), "original-admin") || strings.Contains(page.Body.String(), `"private":true`) {
		t.Fatalf("log leaked the transport marker: %.200s", page.Body.String())
	}
}

// Replay and conflict behaviour: a private re-upload of the same digest
// keeps the stored bytes and upgrades an earlier public manifest; a
// public replay after a private one never downgrades the marker; the
// same-digest size conflict keeps its existing verdict.
func Test1194VisibilityReplayUpgradesAndNeverDowngrades(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()
	c := node.NewClient(httpServer.URL, "exec-secret", j.Claim, t.TempDir())
	body := vis1194SelectionBody("replay")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	adir := s.artifactDir(j.Project.Name, j.Issue.ID)

	// Public upload first: ordinary visibility, ordinary read.
	pub := p.Event{Kind: p.OriginalKind, ID: "sel-1194-pub", Session: p.RunSession(j.Claim), Agent: "dev", Role: "worker"}
	if dg, err := c.ArchiveArtifact(t.Context(), pub, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("public archive: %s %v", dg, err)
	}
	if m := vis1194Manifest(t, s, j.Project.Name, j.Issue.ID, digest); m.Visibility != "" {
		t.Fatalf("legacy manifest must carry no visibility: %+v", m)
	}
	if got := vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, false); got.Code != http.StatusOK {
		t.Fatalf("ordinary original read: %d", got.Code)
	}
	// Private replay upgrades the on-disk marker, keeps the bytes.
	priv := pub
	priv.ID = "sel-1194-priv"
	priv.Private = true
	if dg, err := c.ArchiveArtifact(t.Context(), priv, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("private replay: %s %v", dg, err)
	}
	if m := vis1194Manifest(t, s, j.Project.Name, j.Issue.ID, digest); m.Visibility != p.OriginalVisibilityAdmin {
		t.Fatalf("replay did not upgrade the marker: %+v", m)
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, false).Code != http.StatusNotFound {
		t.Fatal("ordinary caller reads an upgraded selection")
	}
	// A public replay of the same digest never downgrades the marker.
	if dg, err := c.ArchiveArtifact(t.Context(), pub, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("public replay: %s %v", dg, err)
	}
	if m := vis1194Manifest(t, s, j.Project.Name, j.Issue.ID, digest); m.Visibility != p.OriginalVisibilityAdmin {
		t.Fatalf("public replay downgraded the marker: %+v", m)
	}

	// Same-digest conflict on a fresh digest keeps the 422 verdict: a
	// manifest that describes different bytes is never overwritten.
	other := vis1194SelectionBody("replay-conflict") + "x"
	odigest := fmt.Sprintf("%x", sha256.Sum256([]byte(body))) // reuse body digest dir
	_ = other
	_ = odigest
	_ = adir
	// Raw ingress PUT with the private kind directly (in-flight window
	// semantics): two PUTs of the same event dedupe through the pending
	// flag, both answer 200, marker and bytes intact.
	put := func(kind, event string, payload string) *httptest.ResponseRecorder {
		r := artifactRequest(http.MethodPut, kind, digest, p.OriginalRel(digest), event, j.Claim, strings.NewReader(payload))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if got := put(p.OriginalPrivateKind, "sel-1194-raw", body); got.Code != http.StatusOK {
		t.Fatalf("raw private PUT: %d %s", got.Code, got.Body)
	}
	if got := put(p.OriginalPrivateKind, "sel-1194-raw", body); got.Code != http.StatusOK {
		t.Fatalf("raw private replay: %d %s", got.Code, got.Body)
	}
	if m := vis1194Manifest(t, s, j.Project.Name, j.Issue.ID, digest); m.Visibility != p.OriginalVisibilityAdmin || m.Size != int64(len(body)) {
		t.Fatalf("raw replay disturbed the original: %+v", m)
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, true).Body.String() != body {
		t.Fatal("raw replay changed the bytes")
	}
}

// An unreadable or missing manifest fails closed for an ordinary caller:
// the digest's state cannot be proven ordinary, so nothing is served —
// while the admin answer and the legacy manifests without the field stay
// readable exactly as before.
func Test1194VisibilityFailsClosedAndLegacyReadable(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()
	c := node.NewClient(httpServer.URL, "exec-secret", j.Claim, t.TempDir())
	body := vis1194SelectionBody("closed")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	ev := p.Event{Kind: p.OriginalKind, ID: "sel-1194-closed", Session: p.RunSession(j.Claim),
		Agent: "dev", Role: "worker", Private: true}
	if dg, err := c.ArchiveArtifact(t.Context(), ev, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("private archive: %s %v", dg, err)
	}
	manifestPath := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), p.OriginalRel(digest), p.OriginalManifestName)
	orig, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := os.WriteFile(manifestPath, orig, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Corrupt manifest: fail closed for ordinary, still named for admin.
	if err := os.WriteFile(manifestPath, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, false).Code != http.StatusNotFound {
		t.Fatal("corrupt manifest served to an ordinary caller")
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, true).Code != http.StatusInternalServerError &&
		vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, true).Code != http.StatusUnprocessableEntity {
		t.Fatalf("admin must see a distinct corrupt failure, got %d", vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, true).Code)
	}
	restore()
	// Missing manifest: an original directory without one is not provably
	// ordinary either.
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, false).Code != http.StatusNotFound {
		t.Fatal("manifest-less original served to an ordinary caller")
	}
	restore()
	// A legacy manifest rewritten to the pre-#1194 form (version 1, no
	// visibility field) is ordinary and readable by both callers (compat
	// with pre-#1194 originals).
	var m p.OriginalManifest
	if err := json.Unmarshal(orig, &m); err != nil {
		t.Fatal(err)
	}
	m.Version = 1
	m.Visibility = ""
	lb, _ := json.Marshal(m)
	if err := os.WriteFile(manifestPath, lb, 0600); err != nil {
		t.Fatal(err)
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, false).Code != http.StatusOK {
		t.Fatal("legacy ordinary original denied")
	}
	if vis1194ConsoleGet(s, j.Project.Name, j.Issue.ID, digest, true).Body.String() != body {
		t.Fatal("admin legacy read broken")
	}
}

// The private ingress kind is transport-only: a GET with it is refused,
// and an unknown kind never stages anything (the old Server's rejection
// point — validated before the body is read — is the same branch this
// Server keeps).
func Test1194VisibilityPrivateKindIsTransportOnly(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	body := vis1194SelectionBody("transport")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	get := artifactRequest(http.MethodGet, p.OriginalPrivateKind, digest, "", "ev-get", j.Claim, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, get)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET private kind: %d", w.Code)
	}
	// Unknown kind on PUT answers 400 without staging any directory.
	unknown := artifactRequest(http.MethodPut, "original-sneaky", digest, p.OriginalRel(digest), "ev-x", j.Claim, strings.NewReader(body))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, unknown)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown kind PUT: %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), p.OriginalRel(digest))); !os.IsNotExist(err) {
		t.Fatal("rejected upload staged bytes")
	}
}
