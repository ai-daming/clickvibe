package node

// The #820 recovery contract's Runner half. The mandatory-evidence
// checklist a new approval records is read here, from the one state the
// Runner actually owns: the durable pending spool. An entry still in the
// spool is material whose archive is unconfirmed — the Server never
// acknowledged it — so recovery names it missing rather than trusting a
// description. Everything the spool no longer holds was acknowledged, and
// the drain or a replacement client re-sends surviving entries under the
// same event IDs, so filling the gap never duplicates an upload or a
// publish: the Server deduplicates by event ID and content digest, and an
// already-archived piece is only re-verified, never re-produced.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// PendingEvidence implements protocol.PendingEvidenceReader. It first
// makes one best-effort attempt to complete what the spool still holds —
// re-sending surviving entries under their original event IDs, so a
// retry only ever fills an unconfirmed archive — and then reports the
// entries that remain unconfirmed as the pending-evidence snapshot. An
// empty spool is a collected empty checklist: nothing is left to produce,
// and the caller records exactly that instead of re-deriving the list per
// retry.
//
// The fill never waits to reconnect or repeats a request: this snapshot
// is collected while a review conclusion is being recorded, and under a
// sustained outage the caller's deadline must stay available for that
// record. The durable spool and the normal drain retry the surviving
// entries later.
//
// A fill failure that leaves the outcome unknown is not a snapshot
// failure: the entries stay durably pending and the snapshot names them,
// because an original whose archive is unconfirmed is never claimed as
// saved. Only a refusal before the write (a revoked claim) aborts the
// snapshot — no basis is recorded under a claim the Server no longer
// honours.
func (c *Client) PendingEvidence(ctx context.Context) ([]p.EvidenceItem, error) {
	c.logs.Lock()
	defer c.logs.Unlock()
	if err := c.sendLogs(ctx, false); err != nil {
		if errors.Is(err, ErrRevoked) {
			return nil, err
		}
		// The spool is durable and the drain retries it under the same
		// IDs; the visible gap is the snapshot itself, not a warning.
		c.bgLog.Warn("evidence fill pending", "err", c.localFailure(err))
	}
	return c.pendingEvidenceLocked()
}

// pendingEvidenceLocked reads the spool's unconfirmed delivery material.
// Ordinary collaboration events are not material and stay out of the
// checklist; a material entry the Runner cannot even describe is a loud
// failure, never a silent drop.
func (c *Client) pendingEvidenceLocked() ([]p.EvidenceItem, error) {
	files, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, err
	}
	items := make([]p.EvidenceItem, 0)
	seen := make(map[string]bool)
	for _, f := range files {
		if !pendingEntry(f.Name()) {
			continue
		}
		path := filepath.Join(c.dir, f.Name())
		publish := strings.HasSuffix(f.Name(), pendingArtifactSuffix)
		record := path
		if publish {
			if !f.IsDir() {
				return nil, errors.New("invalid pending artifact entry")
			}
			record = filepath.Join(path, "event.json")
		}
		var ev p.Event
		if err := load(record, &ev); err != nil {
			return nil, fmt.Errorf("pending evidence %s: %w", f.Name(), err)
		}
		var kind string
		switch ev.Kind {
		case p.OriginalKind:
			kind = p.OriginalKind
		case "artifact":
			kind = p.EvidenceKindArtifact
		default:
			// Ordinary collaboration events are not delivery material; the
			// same event shape in a publish entry is residue no producer
			// wrote, and is never silently dropped.
			if publish {
				return nil, fmt.Errorf("pending evidence %s: kind %q is not delivery material", f.Name(), ev.Kind)
			}
			continue
		}
		item := p.EvidenceItem{
			Event:  p.ArchiveEventID(c.key, ev.ID),
			Kind:   kind,
			Digest: ev.To,
		}
		switch {
		case publish && uploadedReceipt(filepath.Join(path, artifactUploaded)):
			item.Note = "content archived, archive event unconfirmed"
		case kind == p.OriginalKind:
			item.Note = "original upload pending"
		default:
			item.Note = "archive unconfirmed"
		}
		if err := item.Valid(); err != nil {
			return nil, fmt.Errorf("pending evidence %s: %w", f.Name(), err)
		}
		// The same material logged twice — a retry, or the journal handoff
		// and the run both spooling it — is one missing piece, reported once.
		if seen[item.Key()] {
			continue
		}
		seen[item.Key()] = true
		items = append(items, item)
	}
	return items, nil
}

// uploadedReceipt reports a complete content-upload receipt: the marker
// uploadArtifact writes only after the Server accepted the verified bytes.
func uploadedReceipt(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == 0
}
