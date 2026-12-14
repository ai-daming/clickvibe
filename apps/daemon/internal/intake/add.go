package intake

import (
	"context"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// validPlatformAnchor bounds the optional Feishu message anchors carried on
// the wire; they are opaque platform identifiers and never carry whitespace
// or control characters.
func validPlatformAnchor(id string) bool {
	return len(id) <= maxIDLen && !strings.ContainsFunc(id, func(ch rune) bool {
		return unicode.IsControl(ch) || unicode.IsSpace(ch)
	})
}

// legacyDeliveryEnrichment reports whether in is an already-recorded legacy
// delivery receipt re-reported by an upgraded bridge: a kind "delivered" input
// whose payload is byte-identical to the recorded receipt except for the
// platform prompt anchor now being populated. Re-hashing the input without the
// anchor against the stored digest proves the match, so adopting the anchor
// cannot alter any other field of the recorded callback. The stored digest
// stays the legacy one, which keeps redelivery of either shape an idempotent
// replay while the ordinary same-ID conflict stays exact for every other
// payload change.
func legacyDeliveryEnrichment(in Input, prior string) bool {
	if in.Kind != "delivered" || in.DeliveredMessageID == "" {
		return false
	}
	legacy := in
	legacy.DeliveredMessageID = ""
	return digest(legacy) == prior
}

// adoptDeliveryAnchor fills the prompt anchor of the still-current offer from
// an authentic re-report of its own recorded legacy receipt. A stale receipt
// can never attach to another offer or replace the active anchor: the offer
// must still be the one the receipt confirmed and free of recorded anchor
// evidence. It returns false when there is nothing adoptable, leaving a
// repeat an idempotent replay of the recorded state.
func (r *record) adoptDeliveryAnchor(in Input) bool {
	if r.DeliveryID == "" || r.DeliveryID != in.DeliveryID || r.DeliveredMessageID != "" {
		return false
	}
	switch r.Status {
	case statusAwaitingConfirmation, statusAwaitingDuplicate, statusAwaitingPreflight,
		statusProcessing, statusRetrying, statusPaused, statusCollecting:
		r.DeliveredMessageID = in.DeliveredMessageID
		return true
	}
	return false
}

// Add admits a client input exactly once and applies its transition atomically.
func (s *Service) Add(ctx context.Context, owner, id string, in Input) (Session, error) {
	if len(in.PublishMaterialIDs) > 0 && in.Kind != "confirm" {
		return Session{}, ErrInvalid
	}
	if in.ID == "" || len(in.ID) > maxIDLen || strings.ContainsAny(in.ID, " \t\r\n") || !inputKinds[in.Kind] {
		return Session{}, ErrInvalid
	}
	if !validPlatformAnchor(in.ParentMessageID) || !validPlatformAnchor(in.DeliveredMessageID) {
		return Session{}, ErrInvalid
	}
	if in.Kind == "message" {
		if err := validateMessage(in); err != nil {
			return Session{}, err
		}
	} else if len(in.Attachments) != 0 || len(in.Text) > maxTextBytes {
		return Session{}, ErrInvalid
	}
	if owner != "" {
		in.Actor = owner
	}
	d := digest(in)
	var session Session
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		row, err := tx.Intake(id)
		if err != nil {
			return err
		}
		if owner != "" && row.Owner != owner {
			return store.ErrNotFound
		}
		if owner == "" && row.Owner != "" {
			return store.ErrNotFound
		}
		r, err := unpack(row)
		if err != nil {
			return err
		}
		if prior, ok := r.Seen[in.ID]; ok {
			if prior != d {
				// Compatibility with the bridge upgrade, narrowly bound: only an
				// authentic re-report of the recorded legacy delivery receipt
				// with its prompt anchor added passes here. The receipt never
				// re-authorizes anything; it may only fill the anchor of the
				// offer it already confirmed. Any other payload change stays the
				// ordinary same-ID conflict.
				if !legacyDeliveryEnrichment(in, prior) {
					return store.ErrConflict
				}
				if r.adoptDeliveryAnchor(in) {
					if err := pack(&row, r); err != nil {
						return err
					}
					if err := tx.SaveIntake(row); err != nil {
						return err
					}
				}
			}
			session = r.snapshot().Session
			return nil
		}
		// Every accepted input leaves its deduplication key, including actions
		// and channel callbacks which do not produce transcript entries.
		if len(r.Seen) >= 512 {
			return ErrInvalid
		}
		if len(in.Attachments) > 0 {
			if r.Origin == nil {
				return ErrInvalid
			}
			if err := bindMaterialRefs(tx, row, *r.Origin, &in); err != nil {
				return err
			}
		}
		if r.SpecEnabled && in.Kind == "message" && (r.Writing || r.Status == statusWriteUnknown) && r.WritePhase == writeIssue {
			if err := r.bufferSupplement(in, d, owner); err != nil {
				return err
			}
			if err := pack(&row, r); err != nil {
				return err
			}
			session = r.snapshot().Session
			return tx.SaveIntake(row)
		}
		previousIssue := r.IssueKey
		if r.SpecEnabled && r.IssueKey != "" && (in.Kind == "message" || in.Kind == "approve_issue_edit") {
			if err := s.routeSupplement(ctx, tx, &r, in, owner); err != nil {
				return err
			}
		} else if err := applyInput(&r, &row, in, owner == ""); err != nil {
			return err
		}
		if in.Kind == "binding_conflict" && r.SpecEnabled && previousIssue != "" && r.IssueKey == "" {
			if err := tx.ReleaseUnboundSpec(previousIssue, id); err != nil {
				return err
			}
		}
		r.Seen[in.ID] = d
		if err := pack(&row, r); err != nil {
			return err
		}
		if err := tx.SaveIntake(row); err != nil {
			return err
		}
		session = r.snapshot().Session
		return nil
	})
	return session, err
}
