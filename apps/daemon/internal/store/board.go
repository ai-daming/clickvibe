package store

import (
	"context"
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
		res, err := tx.Exec(`INSERT INTO board_posts(body,repo,issue,task_id,author_role,author_id,published_at)
			VALUES(?,?,?,?,?,?,?)`,
			post.Body, post.Repo, post.Issue, post.TaskID, post.AuthorRole, post.AuthorID, ns(post.PublishedAt))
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
	query := `SELECT id,body,repo,issue,task_id,author_role,author_id,published_at FROM board_posts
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
		if err := rows.Scan(&p.ID, &p.Body, &p.Repo, &p.Issue, &p.TaskID, &p.AuthorRole, &p.AuthorID, &published); err != nil {
			return nil, err
		}
		p.PublishedAt = fromNS(published)
		posts = append(posts, p)
	}
	return posts, rows.Err()
}
