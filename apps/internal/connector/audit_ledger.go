package connector

// Connector-local durable audit ledger (#706).
//
// The Server already preserves an audit event it received (archive or
// auditspool). This ledger covers the interruption window before that call:
// a fact is written under <data_dir>/connector-audit.json before the Server
// call / external write, and an external write records its opening attempt
// and correlation before the provider request. On restart pending facts are
// replayed to the Server's idempotent PreserveAudit (same Event.ID, same
// authored facts), and open attempts are reconciled only from existing
// authoritative state. Recovery never repeats an external write.
//
// The runtime file is an append-only journal (one JSON delta per line,
// synced before returning) so a record never creates a temporary sibling
// directory while another writer/cleanup is active; a startup compaction
// rewrites a bounded snapshot once the journal grows.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	auditLedgerFileName = "connector-audit.json"
	// auditFlushPerCall bounds the pending records replayed after one new
	// fact; startup replay walks the whole snapshot exactly once.
	auditFlushPerCall = 16
	// auditRetryLimit bounds one process's attempts on an unpreserved fact
	// before leaving it visible for the next process start. The fact stays
	// in the ledger; only the retry loop stops.
	auditRetryLimit     = 8
	auditLedgerCauseMax = 300
	auditLedgerCompact  = 256 << 10
)

type auditPending struct {
	Event     protocol.Event `json:"event"`
	AddedAt   string         `json:"added_at,omitempty"`
	Cause     string         `json:"cause,omitempty"`
	Attempts  int            `json:"attempts,omitempty"`
	Permanent bool           `json:"permanent,omitempty"`
}

type auditAttempt struct {
	Key            string    `json:"key"`
	AttemptEventID string    `json:"attempt_event_id,omitempty"`
	Kind           string    `json:"kind"`
	ConvID         string    `json:"conv_id,omitempty"`
	Target         string    `json:"target,omitempty"`
	RequestID      string    `json:"request_id,omitempty"`
	MaterialID     string    `json:"material_id,omitempty"`
	LookupContent  string    `json:"lookup_content,omitempty"`
	LookupSince    time.Time `json:"lookup_since,omitzero"`
	Fact           auditFact `json:"fact"`
	StartedAt      string    `json:"started_at,omitempty"`
	// PendingCheck keeps an unresolved interruption as an explicit local
	// gap until an authoritative fact resolves it; it is re-checked on the
	// next start without ever replaying the external write.
	PendingCheck   bool   `json:"pending_check,omitempty"`
	OutcomeEventID string `json:"outcome_event_id,omitempty"`
	Cause          string `json:"cause,omitempty"`
	CheckedAt      string `json:"checked_at,omitempty"`
}

type auditLedgerState struct {
	Pending  map[string]auditPending `json:"pending,omitempty"`
	Attempts map[string]auditAttempt `json:"attempts,omitempty"`
}

type auditLedgerDelta struct {
	Op       string            `json:"op"`
	ID       string            `json:"id,omitempty"`
	Pending  *auditPending     `json:"pending,omitempty"`
	Attempt  *auditAttempt     `json:"attempt,omitempty"`
	Snapshot *auditLedgerState `json:"snapshot,omitempty"`
}

type auditLedger struct {
	mu    sync.Mutex
	path  string
	state auditLedgerState
	now   func() time.Time
}

func newAuditLedger(dataDir string) (*auditLedger, error) {
	l := &auditLedger{
		state: auditLedgerState{
			Pending:  map[string]auditPending{},
			Attempts: map[string]auditAttempt{},
		},
		now: time.Now,
	}
	if dataDir == "" {
		return l, nil
	}
	l.path = filepath.Join(dataDir, auditLedgerFileName)
	raw, err := os.ReadFile(l.path)
	if err != nil && !os.IsNotExist(err) {
		return nil, failf("store", "审计保全文件不可读: %v", err)
	}
	if err == nil {
		if err := l.replayLocked(raw); err != nil {
			return nil, err
		}
	}
	// Create the journal up front so runtime appends only ever open the
	// existing file (never create a new sibling during an active scan).
	if err := l.ensureFileLocked(); err != nil {
		return nil, err
	}
	if len(raw) >= auditLedgerCompact {
		if err := l.compactLocked(); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *auditLedger) replayLocked(raw []byte) error {
	lines := bytes.Split(raw, []byte("\n"))
	for i, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var d auditLedgerDelta
		if err := json.Unmarshal(line, &d); err != nil {
			// A crash may leave the final line partial; only a middle line
			// with no terminator evidence is corruption. Since bytes.Split
			// leaves the trailing partial as the last element, ignore an
			// invalid last line when the raw data did not end in '\n'.
			if i == len(lines)-1 && len(raw) > 0 && raw[len(raw)-1] != '\n' {
				break
			}
			return failf("store", "审计保全文件损坏: %v", err)
		}
		switch d.Op {
		case "snapshot":
			if d.Snapshot == nil {
				return failf("store", "审计保全文件损坏: 空快照")
			}
			l.state.Pending = map[string]auditPending{}
			l.state.Attempts = map[string]auditAttempt{}
			for id, rec := range d.Snapshot.Pending {
				l.state.Pending[id] = rec
			}
			for id, rec := range d.Snapshot.Attempts {
				l.state.Attempts[id] = rec
			}
		case "put_pending":
			if d.ID != "" && d.Pending != nil {
				l.state.Pending[d.ID] = *d.Pending
			}
		case "remove_pending":
			delete(l.state.Pending, d.ID)
		case "put_attempt":
			if d.ID != "" && d.Attempt != nil {
				l.state.Attempts[d.ID] = *d.Attempt
			}
		case "remove_attempt":
			delete(l.state.Attempts, d.ID)
		}
	}
	return nil
}

func (l *auditLedger) ensureFileLocked() error {
	if l.path == "" {
		return nil
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return causef("store", nil, err)
	}
	if err := f.Close(); err != nil {
		return causef("store", nil, err)
	}
	return nil
}

// appendLocked appends one or more deltas to the existing journal and syncs
// them before returning. The caller holds l.mu.
func (l *auditLedger) appendLocked(deltas ...auditLedgerDelta) error {
	if l == nil || l.path == "" || len(deltas) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, d := range deltas {
		raw, err := json.Marshal(d)
		if err != nil {
			return causef("store", nil, err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return causef("store", nil, err)
	}
	if _, err := f.Write(buf.Bytes()); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return causef("store", nil, err)
	}
	return nil
}

func (l *auditLedger) compactLocked() error {
	if l.path == "" {
		return nil
	}
	snap := auditLedgerState{Pending: l.state.Pending, Attempts: l.state.Attempts}
	d := auditLedgerDelta{Op: "snapshot", Snapshot: &snap}
	raw, err := json.Marshal(d)
	if err != nil {
		return causef("store", nil, err)
	}
	raw = append(raw, '\n')
	return tempwrite.Save(l.path, filepath.Dir(l.path), 0o600, func(w io.Writer) error {
		_, werr := w.Write(raw)
		return werr
	})
}

// addPending stores one canonical audit event until the Server confirms it
// (archived or preserved in its spool). It reports whether the event is now
// durably held by this connector ledger.
func (l *auditLedger) addPending(e protocol.Event, now time.Time) (bool, error) {
	if l == nil {
		return false, errors.New("审计本地账本未接入")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.ID == "" {
		return false, errors.New("审计事件缺少标识")
	}
	if _, ok := l.state.Pending[e.ID]; ok {
		return true, nil
	}
	rec := auditPending{Event: e, AddedAt: now.UTC().Format(time.RFC3339Nano)}
	l.state.Pending[e.ID] = rec
	if err := l.appendLocked(auditLedgerDelta{Op: "put_pending", ID: e.ID, Pending: &rec}); err != nil {
		// Keep the fact in memory so this call still hands it to the Server;
		// the caller reports the local persistence failure explicitly.
		return false, err
	}
	return true, nil
}

func (l *auditLedger) pendingSnapshot(priority string, limit int) []auditPending {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]auditPending, 0, len(l.state.Pending))
	for _, rec := range l.state.Pending {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Event.ID == priority {
			return true
		}
		if out[j].Event.ID == priority {
			return false
		}
		if out[i].AddedAt != out[j].AddedAt {
			return out[i].AddedAt < out[j].AddedAt
		}
		return out[i].Event.ID < out[j].Event.ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (l *auditLedger) removePending(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.state.Pending[id]; !ok {
		return
	}
	delete(l.state.Pending, id)
	_ = l.appendLocked(auditLedgerDelta{Op: "remove_pending", ID: id})
}

func (l *auditLedger) markPending(id, cause string, permanent bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.state.Pending[id]
	if !ok {
		return
	}
	rec.Attempts++
	rec.Cause = clipRunes(protocol.Diagnostic(cause), auditLedgerCauseMax)
	rec.Permanent = rec.Permanent || permanent
	l.state.Pending[id] = rec
	_ = l.appendLocked(auditLedgerDelta{Op: "put_pending", ID: id, Pending: &rec})
}

func (l *auditLedger) beginAttempt(rec auditAttempt, attemptEvent protocol.Event, now time.Time) error {
	if l == nil {
		return errors.New("审计本地账本未接入")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec.Key = attemptEvent.ID
	rec.AttemptEventID = attemptEvent.ID
	if rec.StartedAt == "" {
		rec.StartedAt = now.UTC().Format(time.RFC3339Nano)
	}
	l.state.Attempts[rec.Key] = rec
	deltas := []auditLedgerDelta{{Op: "put_attempt", ID: rec.Key, Attempt: &rec}}
	if _, ok := l.state.Pending[attemptEvent.ID]; !ok {
		pend := auditPending{Event: attemptEvent, AddedAt: now.UTC().Format(time.RFC3339Nano)}
		l.state.Pending[attemptEvent.ID] = pend
		deltas = append(deltas, auditLedgerDelta{Op: "put_pending", ID: attemptEvent.ID, Pending: &pend})
	}
	if err := l.appendLocked(deltas...); err != nil {
		return err
	}
	return nil
}

func (l *auditLedger) completeAttempt(key string, outcomeEvent protocol.Event, now time.Time) error {
	if l == nil {
		return errors.New("审计本地账本未接入")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.state.Attempts, key)
	deltas := []auditLedgerDelta{{Op: "remove_attempt", ID: key}}
	if outcomeEvent.ID != "" {
		if _, ok := l.state.Pending[outcomeEvent.ID]; !ok {
			pend := auditPending{Event: outcomeEvent, AddedAt: now.UTC().Format(time.RFC3339Nano)}
			l.state.Pending[outcomeEvent.ID] = pend
			deltas = append(deltas, auditLedgerDelta{Op: "put_pending", ID: outcomeEvent.ID, Pending: &pend})
		}
	}
	return l.appendLocked(deltas...)
}

// closeAttemptWithOutcome removes the open attempt and records the outcome
// event only when the Server did not confirm it. An archived or
// Server-spooled outcome needs no local pending copy.
func (l *auditLedger) closeAttemptWithOutcome(key string, outcomeEvent protocol.Event, confirmed bool, cause string, now time.Time) error {
	if l == nil {
		return errors.New("审计本地账本未接入")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.state.Attempts, key)
	deltas := []auditLedgerDelta{{Op: "remove_attempt", ID: key}}
	if !confirmed && outcomeEvent.ID != "" {
		if _, ok := l.state.Pending[outcomeEvent.ID]; !ok {
			pend := auditPending{Event: outcomeEvent, AddedAt: now.UTC().Format(time.RFC3339Nano),
				Cause: clipRunes(protocol.Diagnostic(cause), auditLedgerCauseMax)}
			l.state.Pending[outcomeEvent.ID] = pend
			deltas = append(deltas, auditLedgerDelta{Op: "put_pending", ID: outcomeEvent.ID, Pending: &pend})
		}
	}
	return l.appendLocked(deltas...)
}

func (l *auditLedger) markAttemptCheck(key string, outcomeEvent protocol.Event, cause string, now time.Time) error {
	if l == nil {
		return errors.New("审计本地账本未接入")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.state.Attempts[key]
	if !ok {
		return nil
	}
	rec.PendingCheck = true
	deltas := make([]auditLedgerDelta, 0, 2)
	if outcomeEvent.ID != "" {
		rec.OutcomeEventID = outcomeEvent.ID
		if _, ok := l.state.Pending[outcomeEvent.ID]; !ok {
			pend := auditPending{Event: outcomeEvent, AddedAt: now.UTC().Format(time.RFC3339Nano)}
			l.state.Pending[outcomeEvent.ID] = pend
			deltas = append(deltas, auditLedgerDelta{Op: "put_pending", ID: outcomeEvent.ID, Pending: &pend})
		}
	}
	rec.Cause = clipRunes(protocol.Diagnostic(cause), auditLedgerCauseMax)
	rec.CheckedAt = now.UTC().Format(time.RFC3339Nano)
	l.state.Attempts[key] = rec
	deltas = append([]auditLedgerDelta{{Op: "put_attempt", ID: key, Attempt: &rec}}, deltas...)
	return l.appendLocked(deltas...)
}

func (l *auditLedger) updateAttemptCheck(key, cause string, now time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.state.Attempts[key]
	if !ok {
		return
	}
	rec.Cause = clipRunes(protocol.Diagnostic(cause), auditLedgerCauseMax)
	rec.CheckedAt = now.UTC().Format(time.RFC3339Nano)
	l.state.Attempts[key] = rec
	_ = l.appendLocked(auditLedgerDelta{Op: "put_attempt", ID: key, Attempt: &rec})
}

func (l *auditLedger) removeAttempt(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.state.Attempts[key]; !ok {
		return
	}
	delete(l.state.Attempts, key)
	_ = l.appendLocked(auditLedgerDelta{Op: "remove_attempt", ID: key})
}

func (l *auditLedger) attemptSnapshot() []auditAttempt {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]auditAttempt, 0, len(l.state.Attempts))
	for _, rec := range l.state.Attempts {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].Key < out[j].Key
	})
	return out
}
