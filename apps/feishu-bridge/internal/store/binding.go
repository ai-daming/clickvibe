package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Binding is the unique topic-topic binding between an issue and a Feishu
// thread plus its daemon task.
type Binding struct {
	IssueKey          string    `json:"issue_key"`
	DaemonNodeID      string    `json:"daemon_node_id"`
	TaskID            string    `json:"task_id"`
	Bot               string    `json:"bot"`
	ChatID            string    `json:"chat_id"`
	RootMessageID     string    `json:"root_message_id"`
	ThreadID          string    `json:"thread_id"`
	RequesterOpenID   string    `json:"requester_open_id"`
	LastNotifiedState string    `json:"last_notified_state"`
	LastAttentionID   int64     `json:"last_attention_id"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

const bindingColumns = "issue_key,daemon_node_id,task_id,bot,chat_id,root_message_id,thread_id," +
	"requester_open_id,last_notified_state,last_attention_id,created_at,updated_at"

func scanBinding(row rowScanner) (Binding, error) {
	var b Binding
	var created, updated int64
	if err := row.Scan(&b.IssueKey, &b.DaemonNodeID, &b.TaskID, &b.Bot, &b.ChatID,
		&b.RootMessageID, &b.ThreadID, &b.RequesterOpenID, &b.LastNotifiedState,
		&b.LastAttentionID, &created, &updated); err != nil {
		return Binding{}, ifMissing(err)
	}
	b.CreatedAt = fromMS(created)
	b.UpdatedAt = fromMS(updated)
	return b, nil
}

func readBindingTx(tx *Tx, key string) (Binding, error) {
	return scanBinding(tx.QueryRow("SELECT "+bindingColumns+" FROM thread_bindings WHERE issue_key=?", key))
}

// BindingByIssue loads the binding for a canonical issue key.
func (s *Store) BindingByIssue(ctx context.Context, key string) (*Binding, error) {
	canonical, err := canonicalIssueKey(key)
	if err != nil {
		return nil, err
	}
	row := s.db.QueryRowContext(ctx,
		"SELECT "+bindingColumns+" FROM thread_bindings WHERE issue_key=?", canonical)
	binding, err := scanBinding(row)
	if err != nil {
		return nil, err
	}
	return &binding, nil
}

// BindingByDaemonTask requires an unambiguous binding for the node and task.
func (s *Store) BindingByDaemonTask(ctx context.Context, nodeID, taskID string) (*Binding, error) {
	if nodeID == "" || taskID == "" {
		return nil, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+bindingColumns+
		" FROM thread_bindings WHERE daemon_node_id=? AND task_id=? LIMIT 2", nodeID, taskID)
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
	binding, err := scanBinding(rows)
	if err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, ErrConflict
	}
	return &binding, rows.Err()
}

// BindingByThread resolves a binding inside the bot/chat scope by root
// message and/or thread id. Empty scopes never match anything. When the
// root and thread point at different bindings the lookup fails closed with
// ErrConflict instead of guessing via ORDER BY LIMIT 1.
func (s *Store) BindingByThread(ctx context.Context, bot, chat, root, thread string) (*Binding, error) {
	if bot == "" || chat == "" || (root == "" && thread == "") {
		return nil, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+bindingColumns+" FROM thread_bindings"+
			" WHERE bot=? AND chat_id=?"+
			" AND ((? != '' AND root_message_id=?) OR (? != '' AND thread_id=?))"+
			" ORDER BY issue_key",
		bot, chat, root, root, thread, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []Binding
	for rows.Next() {
		binding, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		matches = append(matches, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(matches) {
	case 0:
		return nil, ErrNotFound
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("%w: root %q and thread %q match different bindings", ErrConflict, root, thread)
	}
}

// ReserveExternalBinding atomically reserves a placeholder binding for an
// externally discovered issue (daemon discovery ran before the bridge scan):
// it reuses the binding when the issue is already bound, refuses while any
// intake in the same repository is promoting or promotion_unknown (the
// outcome of a possible issue creation is not yet known), otherwise inserts
// the placeholder binding and enqueues the root notification. When refused
// the error is ErrPromotionPending and nothing is written.
func (s *Store) ReserveExternalBinding(ctx context.Context, binding Binding, rootNotification Outbox) (*Binding, error) {
	key, err := canonicalIssueKey(binding.IssueKey)
	if err != nil {
		return nil, fmt.Errorf("reserve external binding: %v", err)
	}
	if binding.Bot == "" || binding.ChatID == "" {
		return nil, errors.New("reserve external binding requires bot and chat")
	}
	if rootNotification.Key == "" {
		return nil, errors.New("reserve external binding requires a root notification outbox key")
	}
	binding.IssueKey = key
	var stored *Binding
	err = s.Change(ctx, func(tx *Tx) error {
		existing, err := readBindingTx(tx, key)
		switch {
		case err == nil:
			stored = &existing
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		repo, err := issueRepo(key)
		if err != nil {
			return err
		}
		var inFlight int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM intakes WHERE repo=? AND state IN (?, ?)",
			repo, IntakePromoting, IntakePromotionUnknown).Scan(&inFlight); err != nil {
			return err
		}
		if inFlight > 0 {
			return ErrPromotionPending
		}
		if err := checkBindingLocatorFree(tx, binding); err != nil {
			return err
		}
		now := s.now()
		_, err = tx.Exec(
			"INSERT INTO thread_bindings (issue_key,daemon_node_id,task_id,bot,chat_id,root_message_id,thread_id,"+
				"requester_open_id,last_notified_state,last_attention_id,created_at,updated_at)"+
				" VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
			binding.IssueKey, binding.DaemonNodeID, binding.TaskID, binding.Bot, binding.ChatID,
			binding.RootMessageID, binding.ThreadID, binding.RequesterOpenID,
			"", 0, ms(now), ms(now))
		if err != nil {
			return err
		}
		if rootNotification.IssueKey == "" {
			rootNotification.IssueKey = key
		} else if canonical, err := canonicalIssueKey(rootNotification.IssueKey); err != nil {
			return fmt.Errorf("reserve external binding: %v", err)
		} else if canonical != key {
			return fmt.Errorf("%w: root notification targets %s, not the reserved issue %s", ErrConflict, canonical, key)
		}
		rootNotification.Root = true
		if _, err := enqueueOutboxTx(tx, rootNotification, now); err != nil {
			return err
		}
		created, err := readBindingTx(tx, key)
		if err != nil {
			return err
		}
		stored = &created
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// UpdateBindingTask fills the daemon node/task on a binding. Empty stored
// fields may be filled, and already-set fields may be rewritten with the
// same value, but a conflicting daemon or task id is ErrConflict.
func (s *Store) UpdateBindingTask(ctx context.Context, key, nodeID, taskID string) error {
	canonical, err := canonicalIssueKey(key)
	if err != nil {
		return err
	}
	return s.Change(ctx, func(tx *Tx) error {
		binding, err := readBindingTx(tx, canonical)
		if err != nil {
			return err
		}
		if binding.DaemonNodeID != "" && nodeID != "" && binding.DaemonNodeID != nodeID {
			return fmt.Errorf("%w: issue %s already runs on daemon %s", ErrConflict, canonical, binding.DaemonNodeID)
		}
		if binding.TaskID != "" && taskID != "" && binding.TaskID != taskID {
			return fmt.Errorf("%w: issue %s already bound to task %s", ErrConflict, canonical, binding.TaskID)
		}
		_, err = tx.Exec(
			"UPDATE thread_bindings SET"+
				" daemon_node_id=CASE WHEN ? != '' THEN ? ELSE daemon_node_id END,"+
				" task_id=CASE WHEN ? != '' THEN ? ELSE task_id END,"+
				" updated_at=? WHERE issue_key=?",
			nodeID, nodeID, taskID, taskID, ms(s.now()), canonical)
		return err
	})
}

// RecordNotification updates the last notified state and attention id on a
// binding and enqueues the notification outbox item in the same
// transaction. When item.Key is empty no outbox record is enqueued.
func (s *Store) RecordNotification(ctx context.Context, key, state string, attentionID int64, item Outbox) error {
	canonical, err := canonicalIssueKey(key)
	if err != nil {
		return err
	}
	return s.Change(ctx, func(tx *Tx) error {
		if _, err := readBindingTx(tx, canonical); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"UPDATE thread_bindings SET last_notified_state=?,"+
				" last_attention_id=MAX(last_attention_id, ?), updated_at=? WHERE issue_key=?",
			state, attentionID, ms(s.now()), canonical); err != nil {
			return err
		}
		if item.Key == "" {
			return nil
		}
		if item.IssueKey == "" {
			item.IssueKey = canonical
		}
		_, err := enqueueOutboxTx(tx, item, s.now())
		return err
	})
}

// MarkDeferredTask records daemon work that needs a delayed retry.
func (s *Store) MarkDeferredTask(ctx context.Context, nodeID, taskID string) error {
	if nodeID == "" || taskID == "" {
		return errors.New("deferred task requires node and task id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(
			"INSERT INTO deferred_tasks (node_id,task_id,created_at) VALUES (?,?,?)"+
				" ON CONFLICT (node_id, task_id) DO NOTHING",
			nodeID, taskID, ms(s.now()))
		return err
	})
}

// DeferredTasks lists pending retry task ids for a daemon node.
func (s *Store) DeferredTasks(ctx context.Context, nodeID string) ([]string, error) {
	if nodeID == "" {
		return nil, errors.New("node id is required")
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT task_id FROM deferred_tasks WHERE node_id=? ORDER BY created_at, task_id", nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			return nil, err
		}
		out = append(out, taskID)
	}
	return out, rows.Err()
}

// ClearDeferredTask removes a retry entry; clearing an unknown entry is not
// an error.
func (s *Store) ClearDeferredTask(ctx context.Context, nodeID, taskID string) error {
	if nodeID == "" || taskID == "" {
		return errors.New("clear deferred task requires node and task id")
	}
	_, err := s.db.ExecContext(ctx,
		"DELETE FROM deferred_tasks WHERE node_id=? AND task_id=?", nodeID, taskID)
	return err
}

// BindRemoteIntake atomically connects an accepted Daemon Issue to its
// original Feishu topic and queues both the user receipt and discovery scan.
// The legacy scan key covers both creation and reuse of an existing issue.
func (s *Store) BindRemoteIntake(ctx context.Context, b Binding, receipt Outbox) error {
	key, err := canonicalIssueKey(b.IssueKey)
	if err != nil {
		return err
	}
	receiptKey, err := canonicalIssueKey(receipt.IssueKey)
	if err != nil {
		return err
	}
	if b.Bot == "" || b.ChatID == "" || b.RootMessageID == "" || b.RequesterOpenID == "" || receipt.Root || receipt.Bot != b.Bot || receipt.ChatID != b.ChatID || receipt.RootMessageID != b.RootMessageID || receiptKey != key {
		return ErrConflict
	}
	b.IssueKey = key
	receipt.IssueKey = key
	repo, _, _ := strings.Cut(key, "#")
	scanPayload, err := json.Marshal(OutboundPayload{ScanRepo: repo})
	if err != nil {
		return err
	}
	scan := Outbox{
		Key: "scan:" + key, Bot: b.Bot, ChatID: b.ChatID, RootMessageID: b.RootMessageID,
		ThreadID: b.ThreadID, IssueKey: key, Payload: scanPayload,
	}
	now := s.now()
	return s.Change(ctx, func(tx *Tx) error {
		if err := upsertTrustedBinding(tx, b, Intake{}, now); err != nil {
			return err
		}
		if _, err := enqueueOutboxTx(tx, receipt, now); err != nil {
			return err
		}
		_, err := enqueueOutboxTx(tx, scan, now)
		return err
	})
}
