package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type WorkerProfile struct {
	Identity string `json:"identity"`
	Approved bool   `json:"approved"`
	Name     string `json:"name,omitempty"`
	Intro    string `json:"intro,omitempty"`
}

func (s *Store) RecommendationHistory(ctx context.Context, id, offset int64) ([]WorkerAssignment, error) {
	var taskID, identity string
	err := s.db.QueryRowContext(ctx, `SELECT task_id,identity FROM worker_recommendations WHERE id=?`, id).Scan(&taskID, &identity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.workerAssignments(ctx, taskID, identity, WorkerFilter{Offset: offset})
}

type WorkerRecommendation struct {
	ID       int64     `json:"id"`
	Identity string    `json:"identity"`
	TaskID   string    `json:"task_id"`
	Repo     string    `json:"repo"`
	Issue    int       `json:"issue"`
	Title    string    `json:"title"`
	Reason   string    `json:"reason"`
	Status   string    `json:"status"`
	Created  time.Time `json:"created_at"`
	Name     string    `json:"name,omitempty"`
}

func (s *Store) WorkerProfile(ctx context.Context, taskID, key string) (WorkerProfile, error) {
	var profile WorkerProfile
	if key == "" {
		return profile, ErrNotFound
	}
	err := s.db.QueryRowContext(ctx, `SELECT a.worker_identity,p.identity IS NOT NULL,coalesce(p.name,''),coalesce(p.intro,'')`+assignmentSource+`
	WHERE a.role='worker' AND a.worker_identity<>'' AND t.repo=(SELECT repo FROM tasks WHERE id=?) COLLATE NOCASE
	AND (a.worker_identity=? OR p.name=?) LIMIT 1`, taskID, key, key).Scan(&profile.Identity, &profile.Approved, &profile.Name, &profile.Intro)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return profile, err
}

func (tx *Tx) WorkerName(identity string) (string, bool, error) {
	var name string
	err := tx.QueryRow(`SELECT name FROM worker_profiles WHERE identity=?`, identity).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}

func (s *Store) EditWorkerProfile(ctx context.Context, taskID, actorID, field, value string) error {
	value = strings.TrimSpace(value)
	return s.Change(ctx, func(tx *Tx) error {
		actor, err := tx.Actor(taskID, actorID)
		if err != nil {
			return err
		}
		if actor.Role != "worker" || actor.WorkerIdentity == "" || (actor.State != ActorRunning && actor.State != ActorIdle) {
			return errors.New("no active Worker identity")
		}
		identity := actor.WorkerIdentity
		name, approved, err := tx.WorkerName(identity)
		if err != nil {
			return err
		}
		if !approved {
			return errors.New("Worker not yet approved for naming")
		}
		switch field {
		case "name":
			if name != "" {
				return errors.New("Worker already named")
			}
			if value == "" || utf8.RuneCountInString(value) > 64 || strings.HasPrefix(strings.ToUpper(value), "W-") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
				return errors.New("use a name of 1–64 characters without control characters or the W- ID prefix")
			}
			result, err := tx.Exec(`UPDATE OR IGNORE worker_profiles SET name=? WHERE identity=? AND name=''`, value, identity)
			if err != nil {
				return err
			}
			if err := requireOne(result); err != nil {
				return errors.New("name unavailable; choose a different name")
			}
			return nil
		case "intro":
			if name == "" {
				return errors.New("choose a name before publishing an introduction")
			}
			if utf8.RuneCountInString(value) > 2048 {
				return errors.New("introduction exceeds 2048 characters")
			}
			_, err := tx.Exec(`UPDATE worker_profiles SET intro=? WHERE identity=?`, value, identity)
			return err
		default:
			return errors.New("unknown profile field")
		}
	})
}

func (s *Store) RecommendWorker(ctx context.Context, taskID, identity, reason string) error {
	reason = strings.TrimSpace(reason)
	if identity == "" || reason == "" || utf8.RuneCountInString(reason) > 2048 {
		return errors.New("provide a Worker identity and a reason of 1–2048 characters")
	}
	return s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`INSERT INTO worker_recommendations(identity,task_id,reason,created_at)
		SELECT ?,?,?,? WHERE EXISTS (SELECT 1 FROM task_actors WHERE task_id=? AND role='worker' AND worker_identity=?)
		AND NOT EXISTS (SELECT 1 FROM worker_profiles WHERE identity=?) ON CONFLICT DO NOTHING`, identity, taskID, reason, ns(time.Now()), taskID, identity, identity)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return errors.New("only an intern from this task without a pending recommendation here can be recommended")
		}
		return nil
	})
}

func (s *Store) WorkerRecommendations(ctx context.Context, status string, offset int64) ([]WorkerRecommendation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.identity,r.task_id,t.repo,t.issue_number,t.title,r.reason,r.status,r.created_at,coalesce(p.name,'')
	FROM worker_recommendations r JOIN tasks t ON t.id=r.task_id LEFT JOIN worker_profiles p ON p.identity=r.identity
	WHERE r.status=? ORDER BY r.id DESC LIMIT 20 OFFSET ?`, status, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []WorkerRecommendation{}
	for rows.Next() {
		var item WorkerRecommendation
		var created int64
		if err := rows.Scan(&item.ID, &item.Identity, &item.TaskID, &item.Repo, &item.Issue, &item.Title, &item.Reason, &item.Status, &created, &item.Name); err != nil {
			return nil, err
		}
		item.Created = fromNS(created)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) DecideWorker(ctx context.Context, id int64, status string) error {
	if status != "approved" && status != "declined" {
		return ErrConflict
	}
	return s.Change(ctx, func(tx *Tx) error {
		var identity, current string
		err := tx.QueryRow(`SELECT identity,status FROM worker_recommendations WHERE id=?`, id).Scan(&identity, &current)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || current == status {
			return err
		}
		if current != "pending" {
			return ErrConflict
		}
		if status == "approved" {
			if _, err := tx.Exec(`INSERT INTO worker_profiles(identity) VALUES(?)`, identity); err != nil {
				return err
			}
		}
		result, err := tx.Exec(`UPDATE worker_recommendations SET status=?,decided_at=? WHERE identity=? AND status='pending' AND (id=? OR ?='approved')`, status, ns(time.Now()), identity, id, status)
		if err != nil {
			return err
		}
		if status == "declined" {
			return requireOne(result)
		}
		return nil
	})
}
