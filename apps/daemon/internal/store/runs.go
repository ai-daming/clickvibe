package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Run struct {
	ID               int64      `json:"id"`
	TaskID           string     `json:"task_id"`
	ActorID          string     `json:"actor_id,omitempty"`
	TriggerKind      string     `json:"trigger_kind,omitempty"`
	Stage            string     `json:"stage,omitempty"`
	Role             string     `json:"role,omitempty"`
	ParentRunID      *int64     `json:"parent_run_id,omitempty"`
	ResumedFrom      *int64     `json:"resumed_from,omitempty"`
	Label            string     `json:"label,omitempty"`
	PromptPath       string     `json:"prompt_path,omitempty"`
	LogPath          string     `json:"log_path,omitempty"`
	TargetFiles      []string   `json:"target_files"`
	ChangedFiles     []string   `json:"changed_files"`
	Attempt          int        `json:"attempt"`
	LastAction       string     `json:"last_action,omitempty"`
	WorkspaceID      string     `json:"-"`
	WorkspaceBaseSHA string     `json:"-"`
	WaveIndex        int        `json:"wave_index,omitempty"`
	SubtaskID        string     `json:"subtask_id,omitempty"`
	SessionID        string     `json:"session_id"`
	Backend          string     `json:"backend"`
	Model            string     `json:"model"`
	PID              int        `json:"pid"`
	ProcessStartTime string     `json:"process_start_time,omitempty"`
	Status           string     `json:"status"`
	TokensIn         int        `json:"tokens_in"`
	TokensOut        int        `json:"tokens_out"`
	DurationMS       int64      `json:"duration_ms"`
	Summary          string     `json:"result_summary,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

// ModelUnresolved identifies empty and default model names.
func ModelUnresolved(model string) bool {
	model = strings.TrimSpace(model)
	return model == "" || model == "default"
}

func (s *Store) StartRun(ctx context.Context, run Run) (Run, error) {
	return s.StartLoggedRun(ctx, run, nil)
}

// StartLoggedRun assigns the run ID before creating its files, then commits the
// index and starting event together. prepare must not start a nested transaction.
func (s *Store) StartLoggedRun(ctx context.Context, run Run, prepare func(*Run) error) (Run, error) {
	err := s.Change(ctx, func(tx *Tx) error {
		if err := tx.checkRunLinks(run.TaskID, run.ParentRunID, run.ResumedFrom); err != nil {
			return err
		}
		run.Status, run.StartedAt = "starting", time.Now().UTC()
		run.Attempt = max(run.Attempt, 1)
		if run.TargetFiles == nil {
			run.TargetFiles = []string{}
		}
		if run.ChangedFiles == nil {
			run.ChangedFiles = []string{}
		}
		targetFiles, err := encode(run.TargetFiles)
		if err != nil {
			return err
		}
		changedFiles, err := encode(run.ChangedFiles)
		if err != nil {
			return err
		}
		run.ID, err = tx.nextRunID()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO task_runs(id,task_id,stage,role,wave_index,subtask_id,session_id,
			backend,model,status,started_at,parent_run_id,resumed_from,label,target_files_json,
			changed_files_json,attempt,workspace_id,workspace_base_sha) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			run.ID, run.TaskID, run.Stage, run.Role, run.WaveIndex, run.SubtaskID, run.SessionID, run.Backend,
			run.Model, run.Status, ns(run.StartedAt), run.ParentRunID, run.ResumedFrom, run.Label,
			targetFiles, changedFiles, run.Attempt, run.WorkspaceID, run.WorkspaceBaseSHA)
		if err != nil || prepare == nil {
			return err
		}
		if err := prepare(&run); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE task_runs SET prompt_path=?,log_path=? WHERE id=?",
			run.PromptPath, run.LogPath, run.ID); err != nil {
			return err
		}
		if err := tx.emitRun("run.started", run); err != nil {
			return err
		}
		if run.ResumedFrom != nil {
			return tx.emitRun("run.resumed", run)
		}
		return nil
	})
	return run, err
}

// Actor turns and earlier runs share the public run ID namespace.
func (tx *Tx) nextRunID() (int64, error) {
	var id int64
	err := tx.QueryRow(`SELECT 1+MAX(COALESCE((SELECT MAX(id) FROM task_runs),0),
		COALESCE((SELECT seq FROM sqlite_sequence WHERE name='actor_turns'),0))`).Scan(&id)
	return id, err
}

func (tx *Tx) checkRunLinks(taskID string, ids ...*int64) error {
	for _, id := range ids {
		if id == nil {
			continue
		}
		var owner string
		if err := tx.QueryRow("SELECT task_id FROM run_history WHERE id=?", *id).Scan(&owner); err != nil {
			return ifMissing(err)
		}
		if owner != taskID {
			return ErrConflict
		}
	}
	return nil
}

func (s *Store) SetProcess(ctx context.Context, id int64, pid int, started string) error {
	return s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`UPDATE task_runs SET status='running',pid=?,process_start_time=?
			WHERE id=? AND status='starting'`, pid, started, id)
		if err != nil {
			return err
		}
		return requireOne(result)
	})
}

func (s *Store) SetRunSession(ctx context.Context, id int64, sessionID string) error {
	if sessionID == "" {
		return errors.New("agent session is empty")
	}
	return s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`UPDATE task_runs SET session_id=? WHERE id=?
			AND status IN ('starting','running')`, sessionID, id)
		if err != nil {
			return err
		}
		return requireOne(result)
	})
}

// ResolveRunModel records a backend-reported model on an active standalone run.
// The stored value takes precedence over stale callers or later observations.
func (s *Store) ResolveRunModel(ctx context.Context, run Run, reported string) (string, error) {
	reported = strings.TrimSpace(reported)
	if ModelUnresolved(reported) || !ModelUnresolved(run.Model) {
		return run.Model, nil
	}
	var model string
	err := s.Change(ctx, func(tx *Tx) error {
		const active = " WHERE id=? AND task_id=? AND status IN ('starting','running')"
		err := tx.QueryRow("UPDATE task_runs SET model=?"+active+" AND trim(model) IN ('','default') RETURNING model",
			reported, run.ID, run.TaskID).Scan(&model)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.QueryRow("SELECT model FROM task_runs"+active, run.ID, run.TaskID).Scan(&model)
		}
		if err != nil {
			return err
		}
		return tx.emitRunModelResolved(run.TaskID, run.ID, model)
	})
	return model, ifMissing(err)
}

func (tx *Tx) emitRunModelResolved(taskID string, runID int64, model string) error {
	payload := struct {
		RunID   int64  `json:"run_id"`
		TaskID  string `json:"task_id"`
		Role    string `json:"role"`
		ActorID string `json:"actor_id,omitempty"`
		Attempt int    `json:"attempt,omitempty"`
		Label   string `json:"label,omitempty"`
		Model   string `json:"model"`
	}{RunID: runID, TaskID: taskID, Model: model}
	err := tx.QueryRow("SELECT role,actor_id,attempt,label FROM run_history WHERE id=? AND task_id=?", runID, taskID).
		Scan(&payload.Role, &payload.ActorID, &payload.Attempt, &payload.Label)
	if err != nil {
		return ifMissing(err)
	}
	return tx.RunEvent("run.model_resolved", taskID, runID, payload)
}

func (s *Store) RecordRunProgress(ctx context.Context, run Run, action string, in, out int, payload any) error {
	return s.RecordRunProgressAt(ctx, run, action, in, out, payload, 0, 0)
}

func (s *Store) RecordRunProgressAt(ctx context.Context, run Run, action string, in, out int, payload any, seq uint64, index uint32) error {
	return s.recordProgressAt(ctx, run.ID, seq, index, func(tx *Tx) error {
		result, err := tx.Exec(`UPDATE task_runs SET last_action=?,tokens_in=MAX(tokens_in,?),
			tokens_out=MAX(tokens_out,?) WHERE id=? AND task_id=? AND status IN ('starting','running')`,
			action, in, out, run.ID, run.TaskID)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
		return tx.RunEvent("run.progress", run.TaskID, run.ID, payload)
	})
}

func (s *Store) FinishRun(ctx context.Context, run Run) error {
	return s.Change(ctx, func(tx *Tx) error { return tx.FinishRun(run) })
}

func (tx *Tx) FinishRun(run Run) error {
	if run.Status == "" || run.Status == "starting" || run.Status == "running" {
		return fmt.Errorf("cannot finish run in state %q", run.Status)
	}
	if run.ChangedFiles == nil {
		run.ChangedFiles = []string{}
	}
	changed, err := encode(run.ChangedFiles)
	if err != nil {
		return err
	}
	now := ns(time.Now().UTC())
	result, err := tx.Exec(`UPDATE task_runs SET status=?,
			session_id=COALESCE(NULLIF(?,''),session_id),tokens_in=MAX(tokens_in,?),
			tokens_out=MAX(tokens_out,?),duration_ms=MAX(0,(?-started_at)/1000000),
			result_summary=?,finished_at=?,changed_files_json=?
			WHERE id=? AND task_id=? AND status IN ('starting','running')`,
		run.Status, run.SessionID, run.TokensIn, run.TokensOut, now, run.Summary, now, changed, run.ID, run.TaskID)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	completed, err := tx.run(run.TaskID, run.ID)
	if err != nil {
		return err
	}
	if completed.LogPath != "" {
		return tx.emitRun("run.finished", completed)
	}
	return nil
}

func (tx *Tx) emitRun(event string, run Run) error {
	payload := struct {
		Run
		RunID int64 `json:"run_id"`
	}{Run: run, RunID: run.ID}
	return tx.RunEvent(event, run.TaskID, run.ID, payload)
}

func (s *Store) Run(ctx context.Context, taskID string, runID int64) (Run, error) {
	return readRun(s.db.QueryRowContext(ctx, "SELECT "+runFields+" FROM run_history WHERE id=? AND task_id=?", runID, taskID))
}

func (tx *Tx) run(taskID string, runID int64) (Run, error) {
	return readRun(tx.QueryRow("SELECT "+runFields+" FROM run_history WHERE id=? AND task_id=?", runID, taskID))
}

const runFields = `id,task_id,stage,role,parent_run_id,label,prompt_path,target_files_json,
	changed_files_json,attempt,log_path,resumed_from,wave_index,subtask_id,session_id,backend,model,pid,
	process_start_time,status,tokens_in,tokens_out,duration_ms,result_summary,started_at,finished_at,
	workspace_id,workspace_base_sha,last_action,actor_id,trigger_kind`

func (s *Store) Runs(ctx context.Context, taskID string, activeOnly bool) ([]Run, error) {
	return s.runs(ctx, taskID, activeOnly, false)
}

func (s *Store) LegacyRuns(ctx context.Context, taskID string, activeOnly bool) ([]Run, error) {
	return s.runs(ctx, taskID, activeOnly, true)
}

func (s *Store) runs(ctx context.Context, taskID string, activeOnly, legacyOnly bool) ([]Run, error) {
	query := "SELECT " + runFields + " FROM run_history WHERE 1=1"
	if legacyOnly {
		query += " AND actor_id=''"
	}
	var args []any
	if taskID != "" {
		query += " AND task_id=?"
		args = append(args, taskID)
	}
	if activeOnly {
		query += " AND status IN ('starting','running')"
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	return collectRuns(rows)
}

func (tx *Tx) ActiveRuns(taskID string) ([]Run, error) {
	return tx.activeRuns(taskID, false)
}

func (tx *Tx) LegacyActiveRuns(taskID string) ([]Run, error) {
	return tx.activeRuns(taskID, true)
}

func (tx *Tx) activeRuns(taskID string, legacyOnly bool) ([]Run, error) {
	query := "SELECT " + runFields + " FROM run_history WHERE task_id=? AND status IN ('starting','running')"
	if legacyOnly {
		query += " AND actor_id=''"
	}
	rows, err := tx.Query(query+" ORDER BY id", taskID)
	if err != nil {
		return nil, err
	}
	return collectRuns(rows)
}

func collectRuns(rows *sql.Rows) ([]Run, error) {
	defer rows.Close()
	runs := make([]Run, 0)
	for rows.Next() {
		run, err := readRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func readRun(row rowScanner) (Run, error) {
	var run Run
	var started, finished int64
	var parent, resumed sql.NullInt64
	var targetFiles, changedFiles string
	err := row.Scan(&run.ID, &run.TaskID, &run.Stage, &run.Role, &parent, &run.Label,
		&run.PromptPath, &targetFiles, &changedFiles, &run.Attempt, &run.LogPath, &resumed,
		&run.WaveIndex, &run.SubtaskID, &run.SessionID, &run.Backend, &run.Model, &run.PID,
		&run.ProcessStartTime, &run.Status, &run.TokensIn, &run.TokensOut, &run.DurationMS,
		&run.Summary, &started, &finished, &run.WorkspaceID, &run.WorkspaceBaseSHA,
		&run.LastAction, &run.ActorID, &run.TriggerKind)
	if err != nil {
		return Run{}, ifMissing(err)
	}
	if parent.Valid {
		run.ParentRunID = &parent.Int64
	}
	if resumed.Valid {
		run.ResumedFrom = &resumed.Int64
	}
	if err := decode("run target files", targetFiles, &run.TargetFiles); err != nil {
		return Run{}, err
	}
	if err := decode("run changed files", changedFiles, &run.ChangedFiles); err != nil {
		return Run{}, err
	}
	run.StartedAt = fromNS(started)
	if finished != 0 {
		instant := fromNS(finished)
		run.FinishedAt = &instant
	}
	return run, nil
}

// LatestDetachedReviewerRun identifies the only run eligible for legacy evidence
// that predates exact reviewer handoff correlations.
func (s *Store) LatestDetachedReviewerRun(ctx context.Context, taskID string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM task_runs
		WHERE task_id=? AND role='reviewer' ORDER BY id DESC LIMIT 1`, taskID).Scan(&id)
	return id, ifMissing(err)
}

// ReviewerCIRepairHandoff finds an exact detached CI handoff even after mailbox delivery.
func (s *Store) ReviewerCIRepairHandoff(ctx context.Context, taskID, handoff string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM actor_mailbox
		WHERE task_id=? AND to_actor_id=? AND kind=? AND json_extract(payload_json, '$.reviewer_handoff')=?`,
		taskID, LeadActorID(taskID), MailboxCIChecksFailed, handoff).Scan(&count)
	return count == 1, err
}

// LatestCIRepairHandoff supplies the historical mailbox evidence for a legacy continuation.
func (s *Store) LatestCIRepairHandoff(ctx context.Context, taskID string) (json.RawMessage, time.Time, error) {
	var data string
	var createdAt int64
	err := s.db.QueryRowContext(ctx, `SELECT payload_json,created_at FROM actor_mailbox
		WHERE task_id=? AND to_actor_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
		taskID, LeadActorID(taskID), MailboxCIChecksFailed).Scan(&data, &createdAt)
	return json.RawMessage(data), fromNS(createdAt), ifMissing(err)
}
