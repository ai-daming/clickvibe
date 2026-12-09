package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
	"modernc.org/sqlite"
)

// VerificationRecord is one row of the append-only evidence ledger.
type VerificationRecord struct {
	ID        int64
	TaskID    string
	RequestID string
	Evidence  verification.Evidence
}

// AddVerification appends evidence under the daemon-supplied identity
// (taskID, source, requestID). The bool reports a replay of identical caller
// fields. A replay returns the original binding. Reuse of the identity with
// different caller fields returns ErrConflict.
func (s *Store) AddVerification(ctx context.Context, taskID, requestID string, evidence verification.Evidence) (VerificationRecord, bool, error) {
	const phase = "add verification record"
	if !validVerificationRequestID(requestID) {
		return VerificationRecord{}, false, errors.New(phase + ": invalid request identifier")
	}
	record := VerificationRecord{TaskID: taskID, RequestID: requestID}
	var replay bool
	var rejected error
	// The instance lock and sole SQLite connection serialize Change calls.
	// The unique constraint also enforces identity at the database boundary.
	err := s.Change(ctx, func(tx *Tx) error {
		var payload string
		err := tx.QueryRow(`SELECT id,evidence_json FROM verification_records
			WHERE task_id=? AND source=? AND request_id=?`,
			taskID, evidence.Source, requestID).Scan(&record.ID, &payload)
		switch {
		case err == nil:
			record.Evidence, rejected = decodeVerification(phase, payload, evidence.Source)
			if rejected == nil && !sameCallerEvidence(record.Evidence, evidence) {
				rejected = fmt.Errorf("%s: request payload differs: %w", phase, ErrConflict)
			}
			replay = true
			return rejected
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}

		if err := evidence.Validate(); err != nil {
			rejected = fmt.Errorf("%s: %w", phase, err)
			return rejected
		}
		var taskExists int
		err = tx.QueryRow("SELECT 1 FROM tasks WHERE id=?", taskID).Scan(&taskExists)
		if errors.Is(err, sql.ErrNoRows) {
			rejected = fmt.Errorf("%s: task does not exist: %w", phase, ErrNotFound)
			return rejected
		}
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(evidence)
		if err != nil {
			rejected = errors.New(phase + ": evidence encoding failed")
			return rejected
		}
		record.Evidence = evidence
		return tx.QueryRow(`INSERT INTO verification_records(task_id,source,request_id,evidence_json)
			VALUES (?,?,?,?) RETURNING id`, taskID, evidence.Source, requestID, string(encoded)).Scan(&record.ID)
	})
	if rejected != nil {
		return VerificationRecord{}, false, rejected
	}
	if err != nil {
		return VerificationRecord{}, false, verificationStorageError(ctx, phase, err)
	}
	return record, replay, nil
}

// WorkerVerificationReplay reconciles a lost IPC reply against the original
// ledger entry before observing Git again. A replay cannot claim a new HEAD.
func (s *Store) WorkerVerificationReplay(ctx context.Context, taskID, requestID, expectedHead string, evidence verification.Evidence) (int64, error) {
	const phase = "read verification replay"
	var id int64
	var payload string
	err := s.db.QueryRowContext(ctx, `SELECT id,evidence_json FROM verification_records
		WHERE task_id=? AND source=? AND request_id=?`, taskID, verification.SourceWorker, requestID).Scan(&id, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, verificationStorageError(ctx, phase, err)
	}
	prior, err := decodeVerification(phase, payload, verification.SourceWorker)
	if err != nil {
		return 0, err
	}
	if prior.Binding.ObservedCommit != expectedHead || !sameCallerEvidence(prior, evidence) {
		return 0, fmt.Errorf("%s: request payload differs: %w", phase, ErrConflict)
	}
	return id, nil
}

// ListVerification reads the task's ledger in ascending append order. A task
// with no recorded evidence returns an empty result without error.
func (s *Store) ListVerification(ctx context.Context, taskID string) ([]VerificationRecord, error) {
	const phase = "list verification records"
	rows, err := s.db.QueryContext(ctx, `SELECT id,source,request_id,evidence_json
		FROM verification_records WHERE task_id=? ORDER BY id`, taskID)
	if err != nil {
		return nil, verificationStorageError(ctx, phase, err)
	}
	defer rows.Close()
	var records []VerificationRecord
	for rows.Next() {
		record := VerificationRecord{TaskID: taskID}
		var source verification.Source
		var payload string
		if err := rows.Scan(&record.ID, &source, &record.RequestID, &payload); err != nil {
			return nil, verificationStorageError(ctx, phase, err)
		}
		record.Evidence, err = decodeVerification(phase, payload, source)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, verificationStorageError(ctx, phase, err)
	}
	return records, nil
}

func decodeVerification(phase, payload string, source verification.Source) (verification.Evidence, error) {
	var evidence verification.Evidence
	if err := json.Unmarshal([]byte(payload), &evidence); err != nil ||
		evidence.Source != source || evidence.Validate() != nil {
		return verification.Evidence{}, errors.New(phase + ": persisted evidence is invalid")
	}
	return evidence, nil
}

func sameCallerEvidence(a, b verification.Evidence) bool {
	if a.Source != b.Source || a.Identifier != b.Identifier || a.Command != b.Command ||
		a.Result != b.Result || a.ArtifactIndex != b.ArtifactIndex || len(a.Scopes) != len(b.Scopes) {
		return false
	}
	left, right := slices.Clone(a.Scopes), slices.Clone(b.Scopes)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func validVerificationRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r == '.', r == '_', r == ':', r == '-':
		default:
			return false
		}
	}
	return true
}

func verificationStorageError(ctx context.Context, phase string, err error) error {
	if cause := ctx.Err(); cause != nil {
		return fmt.Errorf("%s: %w", phase, cause)
	}
	// SQLite messages can include paths, raw payloads and trigger data.
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return fmt.Errorf("%s: SQLite error code %d", phase, sqliteErr.Code())
	}
	return errors.New(phase + ": database operation failed")
}
