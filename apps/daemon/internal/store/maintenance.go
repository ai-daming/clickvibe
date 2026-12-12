package store

import (
	"context"
	"time"
)

const disposableLog = `NOT EXISTS (SELECT 1 FROM task_actors retained WHERE retained.id=actor_id AND retained.role='worker' AND retained.worker_identity<>'')`

func (s *Store) DisposableRuns(ctx context.Context, taskID string) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+runFields+` FROM run_history WHERE task_id=? AND log_path<>'' AND `+disposableLog, taskID)
	if err != nil {
		return nil, err
	}
	return collectRuns(rows)
}

func (s *Store) TerminalResources(ctx context.Context) ([]Task, error) {
	// The holds mutex spans the query so a task whose synchronized scheduling
	// hold is being registered or released concurrently is never half-seen:
	// terminal maintenance must not delete the cancelled task's workspace and
	// journal while its committed Reviewer CI handoff still owes a verified
	// cleanup under that hold.
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskFields+
		` FROM tasks WHERE (state='cancelled' AND worktree_cleaned=0) OR
		(state='merged' AND NOT EXISTS (SELECT 1 FROM run_history WHERE task_id=tasks.id AND status IN ('starting','running'))
		 AND (worktree_cleaned=0 OR EXISTS (SELECT 1 FROM run_history WHERE task_id=tasks.id AND log_path<>'' AND `+disposableLog+`)))
		ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	tasks, err := collectTasks(rows)
	if err != nil || len(s.holds) == 0 {
		return tasks, err
	}
	kept := make([]Task, 0, len(tasks))
	for _, task := range tasks {
		if _, held := s.holds[task.ID]; held {
			continue
		}
		kept = append(kept, task)
	}
	return kept, nil
}

func (s *Store) MarkTerminalResourcesCleaned(ctx context.Context, task Task) error {
	return s.Change(ctx, func(tx *Tx) error {
		if task.State != Merged && task.State != Cancelled {
			return ErrConflict
		}
		updated, err := tx.Exec(`UPDATE tasks SET worktree_cleaned=1 WHERE id=? AND state=? AND revision=?
			AND (state<>'merged' OR NOT EXISTS
			 (SELECT 1 FROM run_history WHERE task_id=tasks.id AND status IN ('starting','running')))`,
			task.ID, task.State, task.Revision)
		if err != nil {
			return err
		}
		if err := requireOne(updated); err != nil {
			return err
		}
		actors, err := tx.Actors(task.ID)
		if err != nil {
			return err
		}
		for _, actor := range actors {
			if actor.State == ActorClosed {
				continue
			}
			actor.State = ActorClosed
			if err := tx.SaveActor(&actor); err != nil {
				return err
			}
			if err := tx.DropActorMessages(task.ID, actor.ID); err != nil {
				return err
			}
		}
		if task.State != Merged {
			return nil
		}
		if _, err := tx.Exec("UPDATE task_runs SET log_path='' WHERE task_id=?", task.ID); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE actor_turns SET log_path='' WHERE task_id=? AND "+disposableLog, task.ID)
		return err
	})
}

func (s *Store) ExpiredLogFiles(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT CASE WHEN tasks.state='cancelled' AND `+disposableLog+` THEN runs.log_path ELSE '' END,
		runs.prompt_path FROM run_history runs
		JOIN tasks ON tasks.id=runs.task_id
		WHERE tasks.state IN ('merged','cancelled') AND runs.finished_at>0 AND runs.finished_at<?
		AND ((tasks.state='cancelled' AND runs.log_path<>'') OR runs.prompt_path<>'') AND NOT EXISTS
		(SELECT 1 FROM run_history active WHERE active.task_id=tasks.id AND active.status IN ('starting','running'))`, ns(before))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var logPath, promptPath string
		if err := rows.Scan(&logPath, &promptPath); err != nil {
			return nil, err
		}
		if logPath != "" {
			paths = append(paths, logPath)
		}
		if promptPath != "" {
			paths = append(paths, promptPath)
		}
	}
	return paths, rows.Err()
}

// AgentTempOwner describes a reason to keep an issue's temporary directory.
// Pending covers resumable tasks, in-progress launches, and task holds for
// outstanding Reviewer cleanup.
type AgentTempOwner struct {
	Pending          bool
	PID              int
	ProcessStartTime string
}

// AgentTempOwners reads persisted owners and task-scoped holds together, using
// the same mutex-before-query order as TerminalResources. It releases both the
// SQLite statement and the mutex before callers check liveness or clean up.
func (s *Store) AgentTempOwners(ctx context.Context, repo string, number int) ([]AgentTempOwner, error) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	// An empty task ID identifies a run or actor row.
	rows, err := s.db.QueryContext(ctx, `WITH scope AS (
		SELECT id, state, pending_effect FROM tasks WHERE repo=? AND issue_number=?
	)
	SELECT scope.id, scope.state NOT IN ('merged','cancelled') OR scope.pending_effect<>'', 0, '' FROM scope
	UNION ALL
	SELECT '', r.status IN ('pending','starting') OR
		(r.status='running' AND (r.pid<=0 OR scope.state='merged')), r.pid, r.process_start_time
	FROM scope JOIN run_history r ON r.task_id=scope.id
	WHERE r.status IN ('pending','starting','running') OR r.pid>0
	UNION ALL
	SELECT '', a.state='running', a.pid, a.process_start_time
	FROM scope JOIN task_actors a ON a.task_id=scope.id
	WHERE a.state='running' OR a.pid>0`, repo, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owners []AgentTempOwner
	for rows.Next() {
		var taskID string
		var owner AgentTempOwner
		if err := rows.Scan(&taskID, &owner.Pending, &owner.PID, &owner.ProcessStartTime); err != nil {
			return nil, err
		}
		if taskID != "" && !owner.Pending {
			// A terminal task can still owe verified Reviewer teardown.
			if _, held := s.holds[taskID]; !held {
				continue
			}
			owner.Pending = true
		}
		owners = append(owners, owner)
	}
	return owners, rows.Err()
}
