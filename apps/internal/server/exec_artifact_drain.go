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
// Basis.Pending whose anchors match the upload's archived event ID, material
// kind and content digest — or, for a pending entry anchored on an archived
// JournalKind summary, one of the concrete originals that summary's Files
// cite. Anything else is refused.
func (s *Server) verifyDrainEvidence(ctx context.Context, j p.Job, claim, kind, digest, rel, id string) error {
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
			// The summary itself is bound; the upload is one of the
			// concrete originals it names. The relative path of an
			// original PUT is already tied to its digest.
			if item.Event == evID && kind == p.OriginalKind {
				files, err := s.drainJournalOriginals(j.Project, j.Issue.ID, evID)
				if err != nil {
					return err
				}
				if files != nil && files[digest] {
					return nil
				}
			}
		}
	}
	return errors.New("no pending entry binds this upload")
}

// drainItemMatch compares one pending ledger entry against an artifact PUT:
// the material family must map onto the upload kind, and each anchor the
// entry carries must match the upload's digest and archived event ID.
func drainItemMatch(item p.EvidenceItem, kind, digest, evID string) bool {
	switch item.Kind {
	case p.OriginalKind:
		// An original is bound only by its manifest digest: an entry that
		// does not carry the digest never matches directly — it can admit
		// material only through the journal summary's own Files list.
		if kind != p.OriginalKind || item.Digest == "" || item.Digest != digest {
			return false
		}
	case p.EvidenceKindArtifact:
		if kind != "artifact" {
			return false
		}
	default:
		// A review-material entry is never delivered through an artifact
		// upload.
		return false
	}
	if item.Digest != "" && item.Digest != digest {
		return false
	}
	return item.Event == "" || item.Event == evID
}

// drainJournalOriginals reads one archived JournalKind summary and returns
// the digests its Files cite. A summary that is not archived, or whose body
// does not parse, binds nothing.
func (s *Server) drainJournalOriginals(pr p.Project, issue, evID string) (map[string]bool, error) {
	b, err := os.ReadFile(filepath.Join(s.logdir(pr.Name, issue), evID+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ev p.Event
	if json.Unmarshal(b, &ev) != nil || ev.Kind != p.JournalKind || ev.Text == "" {
		return nil, nil
	}
	var sum p.JournalSummary
	if json.Unmarshal([]byte(ev.Text), &sum) != nil {
		return nil, nil
	}
	files := make(map[string]bool, len(sum.Files))
	for _, f := range sum.Files {
		files[f.Digest] = true
	}
	return files, nil
}
