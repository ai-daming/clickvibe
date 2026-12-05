package store

import (
	"context"
	"time"
)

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
		 AND (worktree_cleaned=0 OR EXISTS (SELECT 1 FROM run_history WHERE task_id=tasks.id AND log_path<>'')))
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
		_, err = tx.Exec("UPDATE actor_turns SET log_path='' WHERE task_id=?", task.ID)
		return err
	})
}

func (s *Store) ExpiredLogFiles(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT CASE WHEN tasks.state='cancelled' THEN runs.log_path ELSE '' END,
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
