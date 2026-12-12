package store

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

type WorkerAssignment struct {
	Assignment string    `json:"assignment"`
	Name       string    `json:"name,omitempty"`
	Identity   string    `json:"identity"`
	Repo       string    `json:"repo"`
	Issue      int       `json:"issue"`
	Title      string    `json:"title"`
	Label      string    `json:"label"`
	Summary    string    `json:"last_summary,omitempty"`
	State      string    `json:"task_state"`
	Started    time.Time `json:"started_at"`
}

func (s *Store) WorkerHome(identity string) string {
	return filepath.Join(s.workerHomes, identity)
}

func (tx *Tx) CheckWorkerRecall(repo, identity string) error {
	var available bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_actors a JOIN tasks t ON a.task_id=t.id
		WHERE a.role='worker' AND a.worker_identity=? AND a.worker_identity<>'' AND t.repo=? COLLATE NOCASE)
		AND NOT EXISTS(SELECT 1 FROM task_actors WHERE worker_identity=? AND state<>'closed')`, identity, repo, identity).Scan(&available)
	if err != nil {
		return err
	}
	if !available {
		return errors.New("Worker identity unavailable; check cv-worker roster for available Workers in this project")
	}
	return nil
}

type WorkerFilter struct {
	Repo       string `json:"repo,omitempty"`
	Issue      int    `json:"issue,omitempty"`
	Search     string `json:"search,omitempty"`
	Assignment string `json:"assignment,omitempty"`
	Since      string `json:"since,omitempty"`
	Until      string `json:"until,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
}

func (filter WorkerFilter) conditions(clock string) (string, []any, error) {
	if filter.Offset < 0 || filter.Issue < 0 {
		return "", nil, errors.New("negative issue or offset")
	}
	var query string
	var args []any
	if filter.Repo != "" {
		query += " AND t.repo=? COLLATE NOCASE"
		args = append(args, filter.Repo)
	}
	if filter.Issue > 0 {
		query += " AND t.issue_number=?"
		args = append(args, filter.Issue)
	}
	if filter.Assignment != "" {
		query += " AND a.id=?"
		args = append(args, filter.Assignment)
	}
	if filter.Search != "" {
		query += ` AND (instr(lower(t.title||char(10)||a.label||char(10)||a.last_summary),lower(?))>0
			OR EXISTS (SELECT 1 FROM actor_turns past WHERE past.actor_id=a.id AND instr(lower(past.summary),lower(?))>0))`
		args = append(args, filter.Search, filter.Search)
	}
	for index, value := range []string{filter.Since, filter.Until} {
		if value == "" {
			continue
		}
		stamp, err := time.Parse(time.RFC3339, value)
		if err != nil {
			stamp, err = time.Parse(time.DateOnly, value)
			if err != nil {
				return "", nil, errors.New("use YYYY-MM-DD (UTC) or RFC3339 for dates")
			}
			if index == 1 {
				stamp = stamp.AddDate(0, 0, 1)
			}
		}
		query += " AND " + clock + []string{">=?", "<?"}[index]
		args = append(args, ns(stamp))
	}
	return query, args, nil
}

const assignmentSource = ` FROM task_actors a JOIN tasks t ON t.id=a.task_id
	LEFT JOIN worker_profiles p ON p.identity=a.worker_identity `

func (s *Store) WorkerRoster(ctx context.Context, taskID string, filter WorkerFilter) ([]WorkerAssignment, error) {
	return s.workerAssignments(ctx, taskID, "", filter)
}

func (s *Store) activeIdentity(ctx context.Context, taskID, actorID string) (string, error) {
	actor, err := s.Actor(ctx, taskID, actorID)
	if err != nil {
		return "", err
	}
	if actor.Role != "worker" || actor.WorkerIdentity == "" || (actor.State != ActorRunning && actor.State != ActorIdle) {
		return "", errors.New("no active Worker identity")
	}
	return actor.WorkerIdentity, nil
}

func (s *Store) WorkerHistory(ctx context.Context, taskID, actorID string, filter WorkerFilter) ([]WorkerAssignment, error) {
	identity, err := s.activeIdentity(ctx, taskID, actorID)
	if err != nil {
		return nil, err
	}
	return s.workerAssignments(ctx, taskID, identity, filter)
}

func (s *Store) WorkerResume(ctx context.Context, taskID, key string, filter WorkerFilter) ([]WorkerAssignment, error) {
	profile, err := s.WorkerProfile(ctx, taskID, key)
	if err != nil {
		return nil, err
	}
	return s.workerAssignments(ctx, taskID, profile.Identity, filter)
}

func (s *Store) workerAssignments(ctx context.Context, taskID, identity string, filter WorkerFilter) ([]WorkerAssignment, error) {
	where, values, err := filter.conditions("a.created_at")
	if err != nil {
		return nil, err
	}
	query := `SELECT a.id assignment,a.worker_identity identity,coalesce(p.name,'') name,t.repo,t.issue_number,t.title,a.label,t.state,a.created_at started,
	CASE WHEN ? THEN substr(a.last_summary,1,2048) ELSE '' END summary`
	args := []any{identity != "" && filter.Assignment != "", taskID}
	if identity == "" {
		query += `,row_number() OVER(PARTITION BY a.worker_identity ORDER BY a.created_at DESC,a.id DESC) AS pos`
	}
	query += assignmentSource + ` WHERE a.role='worker' AND a.worker_identity<>'' AND t.repo=(SELECT repo FROM tasks WHERE id=?) COLLATE NOCASE`
	if identity == "" {
		query = `SELECT assignment,identity,name,repo,issue_number,title,label,state,started,summary FROM (` + query + where + ` AND NOT EXISTS(SELECT 1 FROM task_actors busy WHERE busy.worker_identity=a.worker_identity AND busy.state<>'closed')) WHERE pos=1`
	} else {
		query += ` AND a.worker_identity=?` + where
		args = append(args, identity)
	}
	args = append(args, values...)
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY started DESC,assignment DESC LIMIT 20 OFFSET ?`, append(args, filter.Offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]WorkerAssignment, 0)
	for rows.Next() {
		var entry WorkerAssignment
		var started int64
		if err := rows.Scan(&entry.Assignment, &entry.Identity, &entry.Name, &entry.Repo, &entry.Issue, &entry.Title, &entry.Label, &entry.State, &started, &entry.Summary); err != nil {
			return nil, err
		}
		entry.Started = fromNS(started)
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
