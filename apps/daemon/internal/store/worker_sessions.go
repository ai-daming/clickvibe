package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type WorkerSession struct {
	RunID      int64     `json:"run_id"`
	Session    string    `json:"session,omitempty"`
	Assignment string    `json:"assignment"`
	Repo       string    `json:"repo"`
	Issue      int       `json:"issue"`
	Started    time.Time `json:"started_at"`
	Status     string    `json:"status"`
}

func (s *Store) WorkerSessions(ctx context.Context, taskID, actorID string, filter WorkerFilter) ([]WorkerSession, error) {
	identity, err := s.activeIdentity(ctx, taskID, actorID)
	if err != nil {
		return nil, err
	}
	where, args, err := filter.conditions("r.started_at")
	if err != nil {
		return nil, err
	}
	query := `SELECT r.id,r.session_id,a.id,t.repo,t.issue_number,r.started_at,r.status` + assignmentSource + ` JOIN actor_turns r ON r.actor_id=a.id WHERE a.worker_identity=? AND a.role='worker'` + where + ` ORDER BY r.started_at DESC,r.id DESC LIMIT 20 OFFSET ?`
	rows, err := s.db.QueryContext(ctx, query, append(append([]any{identity}, args...), filter.Offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []WorkerSession{}
	for rows.Next() {
		var item WorkerSession
		var started int64
		if err := rows.Scan(&item.RunID, &item.Session, &item.Assignment, &item.Repo, &item.Issue, &started, &item.Status); err != nil {
			return nil, err
		}
		item.Started = fromNS(started)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) WorkerSessionLog(ctx context.Context, taskID, actorID string, runID int64) (Run, error) {
	identity, err := s.activeIdentity(ctx, taskID, actorID)
	if err != nil {
		return Run{}, err
	}
	run := Run{ID: runID}
	err = s.db.QueryRowContext(ctx, `SELECT r.log_path FROM actor_turns r JOIN task_actors a ON a.id=r.actor_id WHERE r.id=? AND a.role='worker' AND a.worker_identity=?`, runID, identity).Scan(&run.LogPath)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && run.LogPath == "") {
		return Run{}, errors.New("session log unavailable for this Worker")
	}
	return run, err
}
