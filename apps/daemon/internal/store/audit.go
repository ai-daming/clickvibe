package store

import (
	"context"
	"time"
)

// ClaimAuditMarker durably claims the audit milestone identified by key for
// taskID before its single comment POST. It returns true only for the call
// that wins the claim; any later call for the same (task, key) — including
// from a restarted daemon after an uncertain POST outcome — returns false so
// each milestone comment is attempted exactly once. Only a duplicate
// (task_id, marker_key) conflict is skipped; every other constraint violation
// (foreign key, NOT NULL) surfaces as an error instead of being silently
// swallowed. The claim is intentionally never released: the journal records
// attempts, not successes. The journal is internal to the audit bypass and is
// never read by API or scheduling paths.
func (s *Store) ClaimAuditMarker(ctx context.Context, taskID, key string) (bool, error) {
	var claimed bool
	err := s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`INSERT INTO audit_comments(task_id, marker_key, claimed_at)
			VALUES (?, ?, ?) ON CONFLICT(task_id, marker_key) DO NOTHING`, taskID, key, ns(time.Now().UTC()))
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		claimed = rows == 1
		return nil
	})
	return claimed, err
}
