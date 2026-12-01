package store

import (
	"context"
	"time"
)

func (s *Store) TerminalWorktrees(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskFields+
		" FROM tasks WHERE state IN ('merged','cancelled') AND worktree_cleaned=0 ORDER BY updated_at")
	if err != nil {
		return nil, err
	}
	return collectTasks(rows)
}

func (s *Store) MarkWorktreeCleaned(ctx context.Context, id string) error {
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE tasks SET worktree_cleaned=1 WHERE id=? AND state IN ('merged','cancelled')", id)
		return err
	})
}

func (s *Store) ExpiredLogFiles(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT log_path,prompt_path FROM task_runs
		WHERE finished_at>0 AND finished_at<? AND (log_path<>'' OR prompt_path<>'')`, ns(before))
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
