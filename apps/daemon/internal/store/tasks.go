package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Task struct {
	ID              string    `json:"id"`
	IssueKey        string    `json:"issue_key"`
	Repo            string    `json:"repo"`
	IssueNumber     int       `json:"issue_number"`
	Title           string    `json:"title"`
	State           string    `json:"state"`
	DependsOn       []string  `json:"depends_on"`
	Branch          string    `json:"branch,omitempty"`
	PRNumber        int       `json:"pr_number,omitempty"`
	PRURL           string    `json:"pr_url,omitempty"`
	PRBody          string    `json:"-"`
	ReviewedSHA     string    `json:"reviewed_sha,omitempty"`
	ReviewRounds    int       `json:"review_rounds"`
	Steering        []string  `json:"steering"`
	ReconcileReason string    `json:"reconcile_reason,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	Revision        int64     `json:"revision"`
	ResumeState     string    `json:"-"`
	LeadSessionID   string    `json:"lead_session_id,omitempty"`
	PendingEffect   string    `json:"pending_effect,omitempty"`
	ReviewedBaseSHA string    `json:"reviewed_base_sha,omitempty"`
	ReplyText       string    `json:"-"`
	ReviewReport    string    `json:"review_report,omitempty"`
	ApprovedSHA     string    `json:"-"`
	ReconcileAction string    `json:"-"`
	ActiveSince     time.Time `json:"-"`
	ActiveMS        int64     `json:"active_ms"`
	BudgetStartedAt time.Time `json:"-"`
	BudgetBaseMS    int64     `json:"-"`
	BudgetExceeded  string    `json:"budget_exceeded,omitempty"`
	SetupComplete   bool      `json:"-"`
}

const taskFields = `id, issue_key, repo, issue_number, title, state, depends_on_json,
	branch, pr_number, pr_url, reviewed_sha, review_rounds, steering_json, reconcile_reason,
	created_at, updated_at, revision, resume_state, lead_session_id, pending_effect,
	reviewed_base_sha, reply_text, review_report, approved_sha, reconcile_action,
	active_since, active_ms, budget_started_at, budget_base_ms, budget_exceeded, setup_complete, pr_body`

type rowScanner interface {
	Scan(...any) error
}

func readTask(row rowScanner) (Task, error) {
	task := Task{}
	var createdAt, updatedAt, activeSince, budgetStartedAt int64
	var dependencies, steering string
	err := row.Scan(&task.ID, &task.IssueKey, &task.Repo, &task.IssueNumber,
		&task.Title, &task.State, &dependencies, &task.Branch, &task.PRNumber, &task.PRURL,
		&task.ReviewedSHA, &task.ReviewRounds, &steering, &task.ReconcileReason,
		&createdAt, &updatedAt, &task.Revision, &task.ResumeState, &task.LeadSessionID, &task.PendingEffect,
		&task.ReviewedBaseSHA, &task.ReplyText, &task.ReviewReport, &task.ApprovedSHA,
		&task.ReconcileAction, &activeSince, &task.ActiveMS, &budgetStartedAt, &task.BudgetBaseMS,
		&task.BudgetExceeded, &task.SetupComplete, &task.PRBody)
	if err != nil {
		return Task{}, ifMissing(err)
	}
	task.CreatedAt, task.UpdatedAt = fromNS(createdAt), fromNS(updatedAt)
	task.ActiveSince, task.BudgetStartedAt = fromNS(activeSince), fromNS(budgetStartedAt)
	if err := decode("task dependencies", dependencies, &task.DependsOn); err != nil {
		return Task{}, err
	}
	if err := decode("task steering", steering, &task.Steering); err != nil {
		return Task{}, err
	}
	return task, nil
}

func (s *Store) Task(ctx context.Context, id string) (Task, error) {
	return readTask(s.db.QueryRowContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE id=?", id))
}

func (tx *Tx) Task(id string) (Task, error) {
	return readTask(tx.QueryRow("SELECT "+taskFields+" FROM tasks WHERE id=?", id))
}

func (s *Store) TaskDetails(ctx context.Context, id string) (Task, []Run, *Attention, error) {
	var task Task
	var runs []Run
	var attention *Attention
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		task, err = tx.Task(id)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+runFields+" FROM run_history WHERE task_id=? ORDER BY id", id)
		if err != nil {
			return err
		}
		runs, err = collectRuns(rows)
		if err != nil {
			return err
		}
		open, err := tx.OpenAttention(id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		attention = &open
		return nil
	})
	return task, runs, attention, err
}

type Filter struct {
	Repo           string
	State          string
	NeedsAttention *bool
}

func (s *Store) Tasks(ctx context.Context, filter Filter) ([]Task, int64, error) {
	var tasks []Task
	var eventID int64
	err := s.Change(ctx, func(tx *Tx) error {
		query := "SELECT " + taskFields + " FROM tasks WHERE 1=1"
		args := make([]any, 0, 2)
		if filter.Repo != "" {
			query += " AND repo=?"
			args = append(args, filter.Repo)
		}
		if filter.State != "" {
			query += " AND state=?"
			args = append(args, filter.State)
		}
		if filter.NeedsAttention != nil {
			query += " AND EXISTS(SELECT 1 FROM attentions WHERE status='open' AND task_id=tasks.id)=?"
			args = append(args, *filter.NeedsAttention)
		}
		rows, err := tx.Query(query+" ORDER BY created_at, repo, issue_number", args...)
		if err != nil {
			return err
		}
		tasks, err = collectTasks(rows)
		if err != nil {
			return err
		}
		return tx.QueryRow("SELECT COALESCE(MAX(id),0) FROM api_events").Scan(&eventID)
	})
	return tasks, eventID, err
}

func collectTasks(rows *sql.Rows) ([]Task, error) {
	defer rows.Close()
	tasks := make([]Task, 0)
	for rows.Next() {
		task, err := readTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (tx *Tx) insertTask(task Task, now time.Time) error {
	task.IssueKey = strings.ToLower(task.IssueKey)
	hash := sha256.Sum256([]byte(task.IssueKey))
	task.ID = fmt.Sprintf("t-%x", hash[:16])
	task.Revision, task.UpdatedAt = 1, now
	if task.DependsOn == nil {
		task.DependsOn = []string{}
	}
	task.Steering = []string{}
	dependencies, err := encode(task.DependsOn)
	if err != nil {
		return err
	}
	result, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,depends_on_json,
		created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(issue_key) DO NOTHING`,
		task.ID, task.IssueKey, task.Repo, task.IssueNumber, task.Title, task.State,
		dependencies, ns(task.CreatedAt), ns(now))
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		return err
	}
	return tx.Event("task.updated", task.ID, task)
}

func (tx *Tx) SaveTask(task *Task) error {
	steering, err := encode(task.Steering)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	task.ActiveMS = task.activeMilliseconds(now)
	task.ActiveSince = time.Time{}
	active := IsActive(task.State)
	if task.State == NeedsInput {
		var err error
		active, err = tx.HasRunningWorkers(task.ID)
		if err != nil {
			return err
		}
	}
	if active {
		task.ActiveSince = now
	}
	result, err := tx.Exec(`UPDATE tasks SET state=?,branch=?,pr_number=?,pr_url=?,reviewed_sha=?,
		review_rounds=?,steering_json=?,reconcile_reason=?,updated_at=?,revision=revision+1,
		resume_state=?,lead_session_id=?,pending_effect=?,reviewed_base_sha=?,reply_text=?,
		review_report=?,approved_sha=?,reconcile_action=?,active_since=?,active_ms=?,budget_started_at=?,
		budget_base_ms=?,budget_exceeded=?,setup_complete=?,pr_body=? WHERE id=? AND revision=?`,
		task.State, task.Branch, task.PRNumber, task.PRURL, task.ReviewedSHA, task.ReviewRounds,
		steering, task.ReconcileReason, ns(now), task.ResumeState, task.LeadSessionID,
		task.PendingEffect, task.ReviewedBaseSHA, task.ReplyText, task.ReviewReport,
		task.ApprovedSHA, task.ReconcileAction, ns(task.ActiveSince), task.ActiveMS, ns(task.BudgetStartedAt),
		task.BudgetBaseMS, task.BudgetExceeded, task.SetupComplete, task.PRBody, task.ID, task.Revision)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	task.Revision++
	task.UpdatedAt = now
	return tx.Event("task.updated", task.ID, task)
}

func requireOne(result sql.Result) error {
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrConflict
	}
	return err
}
