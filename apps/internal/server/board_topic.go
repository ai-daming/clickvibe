package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	boardTopicDefaultTTL = 24 * time.Hour
	boardTopicMaxTTL     = 48 * time.Hour
	boardTopicMaxText    = 65536
)

func boardTopicTTL(hours *float64) (time.Duration, error) {
	if hours == nil {
		return boardTopicDefaultTTL, nil
	}
	h := *hours
	if math.IsNaN(h) || math.IsInf(h, 0) || h <= 0 || h > 48 {
		return 0, fmt.Errorf("%w: board topic ttl must be greater than 0 and at most 48 hours", os.ErrInvalid)
	}
	ttl := time.Duration(h * float64(time.Hour))
	if ttl <= 0 || ttl > boardTopicMaxTTL {
		return 0, fmt.Errorf("%w: board topic ttl must be greater than 0 and at most 48 hours", os.ErrInvalid)
	}
	return ttl, nil
}

// CreateBoardTopic publishes a human-authored project topic with a bounded
// pin lifetime. The topic belongs only to a hosted project and to the board
// archive; it never enters scheduling, tickets, approvals, or Team wakeups.
// The pin and archive records live in two files, so the pin is persisted
// first and the archive record is published last. A failed pin write leaves
// no archive record; a failed archive write restores the prior pins, and any
// residual pin from a failed rollback or an interrupted write names no
// archived post and therefore stays invisible to every reader.
func (s *Server) CreateBoardTopic(_ context.Context, req protocol.BoardTopicRequest) (protocol.Post, error) {
	if !s.board {
		return protocol.Post{}, fmt.Errorf("%w: board disabled", os.ErrInvalid)
	}
	if strings.TrimSpace(req.Project) == "" {
		return protocol.Post{}, fmt.Errorf("%w: board topic project required", os.ErrInvalid)
	}
	if _, hosted := s.projects[req.Project]; !hosted {
		return protocol.Post{}, fmt.Errorf("%w: project not hosted", os.ErrNotExist)
	}
	if strings.TrimSpace(req.Text) == "" || len(req.Text) > boardTopicMaxText {
		return protocol.Post{}, fmt.Errorf("%w: invalid board topic text", os.ErrInvalid)
	}
	ttl, err := boardTopicTTL(req.TTLHours)
	if err != nil {
		return protocol.Post{}, err
	}

	s.archive.Lock()
	defer s.archive.Unlock()
	b, err := s.loadBoard()
	if err != nil {
		return protocol.Post{}, fmt.Errorf("load board: %s", Safe(err))
	}
	id := hash("human-topic", token())
	for {
		if _, exists := b.visible[id]; !exists {
			break
		}
		id = hash("human-topic", token())
	}
	at := s.now().UTC()
	stamp := at.Format(time.RFC3339Nano)
	v := protocol.Post{
		BoardRequest: protocol.BoardRequest{
			ID:    id,
			Agent: "human",
			Role:  "human",
			Op:    "post",
			Text:  req.Text,
		},
		Time:    stamp,
		Project: req.Project,
	}
	rec := boardRecord{Post: v}
	boardDir := filepath.Join(s.root, "board")
	if err := os.MkdirAll(boardDir, 0o700); err != nil {
		return protocol.Post{}, fmt.Errorf("persist board topic: %s", Safe(err))
	}
	pinsPath := s.boardPinsPath()
	_, statErr := os.Stat(pinsPath)
	pinsExisted := !errors.Is(statErr, os.ErrNotExist)
	next := maps.Clone(b.pins)
	next[id] = boardPinRecord{PinnedAt: stamp, ExpiresAt: at.Add(ttl).Format(time.RFC3339Nano)}
	if err := s.atomicWrite(pinsPath, next); err != nil {
		return protocol.Post{}, fmt.Errorf("persist board pins for topic: %s", Safe(err))
	}
	path := recordPath(boardDir, id)
	if err := s.atomicWrite(path, rec); err != nil {
		var rollbackErr error
		if pinsExisted {
			rollbackErr = s.atomicWrite(pinsPath, b.pins)
		} else if rmErr := os.Remove(pinsPath); !errors.Is(rmErr, os.ErrNotExist) {
			rollbackErr = rmErr
		}
		if rollbackErr != nil {
			return protocol.Post{}, fmt.Errorf("persist board topic: %s (rollback board pins failed: %s)", Safe(err), Safe(rollbackErr))
		}
		return protocol.Post{}, fmt.Errorf("persist board topic: %s", Safe(err))
	}
	b.pins = next
	b.now = at
	return b.rendered(&rec), nil
}
