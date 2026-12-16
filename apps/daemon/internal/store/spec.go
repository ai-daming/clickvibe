package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
)

const (
	SpecPending   = "pending"
	SpecAnalyzing = "analyzing"
	SpecQuestion  = "question"
	SpecBlocked   = "blocked"
	SpecSatisfied = "satisfied"
	SpecReady     = "ready"
	SpecAdmitted  = "admitted"
)

const specAdmissionGate = ` AND NOT EXISTS (SELECT 1 FROM task_specs spec WHERE spec.issue_key=tasks.issue_key
	AND spec.status!='admitted' AND (spec.status!='ready' OR spec.create_only!=0 OR EXISTS
	(SELECT 1 FROM deferred_issues WHERE repo=tasks.repo AND issue_key=tasks.issue_key)))`

type DiscoverySpec struct{ Body string }

type SpecJob struct {
	Task          Task
	IntakeID      string
	InputRevision int64
	Generation    int64
	CreateOnly    bool
	Status        string
	Result        SpecResult
}

type SpecResult struct {
	Status        string          `json:"status"`
	BaseSHA       string          `json:"base_sha,omitempty"`
	IssueDigest   string          `json:"issue_digest,omitempty"`
	Summary       string          `json:"summary,omitempty"`
	Specification string          `json:"specification,omitempty"`
	Question      string          `json:"question,omitempty"`
	Details       json.RawMessage `json:"details,omitempty"`
}

func migrateSpecs(tx *Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS task_specs (
		issue_key TEXT PRIMARY KEY COLLATE NOCASE,
		intake_id TEXT NOT NULL DEFAULT '', input_revision INTEGER NOT NULL DEFAULT 0,
		create_only INTEGER NOT NULL DEFAULT 0, generation INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'pending', discovery_digest TEXT NOT NULL DEFAULT '',
		result TEXT NOT NULL DEFAULT '{}');
		CREATE INDEX IF NOT EXISTS task_specs_pending ON task_specs(status,issue_key);
		CREATE UNIQUE INDEX IF NOT EXISTS task_specs_source ON task_specs(intake_id) WHERE intake_id!='';
		PRAGMA user_version = 38;`)
	return err
}

func SpecIssueDigest(title, body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(title+"\x00"+issue.ReviewDigest(body))))
}

func (tx *Tx) discoverSpec(task Task, inserted bool) error {
	digest := SpecIssueDigest(task.Title, task.SpecInput.Body)
	if !inserted {
		var eligible bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE issue_key=? AND state IN ('queued','waiting_deps')
			AND branch='' AND resume_state='' AND session_id='' AND lead_session_id='' AND pr_number=0 AND effective_base_branch=''
			AND NOT EXISTS(SELECT 1 FROM task_specs WHERE issue_key=tasks.issue_key AND status='admitted'))`, task.IssueKey).Scan(&eligible)
		if err != nil || !eligible {
			return err
		}
		dependencies, err := json.Marshal(task.DependsOn)
		if err != nil {
			return err
		}
		changed, err := tx.Exec(`UPDATE tasks SET title=?,state=?,depends_on_json=?,base_branch=?,base_branch_error=?,revision=revision+1,updated_at=?
			WHERE issue_key=? AND (title!=? OR state!=? OR depends_on_json!=? OR base_branch!=? OR base_branch_error!=?)`,
			task.Title, task.State, string(dependencies), task.BaseBranch, task.BaseBranchError, ns(task.UpdatedAt), task.IssueKey,
			task.Title, task.State, string(dependencies), task.BaseBranch, task.BaseBranchError)
		if err != nil {
			return err
		}
		if count, err := changed.RowsAffected(); err != nil {
			return err
		} else if count > 0 {
			fresh, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if err := tx.Event("task.updated", fresh.ID, fresh); err != nil {
				return err
			}
		}
	}
	status := SpecPending
	if strings.Contains(task.SpecInput.Body, "<!-- clickvibe-intake-create:") {
		var unresolved bool
		err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM intake_sessions WHERE repo=? COLLATE NOCASE
			AND json_extract(CAST(data AS TEXT),'$.create_dispatched_at')>0
			AND length(json_extract(CAST(data AS TEXT),'$.create_marker'))>0
			AND instr(char(10)||replace(?,char(13),'')||char(10),char(10)||json_extract(CAST(data AS TEXT),'$.create_marker')||char(10))>0)`, task.Repo, task.SpecInput.Body).Scan(&unresolved)
		if err != nil {
			return err
		}
		if unresolved {
			status = "linking"
		}
	}
	_, err := tx.Exec(`INSERT INTO task_specs(issue_key,status,discovery_digest) VALUES(?,?,?)
		ON CONFLICT(issue_key) DO UPDATE SET discovery_digest=excluded.discovery_digest,
		generation=generation+1,status=CASE WHEN intake_id='' THEN excluded.status ELSE 'pending' END
		WHERE status!='admitted' AND discovery_digest!=excluded.discovery_digest`, task.IssueKey, status, digest)
	return err
}

func (tx *Tx) BindSpec(key, intakeID string, revision int64, createOnly bool) error {
	if intakeID == "" || revision < 1 {
		return ErrConflict
	}
	result, err := tx.Exec(`INSERT INTO task_specs(issue_key,intake_id,input_revision,create_only,status)
		VALUES(?,?,?,?,CASE WHEN EXISTS(SELECT 1 FROM tasks WHERE issue_key=? AND
		(state NOT IN ('queued','waiting_deps') OR branch!='' OR resume_state!='' OR session_id!='' OR lead_session_id!='' OR effective_base_branch!='' OR pr_number>0))
		THEN 'admitted' ELSE 'pending' END)
		ON CONFLICT(issue_key) DO UPDATE SET intake_id=excluded.intake_id, input_revision=excluded.input_revision,
		create_only=MAX(create_only,excluded.create_only),
		generation=generation+(intake_id='' OR input_revision!=excluded.input_revision),
		status=CASE WHEN status='admitted' OR (intake_id!='' AND input_revision=excluded.input_revision)
			THEN status ELSE 'pending' END
		WHERE intake_id='' OR (intake_id=excluded.intake_id AND input_revision<=excluded.input_revision)`, key, intakeID, revision, createOnly, key)
	if err != nil {
		return err
	}
	return requireOne(result)
}

func (tx *Tx) ReleaseUnboundSpec(key, intakeID string) error {
	binding, bErr := tx.IssueBinding(key)
	if bErr == nil {
		if binding.IntakeID != intakeID {
			return ErrConflict
		}
		if _, err := tx.Exec(`DELETE FROM issue_supplements WHERE intake_id=?`, intakeID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM issue_bindings WHERE intake_id=?`, intakeID); err != nil {
			return err
		}
		if !binding.RequireSpec {
			return nil
		}
	} else if !errors.Is(bErr, ErrNotFound) {
		return bErr
	}
	result, err := tx.Exec(`UPDATE task_specs SET intake_id='',input_revision=0,generation=generation+1,
		create_only=0,status=CASE WHEN status='admitted' THEN status ELSE 'pending' END
		WHERE issue_key=? AND intake_id=? AND status IN ('pending','admitted')`, key, intakeID)
	if err != nil {
		return err
	}
	return requireOne(result)
}

const specLookup = `SELECT intake_id,input_revision,generation,create_only,status,result FROM task_specs WHERE issue_key=?`

func readSpec(row rowScanner) (SpecJob, error) {
	var job SpecJob
	var raw string
	err := row.Scan(&job.IntakeID, &job.InputRevision, &job.Generation, &job.CreateOnly, &job.Status, &raw)
	if err != nil {
		return job, ifMissing(err)
	}
	return job, json.Unmarshal([]byte(raw), &job.Result)
}

func (tx *Tx) TaskSpec(key string) (SpecJob, error) {
	return readSpec(tx.QueryRow(specLookup, key))
}

func (tx *Tx) TaskForSpec(key string) (Task, error) {
	return readTask(tx.QueryRow("SELECT "+taskFields+" FROM tasks WHERE issue_key=?", key))
}

func (db *Store) ReadSpec(ctx context.Context, key string) (SpecJob, error) {
	return readSpec(db.db.QueryRowContext(ctx, specLookup, key))
}

func (db *Store) ReleaseSpec(ctx context.Context, job SpecJob) error {
	return db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE task_specs SET status='pending' WHERE issue_key=? AND generation=? AND status='analyzing'`, job.Task.IssueKey, job.Generation)
		return err
	})
}

func (tx *Tx) ResumeManualSpec(task Task, text, channel string) (bool, error) {
	job, err := tx.TaskSpec(task.IssueKey)
	if errors.Is(err, ErrNotFound) || job.Status == SpecAdmitted {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if job.IntakeID != "" || (job.Status != SpecQuestion && job.Status != SpecBlocked && job.Status != SpecSatisfied) {
		return false, ErrConflict
	}
	attention, err := tx.OpenAttention(task.ID)
	if err != nil {
		return false, err
	}
	if err = tx.ResolveAttention(attention, channel, text); err != nil {
		return false, err
	}
	result, err := tx.Exec(`UPDATE task_specs SET status='pending',input_revision=input_revision+1,generation=generation+1 WHERE issue_key=? AND generation=?`, task.IssueKey, job.Generation)
	if err != nil {
		return false, err
	}
	if err = requireOne(result); err != nil {
		return false, err
	}
	task.State, task.ResumeState = Queued, ""
	return true, tx.SaveTask(&task)
}

const specEligible = ` FROM tasks JOIN task_specs USING(issue_key) JOIN discovery_cursors USING(repo)
	WHERE task_specs.status='pending' AND tasks.state='queued' AND discovery_cursors.enabled=1
	AND NOT EXISTS(SELECT 1 FROM intake_sessions AS src WHERE src.id=task_specs.intake_id AND src.connector LIKE 'feishu:%'
		AND json_extract(CAST(src.data AS TEXT),'$.issue_reused')=1 AND COALESCE(json_extract(CAST(src.data AS TEXT),'$.bound'),0)=0)
	AND NOT EXISTS(SELECT 1 FROM deferred_issues WHERE deferred_issues.issue_key=tasks.issue_key)`

func (db *Store) recoverPendingDesign(ctx context.Context) error {
	db.specRecoveryMu.Lock()
	defer db.specRecoveryMu.Unlock()
	if db.specRecovered {
		return nil
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE task_specs SET status='pending',generation=generation+1 WHERE status='analyzing'"); err != nil {
		return err
	}
	db.specRecovered = true
	return nil
}

func (db *Store) PendingSpecRepos(ctx context.Context) ([]string, error) {
	if err := db.recoverPendingDesign(ctx); err != nil {
		return nil, err
	}
	rows, err := db.db.QueryContext(ctx, `SELECT DISTINCT tasks.repo`+specEligible+` ORDER BY tasks.repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []string
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}

func (db *Store) ClaimSpec(ctx context.Context, repo string) (SpecJob, bool, error) {
	var job SpecJob
	if err := db.recoverPendingDesign(ctx); err != nil {
		return job, false, err
	}
	err := db.Change(ctx, func(tx *Tx) error {
		settings, err := tx.NodeOverride()
		if err != nil || settings.Draining || db.UnattachedRunners() > 0 {
			return err
		}
		var id string
		err = tx.QueryRow(`SELECT tasks.id`+specEligible+` AND tasks.repo=? ORDER BY tasks.created_at,tasks.issue_number LIMIT 1`, repo).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		task, err := tx.Task(id)
		if err != nil {
			return err
		}
		changed, err := tx.Exec(`UPDATE task_specs SET status='analyzing',generation=generation+1 WHERE issue_key=? AND status='pending'`, task.IssueKey)
		if err != nil {
			return err
		}
		if err := requireOne(changed); err != nil {
			return err
		}
		job, err = tx.TaskSpec(task.IssueKey)
		job.Task = task
		return err
	})
	return job, err == nil && job.Task.ID != "", err
}

func (tx *Tx) FinishSpec(job SpecJob, result SpecResult) error {
	switch result.Status {
	case SpecReady:
		if result.Specification == "" || result.BaseSHA == "" || result.IssueDigest == "" {
			return ErrConflict
		}
	case SpecQuestion, SpecBlocked, SpecSatisfied, SpecPending:
	default:
		return ErrConflict
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	changed, err := tx.Exec(`UPDATE task_specs SET status=?,result=? WHERE issue_key=? AND generation=? AND intake_id=?
		AND input_revision=? AND status='analyzing' AND EXISTS(SELECT 1 FROM tasks WHERE id=? AND revision=? AND state='queued')`,
		result.Status, string(encoded), job.Task.IssueKey, job.Generation, job.IntakeID, job.InputRevision, job.Task.ID, job.Task.Revision)
	if err != nil {
		return err
	}
	return requireOne(changed)
}
