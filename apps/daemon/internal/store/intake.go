package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// IntakeRow is one row of the intake_sessions table.
type IntakeRow struct {
	ID           string
	Owner        string
	Connector    string
	Conversation string
	Repo         string
	Status       string
	NextAt       int64
	Data         []byte
}

const intakeFields = `id,owner,connector,conversation,repo,status,next_at,data`

func scanIntake(row interface{ Scan(...any) error }) (IntakeRow, error) {
	var r IntakeRow
	if err := row.Scan(&r.ID, &r.Owner, &r.Connector, &r.Conversation, &r.Repo, &r.Status, &r.NextAt, &r.Data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return IntakeRow{}, ErrNotFound
		}
		return IntakeRow{}, fmt.Errorf("scan intake session: %w", err)
	}
	return r, nil
}

// Intake returns the intake session by ID, or ErrNotFound.
func (tx *Tx) Intake(id string) (IntakeRow, error) {
	return scanIntake(tx.QueryRow("SELECT "+intakeFields+" FROM intake_sessions WHERE id=?", id))
}

func (s *Store) ReadIntake(ctx context.Context, id string) (IntakeRow, error) {
	return scanIntake(s.db.QueryRowContext(ctx, "SELECT "+intakeFields+" FROM intake_sessions WHERE id=?", id))
}

func (s *Store) ReadIntakeByOrigin(ctx context.Context, connector, conversation string) (IntakeRow, error) {
	return scanIntake(s.db.QueryRowContext(ctx, "SELECT "+intakeFields+" FROM intake_sessions WHERE connector=? AND conversation=?", connector, conversation))
}

// IntakeByOrigin returns the intake session for a connector conversation, or ErrNotFound.
func (tx *Tx) IntakeByOrigin(connector, conversation string) (IntakeRow, error) {
	return scanIntake(tx.QueryRow("SELECT "+intakeFields+" FROM intake_sessions WHERE connector=? AND conversation=?", connector, conversation))
}

// InsertIntake inserts a new intake session row.
func (tx *Tx) InsertIntake(row IntakeRow) error {
	_, err := tx.Exec(
		"INSERT INTO intake_sessions (id,owner,connector,conversation,repo,status,next_at,data) VALUES (?,?,?,?,?,?,?,?)",
		row.ID, row.Owner, row.Connector, row.Conversation, row.Repo, row.Status, row.NextAt, row.Data,
	)
	if err != nil {
		return fmt.Errorf("insert intake session %s: %w", row.ID, err)
	}
	return nil
}

// SaveIntake updates an existing intake session row by ID.
func (tx *Tx) SaveIntake(row IntakeRow) error {
	res, err := tx.Exec(
		"UPDATE intake_sessions SET owner=?,connector=?,conversation=?,repo=?,status=?,next_at=?,data=? WHERE id=?",
		row.Owner, row.Connector, row.Conversation, row.Repo, row.Status, row.NextAt, row.Data, row.ID,
	)
	if err != nil {
		return fmt.Errorf("save intake session %s: %w", row.ID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

type IntakeFilter struct {
	Owner        string
	Connector    string
	Conversation string
	Active       bool
	PendingBy    int64
}

func (s *Store) IntakeRows(ctx context.Context, filter IntakeFilter) ([]IntakeRow, error) {
	query := "SELECT " + intakeFields + " FROM intake_sessions WHERE 1=1"
	args := []any{}
	if filter.Owner != "" {
		query += " AND owner=?"
		args = append(args, filter.Owner)
	}
	if filter.Connector != "" {
		query += " AND connector=?"
		args = append(args, filter.Connector)
	}
	if filter.Conversation != "" {
		query += " AND conversation=?"
		args = append(args, filter.Conversation)
	}
	if filter.Active && filter.Conversation == "" {
		query += ` AND (status NOT IN ('cancelled','completed') OR
			(status='completed' AND (NOT COALESCE(json_extract(CAST(data AS TEXT),'$.bound'),0)
			OR EXISTS (SELECT 1 FROM task_specs WHERE intake_id=intake_sessions.id AND status!='admitted')
			OR EXISTS (SELECT 1 FROM issue_bindings WHERE intake_id=intake_sessions.id AND admitted=0)
			OR (json_extract(CAST(data AS TEXT),'$.delivery_id')!='' AND json_extract(CAST(data AS TEXT),'$.delivered_at')=0))))`
	}
	if filter.PendingBy > 0 {
		query += " AND next_at>0 AND next_at<=?"
		args = append(args, filter.PendingBy)
	}
	query += " ORDER BY next_at, rowid"
	if filter.PendingBy > 0 {
		query += " LIMIT 16"
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list intake sessions: %w", err)
	}
	defer rows.Close()
	var out []IntakeRow
	for rows.Next() {
		r, err := scanIntake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// IntakeWritesPending gates only unbound external-task topic creation. It
// reads local reservations, with no Github lookups and no cross-repo pause.
func (s *Store) IntakeWritesPending(ctx context.Context, repo, issueKey string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM intake_sessions
		WHERE repo=? COLLATE NOCASE AND connector LIKE 'feishu:%'
		  AND NOT json_extract(CAST(data AS TEXT),'$.bound')
		  AND (((status='write_unknown' OR json_extract(CAST(data AS TEXT),'$.writing'))
		    AND COALESCE(json_extract(CAST(data AS TEXT),'$.write_phase'),'')<>'attachment')
		       OR json_extract(CAST(data AS TEXT),'$.issue_key')=? COLLATE NOCASE))`, repo, issueKey).Scan(&pending)
	return pending, err
}
