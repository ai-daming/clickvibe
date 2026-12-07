package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

type Cursor struct {
	Repo      string
	StartedAt time.Time
	Cursor    time.Time
}

func (s *Store) GetOrStartCursor(ctx context.Context, repo string, now time.Time) (Cursor, error) {
	var cursor Cursor
	var startedAt, position int64
	err := s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO discovery_cursors(repo,started_at,cursor)
			VALUES (?,?,?) ON CONFLICT(repo) DO NOTHING`, repo, ns(now), ns(now))
		if err != nil {
			return err
		}
		return tx.QueryRow(`SELECT repo,started_at,cursor FROM discovery_cursors WHERE repo=?`, repo).
			Scan(&cursor.Repo, &startedAt, &position)
	})
	cursor.StartedAt, cursor.Cursor = fromNS(startedAt), fromNS(position)
	return cursor, err
}

// DiscoveryStartedAt reads the immutable discovery start floor (started_at)
// for a repo with a pure SQL read. Unlike GetOrStartCursor it never writes,
// so it cannot initialize a cursor: an empty time and ErrNotFound report
// that discovery has not started for the repo yet.
func (s *Store) DiscoveryStartedAt(ctx context.Context, repo string) (time.Time, error) {
	var startedAt int64
	err := s.db.QueryRowContext(ctx,
		"SELECT started_at FROM discovery_cursors WHERE repo=?", repo).Scan(&startedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromNS(startedAt), nil
}

func (s *Store) GetDeferred(ctx context.Context, repo string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT issue_key FROM deferred_issues WHERE repo=?", repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deferred []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		deferred = append(deferred, key)
	}
	return deferred, rows.Err()
}

func (s *Store) CommitDiscovery(ctx context.Context, repo string, position time.Time, tasks []Task, deferred []string) error {
	return s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec("UPDATE discovery_cursors SET cursor=? WHERE repo=? AND cursor<=?",
			ns(position), repo, ns(position))
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
		for _, task := range tasks {
			if err := tx.insertTask(task, position); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM deferred_issues WHERE repo=?", repo); err != nil {
			return err
		}
		for _, key := range deferred {
			if _, err := tx.Exec(`INSERT INTO deferred_issues(repo,issue_key)
				VALUES (?,?) ON CONFLICT DO NOTHING`, repo, key); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) WaitingTasks(ctx context.Context, repo string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE repo=? AND state=?", repo, WaitingDeps)
	if err != nil {
		return nil, err
	}
	return collectTasks(rows)
}

// IsTaskMerged reports whether this Daemon has delivered the dependency.
func (s *Store) IsTaskMerged(ctx context.Context, issueKey string) (bool, error) {
	var merged bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM tasks WHERE issue_key=? AND state=?
	)`, strings.ToLower(strings.TrimSpace(issueKey)), Merged).Scan(&merged); err != nil {
		return false, err
	}
	return merged, nil
}

func (s *Store) Unblock(ctx context.Context, id string) (bool, error) {
	err := s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(id)
		if err != nil {
			return err
		}
		if task.State != WaitingDeps {
			return ErrConflict
		}
		task.State = Queued
		return tx.SaveTask(&task)
	})
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
	return err == nil, err
}
