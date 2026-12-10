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

// Add admits a client input exactly once and applies its transition atomically.
func (s *Service) Add(ctx context.Context, owner, id string, in Input) (Session, error) {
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
				return store.ErrConflict
			}
			session = r.snapshot().Session
			return nil
		}
		// Every accepted input leaves its deduplication key, including actions
		// and channel callbacks which do not produce transcript entries.
		if len(r.Seen) >= 512 {
			return ErrInvalid
		}
		if err := applyInput(&r, &row, in, owner == ""); err != nil {
			return err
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
