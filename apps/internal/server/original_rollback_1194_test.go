package server

// Issue #1194 rollback boundary: the private-byte fact of an admin-only
// original rides the manifest's mandatory version check (version 2), not
// a free-standing field. A Server that predates the marker decodes with
// permissive json.Unmarshal and would silently ignore a visibility field
// on a version-1 manifest, serving already-accepted private payloads to
// ordinary callers after a rollback. This test drives the real current
// HTTP private ingress, then answers the persisted manifest against the
// exact baseline reader (fa193342) — copied verbatim below, clearly
// labeled, sources cited — to prove that reader now fails closed on the
// private form while every ordinary original stays readable to it.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacyOriginalManifestValid1194 is the verbatim baseline
// OriginalManifest.Valid from fa193342
// (apps/internal/protocol/original.go, receiver rewritten as a free
// function because a method cannot be added to the protocol package
// from this test): permissive of everything except version, compression
// shape, digest shapes and contiguous ranges. It has no visibility
// clause — the marker did not exist on that baseline — so the boundary
// it does enforce is the version check.
func legacyOriginalManifestValid1194(m *p.OriginalManifest) error {
	if m.Version != 1 {
		return fmt.Errorf("unsupported original manifest version %d", m.Version)
	}
	if m.Compression != "" && m.Compression != p.OriginalCompressionZstd {
		return fmt.Errorf("unsupported original compression %q", m.Compression)
	}
	if !p.ArtifactDigest(m.Digest) {
		return fmt.Errorf("original digest is not a lowercase 64-hex digest")
	}
	var off int64
	for i, seg := range m.Segments {
		if seg.Index != i || seg.Offset != off || seg.Size < 0 || !p.ArtifactDigest(seg.Digest) {
			return fmt.Errorf("original segment %d is out of range or misdescribed", i)
		}
		if seg.Stored < 0 {
			return fmt.Errorf("original segment %d records a negative stored size", i)
		}
		if m.Compression == p.OriginalCompressionZstd && seg.Stored <= 0 {
			return fmt.Errorf("compressed original segment %d records no stored size", i)
		}
		if m.Compression == "" && seg.Stored != 0 && seg.Stored != seg.Size {
			return fmt.Errorf("raw original segment %d records %d stored bytes for %d original bytes", i, seg.Stored, seg.Size)
		}
		off += seg.Size
	}
	if off != m.Size {
		return fmt.Errorf("original segments cover %d bytes, manifest says %d", off, m.Size)
	}
	return nil
}

// legacyOpenOriginalManifest1194 is the verbatim baseline
// openOriginalManifest from fa193342
// (apps/internal/server/original.go, receiver-free: that baseline had no
// receiver either, and Safe is the same helper): a permissive
// json.Unmarshal into the manifest followed by the baseline Valid. This
// is the reader a rolled-back Server restarts with over an existing
// archive.
func legacyOpenOriginalManifest1194(adir, digest string) (p.OriginalManifest, error) {
	var m p.OriginalManifest
	dir := filepath.Join(adir, p.OriginalsRoot, digest)
	info, err := os.Lstat(dir)
	if err != nil {
		return m, err
	}
	if !info.IsDir() {
		return m, errors.New("original directory is not a managed directory")
	}
	b, err := os.ReadFile(filepath.Join(dir, p.OriginalManifestName))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("original manifest is corrupt: %s", Safe(err))
	}
	if err := legacyOriginalManifestValid1194(&m); err != nil {
		return m, err
	}
	if m.Digest != digest {
		return m, errors.New("original manifest does not name this digest")
	}
	return m, nil
}

// A private original ingested through the real HTTP ingress persists
// version 2 plus the admin marker in its on-disk manifest; the verbatim
// baseline reader fails closed on exactly that manifest, and the same
// reader still accepts an ordinary original ingested side by side.
func Test1194RollbackPrivateManifestFailsClosedOnBaselineReader(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	claim, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, c := bound1194Client(t, s, claim)
	adir := s.artifactDir(claim.Project.Name, claim.Issue.ID)

	// The actual current ingress: a node client PUT with the private
	// transport kind over HTTP.
	digest, _, body := bound1194PrivateOriginal(t, s, claim, c, "rollback")

	// The persisted manifest carries the private form: version 2 with
	// the admin marker, one durable boundary with the bytes.
	pm := vis1194Manifest(t, s, claim.Project.Name, claim.Issue.ID, digest)
	if pm.Version != 2 || pm.Visibility != p.OriginalVisibilityAdmin {
		t.Fatalf("private manifest is not the version-2 form: %+v", pm)
	}

	// The exact baseline reader must fail closed: its own mandatory
	// version check rejects the manifest, so serveOriginal never
	// reassembles the private bytes after a rollback.
	if m, err := legacyOpenOriginalManifest1194(adir, digest); err == nil {
		t.Fatalf("baseline reader served a private original: %+v", m)
	} else if !strings.Contains(err.Error(), "unsupported original manifest version") {
		t.Fatalf("baseline reader failed for the wrong reason: %v", err)
	}

	// An ordinary original ingested through the same ingress stays on
	// version 1 with no visibility fact and remains readable to the
	// baseline reader and to every current surface.
	ordBody := "ordinary rollback companion " + digest
	ordDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(ordBody)))
	pub := p.Event{Kind: p.OriginalKind, ID: "sel-bound-rollback-ord", Session: p.RunSession(claim.Claim), Agent: "dev", Role: "worker"}
	if dg, err := c.ArchiveArtifact(t.Context(), pub, strings.NewReader(ordBody), ""); err != nil || dg != ordDigest {
		t.Fatalf("public archive: %s %v", dg, err)
	}
	om := vis1194Manifest(t, s, claim.Project.Name, claim.Issue.ID, ordDigest)
	if om.Version != 1 || om.Visibility != "" {
		t.Fatalf("ordinary manifest is not the legacy version-1 form: %+v", om)
	}
	lm, err := legacyOpenOriginalManifest1194(adir, ordDigest)
	if err != nil {
		t.Fatalf("baseline reader lost an ordinary original: %v", err)
	}
	if lm.Digest != ordDigest || lm.Size != int64(len(ordBody)) {
		t.Fatalf("baseline reader misread the ordinary original: %+v", lm)
	}

	// The current authorized usage is intact on the same archive: the
	// ordinary original downloads to an ordinary caller, the private one
	// answers not-found and the admin gets the exact bytes.
	if got := vis1194ConsoleGet(s, claim.Project.Name, claim.Issue.ID, ordDigest, false); got.Code != 200 || got.Body.String() != ordBody {
		t.Fatalf("ordinary download: %d %q", got.Code, got.Body.String())
	}
	if got := vis1194ConsoleGet(s, claim.Project.Name, claim.Issue.ID, digest, false); got.Code != 404 {
		t.Fatalf("ordinary caller read a private original: %d", got.Code)
	}
	if got := vis1194ConsoleGet(s, claim.Project.Name, claim.Issue.ID, digest, true); got.Code != 200 || got.Body.String() != body {
		t.Fatalf("admin download: %d %q", got.Code, got.Body.String())
	}
}
