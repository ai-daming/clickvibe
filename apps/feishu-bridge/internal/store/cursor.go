package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Cursor returns the stored SSE last-event-id for a daemon node, or an
// empty string when no cursor exists yet.
func (s *Store) Cursor(ctx context.Context, nodeID string) (string, error) {
	if nodeID == "" {
		return "", errors.New("node id is required")
	}
	var cursor string
	err := s.db.QueryRowContext(ctx,
		"SELECT last_event_id FROM sse_cursors WHERE node_id=?", nodeID).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return cursor, nil
}

// SetCursor stores the SSE last-event-id for a daemon node. The value must
// be a NON-NEGATIVE decimal int64; snapshot rewinds (any smaller stored
// value) remain permitted. The persisted text is the canonical
// strconv.FormatInt form, so equivalent spellings never diverge. An empty
// string is invalid here (Cursor returns "" only for a missing row).
func (s *Store) SetCursor(ctx context.Context, nodeID, cursor string) error {
	if nodeID == "" {
		return errors.New("node id is required")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(cursor), 10, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("cursor %q must be a non-negative decimal int64 string", cursor)
	}
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO sse_cursors (node_id,last_event_id,updated_at) VALUES (?,?,?)"+
			" ON CONFLICT (node_id) DO UPDATE SET last_event_id=excluded.last_event_id, updated_at=excluded.updated_at",
		nodeID, strconv.FormatInt(n, 10), ms(s.now()))
	return err
}
