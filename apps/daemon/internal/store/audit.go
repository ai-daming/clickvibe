package store

// Durable enforcement boundary for outbound audit milestones (issue #224
// design reset). The outbox table audit_events holds exactly what the
// daemon may durably know about a milestone it accepted for publication:
// identity metadata (task, marker key, kind, PR number, strict SHA, round,
// decision) plus an optional versioned evidence document that the producer
// already sanitized through the outbound privacy envelope. It never stores
// rendered Markdown, comment bodies, raw verdict text, or raw causes, so
// nothing private can ride a milestone row to GitHub.
//
// Delivery is gated by the shared once-only journal audit_comments
// (task_id, marker_key, claimed_at), kept byte-compatible with the legacy
// schema: claiming an event journals its marker identity and retires the
// row in ONE transaction, so a claimed or uncertain milestone can never be
// re-delivered after a restart — the journal holds the identity even when
// the POST outcome was unknown. Enqueue refuses identities that the journal
// already holds, so migration and reopen paths cannot enqueue a stale
// attempted key.
//
// Renderer contract (renderers parse, the store only enforces structure):
// Version 0 (legacy, migrated) or an unrecognized version means the row
// carries no trusted provenance — render static-only content and never any
// stored body (there is none to render). Version AuditEventVersion rows may
// parse Evidence as their documented JSON document.
//
// This file must not import the internal/audit package: audit.Privacy
// imports store, and the boundary stays one-directional (audit produces
// already-sanitized evidence; store persists and gates it).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
)

// Milestone kinds. Each kind owns exactly one marker identity shape:
//
//	review     review/run=N
//	merge      merge/pr=N:head=SHA
//	reconcile  reconcile/rev=N
const (
	AuditReview    = "review"
	AuditMerge     = "merge"
	AuditReconcile = "reconcile"
)

// Review decision vocabulary accepted on AuditEvent.Decision ("" otherwise).
// These mirror the reviewer's closed decision tokens; free-form verdict text
// never crosses this boundary.
const (
	AuditApprove         = "APPROVE"
	AuditChangesRequired = "CHANGES_REQUIRED"
	AuditWait            = "WAIT"
)

// AuditEventVersion is the evidence schema version stamped on current outbox
// rows. Migrated legacy rows carry version 0; renderers treat any absent or
// unknown version as static-only.
const AuditEventVersion = 1

// Bounds. The outbox has no global pending cap: a sustained milestone
// backlog must never discard valid accepted milestones, so admission is
// bounded per event instead (maxAuditEvidenceRunes below) and the dispatcher
// drains in bounded per-claim batches (LIMIT 1 per claim, caller-supplied
// limits on reads).
const (
	// maxAuditEvidenceRunes bounds one evidence document; the producer
	// sanitizes content before enqueueing, and the store additionally
	// refuses anything that cannot be bounded or parsed as one JSON object.
	maxAuditEvidenceRunes = 8192
)

// Attention/ref vocabulary shared with the HITL channels. The reconcile
// claim validates the exact open attention kind, and the delivery paths
// coordinate through one external-ref key so the HITL receiver and the audit
// dispatcher can never double-post the same prompt: whoever delivers first
// marks the attention attempted, the other path stands down.
const (
	// AttentionCommentRef is the attentions.external_refs key recording the
	// GitHub comment that carries a prompt ("attempted" before the outcome
	// is known, the comment id after success).
	AttentionCommentRef = "github_comment"
	// AttentionRefAttempted is the sentinel ref value meaning a delivery was
	// attempted but its outcome is not yet known.
	AttentionRefAttempted = "attempted"
	// AttentionReconcile is the attention kind a reconcile milestone must
	// match (exact revision and kind) to be claimable.
	AttentionReconcile = "reconcile_required"
)

// AuditEvent is one durable outbound milestone: routing metadata plus an
// optional versioned, already-sanitized evidence document. Fields not
// applicable to the marker identity stay zero and are validated against the
// Key so a row can never contradict its own identity.
type AuditEvent struct {
	ID       int64
	TaskID   string
	Key      string
	Kind     string
	PRNumber int
	HeadSHA  string
	Round    int64
	Decision string
	Evidence string
	Version  int
}

// auditMarkerPattern matches the shared marker identities. The merge head
// accepts 40-hex lowercase or the legacy "unknown" placeholder produced by
// the removed dispatcher; only real hex may surface as HeadSHA metadata.
var auditMarkerPattern = regexp.MustCompile(
	`^review/run=([1-9][0-9]*)$` +
		`|^merge/pr=([1-9][0-9]*):head=([0-9a-f]{40}|unknown)$` +
		`|^reconcile/rev=([1-9][0-9]*)$`)

// parseAuditMarker decomposes one marker identity into its kind and the
// metadata fields it carries. ok is false for anything outside the shared
// vocabulary.
func parseAuditMarker(key string) (kind string, round, pr int64, head string, ok bool) {
	m := auditMarkerPattern.FindStringSubmatch(key)
	if m == nil {
		return "", 0, 0, "", false
	}
	switch {
	case m[1] != "":
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return AuditReview, n, 0, "", true
	case m[2] != "":
		n, _ := strconv.ParseInt(m[2], 10, 64)
		if m[3] == "unknown" {
			return AuditMerge, 0, n, "", true
		}
		return AuditMerge, 0, n, m[3], true
	default:
		n, _ := strconv.ParseInt(m[4], 10, 64)
		return AuditReconcile, n, 0, "", true
	}
}

// validate enforces the boundary's structure contract on an event about to
// enter the outbox: kind and marker identity agree, metadata fields match
// exactly what the identity carries, the decision uses the closed
// vocabulary, and the evidence document is bounded, structured, and only
// present when a known version claims it.
func (e AuditEvent) validate() error {
	if e.TaskID == "" {
		return errors.New("audit event requires a task id")
	}
	switch e.Kind {
	case AuditReview, AuditMerge, AuditReconcile:
	default:
		return fmt.Errorf("invalid audit kind %q", e.Kind)
	}
	markerKind, round, pr, head, ok := parseAuditMarker(e.Key)
	if !ok {
		return fmt.Errorf("invalid audit marker key %q", e.Key)
	}
	if markerKind != e.Kind {
		return fmt.Errorf("audit kind %q does not match marker key %q", e.Kind, e.Key)
	}
	switch e.Kind {
	case AuditReview:
		if e.PRNumber != 0 || e.HeadSHA != "" || e.Round != round {
			return fmt.Errorf("review event metadata disagrees with marker key %q", e.Key)
		}
	case AuditMerge:
		if e.PRNumber != int(pr) || e.HeadSHA != head || e.Round != 0 {
			return fmt.Errorf("merge event metadata disagrees with marker key %q", e.Key)
		}
	case AuditReconcile:
		if e.PRNumber != 0 || e.HeadSHA != "" || e.Round != round {
			return fmt.Errorf("reconcile event metadata disagrees with marker key %q", e.Key)
		}
	}
	switch e.Decision {
	case "", AuditApprove, AuditChangesRequired, AuditWait:
	default:
		return fmt.Errorf("invalid audit decision %q", e.Decision)
	}
	if e.Version < 0 {
		return fmt.Errorf("invalid audit event version %d", e.Version)
	}
	if e.Version == 0 {
		if e.Evidence != "" {
			return errors.New("audit event without a version must carry no evidence")
		}
		return nil
	}
	if e.Evidence == "" {
		return nil
	}
	if utf8.RuneCountInString(e.Evidence) > maxAuditEvidenceRunes {
		return fmt.Errorf("audit evidence exceeds %d runes", maxAuditEvidenceRunes)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal([]byte(e.Evidence), &document); err != nil {
		return fmt.Errorf("audit evidence must be one JSON object: %w", err)
	}
	return nil
}

const auditEventFields = `id,task_id,marker_key,kind,pr_number,head_sha,round,decision,evidence_json,version`

func readAuditEvent(row rowScanner) (AuditEvent, error) {
	var e AuditEvent
	err := row.Scan(&e.ID, &e.TaskID, &e.Key, &e.Kind, &e.PRNumber, &e.HeadSHA,
		&e.Round, &e.Decision, &e.Evidence, &e.Version)
	return e, ifMissing(err)
}

// AuditAttempted reports whether the (task, marker) identity was already
// claimed in the shared once-only journal. Existing attempted refs are
// honored everywhere: enqueue, migration, claim, and any caller composing
// its own attempted-ref transaction.
func (t *Tx) AuditAttempted(taskID, markerKey string) (bool, error) {
	var attempted int
	err := t.QueryRow(`SELECT COUNT(*) FROM audit_comments WHERE task_id=? AND marker_key=?`,
		taskID, markerKey).Scan(&attempted)
	return attempted > 0, err
}

// EnqueueAuditEvent appends one milestone to the durable outbox inside the
// caller's transaction, so acceptance and enqueue commit or roll back
// together. It is the identity enforcement boundary:
//
//   - an identity already attempted in the shared journal is silently
//     skipped — a milestone that was POSTed, or whose outcome is uncertain,
//     can never re-enter the sendable queue;
//   - a duplicate pending identity is idempotently ignored via the targeted
//     ON CONFLICT on (task_id, marker_key), so any other constraint failure
//     still surfaces.
func (t *Tx) EnqueueAuditEvent(e AuditEvent) error {
	if err := e.validate(); err != nil {
		return err
	}
	attempted, err := t.AuditAttempted(e.TaskID, e.Key)
	if err != nil {
		return err
	}
	if attempted {
		return nil
	}
	_, err = t.Exec(`INSERT INTO audit_events
		(task_id,marker_key,kind,pr_number,head_sha,round,decision,evidence_json,version,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(task_id,marker_key) DO NOTHING`,
		e.TaskID, e.Key, e.Kind, e.PRNumber, e.HeadSHA, e.Round, e.Decision, e.Evidence, e.Version,
		ns(time.Now().UTC()))
	return err
}

// ClaimAuditEvent atomically claims the FIFO head and retires it inside the
// caller's transaction: the marker identity is journaled in audit_comments
// and the row is deleted by one commit. No outcome — including an uncertain
// commit after a crash — can leave a claimed row pending again, so callers
// must POST only after this transaction commits and must never retry a
// claimed milestone, whatever the POST outcome.
//
// Stale heads (rows whose identity was attempted before their row was
// written, possible only as a legacy anomaly) are retired, never delivered.
// ok is false when nothing claimable remains. Composable: callers that
// claim inside a broader attempted-ref transaction (e.g. HITL) call this on
// their own *Tx alongside their writes.
func (t *Tx) ClaimAuditEvent() (AuditEvent, bool, error) {
	for {
		event, err := readAuditEvent(t.QueryRow(`SELECT ` + auditEventFields +
			` FROM audit_events ORDER BY id LIMIT 1`))
		if errors.Is(err, ErrNotFound) {
			return AuditEvent{}, false, nil
		}
		if err != nil {
			return AuditEvent{}, false, err
		}
		attempted, err := t.AuditAttempted(event.TaskID, event.Key)
		if err != nil {
			return AuditEvent{}, false, err
		}
		if attempted {
			if _, err := t.Exec(`DELETE FROM audit_events WHERE id=?`, event.ID); err != nil {
				return AuditEvent{}, false, err
			}
			continue
		}
		if err := t.journalMarker(event); err != nil {
			return AuditEvent{}, false, err
		}
		if _, err := t.Exec(`DELETE FROM audit_events WHERE id=?`, event.ID); err != nil {
			return AuditEvent{}, false, err
		}
		return event, true, nil
	}
}

// journalMarker records one marker identity in the shared once-only journal.
func (t *Tx) journalMarker(event AuditEvent) error {
	_, err := t.Exec(`INSERT INTO audit_comments(task_id,marker_key,claimed_at) VALUES (?,?,?)`,
		event.TaskID, event.Key, ns(time.Now().UTC()))
	return err
}

// ClaimAuditMarker claims the FIFO head under the shared marker contract and
// retires it in the caller's transaction — the plain ClaimAuditEvent contract
// (journal identity, retire row, never replay) plus the reconcile attention
// gate:
//
//   - a reconcile milestone is deliverable only while the task holds an OPEN
//     attention of the exact reconcile kind and revision (marker rev);
//   - a reconcile milestone whose attention is missing, resolved, of another
//     kind, or at another revision is stale: it is retired without delivery
//     and without journaling (no attempt was made), so it never blocks the
//     queue head;
//   - a reconcile milestone whose attention already carries a
//     AttentionCommentRef honors that previous attempt (the HITL receiver
//     delivered the prompt): the identity is journaled so it can never be
//     claimed again, but nothing is returned for delivery.
//
// The method is composable: the HITL worker calls it in the same transaction
// that writes the attention attempted ref (AttentionCommentRef =
// AttentionRefAttempted), making claim, journal, retire and ref one atomic
// commit. No remote lookup happens here — attention state is local only.
func (t *Tx) ClaimAuditMarker() (AuditEvent, bool, error) {
	for {
		event, err := readAuditEvent(t.QueryRow(`SELECT ` + auditEventFields +
			` FROM audit_events ORDER BY id LIMIT 1`))
		if errors.Is(err, ErrNotFound) {
			return AuditEvent{}, false, nil
		}
		if err != nil {
			return AuditEvent{}, false, err
		}
		attempted, err := t.AuditAttempted(event.TaskID, event.Key)
		if err != nil {
			return AuditEvent{}, false, err
		}
		if !attempted && event.Kind == AuditReconcile {
			deliver, attemptedByRef, err := t.reconcileState(event)
			if err != nil {
				return AuditEvent{}, false, err
			}
			if !deliver {
				if attemptedByRef {
					// A previous attempt is preserved: journal the identity so
					// no second claim is ever possible.
					if err := t.journalMarker(event); err != nil {
						return AuditEvent{}, false, err
					}
				}
				if _, err := t.Exec(`DELETE FROM audit_events WHERE id=?`, event.ID); err != nil {
					return AuditEvent{}, false, err
				}
				continue
			}
		}
		if attempted {
			if _, err := t.Exec(`DELETE FROM audit_events WHERE id=?`, event.ID); err != nil {
				return AuditEvent{}, false, err
			}
			continue
		}
		if err := t.journalMarker(event); err != nil {
			return AuditEvent{}, false, err
		}
		if _, err := t.Exec(`DELETE FROM audit_events WHERE id=?`, event.ID); err != nil {
			return AuditEvent{}, false, err
		}
		return event, true, nil
	}
}

// reconcileState validates one reconcile milestone against the task's open
// attention: deliver when kind and revision match exactly and no comment ref
// exists; attemptedByRef reports a previous attempt (legacy comment ref)
// that must be honored without a second delivery.
func (t *Tx) reconcileState(event AuditEvent) (deliver, attemptedByRef bool, err error) {
	attention, err := t.OpenAttention(event.TaskID)
	if errors.Is(err, ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if attention.Kind != AttentionReconcile || attention.Revision != event.Round {
		return false, false, nil
	}
	if attention.ExternalRefs[AttentionCommentRef] != "" {
		return false, true, nil
	}
	return true, false, nil
}

// AuditEvent returns one outbox row by id.
func (t *Tx) AuditEvent(id int64) (AuditEvent, error) {
	return readAuditEvent(t.QueryRow(`SELECT `+auditEventFields+` FROM audit_events WHERE id=?`, id))
}

// auditEvents reads up to limit outbox rows oldest-first (FIFO) without
// claiming them.
func (t *Tx) auditEvents(limit int) ([]AuditEvent, error) {
	rows, err := t.Query(`SELECT `+auditEventFields+` FROM audit_events ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []AuditEvent
	for rows.Next() {
		event, err := readAuditEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// EnqueueAuditEvent durably appends one milestone to the outbox.
func (s *Store) EnqueueAuditEvent(ctx context.Context, e AuditEvent) error {
	return s.Change(ctx, func(tx *Tx) error {
		return tx.EnqueueAuditEvent(e)
	})
}

// AuditEvents reads up to limit pending events oldest-first (FIFO) without
// claiming them. limit must be positive.
func (s *Store) AuditEvents(ctx context.Context, limit int) ([]AuditEvent, error) {
	if limit < 1 {
		return nil, errors.New("audit event limit must be positive")
	}
	var events []AuditEvent
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		events, err = tx.auditEvents(limit)
		return err
	})
	return events, err
}

// ClaimAuditEvent claims and retires the FIFO head in one transaction and
// journals its marker identity. ok is false when the queue is empty. See
// Tx.ClaimAuditEvent for the delivery contract.
func (s *Store) ClaimAuditEvent(ctx context.Context) (AuditEvent, bool, error) {
	var event AuditEvent
	var ok bool
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		event, ok, err = tx.ClaimAuditEvent()
		return err
	})
	return event, ok, err
}

// ClaimAuditMarker claims the FIFO head under the shared marker contract (see
// Tx.ClaimAuditMarker). ok is false when nothing claimable remains.
func (s *Store) ClaimAuditMarker(ctx context.Context) (AuditEvent, bool, error) {
	var event AuditEvent
	var ok bool
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		event, ok, err = tx.ClaimAuditMarker()
		return err
	})
	return event, ok, err
}

// AuditEvent looks up one pending outbox row by id.
func (s *Store) AuditEvent(ctx context.Context, id int64) (AuditEvent, error) {
	var event AuditEvent
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		event, err = tx.AuditEvent(id)
		return err
	})
	return event, err
}
