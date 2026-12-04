package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// githubCommentRef is the attention external-ref key the GitHub comment
// feedback channel (internal/hitl) records on an attention to mark its chosen
// notification: the sentinel "attempted" while the prompt POST outcome is
// uncertain, or the bound comment ID once confirmed. The reconcile audit
// claim recognizes both shapes, so a notification chosen before this journal
// existed still suppresses a duplicate audit note.
const githubCommentRef = "github_comment"

// reconcileRequiredKind is the attention kind opened for every paused
// reconcile_required milestone (internal/hitl KindReconcileRequired).
const reconcileRequiredKind = "reconcile_required"

// reconcileAuditKey is the shared audit journal key for one reconcile pause.
// It must stay identical to the marker key the audit publisher renders for
// reconcile milestones (internal/audit renderReconcile); the store cannot
// import that package, so the identity is enforced by tests on both sides.
func reconcileAuditKey(revision int64) string {
	return fmt.Sprintf("reconcile/rev=%d", revision)
}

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
		var err error
		claimed, err = tx.ClaimAuditMarker(taskID, key)
		return err
	})
	return claimed, err
}

// ClaimAuditMarker inserts the durable audit journal row inside the caller's
// transaction so a channel claim can share one atomic commit with its own
// bookkeeping (for example the HITL attempted comment ref).
func (tx *Tx) ClaimAuditMarker(taskID, key string) (bool, error) {
	result, err := tx.Exec(`INSERT INTO audit_comments(task_id, marker_key, claimed_at)
		VALUES (?, ?, ?) ON CONFLICT(task_id, marker_key) DO NOTHING`, taskID, key, ns(time.Now().UTC()))
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// AuditMarkerClaimed reports whether the durable journal already holds a
// claim for (taskID, key). The transaction form lets the HITL comment claim
// verify the shared key in the same transaction that records its attempted
// ref, so the audit note and the HITL prompt can never both fire.
func (s *Store) AuditMarkerClaimed(ctx context.Context, taskID, key string) (bool, error) {
	var claimed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_comments
		WHERE task_id=? AND marker_key=?)`, taskID, key).Scan(&claimed)
	return claimed, err
}

// AuditMarkerClaimed is the transaction form of Store.AuditMarkerClaimed.
func (tx *Tx) AuditMarkerClaimed(taskID, key string) (bool, error) {
	var claimed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM audit_comments
		WHERE task_id=? AND marker_key=?)`, taskID, key).Scan(&claimed)
	return claimed, err
}

// ClaimReconcileAuditComment claims the paused-for-reconciliation audit note
// for one open reconcile attention: taskID plus the attention revision share
// one atomic claim with the HITL comment channel, so the same pause can never
// surface as two GitHub comments — no matter in which order comment feedback
// was enabled, whether an earlier POST outcome stayed uncertain, or whether
// the audit path and the HITL path race. In one transaction it verifies the
// pause is still the live open attention at exactly this revision (which also
// covers async runner dispatch after the pause commit), recognizes a legacy
// or current HITL notification — the attempted sentinel or a bound comment
// ref — as an existing notification, and only then inserts the journal row.
// Every refusal returns (false, nil) so the caller silently skips instead of
// posting; the claim is never released, and only a non-duplicate constraint
// violation surfaces as an error.
func (s *Store) ClaimReconcileAuditComment(ctx context.Context, taskID string, revision int64) (bool, error) {
	var claimed bool
	err := s.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Task(taskID); err != nil {
			return err // unknown task identity: surface instead of swallowing
		}
		attention, err := tx.OpenAttention(taskID)
		if errors.Is(err, ErrNotFound) {
			return nil // the pause is no longer live: nothing to publish
		}
		if err != nil {
			return err
		}
		if attention.Kind != reconcileRequiredKind || attention.Revision != revision {
			return nil // superseded: the open attention moved past this pause
		}
		if attention.ExternalRefs[githubCommentRef] != "" {
			return nil // a HITL notification was already chosen for this pause
		}
		claimed, err = tx.ClaimAuditMarker(taskID, reconcileAuditKey(revision))
		return err
	})
	return claimed, err
}
