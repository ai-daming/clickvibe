package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeEventFixture writes one archived event file into the issue's log
// archive, so an evidence item's anchor resolves (or deliberately does
// not). It returns the anchor the item must carry.
func writeEventFixture(t *testing.T, s *Server, issueID string, ev p.Event) string {
	t.Helper()
	anchor := digest64(t, ev.ID)
	if err := os.MkdirAll(s.logdir("demo", issueID), 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.logdir("demo", issueID), anchor+".json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	return anchor
}

// summaryEvent builds a JournalKind archived event whose body is the given
// summary, as the journal handoff archives it.
func summaryEvent(id string, summary p.JournalSummary) p.Event {
	body, err := json.Marshal(summary)
	if err != nil {
		panic(err)
	}
	return p.Event{Agent: "reviewer", Role: "reviewer", Kind: p.JournalKind, ID: id, Text: string(body)}
}

// An event-only artifact entry — no content digest, only the anchor
// event — must refuse when the anchor event is not archived: the event is
// the only proof the material exists, never a silent pass.
func TestEventOnlyArtifactRequiresItsEvent(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	issue := f.issues[0].ID
	item := p.EvidenceItem{Kind: p.EvidenceKindArtifact, Event: digest64(t, "missing-anchor")}
	err := s.confirmedEvidence(t.Context(), p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: issue}}, item)
	if err == nil || !strings.Contains(err.Error(), "not archived") {
		t.Fatalf("event-only artifact passed without its anchor event: %v", err)
	}
	// Once the anchor event is archived and names archived content, the
	// entry confirms — and the content must really be there.
	digest := contentFixture(t, s, issue, "event-only-artifact")
	anchor := writeEventFixture(t, s, issue, p.Event{Kind: "artifact", ID: "event-only-artifact", To: digest})
	item.Event = anchor
	j := p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: issue}}
	if err := s.confirmedEvidence(t.Context(), j, item); err != nil {
		t.Fatalf("archived event-only artifact refused: %v", err)
	}
	// An archived anchor whose content never landed still refuses.
	item.Event = writeEventFixture(t, s, issue, p.Event{Kind: "artifact", ID: "event-only-hollow", To: digest64(t, "never-uploaded")})
	if err := s.confirmedEvidence(t.Context(), j, item); err == nil {
		t.Fatal("event-only artifact passed over content missing from the archive")
	}
}

// An entry carrying both content digest and anchor event — what the
// Runner registers while "content archived, archive event unconfirmed" —
// confirms only once both halves exist: the archived content alone
// without its event is a named gap, and the event alone without its
// content is equally one. A digest-only entry (no event) keeps its
// content-only confirmation.
func TestDigestAndEventEntriesConfirmInTwoPhases(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	issue := f.issues[0].ID
	j := p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: issue}}
	anchorID := "two-phase-original"
	anchor := digest64(t, anchorID)

	// Original: content archived, event not yet — refuse.
	odigest := digest64(t, "two-phase-original-content")
	originalFixture(t, s, "two-phase-original-content", issue, odigest, []byte("original bytes"))
	item := p.EvidenceItem{Kind: p.OriginalKind, Digest: odigest, Event: anchor}
	err := s.confirmedEvidence(t.Context(), j, item)
	if err == nil || !strings.Contains(err.Error(), "missing its archive event") {
		t.Fatalf("original passed on content alone, event unarchived: %v", err)
	}
	// Event lands: the double-field original confirms.
	writeEventFixture(t, s, issue, p.Event{Kind: p.OriginalKind, ID: anchorID, To: odigest})
	if err := s.confirmedEvidence(t.Context(), j, item); err != nil {
		t.Fatalf("double-field original refused after both halves landed: %v", err)
	}

	// Artifact: content archived, event not yet — refuse; event lands —
	// confirm; content gone again — refuse.
	adigest := contentFixture(t, s, issue, "two-phase-artifact")
	artAnchor := digest64(t, "two-phase-artifact-event")
	aItem := p.EvidenceItem{Kind: p.EvidenceKindArtifact, Digest: adigest, Event: artAnchor}
	if err := s.confirmedEvidence(t.Context(), j, aItem); err == nil || !strings.Contains(err.Error(), "missing its archive event") {
		t.Fatalf("artifact passed on content alone, event unarchived: %v", err)
	}
	writeEventFixture(t, s, issue, p.Event{Kind: "artifact", ID: "two-phase-artifact-event", To: adigest})
	if err := s.confirmedEvidence(t.Context(), j, aItem); err != nil {
		t.Fatalf("double-field artifact refused after both halves landed: %v", err)
	}

	// A digest-only entry still confirms on its content, no event needed.
	if err := s.confirmedEvidence(t.Context(), j, p.EvidenceItem{Kind: p.EvidenceKindArtifact, Digest: adigest}); err != nil {
		t.Fatalf("digest-only artifact refused: %v", err)
	}
}

// An original entry is confirmed by its manifest plus every segment the
// manifest describes, actually present at its recorded size. A manifest
// alone, a missing segment or a truncated segment is a named gap.
func TestOriginalRequiresSegmentsOnDisk(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	issue := f.issues[0].ID
	digest := digest64(t, "segmented-original")
	j := p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: issue}}
	item := p.EvidenceItem{Kind: p.OriginalKind, Digest: digest}
	originalFixture(t, s, "segmented-original", issue, digest, []byte("original bytes"))
	if err := s.confirmedEvidence(t.Context(), j, item); err != nil {
		t.Fatalf("complete original refused: %v", err)
	}
	adir := s.artifactDir("demo", issue)
	seg := filepath.Join(adir, p.OriginalsRoot, digest, p.OriginalSegmentFile(0))
	// A missing segment behind a present manifest is not preservation.
	if err := os.Remove(seg); err != nil {
		t.Fatal(err)
	}
	err := s.confirmedEvidence(t.Context(), j, item)
	if err == nil || !strings.Contains(err.Error(), "segment 0 is missing") {
		t.Fatalf("manifest without segments passed: %v", err)
	}
	// A truncated segment is equally a gap.
	originalFixture(t, s, "segmented-original", issue, digest, []byte("original bytes"))
	if err := os.Truncate(seg, 3); err != nil {
		t.Fatal(err)
	}
	err = s.confirmedEvidence(t.Context(), j, item)
	if err == nil || !strings.Contains(err.Error(), "stored bytes") {
		t.Fatalf("truncated segment passed: %v", err)
	}
	// The same checks gate a journal summary's Files originals.
	summary := p.JournalSummary{Version: 1, Outcome: "ok", Files: []p.JournalEntry{{Rel: "model_out", Digest: digest, Size: int64(len("original bytes"))}}}
	anchor := writeEventFixture(t, s, issue, summaryEvent("summary-of-truncated", summary))
	rItem := p.EvidenceItem{Kind: p.EvidenceKindReview, Event: anchor}
	err = s.confirmedEvidence(t.Context(), j, rItem)
	if err == nil || !strings.Contains(err.Error(), "not fully archived") {
		t.Fatalf("summary over a truncated original passed: %v", err)
	}
}

// A review-evidence entry's journal summary is never confirmed by its
// presence alone: an empty Files list, a misdescribed entry or a size
// mismatch with the stored original is a named gap.
func TestJournalSummaryMustDescribeItsOriginals(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	issue := f.issues[0].ID
	j := p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: issue}}
	outDigest := digest64(t, "summary-out")
	originalFixture(t, s, "summary-out", issue, outDigest, []byte("model output"))

	empty := writeEventFixture(t, s, issue, summaryEvent("summary-empty", p.JournalSummary{Version: 1, Outcome: "ok"}))
	err := s.confirmedEvidence(t.Context(), j, p.EvidenceItem{Kind: p.EvidenceKindReview, Event: empty})
	if err == nil || !strings.Contains(err.Error(), "names no archived files") {
		t.Fatalf("empty journal summary passed: %v", err)
	}

	bad := writeEventFixture(t, s, issue, summaryEvent("summary-bad-digest", p.JournalSummary{Version: 1, Files: []p.JournalEntry{{Rel: "model_out", Digest: "nothex"}}}))
	err = s.confirmedEvidence(t.Context(), j, p.EvidenceItem{Kind: p.EvidenceKindReview, Event: bad})
	if err == nil || !strings.Contains(err.Error(), "content digest") {
		t.Fatalf("summary with a malformed digest passed: %v", err)
	}

	mislabeled := writeEventFixture(t, s, issue, summaryEvent("summary-size", p.JournalSummary{Version: 1, Files: []p.JournalEntry{{Rel: "model_out", Digest: outDigest, Size: 999}}}))
	err = s.confirmedEvidence(t.Context(), j, p.EvidenceItem{Kind: p.EvidenceKindReview, Event: mislabeled})
	if err == nil || !strings.Contains(err.Error(), "the summary says 999") {
		t.Fatalf("summary with a mismatched size passed: %v", err)
	}

	ok := writeEventFixture(t, s, issue, summaryEvent("summary-ok", p.JournalSummary{Version: 1, Outcome: "ok", Files: []p.JournalEntry{{Rel: "model_out", Digest: outDigest, Size: int64(len("model output"))}}}))
	if err := s.confirmedEvidence(t.Context(), j, p.EvidenceItem{Kind: p.EvidenceKindReview, Event: ok}); err != nil {
		t.Fatalf("faithful summary refused: %v", err)
	}
}

// verifyApprovalEvidence re-checks every pending entry an approval
// collected, not only the review ones: a basis whose original or artifact
// entry is not archived refuses every delivery path on that approval,
// and confirms once the material lands.
func TestVerifyApprovalEvidenceCoversEveryKind(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	issue := f.issues[0].ID
	j := p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: issue}}
	outDigest := digest64(t, "approval-review-out")
	originalFixture(t, s, "approval-review-out", issue, outDigest, []byte("review output"))
	summary := p.JournalSummary{Version: 1, Outcome: "ok", Files: []p.JournalEntry{{Rel: "model_out", Digest: outDigest, Size: int64(len("review output"))}}}
	anchor := writeEventFixture(t, s, issue, summaryEvent("approval-summary", summary))

	rec := p.Review{Basis: &p.ReviewBasis{Pending: []p.EvidenceItem{
		{Kind: p.EvidenceKindReview, Event: anchor},
		{Kind: p.OriginalKind, Digest: digest64(t, "approval-original")},
	}}}
	err := s.verifyApprovalEvidence(t.Context(), j, rec)
	if err == nil || !strings.Contains(err.Error(), "not archived yet") {
		t.Fatalf("approval evidence passed over a missing original: %v", err)
	}
	originalFixture(t, s, "approval-original", issue, digest64(t, "approval-original"), []byte("the original"))
	if err := s.verifyApprovalEvidence(t.Context(), j, rec); err != nil {
		t.Fatalf("complete approval evidence refused: %v", err)
	}
}
