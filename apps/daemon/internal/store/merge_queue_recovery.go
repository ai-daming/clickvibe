package store

import (
	"context"
	"errors"
)

// ManagedMergeQueueLane returns the configured target that already owns an
// exact approved daemon task, or an empty string when it has never queued.
func (s *Store) ManagedMergeQueueLane(ctx context.Context, taskID, head string) (string, error) {
	var lane string
	err := s.db.QueryRowContext(ctx, `SELECT lane FROM merge_queue
		WHERE managed=1 AND task_id=? AND head=? ORDER BY seq LIMIT 1`, taskID, head).Scan(&lane)
	if errors.Is(ifMissing(err), ErrNotFound) {
		return "", nil
	}
	return lane, err
}
