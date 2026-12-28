package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boardPinRecord persists admin-curated pin state outside the immutable
// board/*.json post archive, so pin updates never rewrite or risk damaging
// historical post entries.
type boardPinRecord struct {
	PinnedAt string `json:"pinned_at"`
	// ExpiresAt is optional: absent records keep the legacy permanent pin
	// behavior, while human topics persist a bounded expiry here.
	ExpiresAt string `json:"expires_at,omitempty"`
}

func (s *Server) boardPinsPath() string {
	return filepath.Join(s.root, "board_pins.json")
}

func (s *Server) loadBoardPins() (map[string]boardPinRecord, error) {
	data, err := os.ReadFile(s.boardPinsPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]boardPinRecord{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read board pins: %w", err)
	}
	var pins map[string]boardPinRecord
	if err := json.Unmarshal(data, &pins); err != nil {
		return nil, fmt.Errorf("parse board pins: %w", err)
	}
	if pins == nil {
		return nil, errors.New("parse board pins: expected object")
	}
	return pins, nil
}

// PinPost sets or clears the admin pin on one currently visible board post.
// Nonexistent and unhosted-project IDs return os.ErrNotExist identically so
// visibility never becomes an existence oracle. A human topic is created
// with its bounded pin already set: it can only be unpinned, never renewed
// or promoted to a permanent pin. Persistence uses atomicWrite on
// board_pins.json; a failed write leaves prior pin state and board posts
// untouched.
func (s *Server) PinPost(_ context.Context, id string, pinned bool) (p.Post, error) {
	if !p.ValidBoardPostID(id) {
		return p.Post{}, errors.New("invalid board post id")
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	b, err := s.loadBoard()
	if err != nil {
		return p.Post{}, fmt.Errorf("load board: %s", Safe(err))
	}
	idx, ok := b.visible[id]
	if !ok {
		return p.Post{}, os.ErrNotExist
	}
	if pinned && b.rows[idx].Role == "human" {
		return p.Post{}, fmt.Errorf("%w: human topics cannot be pinned or renewed", os.ErrPermission)
	}
	_, hasRecord := b.pins[id]
	if !pinned && !hasRecord {
		return b.rendered(&b.rows[idx]), nil
	}
	if pinned && hasRecord && b.pinActive(b.pins[id]) {
		return b.rendered(&b.rows[idx]), nil
	}
	next := maps.Clone(b.pins)
	if pinned {
		next[id] = boardPinRecord{PinnedAt: s.now().UTC().Format(time.RFC3339Nano)}
	} else {
		delete(next, id)
	}
	if err := s.atomicWrite(s.boardPinsPath(), next); err != nil {
		return p.Post{}, fmt.Errorf("persist board pins: %s", Safe(err))
	}
	b.pins = next
	return b.rendered(&b.rows[idx]), nil
}
