package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrInvalidWatch reports a remote spec watch missing its identity fields.
var ErrInvalidWatch = errors.New("invalid remote spec watch")

// RemoteSpecWatch is the durable registration of one remote Spec session a
// topic may still need to reach after the session left the daemon's active
// list (issue #506): bound or completed Spec sessions usually disappear from
// active listings, so the Bridge keeps the session id per topic and polls it
// directly. Rows are removed once the spec reaches a terminal state, the
// session is cancelled or the topic is admitted into execution.
type RemoteSpecWatch struct {
	SessionID     string    `json:"session_id"`
	NodeID        string    `json:"node_id"`
	Bot           string    `json:"bot"`
	ChatID        string    `json:"chat_id"`
	RootMessageID string    `json:"root_message_id"`
	ThreadID      string    `json:"thread_id"`
	Repo          string    `json:"repo"`
	Requester     string    `json:"requester"`
	IssueKey      string    `json:"issue_key"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// UpsertRemoteSpecWatch registers or refreshes the watch for one session.
func (s *Store) UpsertRemoteSpecWatch(ctx context.Context, w RemoteSpecWatch) error {
	if w.SessionID == "" || w.NodeID == "" || w.Bot == "" || w.ChatID == "" || w.RootMessageID == "" {
		return fmt.Errorf("remote spec watch requires session, node, bot, chat and root: %w", ErrInvalidWatch)
	}
	now := s.now()
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(
			`INSERT INTO remote_spec_watches
				(session_id, node_id, bot, chat_id, root_message_id, thread_id, repo, requester, issue_key, created_at, updated_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(session_id) DO UPDATE SET
				node_id=excluded.node_id, bot=excluded.bot, chat_id=excluded.chat_id,
				root_message_id=excluded.root_message_id, thread_id=excluded.thread_id,
				repo=excluded.repo, requester=excluded.requester, issue_key=excluded.issue_key,
				updated_at=excluded.updated_at`,
			w.SessionID, w.NodeID, w.Bot, w.ChatID, w.RootMessageID, w.ThreadID,
			w.Repo, w.Requester, w.IssueKey, now.UnixMilli(), now.UnixMilli(),
		)
		return err
	})
}

// RemoteSpecWatch resolves the watch for a topic inside the bot/chat scope
// by root or thread alias. Empty aliases never match.
func (s *Store) RemoteSpecWatch(ctx context.Context, bot, chat, root, thread string) (*RemoteSpecWatch, error) {
	q := `SELECT session_id, node_id, bot, chat_id, root_message_id, thread_id, repo, requester, issue_key, created_at, updated_at
	      FROM remote_spec_watches WHERE bot=? AND chat_id=? AND ((? != '' AND root_message_id=?) OR (? != '' AND thread_id=?))
	      ORDER BY updated_at DESC LIMIT 1`
	rows, err := s.db.QueryContext(ctx, q, bot, chat, root, root, thread, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	w, err := scanRemoteSpecWatch(rows)
	if err != nil {
		return nil, err
	}
	return &w, rows.Err()
}

// RemoteSpecWatches lists every registered watch.
func (s *Store) RemoteSpecWatches(ctx context.Context) ([]RemoteSpecWatch, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT session_id, node_id, bot, chat_id, root_message_id, thread_id, repo, requester, issue_key, created_at, updated_at
		 FROM remote_spec_watches ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []RemoteSpecWatch
	for rows.Next() {
		w, err := scanRemoteSpecWatch(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}

// DeleteRemoteSpecWatch removes the watch for one session; removing an
// unknown session is not an error.
func (s *Store) DeleteRemoteSpecWatch(ctx context.Context, sessionID string) error {
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`DELETE FROM remote_spec_watches WHERE session_id=?`, sessionID)
		return err
	})
}

func scanRemoteSpecWatch(rows interface{ Scan(...any) error }) (RemoteSpecWatch, error) {
	var w RemoteSpecWatch
	var created, updated int64
	if err := rows.Scan(&w.SessionID, &w.NodeID, &w.Bot, &w.ChatID, &w.RootMessageID, &w.ThreadID,
		&w.Repo, &w.Requester, &w.IssueKey, &created, &updated); err != nil {
		return w, err
	}
	w.CreatedAt, w.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	return w, nil
}
