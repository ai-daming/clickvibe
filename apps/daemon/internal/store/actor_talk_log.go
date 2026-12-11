package store

import "context"

// talkLogBatchSize bounds one keyset read of the permanent talk log. Batches
// stay small so the export releases query rows between HTTP writes.
const talkLogBatchSize = 16

// MaxActorTalkMessageID returns the newest permanent talk message ID for the
// task, or 0 when the task has no talk messages. An export captures this
// value at start so later messages do not extend an active export.
func (s *Store) MaxActorTalkMessageID(ctx context.Context, taskID string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM actor_mailbox
		WHERE task_id=? AND kind=?`, taskID, MailboxTalk).Scan(&id)
	return id, err
}

// ActorTalkMessages returns one ascending keyset batch of permanent talk
// messages for the task, strictly after afterID and never beyond maxID.
func (s *Store) ActorTalkMessages(ctx context.Context, taskID string, afterID, maxID int64) ([]ActorMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+actorMessageFields+` FROM actor_mailbox
		WHERE task_id=? AND kind=? AND id>? AND id<=? ORDER BY id LIMIT ?`,
		taskID, MailboxTalk, afterID, maxID, talkLogBatchSize)
	if err != nil {
		return nil, err
	}
	return collectActorMessages(rows)
}
