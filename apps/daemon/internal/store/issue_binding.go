package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
)

func migrateV41(tx *Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS issue_bindings(
			issue_key TEXT PRIMARY KEY COLLATE NOCASE,
			intake_id TEXT UNIQUE,
			admitted INTEGER NOT NULL DEFAULT 0,
			create_only INTEGER NOT NULL DEFAULT 0,
			require_spec INTEGER NOT NULL DEFAULT 0,
			linking INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS issue_supplements(
			issue_key TEXT COLLATE NOCASE,
			intake_id TEXT,
			message_id TEXT,
			body TEXT,
			UNIQUE(intake_id,message_id)
		);
		INSERT OR IGNORE INTO issue_bindings(issue_key,intake_id,admitted,create_only,require_spec)
		SELECT issue_key,intake_id,status='admitted',create_only,1
		FROM task_specs
		WHERE intake_id!='';
		INSERT OR IGNORE INTO issue_bindings(issue_key,intake_id,admitted,create_only,require_spec)
		SELECT
			json_extract(CAST(data AS TEXT),'$.issue_key'),
			intake_sessions.id,
			EXISTS(SELECT 1 FROM tasks t WHERE t.issue_key=json_extract(CAST(intake_sessions.data AS TEXT),'$.issue_key') AND (t.state NOT IN ('queued','waiting_deps') OR t.branch!='' OR t.session_id!='' OR t.lead_session_id!='' OR t.pr_number>0)),
			COALESCE(json_extract(CAST(data AS TEXT),'$.create_only'),0),
			COALESCE(json_extract(CAST(data AS TEXT),'$.spec_enabled'),0)
		FROM intake_sessions
		WHERE status='completed'
			AND json_valid(CAST(data AS TEXT))
			AND COALESCE(json_extract(CAST(data AS TEXT),'$.issue_key'),'')!=''
		ORDER BY rowid;
		PRAGMA user_version = 41;
	`)
	return err
}

// IssueBinding describes how a task issue is bound to an intake record.
type IssueBinding struct {
	IntakeID    string
	Admitted    bool
	CreateOnly  bool
	RequireSpec bool
}

// BindIssue binds the issue key to the intake record, reusing an existing
// binding only when it belongs to the same intake.
func (tx *Tx) BindIssue(key, intakeID string, revision int64, createOnly, requireSpec bool) error {
	if key == "" || intakeID == "" || revision < 1 {
		return ErrConflict
	}

	res, err := tx.Exec(`
		INSERT INTO issue_bindings (issue_key, intake_id, admitted, create_only, require_spec)
		VALUES (
			?,
			?,
			EXISTS(
				SELECT 1 FROM tasks
				WHERE issue_key = ?
				  AND (
					state NOT IN ('queued', 'waiting_deps')
					OR branch != ''
					OR resume_state != ''
					OR session_id != ''
					OR lead_session_id != ''
					OR effective_base_branch != ''
					OR pr_number > 0
				  )
			),
			?,
			?
		)
		ON CONFLICT(issue_key) DO UPDATE SET
			linking = 0,
			create_only = max(issue_bindings.create_only, excluded.create_only),
			require_spec = excluded.require_spec,
			admitted = max(issue_bindings.admitted, excluded.admitted)
		WHERE issue_bindings.intake_id = excluded.intake_id
	`, key, intakeID, key, createOnly, requireSpec)
	if err != nil {
		return err
	}
	if err := requireOne(res); err != nil {
		return err
	}

	if requireSpec {
		return tx.BindSpec(key, intakeID, revision, createOnly)
	}
	return nil
}

// IssueBinding returns the binding for the issue key.
func (tx *Tx) IssueBinding(key string) (IssueBinding, error) {
	return readIssueBinding(tx.QueryRow(sqlIssueBindingSelect, key))
}

// ReadIssueBinding returns the binding for the issue key outside a transaction.
func (s *Store) ReadIssueBinding(ctx context.Context, key string) (IssueBinding, error) {
	return readIssueBinding(s.db.QueryRowContext(ctx, sqlIssueBindingSelect, key))
}

const sqlIssueBindingSelect = `
	SELECT intake_id, admitted, create_only, require_spec
	FROM issue_bindings
	WHERE issue_key = ?
`

func readIssueBinding(row rowScanner) (IssueBinding, error) {
	var binding IssueBinding
	err := row.Scan(
		&binding.IntakeID,
		&binding.Admitted,
		&binding.CreateOnly,
		&binding.RequireSpec,
	)
	if err != nil {
		return IssueBinding{}, ifMissing(err)
	}
	return binding, nil
}

// QueueSupplement stores a supplement message for an intake that has not yet
// been admitted.
func (tx *Tx) QueueSupplement(key, intakeID, messageID, text string) error {
	_, err := tx.Exec(`
		INSERT INTO issue_supplements (issue_key, intake_id, message_id, body)
		SELECT ?, ?, ?, ?
		WHERE EXISTS(
			SELECT 1 FROM issue_bindings
			WHERE issue_key = ? AND intake_id = ? AND admitted = 0
		)
		ON CONFLICT(intake_id, message_id) DO NOTHING
	`, key, intakeID, messageID, text, key, intakeID)
	return err
}

// admitIssue marks the task's binding as admitted and hands queued supplements
// to the task.
func (tx *Tx) admitIssue(task *Task) error {
	res, err := tx.Exec(`
		UPDATE issue_bindings
		SET admitted = 1
		WHERE issue_key = ? AND admitted = 0
	`, task.IssueKey)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return nil
	}

	var raw string
	err = tx.QueryRow(`
		SELECT COALESCE(json_group_array(body), '[]')
		FROM (
			SELECT body FROM issue_supplements
			WHERE issue_key = ?
			ORDER BY rowid
		)
	`, task.IssueKey).Scan(&raw)
	if err != nil {
		return err
	}

	var supplements []string
	if err := json.Unmarshal([]byte(raw), &supplements); err != nil {
		return err
	}
	task.Steering = append(task.Steering, supplements...)

	_, err = tx.Exec(`DELETE FROM issue_supplements WHERE issue_key = ?`, task.IssueKey)
	return err
}

// DiscussionLead returns the adapter-owned session of the admitted topic.
// A GitHub-only issue and a topic created before native handoff have no ref.
func (s *Store) DiscussionLead(ctx context.Context, repo, key string) (*leadsession.Ref, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT json_extract(CAST(i.data AS TEXT),'$.native_lead')
 FROM issue_bindings b JOIN intake_sessions i ON i.id=b.intake_id
 WHERE b.issue_key=? AND i.repo=? COLLATE NOCASE
 AND b.admitted=1 AND b.create_only=0 AND b.linking=0
 AND json_extract(CAST(i.data AS TEXT),'$.issue_key')=b.issue_key`, key, repo).Scan(&raw)
	if err == sql.ErrNoRows || err == nil && len(raw) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ref leadsession.Ref
	if err := json.Unmarshal(raw, &ref); err != nil {
		return nil, err
	}
	return &ref, nil
}
