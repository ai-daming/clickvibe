package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// OutboxFailed marks a remote-intake row whose Feishu send was definitely
// refused or is known never to have been dispatched: a terminal state that
// is never re-sent and never blocks other items.
const OutboxFailed = "failed"

// Remote intake terminal receipt states, mirrored on the Daemon by
// artifact_receipt inputs.
const (
	RemoteArtifactDelivered = "delivered"
	RemoteArtifactFailed    = "failed"
	RemoteArtifactUnknown   = "unknown"
)

// ClaimRemoteArtifactDispatch durably claims a remote-intake row's single
// dispatch: it stamps the first-attempt instant and the exact claimed
// kind/resource payload atomically before the one Feishu POST, so a
// restarted process reads the ambiguous outcome instead of re-sending. It
// returns false when the row was already claimed or is no longer pending.
func (s *Store) ClaimRemoteArtifactDispatch(ctx context.Context, key, kind, resource string) (bool, error) {
	claimed := false
	err := s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending || !item.FirstAttemptAt.IsZero() {
			return nil
		}
		var p OutboundPayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return err
			}
		}
		if p.RemoteArtifactKind != "" || p.RemoteArtifactResource != "" {
			return nil
		}
		p.RemoteArtifactKind = kind
		p.RemoteArtifactResource = resource
		encoded, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE outbox SET payload=?, first_attempt_at=? WHERE key=? AND status=?",
			encoded, ms(s.now()), key, OutboxPending)
		if err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return claimed, err
}

// FailRemoteArtifact settles a pending remote-intake row terminally: state
// "failed" marks a definite refusal or known-unsent failure, "unknown" an
// outcome read-only verification could not prove. Both park the row so it
// can never be re-dispatched or starve the loop, and both record the
// receipt state the Daemon still has to be told about.
func (s *Store) FailRemoteArtifact(ctx context.Context, key, state string) error {
	if state != RemoteArtifactFailed && state != RemoteArtifactUnknown {
		return fmt.Errorf("remote artifact state %q is neither failed nor unknown", state)
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(item.Key, RemoteIntakeReplyPrefix) || item.Root {
			return ErrConflict
		}
		if item.Status != OutboxPending {
			return nil
		}
		p := OutboundPayload{}
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return err
			}
		}
		if p.RemoteArtifact != nil {
			p.RemoteArtifactReceipt = state
		}
		encoded, err := json.Marshal(p)
		if err != nil {
			return err
		}
		status := OutboxParked
		if state == RemoteArtifactFailed {
			status = OutboxFailed
		}
		_, err = tx.Exec("UPDATE outbox SET status=?, payload=? WHERE key=? AND status=?",
			status, encoded, key, OutboxPending)
		return err
	})
}

// MarkRemoteArtifactReceiptReported flags the durable receipt as accepted
// by the Daemon.
func (s *Store) MarkRemoteArtifactReceiptReported(ctx context.Context, key string) error {
	return s.updateRemoteArtifactPayload(ctx, key, func(p *OutboundPayload) {
		p.RemoteArtifactReported = true
	})
}

// stampRemoteArtifactReceiptTx records the delivered receipt inside the
// completion transaction so a sent artifact row never lacks its durable
// receipt, however briefly.
func stampRemoteArtifactReceiptTx(tx *Tx, key string, payload []byte, state string) error {
	var p OutboundPayload
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &p); err != nil {
			return err
		}
	}
	p.RemoteArtifactReceipt = state
	encoded, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE outbox SET payload=? WHERE key=?", encoded, key)
	return err
}

// ScheduleRemoteArtifactRetry arms the delayed single retry of a failed
// artifact row by stamping its not-before instant; the CAS fires only once,
// while the row is still failed with no retry scheduled.
func (s *Store) ScheduleRemoteArtifactRetry(ctx context.Context, key string, notBeforeMS int64) error {
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxFailed {
			return nil
		}
		var p OutboundPayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return err
			}
		}
		if p.RemoteArtifactReceipt != RemoteArtifactFailed || p.RemoteArtifactRetryNotBeforeMS != 0 {
			return nil
		}
		p.RemoteArtifactRetryNotBeforeMS = notBeforeMS
		encoded, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?", encoded, key, OutboxFailed)
		return err
	})
}

// RetryFailedRemoteArtifact re-arms exactly one daemon-confirmed failed
// artifact row for its single automatic retry: the CAS fires only while the
// row is still failed, its local failed receipt is confirmed, the failure
// has actually been reported to the Daemon and no retry has run yet. It
// resets the row to pending, clears the first-attempt
// instant, the dispatch journal and the receipt flags, and persists the
// retry count so a restart continues the same attempt instead of looping.
func (s *Store) RetryFailedRemoteArtifact(ctx context.Context, key string) (bool, error) {
	armed := false
	err := s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxFailed {
			return nil
		}
		var p OutboundPayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return err
			}
		}
		if p.RemoteArtifact == nil || p.RemoteArtifactReceipt != RemoteArtifactFailed || !p.RemoteArtifactReported || p.RemoteArtifactRetries != 0 {
			return nil
		}
		p.RemoteArtifactRetries++
		p.RemoteArtifactReceipt = ""
		p.RemoteArtifactReported = false
		p.RemoteArtifactKind = ""
		p.RemoteArtifactResource = ""
		p.RemoteArtifactRetryNotBeforeMS = 0
		encoded, err := json.Marshal(p)
		if err != nil {
			return err
		}
		result, err := tx.Exec("UPDATE outbox SET status=?, payload=?, first_attempt_at=0 WHERE key=? AND status=?",
			OutboxPending, encoded, key, OutboxFailed)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		armed = affected == 1
		return nil
	})
	return armed, err
}

// ListRetryableFailedRemoteArtifacts returns failed artifact rows still
// eligible for their single automatic retry (failure already reported, no
// retry run yet), oldest first. Text rows, unknown rows and already-retried
// rows never appear.
func (s *Store) ListRetryableFailedRemoteArtifacts(ctx context.Context) ([]Outbox, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+outboxColumns+" FROM outbox WHERE key GLOB ? AND status = ?"+
			" AND json_valid(CAST(payload AS TEXT))"+
			" AND json_extract(CAST(payload AS TEXT),'$.remote_artifact') IS NOT NULL"+
			" AND COALESCE(json_extract(CAST(payload AS TEXT),'$.remote_artifact_retries'),0)=0"+
			" AND COALESCE(json_extract(CAST(payload AS TEXT),'$.remote_artifact_reported'),0)=1"+
			" ORDER BY id", RemoteIntakeReplyPrefix+"*", OutboxFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) updateRemoteArtifactPayload(ctx context.Context, key string, mutate func(*OutboundPayload)) error {
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		var p OutboundPayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return err
			}
		}
		mutate(&p)
		encoded, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE outbox SET payload=? WHERE key=?", encoded, key)
		return err
	})
}

// ListRemoteArtifactReceipts returns terminal remote-intake rows whose
// per-item Daemon receipt is recorded but not yet reported, oldest first.
// A restarted process replays exactly this list with the same stable
// receipt ids; it never re-sends anything to Feishu.
func (s *Store) ListRemoteArtifactReceipts(ctx context.Context) ([]Outbox, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+outboxColumns+" FROM outbox WHERE key GLOB ? AND status IN (?,?,?)"+
			" AND json_valid(CAST(payload AS TEXT))"+
			" AND COALESCE(json_extract(CAST(payload AS TEXT),'$.remote_artifact_receipt'),'')!=''"+
			" AND COALESCE(json_extract(CAST(payload AS TEXT),'$.remote_artifact_reported'),0)=0"+
			" ORDER BY id", RemoteIntakeReplyPrefix+"*", OutboxSent, OutboxFailed, OutboxParked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
