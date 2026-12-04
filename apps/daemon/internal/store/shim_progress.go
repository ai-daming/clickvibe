package store

import "context"

// Legacy runs and actor turns share the run ID allocator. Commit the cursor
// with its corresponding progress update and SSE event so replay never
// publishes the same event again, including two events in one raw frame.
func (s *Store) recordProgressAt(ctx context.Context, runID int64, seq uint64, index uint32, write func(*Tx) error) error {
	return s.Change(ctx, func(tx *Tx) error {
		if seq == 0 {
			return write(tx)
		}
		result, err := tx.Exec(`INSERT INTO shim_progress(run_id,seq,frame_index) VALUES (?,?,?)
			ON CONFLICT(run_id) DO UPDATE SET seq=excluded.seq,frame_index=excluded.frame_index
			WHERE excluded.seq > seq OR (excluded.seq = seq AND excluded.frame_index > frame_index)`,
			runID, seq, index)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		return write(tx)
	})
}
