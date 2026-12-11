package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// BoardPost is a single coordination-board message attributed to a verified
// daemon identity. Attribution fields are set from trusted store state at
// insert time and cannot be overridden by callers.
type BoardPost struct {
	ID          int64     `json:"id"`
	Body        string    `json:"body"`
	Repo        string    `json:"repo"`
	Issue       int       `json:"issue"`
	TaskID      string    `json:"task_id"`
	AuthorRole  string    `json:"author_role"`
	AuthorLabel string    `json:"author_label,omitempty"`
	AuthorID    string    `json:"author_id"`
	PublishedAt time.Time `json:"published_at"`
}

// BoardQuery selects board posts. Before is an exclusive order-key cursor on
// (published_at,id); zero disables it. Limit is clamped by callers.
type BoardQuery struct {
	Repo   string
	Issue  int
	Query  string
	Limit  int
	Before int64
}

// InsertBoardPost atomically stores one post, assigning its ID and UTC
// publish time.
func (s *Store) InsertBoardPost(ctx context.Context, post BoardPost) (BoardPost, error) {
	err := s.Change(ctx, func(tx *Tx) error {
		post.PublishedAt = time.Now().UTC()
		res, err := tx.Exec(`INSERT INTO board_posts(body,repo,issue,task_id,author_role,author_id,author_label,published_at)
			VALUES(?,?,?,?,?,?,?,?)`,
			post.Body, post.Repo, post.Issue, post.TaskID, post.AuthorRole, post.AuthorID, post.AuthorLabel, ns(post.PublishedAt))
		if err != nil {
			return err
		}
		post.ID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return BoardPost{}, err
	}
	return post, nil
}

// BoardOrigin is the project, issue and optional worker label resolved for a
// current board session.
type BoardOrigin struct {
	Repo        string
	Issue       int
	AuthorLabel string
}

// BoardOrigin checks the live identity and resolves its origin in one query.
func (s *Store) BoardOrigin(ctx context.Context, taskID, role, actorID string, runID int64) (BoardOrigin, error) {
	var query string
	var args []any
	switch role {
	case "lead", "worker":
		query = `SELECT t.repo,t.issue_number,CASE WHEN a.role='worker' THEN a.label ELSE '' END
			FROM tasks t
			JOIN task_actors a ON a.task_id=t.id
			WHERE t.id=? AND a.id=? AND a.role=? AND a.state IN (?,?)`
		args = []any{taskID, actorID, role, ActorIdle, ActorRunning}
	case "reviewer":
		query = `SELECT t.repo,t.issue_number,'' FROM tasks t
			JOIN task_runs r ON r.task_id=t.id
			WHERE t.id=? AND r.id=? AND r.role='reviewer' AND r.status IN ('starting','running')`
		args = []any{taskID, runID}
	default:
		return BoardOrigin{}, fmt.Errorf("board: unknown role %q", role)
	}
	var origin BoardOrigin
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&origin.Repo, &origin.Issue, &origin.AuthorLabel)
	return origin, err
}

// BoardPosts returns matching posts, newest first by published_at then id.
func (s *Store) BoardPosts(ctx context.Context, q BoardQuery) ([]BoardPost, error) {
	conditions := []string{"repo=?"}
	args := []any{q.Repo}
	if q.Issue != 0 {
		conditions = append(conditions, "issue=?")
		args = append(args, q.Issue)
	}
	if q.Query != "" {
		conditions = append(conditions, "instr(body,?)>0")
		args = append(args, q.Query)
	}
	if q.Before != 0 {
		conditions = append(conditions, `(published_at,id) < (SELECT published_at,id FROM board_posts WHERE id=?)`)
		args = append(args, q.Before)
	}
	query := `SELECT id,body,repo,issue,task_id,author_role,author_id,author_label,published_at FROM board_posts
		WHERE ` + strings.Join(conditions, " AND ") + `
		ORDER BY published_at DESC, id DESC LIMIT ?`
	args = append(args, q.Limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	posts := make([]BoardPost, 0)
	for rows.Next() {
		var p BoardPost
		var published int64
		if err := rows.Scan(&p.ID, &p.Body, &p.Repo, &p.Issue, &p.TaskID, &p.AuthorRole, &p.AuthorID, &p.AuthorLabel, &published); err != nil {
			return nil, err
		}
		p.PublishedAt = fromNS(published)
		posts = append(posts, p)
	}
	return posts, rows.Err()
}
