package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Durable needs-human cause-group state (issue #455). The daemon emits one
// task.wait_needs_human per cause group and task.wait_needs_human_members
// with the full membership on every actual join or leave. The bridge keeps
// one row per group so the single Feishu notice per (group, route) holds
// across replays, restarts and membership churn, and so a notice whose row
// was never dispatched can still be re-rendered from the latest
// authoritative membership.
//
// CreationEvent is the SSE event id the bridge first treated as the group's
// notice: it derives the stable outbox keys, so replays of the same event
// and restarts with a persisted cursor collapse onto the same rows. Notice
// keys are recorded on the group row because a disbanding event carries no
// members, so the affected routes can no longer be derived from bindings.

// WaitGroupMember is one task's entry in a persisted cause group. Phase and
// Reason retain that member's own wait context.
type WaitGroupMember struct {
	TaskID string `json:"task_id"`
	Phase  string `json:"phase"`
	Reason string `json:"reason"`
}

// WaitCauseGroup is the bridge-local state of one daemon cause group,
// scoped to one daemon node: the group hash is identical across nodes, and
// their event ids are node-local counters, so neither is unique alone.
type WaitCauseGroup struct {
	GroupKey      string
	Class         string
	Cause         string
	Members       []WaitGroupMember
	CreationEvent string
	NoticeKeys    []string
	// LastEvent is the node-local SSE event id of the newest processed
	// group event. An equal or older event id is a replay or an
	// out-of-order delivery: it never moves membership backwards, reissues
	// the notice or cancels a live group.
	LastEvent   string
	UpdatedAt   time.Time
}

func waitGroupMembersJSON(members []WaitGroupMember) string {
	if members == nil {
		members = []WaitGroupMember{}
	}
	encoded, err := json.Marshal(members)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func waitGroupNoticeKeysJSON(keys []string) string {
	if keys == nil {
		keys = []string{}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func scanWaitGroup(group *WaitCauseGroup, class, cause, members, creation, keys, lastEvent string, updated int64) error {
	group.Class, group.Cause, group.CreationEvent, group.LastEvent = class, cause, creation, lastEvent
	if err := json.Unmarshal([]byte(members), &group.Members); err != nil {
		group.Members = nil
	}
	if err := json.Unmarshal([]byte(keys), &group.NoticeKeys); err != nil {
		group.NoticeKeys = nil
	}
	group.UpdatedAt = fromMS(updated)
	return nil
}

const waitGroupColumns = "class,cause,members_json,creation_event,notice_keys_json,last_event,updated_at"

// WaitCauseGroup loads one group's durable state; ErrNotFound when the
// bridge has never recorded it.
func (s *Store) WaitCauseGroup(ctx context.Context, key string) (*WaitCauseGroup, error) {
	var class, cause, members, creation, keys, lastEvent string
	var updated int64
	row := s.db.QueryRowContext(ctx,
		"SELECT "+waitGroupColumns+" FROM wait_cause_groups WHERE group_key=?", key)
	group := &WaitCauseGroup{GroupKey: key}
	if err := row.Scan(&class, &cause, &members, &creation, &keys, &lastEvent, &updated); err != nil {
		return nil, ifMissing(err)
	}
	if err := scanWaitGroup(group, class, cause, members, creation, keys, lastEvent, updated); err != nil {
		return nil, err
	}
	return group, nil
}

// SaveWaitCauseGroup upserts one group's state and reports whether any
// observed field changed. Replayed events with identical content are no-ops
// (changed=false), so restart and redelivery never re-render or re-deliver.
func (s *Store) SaveWaitCauseGroup(ctx context.Context, group WaitCauseGroup) (bool, error) {
	members := waitGroupMembersJSON(group.Members)
	keys := waitGroupNoticeKeysJSON(group.NoticeKeys)
	changed := false
	err := s.Change(ctx, func(tx *Tx) error {
		var class, cause, priorMembers, creation, priorKeys, priorLastEvent string
		var updated int64
		err := tx.QueryRow("SELECT "+waitGroupColumns+" FROM wait_cause_groups WHERE group_key=?",
			group.GroupKey).Scan(&class, &cause, &priorMembers, &creation, &priorKeys, &priorLastEvent, &updated)
		switch {
		case err == nil:
			changed = class != group.Class || cause != group.Cause ||
				priorMembers != members || creation != group.CreationEvent ||
				priorKeys != keys || priorLastEvent != group.LastEvent
			if !changed {
				return nil
			}
			_, err = tx.Exec(`UPDATE wait_cause_groups SET class=?,cause=?,members_json=?,
				creation_event=?,notice_keys_json=?,last_event=?,updated_at=? WHERE group_key=?`,
				group.Class, group.Cause, members, group.CreationEvent, keys, group.LastEvent,
				ms(s.now()), group.GroupKey)
			return err
		case errors.Is(err, sql.ErrNoRows):
			changed = true
			_, err = tx.Exec(`INSERT INTO wait_cause_groups
				(group_key,class,cause,members_json,creation_event,notice_keys_json,last_event,created_at,updated_at)
				VALUES (?,?,?,?,?,?,?,?,?)`,
				group.GroupKey, group.Class, group.Cause, members, group.CreationEvent, keys,
				group.LastEvent, ms(s.now()), ms(s.now()))
			return err
		default:
			return err
		}
	})
	return changed, err
}

// DeleteWaitCauseGroup forgets one group. The daemon deletes its group row
// when the last member leaves; the bridge forgets with it, so a genuine
// later re-creation of the same cause notices again.
func (s *Store) DeleteWaitCauseGroup(ctx context.Context, key string) error {
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("DELETE FROM wait_cause_groups WHERE group_key=?", key)
		return err
	})
}

// pendingNoticeGuard is the WHERE clause every silent notice mutation
// shares: the row must still be pending, never attempted and never
// dispatched. Once a dispatch began the delivery identity is immutable.
const pendingNoticeGuard = "status='pending' AND first_attempt_at=0 AND message_id=''"

// UpdatePendingOutboxPayload re-renders a never-dispatched notice row's
// payload (issue #455): membership events may arrive between the enqueue of
// a cause-group notice and its first dispatch, and the eventual single
// notice must carry the full current membership. Rows that were already
// attempted keep their immutable payload; the boolean reports whether the
// rewrite happened.
func (s *Store) UpdatePendingOutboxPayload(ctx context.Context, key string, payload []byte) (bool, error) {
	var updated bool
	err := s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND "+pendingNoticeGuard,
			payload, key)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		updated = n > 0
		return nil
	})
	return updated, err
}

// CancelPendingOutboxRows silently completes never-attempted pending rows:
// a cause group that disbanded (or a route that lost all its members)
// before its notice was ever dispatched has nothing left to announce, and
// the empty completion keeps the stable key so a replayed event can never
// resurrect the delivery. Attempted rows are never touched — their outcome
// stays with the existing parking and reconciliation rules. Returns the
// keys that were actually cancelled.
func (s *Store) CancelPendingOutboxRows(ctx context.Context, keys []string) ([]string, error) {
	var cancelled []string
	err := s.Change(ctx, func(tx *Tx) error {
		for _, key := range keys {
			result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND "+pendingNoticeGuard,
				OutboxSent, key)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				cancelled = append(cancelled, key)
			}
		}
		return nil
	})
	return cancelled, err
}

// MarkWaitTextDispatching flips the first-send marker on a pending wait
// text row in one transaction (issue #455 release hardening; the marker
// covers both wait text kinds — informational notices and actionable group
// notices). It is the durable single-dispatch checkpoint: a row whose
// marker is already present at dispatch time carries a prior attempt with
// unknown outcome and must park locally, never resend. false reports the
// marker was already claimed.
func (s *Store) MarkWaitTextDispatching(ctx context.Context, key string) (bool, error) {
	claimed := false
	err := s.Change(ctx, func(tx *Tx) error {
		var status string
		var payload []byte
		err := tx.QueryRow("SELECT status,payload FROM outbox WHERE key=?", key).Scan(&status, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("wait notice row %s: %w", key, ErrNotFound)
		}
		if err != nil {
			return err
		}
		if status != OutboxPending {
			return nil
		}
		var p OutboundPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("decode wait notice payload %s: %w", key, err)
		}
		if p.WaitNoticeDispatching {
			return nil
		}
		p.WaitNoticeDispatching = true
		encoded, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("encode wait notice payload %s: %w", key, err)
		}
		result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?",
			encoded, key, OutboxPending)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// CancelWaitNoticeRow silently completes a pending wait-notice row whose
// episode provably ended or was superseded before its first send attempt.
// The caller verified the payload carries a WaitNotice journal and the
// dispatching marker is absent; the transactional marker re-check keeps
// rows whose first send already began — attempted or delivered sends are
// never reinterpreted as unsent — and the pending status guard keeps every
// other row kind out of reach.
func (s *Store) CancelWaitNoticeRow(ctx context.Context, key string) (bool, error) {
	cancelled := false
	err := s.Change(ctx, func(tx *Tx) error {
		var status string
		var payload []byte
		err := tx.QueryRow("SELECT status,payload FROM outbox WHERE key=?", key).Scan(&status, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // nothing left to cancel
		}
		if err != nil {
			return err
		}
		if status != OutboxPending {
			return nil
		}
		var p OutboundPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("decode wait notice payload %s: %w", key, err)
		}
		if p.WaitNoticeDispatching {
			// The first send began; its outcome is unknown and the row's
			// fate is the local park, never a silent completion.
			return nil
		}
		result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
			OutboxSent, key, OutboxPending)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		cancelled = n > 0
		return nil
	})
	return cancelled, err
}

// ParkWaitTextRow parks a pending wait text row whose first send attempt
// ended ambiguously (lost or torn response, restart with a prior
// checkpoint): parked rows never re-enter delivery, so no second remote
// write can happen without operator reconciliation. The row and its
// journal stay inspectable in place.
func (s *Store) ParkWaitTextRow(ctx context.Context, key string) (bool, error) {
	var parked bool
	err := s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
			OutboxParked, key, OutboxPending)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		parked = n > 0
		return nil
	})
	return parked, err
}
