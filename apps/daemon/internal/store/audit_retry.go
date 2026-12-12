package store

// Durable audit redelivery substrate (issue #454). The once-only journal
// audit_comments already reserves a milestone identity before any POST; this
// substrate adds the durable attempt state the identity needs to survive a
// restart with its payload intact: one audit_attempts row per write stage,
// opened in the same transaction that claims the milestone, holding the
// sanitized evidence and routing metadata plus the progress bookkeeping
// (state, attempts, first failure, next attempt, bounded sanitized cause,
// phase). It never stores rendered Markdown, raw verdict text or raw
// diagnostics — the same privacy boundary as audit_events.
//
// Outcomes stay additive and crash-window safe:
//
//   - pending ("") — the claim committed but the write attempt's outcome is
//     unknown (crash between claim and POST, or an in-flight write). Due
//     immediately for reconciliation; the marker read-back gates any replay.
//   - deferred — a known failure (typed waitable or needs_human, or an
//     unclassified uncertain one) deferred the stage to next_attempt_at on
//     the configured schedule. Other milestones keep draining meanwhile.
//   - refused — a deterministic terminal outcome (conflicting evidence or a
//     deterministic 4xx): never retried or replayed; the row is retained as
//     the sanitized diagnostic tombstone beside the journal entry.
//   - settled — the write is confirmed delivered; the row is deleted and the
//     journal keeps the identity tombstone forever.
//
// Claims journaled by pre-30 binaries have no attempt rows and no retained
// payload; they stay terminal tombstones through the journal and are never
// fabricated here, so an old missing payload is never re-attempted.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Audit write stages. Each stage owns exactly one remote write of the
// milestone and its own conclusive read-back, so the native PR review and
// its companion issue comment stay independently durable: one successful
// write is never repeated, and a target read is never confused by the other
// stage's outcome.
const (
	// AuditStageComment is the issue comment write of a milestone.
	AuditStageComment = "comment"
	// AuditStageReview is the native PR review write of a review milestone.
	AuditStageReview = "review"
)

// Attempt states (additive transition vocabulary).
const (
	// AuditAttemptPending marks a claimed stage whose write outcome is
	// unknown. The empty value keeps fresh rows crash-window pending without
	// a second write at open time.
	AuditAttemptPending = ""
	// AuditAttemptDeferred marks a stage with a known failure, scheduled for
	// the read-back-gated retry at next_attempt_at.
	AuditAttemptDeferred = "deferred"
	// AuditAttemptRefused marks a deterministic terminal outcome. The row is
	// retained with its sanitized diagnostics and never selected again.
	AuditAttemptRefused = "refused"
)

// maxAuditAttemptCauseRunes bounds the persisted sanitized cause; the
// producer redacts and bounds it first, the store applies the shape
// defensively like every persisted diagnostic.
const maxAuditAttemptCauseRunes = 240

// maxAuditAttemptPhaseRunes bounds the persisted phase label. Producers send
// fixed vocabulary; the store rejects anything that could smuggle prose.
const maxAuditAttemptPhaseRunes = 64

// AuditAttempt is one durable write stage of a claimed milestone. The event
// columns mirror audit_events so reconciliation can rebuild the exact
// milestone and re-run the same preparation gates as the original dispatch.
type AuditAttempt struct {
	TaskID        string
	Key           string
	Stage         string
	Kind          string
	PRNumber      int
	HeadSHA       string
	Round         int64
	Decision      string
	Evidence      string
	Version       int
	State         string
	Attempts      int
	FirstFailedAt time.Time
	NextAttemptAt time.Time
	Cause         string
	Phase         string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Event rebuilds the milestone identity and payload the attempt retains, so
// reconciliation re-runs the same preparation and renderers as the original
// dispatch. The rebuilt event carries no queue id: the outbox row retired at
// claim time and the attempt row is the delivery vehicle now.
func (a AuditAttempt) Event() AuditEvent {
	return AuditEvent{
		TaskID: a.TaskID, Key: a.Key, Kind: a.Kind, PRNumber: a.PRNumber,
		HeadSHA: a.HeadSHA, Round: a.Round, Decision: a.Decision,
		Evidence: a.Evidence, Version: a.Version,
	}
}

// validAuditStage enforces the stage vocabulary: every milestone may carry a
// comment stage, and only a review milestone may carry the native review
// stage.
func validAuditStage(stage, kind string) error {
	switch stage {
	case AuditStageComment:
		return nil
	case AuditStageReview:
		if kind == AuditReview {
			return nil
		}
		return fmt.Errorf("audit attempt stage %q requires the %s kind", stage, AuditReview)
	default:
		return fmt.Errorf("invalid audit attempt stage %q", stage)
	}
}

const auditAttemptFields = `task_id,marker_key,stage,kind,pr_number,head_sha,round,decision,` +
	`evidence_json,version,state,attempts,next_attempt_at,first_failed_at,cause,phase,created_at,updated_at`

func readAuditAttempt(row rowScanner) (AuditAttempt, error) {
	var a AuditAttempt
	var next, first, createdAt, updatedAt int64
	err := row.Scan(&a.TaskID, &a.Key, &a.Stage, &a.Kind, &a.PRNumber, &a.HeadSHA,
		&a.Round, &a.Decision, &a.Evidence, &a.Version, &a.State, &a.Attempts,
		&next, &first, &a.Cause, &a.Phase, &createdAt, &updatedAt)
	a.NextAttemptAt, a.FirstFailedAt = fromNS(next), fromNS(first)
	a.CreatedAt, a.UpdatedAt = fromNS(createdAt), fromNS(updatedAt)
	return a, ifMissing(err)
}

// persistAttemptCause enforces the persisted diagnostic shape on the store
// side: the producer redacts and bounds, the store folds and caps
// defensively so any caller stays within the persisted bound. The phase is
// fixed vocabulary from the producer and is rejected, not normalized, when
// it could smuggle prose.
func persistAttemptCause(cause, phase string) (string, string, error) {
	if phase == "" || len([]rune(phase)) > maxAuditAttemptPhaseRunes || strings.ContainsFunc(phase, unicode.IsControl) {
		return "", "", errors.New("audit attempt phase must be a bounded single-line label")
	}
	return boundAttemptCause(cause), phase, nil
}

// boundAttemptCause folds control runes into single spaces and caps the
// cause at the shared single-line bound, the persisted shape every stored
// diagnostic keeps. Redaction remains the producer's duty.
func boundAttemptCause(cause string) string {
	line := strings.Join(strings.Fields(
		strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, cause)), " ")
	runes := []rune(line)
	if len(runes) <= maxAuditAttemptCauseRunes {
		return line
	}
	const marker = "…"
	keep := maxAuditAttemptCauseRunes - len([]rune(marker))
	head := keep * 2 / 3
	tail := keep - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:])
}

// OpenAuditAttempts opens the pending attempt rows for a milestone claimed
// in the caller's transaction, so the identity's payload and progress state
// commit or roll back together with the claim journal. Stages must be unique
// and within the vocabulary; an empty stage list opens nothing (the legacy
// retire-without-send path). A pending row is due for reconciliation
// immediately: between the claim commit and the write attempt lies a crash
// window no local state can rule out, so the read-back gates any replay.
func (t *Tx) OpenAuditAttempts(event AuditEvent, stages []string, now time.Time) error {
	if len(stages) == 0 {
		return nil
	}
	if err := event.validate(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(stages))
	for _, stage := range stages {
		if err := validAuditStage(stage, event.Kind); err != nil {
			return err
		}
		if seen[stage] {
			return fmt.Errorf("duplicate audit attempt stage %q", stage)
		}
		seen[stage] = true
	}
	for _, stage := range stages {
		if _, err := t.Exec(`INSERT INTO audit_attempts
			(task_id,marker_key,stage,kind,pr_number,head_sha,round,decision,evidence_json,version,
			 state,attempts,next_attempt_at,first_failed_at,cause,phase,created_at,updated_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,0,0,0,'','',?,?)`,
			event.TaskID, event.Key, stage, event.Kind, event.PRNumber, event.HeadSHA,
			event.Round, event.Decision, event.Evidence, event.Version,
			AuditAttemptPending, ns(now), ns(now)); err != nil {
			return err
		}
	}
	return nil
}

// auditAttemptsFor reads every attempt row of one milestone identity,
// review stage first, so a caller walks the stages in their delivery order.
func (t *Tx) auditAttemptsFor(taskID, key string) ([]AuditAttempt, error) {
	rows, err := t.Query(`SELECT `+auditAttemptFields+` FROM audit_attempts
		WHERE task_id=? AND marker_key=?
		ORDER BY CASE stage WHEN ? THEN 0 ELSE 1 END ASC, stage ASC`,
		taskID, key, AuditStageReview)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectAuditAttempts(rows)
}

// auditAttemptsDue reads up to limit attempts whose write attempt is due for
// reconciliation: pending rows (a claim whose outcome never became known)
// and deferred rows whose next attempt instant has passed. Refused rows are
// terminal and never selected. Review stages order before the companion
// comment stage of the same identity.
func (t *Tx) auditAttemptsDue(now time.Time, limit int) ([]AuditAttempt, error) {
	rows, err := t.Query(`SELECT `+auditAttemptFields+` FROM audit_attempts
		WHERE state<>? AND next_attempt_at<=?
		ORDER BY created_at ASC, CASE stage WHEN ? THEN 0 ELSE 1 END ASC, stage ASC
		LIMIT ?`,
		AuditAttemptRefused, ns(now), AuditStageReview, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectAuditAttempts(rows)
}

func collectAuditAttempts(rows *sql.Rows) ([]AuditAttempt, error) {
	var attempts []AuditAttempt
	for rows.Next() {
		attempt, err := readAuditAttempt(rows)
		if err != nil {
			return nil, err
		}
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}

// AuditStagePending reports whether the given stage of the identity still
// has an unfinished attempt row (pending or deferred). A settled row is
// deleted and a refused row is terminal; both read as not pending, so the
// companion stage's gate needs no second meaning for the empty state.
func (t *Tx) AuditStagePending(taskID, key, stage string) (bool, error) {
	var pending int
	err := t.QueryRow(`SELECT COUNT(*) FROM audit_attempts
		WHERE task_id=? AND marker_key=? AND stage=? AND state<>?`,
		taskID, key, stage, AuditAttemptRefused).Scan(&pending)
	return pending > 0, err
}

// SettleAuditAttempt deletes one attempt row whose write is confirmed
// delivered; the journal keeps the identity tombstone forever. Settling a
// missing row is idempotent success: the confirm path may race nothing, but
// a redelivery pass and a dispatcher completion must not fight over who
// records the same success.
func (t *Tx) SettleAuditAttempt(taskID, key, stage string) error {
	_, err := t.Exec(`DELETE FROM audit_attempts WHERE task_id=? AND marker_key=? AND stage=?`,
		taskID, key, stage)
	return err
}

// DeferAuditAttempt books one known failure of a write attempt inside the
// caller's transaction: the stage keeps its marker, counts the consumed
// attempt, records the bounded sanitized cause and phase, and schedules the
// read-back-gated retry at next. The first failure instant sticks for the
// stage's lifetime so the schedule and any observer see one episode.
func (t *Tx) DeferAuditAttempt(a AuditAttempt, cause, phase string, next, now time.Time) error {
	if err := a.identity(); err != nil {
		return err
	}
	cause, phase, err := persistAttemptCause(cause, phase)
	if err != nil {
		return err
	}
	if next.IsZero() || now.IsZero() {
		return errors.New("audit attempt deferral requires explicit next-attempt and booking instants")
	}
	attempts := a.Attempts + 1
	first := a.FirstFailedAt
	if first.IsZero() {
		first = now
	}
	result, err := t.Exec(`UPDATE audit_attempts SET
		state=?, attempts=?, next_attempt_at=?, first_failed_at=?, cause=?, phase=?, updated_at=?
		WHERE task_id=? AND marker_key=? AND stage=?`,
		AuditAttemptDeferred, attempts, ns(next), ns(first), cause, phase, ns(now),
		a.TaskID, a.Key, a.Stage)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		return ErrNotFound
	}
	return nil
}

// RefuseAuditAttempt records the deterministic terminal outcome inside the
// caller's transaction: the stage is never retried or replayed, the row is
// retained as the sanitized diagnostic tombstone beside the journal entry,
// and the consumed attempt is counted. Refusing an already-terminal row is
// idempotent: both bookkeeping writes land the same state.
func (t *Tx) RefuseAuditAttempt(a AuditAttempt, cause, phase string, now time.Time) error {
	if err := a.identity(); err != nil {
		return err
	}
	cause, phase, err := persistAttemptCause(cause, phase)
	if err != nil {
		return err
	}
	if now.IsZero() {
		return errors.New("audit attempt refusal requires an explicit booking instant")
	}
	attempts := a.Attempts + 1
	first := a.FirstFailedAt
	if first.IsZero() {
		first = now
	}
	_, err = t.Exec(`UPDATE audit_attempts SET
		state=?, attempts=?, next_attempt_at=0, first_failed_at=?, cause=?, phase=?, updated_at=?
		WHERE task_id=? AND marker_key=? AND stage=?`,
		AuditAttemptRefused, attempts, ns(first), cause, phase, ns(now),
		a.TaskID, a.Key, a.Stage)
	return err
}

// identity enforces the persisted key shape every outcome write addresses.
func (a AuditAttempt) identity() error {
	if a.TaskID == "" || a.Key == "" {
		return errors.New("audit attempt requires a task and marker identity")
	}
	return validAuditStage(a.Stage, a.Kind)
}

// DueAuditAttempts reads up to limit attempts due for reconciliation. limit
// must be positive.
func (s *Store) DueAuditAttempts(ctx context.Context, now time.Time, limit int) ([]AuditAttempt, error) {
	if limit < 1 {
		return nil, errors.New("audit attempt limit must be positive")
	}
	var attempts []AuditAttempt
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		attempts, err = tx.auditAttemptsDue(now, limit)
		return err
	})
	return attempts, err
}

// AuditAttemptsFor reads every attempt row of one milestone identity.
func (s *Store) AuditAttemptsFor(ctx context.Context, taskID, key string) ([]AuditAttempt, error) {
	var attempts []AuditAttempt
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		attempts, err = tx.auditAttemptsFor(taskID, key)
		return err
	})
	return attempts, err
}

// AuditStagePending reads whether one stage of the identity is still
// unfinished; a settled row is deleted and a refused row is terminal.
func (s *Store) AuditStagePending(ctx context.Context, taskID, key, stage string) (bool, error) {
	var pending bool
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		pending, err = tx.AuditStagePending(taskID, key, stage)
		return err
	})
	return pending, err
}

// SettleAuditAttempt confirms one stage's write delivered in its own
// transaction.
func (s *Store) SettleAuditAttempt(ctx context.Context, taskID, key, stage string) error {
	return s.Change(ctx, func(tx *Tx) error {
		return tx.SettleAuditAttempt(taskID, key, stage)
	})
}

// DeferAuditAttempt books one known failure in its own transaction.
func (s *Store) DeferAuditAttempt(ctx context.Context, a AuditAttempt, cause, phase string, next, now time.Time) error {
	return s.Change(ctx, func(tx *Tx) error {
		return tx.DeferAuditAttempt(a, cause, phase, next, now)
	})
}

// RefuseAuditAttempt records one deterministic terminal outcome in its own
// transaction.
func (s *Store) RefuseAuditAttempt(ctx context.Context, a AuditAttempt, cause, phase string, now time.Time) error {
	return s.Change(ctx, func(tx *Tx) error {
		return tx.RefuseAuditAttempt(a, cause, phase, now)
	})
}
