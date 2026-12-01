package store

import (
	"context"
	"database/sql"
	"time"
)

type Run struct {
	ID               int64      `json:"id"`
	TaskID           string     `json:"task_id"`
	Stage            string     `json:"stage"`
	WaveIndex        int        `json:"wave_index"`
	SubtaskID        string     `json:"subtask_id"`
	SessionID        string     `json:"session_id"`
	Backend          string     `json:"backend"`
	Model            string     `json:"model"`
	PID              int        `json:"pid"`
	ProcessStartTime string     `json:"process_start_time,omitempty"`
	Status           string     `json:"status"`
	TokensIn         int        `json:"tokens_in"`
	TokensOut        int        `json:"tokens_out"`
	DurationMS       int64      `json:"duration_ms"`
	Summary          string     `json:"summary,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

func (s *Store) StartRun(ctx context.Context, run Run) (Run, error) {
	err := s.Change(ctx, func(tx *Tx) error {
		run.Status, run.StartedAt = "starting", time.Now().UTC()
		result, err := tx.Exec(`INSERT INTO task_runs(task_id,stage,wave_index,subtask_id,session_id,
			backend,model,status,started_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			run.TaskID, run.Stage, run.WaveIndex, run.SubtaskID, run.SessionID, run.Backend,
			run.Model, run.Status, ns(run.StartedAt))
		if err != nil {
			return err
		}
		run.ID, err = result.LastInsertId()
		return err
	})
	return run, err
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

func (s *Store) FinishRun(ctx context.Context, run Run) error {
	return s.Change(ctx, func(tx *Tx) error {
		now := time.Now().UTC()
		result, err := tx.Exec(`UPDATE task_runs SET status=?,session_id=?,tokens_in=?,tokens_out=?,duration_ms=?,
			summary=?,finished_at=? WHERE id=? AND status IN ('starting','running')`,
			run.Status, run.SessionID, run.TokensIn, run.TokensOut, now.Sub(run.StartedAt).Milliseconds(),
			run.Summary, ns(now), run.ID)
		if err != nil {
			return err
		}
		return requireOne(result)
	})
}

const runFields = `id,task_id,stage,wave_index,subtask_id,session_id,backend,model,pid,
		process_start_time,status,tokens_in,tokens_out,duration_ms,summary,started_at,finished_at
		`

func (s *Store) Runs(ctx context.Context, taskID string, activeOnly bool) ([]Run, error) {
	query := "SELECT " + runFields + " FROM task_runs WHERE 1=1"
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
	rows, err := tx.Query("SELECT "+runFields+
		" FROM task_runs WHERE task_id=? AND status IN ('starting','running') ORDER BY id", taskID)
	if err != nil {
		return nil, err
	}
	return collectRuns(rows)
}

func collectRuns(rows *sql.Rows) ([]Run, error) {
	defer rows.Close()
	runs := make([]Run, 0)
	for rows.Next() {
		var run Run
		var started, finished int64
		err := rows.Scan(&run.ID, &run.TaskID, &run.Stage, &run.WaveIndex, &run.SubtaskID,
			&run.SessionID, &run.Backend, &run.Model, &run.PID, &run.ProcessStartTime,
			&run.Status, &run.TokensIn, &run.TokensOut, &run.DurationMS, &run.Summary, &started, &finished)
		if err != nil {
			return nil, err
		}
		run.StartedAt = fromNS(started)
		if finished != 0 {
			instant := fromNS(finished)
			run.FinishedAt = &instant
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}
