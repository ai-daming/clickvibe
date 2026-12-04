package store

import (
	"context"
	"database/sql"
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

// AuditDelivery is one durably pending audit milestone: the minimal routing
// identity plus the final, already-sanitized comment body, persisted before
// any POST attempt so an accepted review or confirmed merge milestone
// survives dispatcher queue saturation and a daemon restart. It carries no
// verdict structure, private reply, transcript, or credential material —
// Body is exactly the bounded text the publisher posts, nothing more.
type AuditDelivery struct {
	ID          int64
	TaskID      string
	Repo        string
	IssueNumber int
	Kind        string
	MarkerKey   string
	Body        string
	CreatedAt   time.Time
}

const auditDeliveryColumns = `id, task_id, repo, issue_number, kind, marker_key, body, created_at`

// EnqueueAuditDelivery durably records one pending audit milestone before
// any POST attempt. It returns the stored row id (> 0) only when a new
// pending row was inserted: a milestone whose attempt journal already holds
// a claim (an earlier uncertain POST) or that is already pending is silently
// skipped, so enqueue can never set up a second POST for the same milestone
// key. Only the duplicate (task_id, marker_key) conflict is skipped; every
// other constraint violation (foreign key, NOT NULL) surfaces as an error.
func (s *Store) EnqueueAuditDelivery(ctx context.Context, delivery AuditDelivery) (int64, bool, error) {
	var (
		id       int64
		inserted bool
	)
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		id, inserted, err = tx.EnqueueAuditDelivery(delivery)
		return err
	})
	return id, inserted, err
}

// EnqueueAuditDelivery is the transaction form of Store.EnqueueAuditDelivery.
func (tx *Tx) EnqueueAuditDelivery(delivery AuditDelivery) (int64, bool, error) {
	claimed, err := tx.AuditMarkerClaimed(delivery.TaskID, delivery.MarkerKey)
	if err != nil || claimed {
		return 0, false, err // already attempted: never enqueue a second POST
	}
	result, err := tx.Exec(`INSERT INTO audit_pending(task_id, repo, issue_number, kind, marker_key, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(task_id, marker_key) DO NOTHING`,
		delivery.TaskID, delivery.Repo, delivery.IssueNumber, delivery.Kind, delivery.MarkerKey,
		delivery.Body, ns(time.Now().UTC()))
	if err != nil {
		return 0, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if rows != 1 {
		return 0, false, nil // already pending: never a second POST
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// ClaimAuditDelivery atomically transitions one pending milestone to
// claimed: it reads the pending row, records the shared attempt-journal
// claim for (task, key), and retires the pending row in one SQLite
// transaction, immediately before the single POST. The returned bool is true
// only for the caller that won the claim and may POST. A missing row returns
// (zero, false, nil): the milestone was already delivered through a
// duplicate queue entry. A lost claim — the journal already holds the key
// from an earlier uncertain attempt — still retires the stale pending row
// (an attempted milestone never waits for delivery again) and keeps the
// claim: neither outcome is ever re-POSTed.
func (s *Store) ClaimAuditDelivery(ctx context.Context, id int64) (AuditDelivery, bool, error) {
	var (
		delivery AuditDelivery
		claimed  bool
	)
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		delivery, claimed, err = tx.ClaimAuditDelivery(id)
		return err
	})
	return delivery, claimed, err
}

// ClaimAuditDelivery is the transaction form of Store.ClaimAuditDelivery.
func (tx *Tx) ClaimAuditDelivery(id int64) (AuditDelivery, bool, error) {
	var delivery AuditDelivery
	var created int64
	err := tx.QueryRow(`SELECT `+auditDeliveryColumns+` FROM audit_pending WHERE id=?`, id).
		Scan(&delivery.ID, &delivery.TaskID, &delivery.Repo, &delivery.IssueNumber,
			&delivery.Kind, &delivery.MarkerKey, &delivery.Body, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditDelivery{}, false, nil // already delivered via a duplicate entry
	}
	if err != nil {
		return AuditDelivery{}, false, err
	}
	delivery.CreatedAt = fromNS(created)
	claimed, err := tx.ClaimAuditMarker(delivery.TaskID, delivery.MarkerKey)
	if err != nil {
		return AuditDelivery{}, false, err
	}
	// The pending row retires with the claim either way: a won claim means
	// the POST is next, a lost claim means the milestone was attempted
	// before. No path unclaims, so uncertain outcomes stay once-only.
	if _, err := tx.Exec(`DELETE FROM audit_pending WHERE id=?`, id); err != nil {
		return AuditDelivery{}, false, err
	}
	return delivery, claimed, nil
}

// RetireAuditDelivery removes one pending milestone without recording an
// attempt, for rows that can never be routed (unknown repo configuration,
// broken identity). Nothing was claimed or posted; the caller logs the loss
// explicitly, and a restarted daemon will not retry the row.
func (s *Store) RetireAuditDelivery(ctx context.Context, id int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM audit_pending WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// PendingAuditDeliveries returns up to limit pending milestones in FIFO
// (insertion) order without claiming them: the dispatcher hands them to its
// worker while the claim stays atomic with the POST, so a crash between the
// scan and the claim leaves every row recoverable.
func (s *Store) PendingAuditDeliveries(ctx context.Context, limit int64) ([]AuditDelivery, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+auditDeliveryColumns+` FROM audit_pending ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deliveries := make([]AuditDelivery, 0, limit)
	for rows.Next() {
		var delivery AuditDelivery
		var created int64
		if err := rows.Scan(&delivery.ID, &delivery.TaskID, &delivery.Repo, &delivery.IssueNumber,
			&delivery.Kind, &delivery.MarkerKey, &delivery.Body, &created); err != nil {
			return nil, err
		}
		delivery.CreatedAt = fromNS(created)
		deliveries = append(deliveries, delivery)
	}
	return deliveries, rows.Err()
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
