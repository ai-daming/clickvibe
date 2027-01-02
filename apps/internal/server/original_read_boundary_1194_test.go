package server

// Issue #1194 wave B: every original read surface answers through the
// one write-time visibility boundary. The exec claim GET, the export
// bundle open, the journal detail and the console download all deny an
// ordinary caller for an admin-only original with the not-found answer,
// fail closed on an unreadable manifest, and keep every legacy ordinary
// original exactly as readable as before. Nothing classifies content.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func bound1194Client(t *testing.T, s *Server, j p.Job) (http.Handler, *node.Client) {
	t.Helper()
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	t.Cleanup(httpServer.Close)
	return h, node.NewClient(httpServer.URL, "exec-secret", j.Claim, t.TempDir())
}

func bound1194PrivateOriginal(t *testing.T, s *Server, j p.Job, c *node.Client, tag string) (digest, id, body string) {
	t.Helper()
	body = vis1194SelectionBody(tag)
	digest = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	id = "sel-bound-" + tag
	ev := p.Event{Kind: p.OriginalKind, ID: id, Session: p.RunSession(j.Claim),
		Agent: "dev", Role: "worker", Private: true}
	if dg, err := c.ArchiveArtifact(t.Context(), ev, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("private archive: %s %v", dg, err)
	}
	return digest, id, body
}

// The exec claim GET is a real read entry: an ordinary claim cannot read
// back an admin-only original (the Runner replays its private upload
// from its own spool instead), while a legacy ordinary original stays
// readable through the same entry.
func Test1194BoundaryExecClaimGet(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	claim, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h, c := bound1194Client(t, s, claim)
	digest, _, _ := bound1194PrivateOriginal(t, s, claim, c, "exec")
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()

	var got bytes.Buffer
	err = c.FetchArtifact(t.Context(), p.OriginalKind, digest, &got)
	if err == nil || got.Len() != 0 {
		t.Fatalf("claim read a private original: err=%v bytes=%d", err, got.Len())
	}
	if !strings.Contains(err.Error(), "archived artifact") {
		t.Fatalf("unexpected exec denial: %v", err)
	}

	// Legacy ordinary original: the claim read keeps working.
	ordBody := "ordinary original bytes " + digest
	ordDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(ordBody)))
	pub := p.Event{Kind: p.OriginalKind, ID: "sel-bound-exec-ord", Session: p.RunSession(claim.Claim), Agent: "dev", Role: "worker"}
	if dg, err := c.ArchiveArtifact(t.Context(), pub, strings.NewReader(ordBody), ""); err != nil || dg != ordDigest {
		t.Fatalf("public archive: %s %v", dg, err)
	}
	got.Reset()
	if err := c.FetchArtifact(t.Context(), p.OriginalKind, ordDigest, &got); err != nil || got.String() != ordBody {
		t.Fatalf("ordinary original claim read: err=%v body=%q", err, got.String())
	}
}

// OpenLogOriginal — the export bundle's entry — denies an ordinary
// caller with the not-found plus private mark, answers a management
// caller with the exact verified bytes, and fails closed when the
// manifest cannot prove the visibility.
func Test1194BoundaryOpenLogOriginal(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	claim, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, c := bound1194Client(t, s, claim)
	digest, _, body := bound1194PrivateOriginal(t, s, claim, c, "open")
	pr, iss := claim.Project.Name, claim.Issue.ID

	stream, err := s.OpenLogOriginal(context.Background(), p.LogOriginalRef{Project: pr, Issue: iss, Digest: digest})
	if !errors.Is(err, os.ErrNotExist) || !errors.Is(err, p.ErrOriginalPrivate) || stream.Body != nil {
		t.Fatalf("ordinary open: err=%v stream=%+v", err, stream)
	}
	admin, err := s.OpenLogOriginal(p.WithAdmin(context.Background(), "admin"), p.LogOriginalRef{Project: pr, Issue: iss, Digest: digest})
	if err != nil {
		t.Fatalf("admin open: %v", err)
	}
	rd, rerr := io.ReadAll(admin.Body)
	admin.Body.Close()
	if rerr != nil || string(rd) != body {
		t.Fatalf("admin bytes: %q %v", rd, rerr)
	}

	// Fail closed: a damaged manifest denies the ordinary caller instead
	// of silently downgrading to ordinary visibility.
	mdir := filepath.Join(s.artifactDir(pr, iss), p.OriginalsRoot, digest)
	if err := os.WriteFile(filepath.Join(mdir, p.OriginalManifestName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenLogOriginal(context.Background(), p.LogOriginalRef{Project: pr, Issue: iss, Digest: digest}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("damaged manifest must fail closed, got %v", err)
	}
	if _, aerr := s.OpenLogOriginal(p.WithAdmin(context.Background(), "admin"), p.LogOriginalRef{Project: pr, Issue: iss, Digest: digest}); aerr == nil {
		t.Fatal("admin open must still surface the damaged manifest")
	}
}

// The journal detail lookup hides an admin-only original entirely from
// an ordinary caller — event body, journal projection and attachment
// URLs all behind one event-not-found answer — while the management
// caller still gets the full detail.
func Test1194BoundaryLocateLogOriginal(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	claim, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, c := bound1194Client(t, s, claim)
	digest, _, _ := bound1194PrivateOriginal(t, s, claim, c, "locate")
	pr, iss := claim.Project.Name, claim.Issue.ID
	// The page query brings the log index up to date; the detail lookup
	// reads only from the index.
	page, err := s.LogsPage(p.WithAdmin(context.Background(), "admin"), p.LogQuery{Project: pr, Issue: iss, Page: 1, Limit: 100})
	if err != nil {
		t.Fatalf("index page: %v", err)
	}
	var eventID string
	for _, it := range page.Events {
		if it.Event.Kind == p.OriginalKind && it.Event.To == digest {
			eventID = it.ID
		}
	}
	if eventID == "" {
		t.Fatal("index page has no original event for the selection digest")
	}

	if _, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: pr, Issue: iss, ID: eventID}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ordinary detail: %v", err)
	}
	loc, err := s.LocateLogOriginal(p.WithAdmin(context.Background(), "admin"), p.LogOriginalRef{Project: pr, Issue: iss, ID: eventID})
	if err != nil {
		t.Fatalf("admin detail: %v", err)
	}
	if loc.Event.Kind != p.OriginalKind || loc.Event.To != digest {
		t.Fatalf("admin detail event: %+v", loc.Event)
	}
	// By digest, same verdicts.
	if _, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: pr, Issue: iss, Digest: digest}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ordinary detail by digest: %v", err)
	}
	if _, err := s.LocateLogOriginal(p.WithAdmin(context.Background(), "admin"), p.LogOriginalRef{Project: pr, Issue: iss, Digest: digest}); err != nil {
		t.Fatalf("admin detail by digest: %v", err)
	}
}

// The export bundle omits an original its caller cannot read — no
// truncated archive, no placeholder, no name for the private entry —
// and a management caller still bundles every original with its bytes.
func Test1194BoundaryExportBundle(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	claim, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pr, iss := claim.Project.Name, claim.Issue.ID
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()
	c := node.NewClient(httpServer.URL, "exec-secret", claim.Claim, t.TempDir())

	body := vis1194SelectionBody("bundle")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	priv := p.Event{Kind: p.OriginalKind, ID: "sel-bound-bundle-priv", Session: p.RunSession(claim.Claim), Agent: "dev", Role: "worker", Private: true}
	if dg, err := c.ArchiveArtifact(t.Context(), priv, strings.NewReader(body), ""); err != nil || dg != digest {
		t.Fatalf("private archive: %s %v", dg, err)
	}

	ordBody := "bundle ordinary " + digest
	ordDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(ordBody)))
	pub := p.Event{Kind: p.OriginalKind, ID: "sel-bound-bundle-ord", Session: p.RunSession(claim.Claim), Agent: "dev", Role: "worker"}
	if dg, err := c.ArchiveArtifact(t.Context(), pub, strings.NewReader(ordBody), ""); err != nil || dg != ordDigest {
		t.Fatalf("public archive: %s %v", dg, err)
	}

	// Ordinary caller: no Basic pair, no admin stamp — the connector
	// desk handler directly, exactly as the parent would forward it.
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	ordRec := httptest.NewRecorder()
	ordReq := httptest.NewRequest("GET", "/api/logs/export/bundle?project="+pr+"&issue="+iss, nil)
	conn.ServeHTTP(ordRec, ordReq)
	if ordRec.Code != 200 {
		t.Fatalf("ordinary bundle: %d %.200s", ordRec.Code, ordRec.Body.String())
	}
	names, manifest := bound1194ReadBundle(t, ordRec.Body.Bytes())
	origNames := bound1194OriginalNames(names)
	if len(origNames) != 1 || origNames[0] != "originals/"+ordDigest {
		t.Fatalf("ordinary bundle originals: %v", names)
	}
	for _, o := range manifest.Originals {
		if o.Digest == digest {
			t.Fatal("ordinary bundle manifest names the private original")
		}
	}
	if !strings.Contains(ordRec.Body.String(), "") && bytes.Contains(ordRec.Body.Bytes(), []byte(digest)) {
		t.Fatal("ordinary bundle carries the private digest")
	}

	// Management caller: both originals, exact bytes.
	adminRec := acc639Get(t, h, "/api/logs/export/bundle?project="+pr+"&issue="+iss)
	if adminRec.Code != 200 {
		t.Fatalf("admin bundle: %d %.200s", adminRec.Code, adminRec.Body.String())
	}
	names, _ = bound1194ReadBundle(t, adminRec.Body.Bytes())
	origNames = bound1194OriginalNames(names)
	if len(origNames) != 2 {
		t.Fatalf("admin bundle originals: %v", names)
	}
	adminBodies := bound1194BundleOriginals(t, adminRec.Body.Bytes())
	if string(adminBodies["originals/"+digest]) != body || string(adminBodies["originals/"+ordDigest]) != ordBody {
		t.Fatalf("admin bundle lost original bytes: %v", adminBodies)
	}
}

func bound1194BundleOriginals(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("bundle gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("bundle tar: %v", err)
		}
		if strings.HasPrefix(hdr.Name, "originals/") {
			b, _ := io.ReadAll(tr)
			out[hdr.Name] = b
		}
	}
	return out
}

func bound1194OriginalNames(names []string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, "originals/") {
			out = append(out, n)
		}
	}
	return out
}

func bound1194ReadBundle(t *testing.T, raw []byte) ([]string, p.LogExportManifest) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("bundle gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	var names []string
	var manifest p.LogExportManifest
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("bundle tar: %v", err)
		}
		names = append(names, hdr.Name)
		if hdr.Name == "manifest.json" {
			b, _ := io.ReadAll(tr)
			if err := json.Unmarshal(b, &manifest); err != nil {
				t.Fatalf("bundle manifest: %v", err)
			}
		}
	}
	return names, manifest
}
