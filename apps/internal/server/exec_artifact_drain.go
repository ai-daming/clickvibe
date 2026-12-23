package server

// The old claim's drain re-send path (#820). A claim whose lease is gone —
// revoked, expired past its tick, or superseded by a successor — still
// carries spooled delivery material the Server never acknowledged, and the
// drain re-sends it under the original claim key and event IDs. The event
// log already attributes such late events through the surviving origin
// record; the artifact upload path was the gap: both its current-claim
// checks refused every PUT, so evidence the formal approval registered as
// pending could never be filled. The origin resolves the issue again, and
// the upload is accepted only when it is exactly the material the issue's
// persisted formal approval bound: an entry of the approval's Basis.Pending
// (matching event and digest), or one of the specific originals the bound
// JournalKind summary's Files cite. Nothing else passes, no lease is
// renewed or resurrected, and no business progress changes: the upload
// writes the same content and pending flag a live claim would have, so the
// drain's own acknowledgement event clears it as usual.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// drainOrigin re-resolves a stale claim's issue through the origin record.
// The origin is written at claim time and survives lease revocation; a
// claim that never owned work, or whose project no longer exists, stays
// stale.
func (s *Server) drainOrigin(key string) (p.Project, string, error) {
	b, err := os.ReadFile(filepath.Join(s.root, "origins", hash(key)))
	if err != nil {
		return p.Project{}, "", ErrStale
	}
	var o origin
	if json.Unmarshal(b, &o) != nil {
		return p.Project{}, "", ErrStale
	}
	pr, ok := s.projects[o.Project]
	if !ok {
		return p.Project{}, "", ErrStale
	}
	return pr, o.Issue, nil
}

// verifyDrainEvidence accepts a draining claim's PUT only when it delivers
// exactly one bound piece: an entry of a recorded formal approval's
// Basis.Pending whose event anchor and content digest both match the
// upload — or, for a pending review entry anchored on an archived
// JournalKind summary, one of the concrete originals that summary's Files
// cite. Anything else is refused.
func (s *Server) verifyDrainEvidence(ctx context.Context, j p.Job, claim, kind, digest, id string) error {
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	evID := p.ArchiveEventID(claim, id)
	for i := range d.Rounds {
		r := d.Rounds[i]
		if r.Decision != "approve" || r.Basis == nil {
			continue
		}
		for _, item := range r.Basis.Pending {
			if drainItemMatch(item, kind, digest, evID) {
				return nil
			}
			// A review entry binds the journal summary whose Files cite
			// the review originals. The summary's standing event ID is the
			// identity's "summary" member, never an original's rel-derived
			// ID, so the entry's own anchor locates the summary — the
			// upload's event ID cannot match it. Only an original-kind upload
			// can be an original the summary cites; other kinds cannot
			// smuggle the original through another material family. The
			// original passes only when that summary binds its digest and was
			// recorded under this claim's own session.
			if item.Kind == p.EvidenceKindReview && kind == p.OriginalKind {
				ok, err := s.drainSummaryOriginal(j, claim, item.Event, digest)
				if err != nil {
					return err
				}
				if ok {
					return nil
				}
			}
		}
	}
	return errors.New("no pending entry binds this upload")
}

// drainItemMatch compares one pending ledger entry against an artifact PUT:
// the event anchor is mandatory and must equal the upload's archived event
// ID — the claim key and authored event ID together tie the upload to the
// exact registration, so a digest alone never admits another claim's bytes
// and an event alone never admits a digest the ledger does not bind. The
// material family must map onto the upload kind, and a bound digest must
// match exactly; an entry without a recorded digest binds no content.
func drainItemMatch(item p.EvidenceItem, kind, digest, evID string) bool {
	if item.Event == "" || item.Event != evID {
		return false
	}
	switch item.Kind {
	case p.OriginalKind:
		return kind == p.OriginalKind && item.Digest != "" && item.Digest == digest
	case p.EvidenceKindArtifact:
		return kind == "artifact" && item.Digest != "" && item.Digest == digest
	default:
		// A review-material entry is never delivered through an artifact
		// upload; it admits originals only through its journal summary's
		// own Files list.
		return false
	}
}

// drainSummaryOriginal reports whether one archived JournalKind summary —
// located by the ledger entry's own anchor — cites the digest in its Files
// list, and only when the summary event was archived under the draining
// claim's own session: another claim cannot borrow this approval's review
// evidence by re-sending the same bytes. A summary that is not archived,
// unattributed, or whose body does not parse binds nothing.
func (s *Server) drainSummaryOriginal(j p.Job, claim, anchor, digest string) (bool, error) {
	if anchor == "" {
		return false, nil
	}
	b, err := os.ReadFile(filepath.Join(s.logdir(j.Project.Name, j.Issue.ID), anchor+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var ev p.Event
	if json.Unmarshal(b, &ev) != nil || ev.Kind != p.JournalKind || ev.Text == "" {
		return false, nil
	}
	if ev.Session == "" || ev.Session != p.RunSession(claim) {
		return false, nil
	}
	var sum p.JournalSummary
	if json.Unmarshal([]byte(ev.Text), &sum) != nil {
		return false, nil
	}
	for _, f := range sum.Files {
		if f.Digest == digest {
			return true, nil
		}
	}
	return false, nil
}
