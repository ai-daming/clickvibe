package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A revoked claim's drain PUT is refused unless the upload is exactly the
// delivery evidence the issue's persisted formal approval bound (#820).
func TestDrainClaimUploadsBoundEvidence(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	h := acc639Handler(t, s)

	report := "drained acceptance report"
	reportDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(report)))
	original := strings.Repeat("drained journal original\n", 100)
	originalDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(original)))
	stray := "stray bytes the approval never bound"
	strayDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(stray)))

	// The formal approval binds the report, one directly registered
	// original and a journal summary; the summary's Files cite a further
	// original the drain still owes. The summary and the original carry
	// genuinely distinct standing event IDs, exactly as the journal derives
	// them: the summary hashes the identity's \"summary\" member, the
	// original hashes its spool-relative name.
	sumID, origID := "jrnl-5f2e00000000000000000001", "jrnl-5f2e00000000000000000002"
	sum := p.JournalSummary{Version: 1, Session: p.RunSession(j.Claim), Files: []p.JournalEntry{{Rel: "journal.log", Digest: originalDigest, Size: int64(len(original))}}}
	sumText, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: sumID, Kind: p.JournalKind, Agent: "dev", Role: "worker",
		Session: p.RunSession(j.Claim), Text: string(sumText)}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Rounds = append(d.Rounds, p.Review{Round: 1, Decision: "approve", Head: j.Head, Base: j.Base, Digest: j.Digest,
		Basis: &p.ReviewBasis{Pending: []p.EvidenceItem{
			{Event: p.ArchiveEventID(j.Claim, "report-obj"), Kind: p.EvidenceKindArtifact, Digest: reportDigest},
			{Event: p.ArchiveEventID(j.Claim, origID), Kind: p.OriginalKind, Digest: originalDigest},
			{Event: p.ArchiveEventID(j.Claim, sumID), Kind: p.EvidenceKindReview},
		}}})
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}

	drainPut := func(kind, digest, rel, event, body string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, artifactRequest(http.MethodPut, kind, digest, rel, event, j.Claim, strings.NewReader(body)))
		return w.Code
	}

	// Revoke the claim: the drain path takes over.
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}

	// Unbound material is refused even from the original claim.
	if code := drainPut("artifact", strayDigest, "report", "report-obj", stray); code != http.StatusConflict {
		t.Fatalf("unbound artifact drain: HTTP %d", code)
	}
	if code := drainPut("artifact", reportDigest, "report", "other-event", report); code != http.StatusConflict {
		t.Fatalf("wrong event anchor: HTTP %d", code)
	}
	if code := drainPut(p.OriginalKind, strayDigest, p.OriginalRel(strayDigest), origID, stray); code != http.StatusConflict {
		t.Fatalf("unbound original drain: HTTP %d", code)
	}
	// Admission binds content, not the upload's event ID: an original
	// carrying the summary's own standing ID is still the bound content —
	// the drain's real acknowledgement travels under the original's own
	// rel-derived ID, never the summary's.
	if code := drainPut(p.OriginalKind, originalDigest, p.OriginalRel(originalDigest), sumID, original); code != http.StatusOK {
		t.Fatalf("summary-anchored original drain: HTTP %d", code)
	}
	// Another claim of the same issue cannot borrow the approval's bound
	// evidence: the summary's session names the original claim.
	borrow, err := s.Claim(t.Context())
	if err != nil || borrow.Claim == "" {
		t.Fatalf("second claim: %v", err)
	}
	if err := s.dropLease(borrow.Claim); err != nil {
		t.Fatal(err)
	}
	ph := acc639Handler(t, s)
	borrowPut := func(kind, digest, rel, event, body string) int {
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, artifactRequest(http.MethodPut, kind, digest, rel, event, borrow.Claim, strings.NewReader(body)))
		return w.Code
	}
	if code := borrowPut(p.OriginalKind, originalDigest, p.OriginalRel(originalDigest), origID, original); code != http.StatusConflict {
		t.Fatalf("borrowing claim drain: HTTP %d", code)
	}
	bw := httptest.NewRecorder()
	ph.ServeHTTP(bw, artifactRequest(http.MethodPut, "artifact", reportDigest, "report", "report-obj", borrow.Claim, strings.NewReader(report)))
	if bw.Code != http.StatusConflict {
		t.Fatalf("borrowing artifact drain: HTTP %d", bw.Code)
	}
	// An unknown claim has no origin and stays stale.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, artifactRequest(http.MethodPut, "artifact", reportDigest, "report", "report-obj", strings.Repeat("f", 48), strings.NewReader(report)))
	if w.Code != http.StatusConflict {
		t.Fatalf("unknown claim: HTTP %d", w.Code)
	}

	// The bound report uploads; both registered originals upload too — the
	// directly bound one by its own event anchor and digest, the summary's
	// through its Files list under its own rel-derived event ID.
	if code := drainPut("artifact", reportDigest, "report", "report-obj", report); code != http.StatusOK {
		t.Fatalf("bound artifact drain: HTTP %d", code)
	}
	if code := drainPut(p.OriginalKind, originalDigest, p.OriginalRel(originalDigest), origID, original); code != http.StatusOK {
		t.Fatalf("journal-bound original drain: HTTP %d", code)
	}

	adir := s.artifactDir(pr.Name, j.Issue.ID)
	if raw, err := os.ReadFile(filepath.Join(adir, reportDigest)); err != nil || string(raw) != report {
		t.Fatalf("report content: %q %v", raw, err)
	}
	if m, err := openOriginalManifest(adir, originalDigest); err != nil || m.Size != int64(len(original)) {
		t.Fatalf("original manifest: %+v %v", m, err)
	} else if f, err := s.verifyAndStageOriginal(adir, m); err != nil {
		t.Fatalf("original content: %v", err)
	} else {
		defer os.Remove(f.Name())
		raw, err := io.ReadAll(f)
		if err != nil || string(raw) != original {
			t.Fatalf("original content: %q %v", raw, err)
		}
	}
	session := p.RunSession(j.Claim)
	if !flagExists(adir, reportDigest, "report", session, "report-obj") {
		t.Fatal("report pending flag missing")
	}
	if !flagExists(adir, originalDigest, p.OriginalRel(originalDigest), session, origID) {
		t.Fatal("original pending flag missing")
	}

	// The drain's acknowledgement event clears the pending flag, exactly
	// as for a live claim.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "report-obj", Kind: "artifact", To: reportDigest,
		Text: "report", Session: session, Agent: "dev", Role: "worker"}); err != nil {
		t.Fatal(err)
	}
	if flagExists(adir, reportDigest, "report", session, "report-obj") {
		t.Fatal("acknowledgement did not clear the pending flag")
	}

	// A new claim on the same issue sees the recovered material: the
	// delivery keeps the archived bytes without re-producing them.
	if _, err := s.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A pending artifact entry without a recorded digest binds no content: the
// drain cannot fill it with arbitrary bytes under the right anchor, and a
// summary-anchored review entry admits an original only through an
// original-kind upload, never through an artifact path.
func TestDrainClaimRefusesUnboundArtifactAndMisfiledOriginal(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	h := acc639Handler(t, s)

	original := strings.Repeat("bound journal original\n", 100)
	originalDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(original)))
	arbitrary := "bytes no ledger entry ever bound"
	arbitraryDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(arbitrary)))

	sumID, origID := "jrnl-5f2e00000000000000000011", "jrnl-5f2e00000000000000000012"
	sum := p.JournalSummary{Version: 1, Session: p.RunSession(j.Claim), Files: []p.JournalEntry{{Rel: "journal.log", Digest: originalDigest, Size: int64(len(original))}}}
	sumText, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: sumID, Kind: p.JournalKind, Agent: "dev", Role: "worker",
		Session: p.RunSession(j.Claim), Text: string(sumText)}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Rounds = append(d.Rounds, p.Review{Round: 1, Decision: "approve", Head: j.Head, Base: j.Base, Digest: j.Digest,
		Basis: &p.ReviewBasis{Pending: []p.EvidenceItem{
			{Event: p.ArchiveEventID(j.Claim, "loose-obj"), Kind: p.EvidenceKindArtifact},
			{Event: p.ArchiveEventID(j.Claim, sumID), Kind: p.EvidenceKindReview},
		}}})
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}

	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	put := func(kind, digest, rel, event, body string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, artifactRequest(http.MethodPut, kind, digest, rel, event, j.Claim, strings.NewReader(body)))
		return w.Code
	}

	// The digest-less artifact entry accepts no content at all, even under
	// its own exact anchor and claim.
	if code := put("artifact", arbitraryDigest, "loose", "loose-obj", arbitrary); code != http.StatusConflict {
		t.Fatalf("digest-less artifact entry accepted arbitrary content: HTTP %d", code)
	}
	if code := put("artifact", originalDigest, "loose", "loose-obj", original); code != http.StatusConflict {
		t.Fatalf("digest-less artifact entry accepted bound content: HTTP %d", code)
	}

	// The review entry's summary cites the original, but an original-kind
	// path is required: pushing the original bytes through an artifact
	// path is refused even though anchor and digest match the summary.
	if code := put("artifact", originalDigest, "loose", "loose-obj", original); code != http.StatusConflict {
		t.Fatalf("original misfiled as artifact: HTTP %d", code)
	}

	// The legitimate path still fills the summary's original.
	if code := put(p.OriginalKind, originalDigest, p.OriginalRel(originalDigest), origID, original); code != http.StatusOK {
		t.Fatalf("summary-bound original drain: HTTP %d", code)
	}
}

// An expired (not yet ticked) claim may also fill bound evidence, and the
// fill never renews or resurrects the lease.
func TestDrainClaimExpiredFillsWithoutRenewal(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	h := acc639Handler(t, s)
	body := "expired claim's bound report"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Rounds = append(d.Rounds, p.Review{Round: 1, Decision: "approve", Head: j.Head, Base: j.Base, Digest: j.Digest,
		Basis: &p.ReviewBasis{Pending: []p.EvidenceItem{
			{Event: p.ArchiveEventID(j.Claim, "ev"), Kind: p.EvidenceKindArtifact, Digest: digest},
		}}})
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Second)
	s.leases.Unlock()

	w := httptest.NewRecorder()
	h.ServeHTTP(w, artifactRequest(http.MethodPut, "artifact", digest, "report", "ev", j.Claim, strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("expired claim bound fill: HTTP %d %s", w.Code, w.Body)
	}
	s.leases.Lock()
	l := s.active[j.Claim]
	expired := l == nil || l.Released || !s.now().Before(l.Until)
	s.leases.Unlock()
	if !expired {
		t.Fatal("drain fill renewed the lease")
	}
}
