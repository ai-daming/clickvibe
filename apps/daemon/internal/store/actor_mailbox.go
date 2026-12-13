package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Durable mailbox message kinds delivered to task actors. Kinds are part of
// the store integration contract: the runner consumes them verbatim.
const (
	// MailboxBaseBranchStale tells the Lead that origin/<base_branch> advanced
	// past the frozen baseline (Done Gate, APPROVE Gate, or merge lock). It
	// reuses the plain pending-mailbox semantics: pending messages coalesce in
	// id order into the Lead's next turn (actor-orchestration.md §5.2).
	MailboxBaseBranchStale = "base_branch_stale"
	// MailboxCIChecksFailed reports failed CI checks to the Lead.
	MailboxCIChecksFailed = "ci_checks_failed"
	// MailboxReviewOutcome carries a gated independent review verdict.
	MailboxReviewOutcome = "review_outcome"
	// MailboxHumanReply carries a natural-language human reply or steer to the
	// Lead. Unlike the plain pending-mailbox kinds it carries the originating
	// phase so the Lead can route the reply to the right worker turn.
	MailboxHumanReply = "human_reply"
	// MailboxSteer carries human steering to Lead or Lead steering to a Worker.
	MailboxSteer = "steer"
	// MailboxWorkerCommand has a durable issue step. Worker steering rows
	// written before that protocol used MailboxSteer.
	MailboxWorkerCommand = "worker_command"
	// MailboxTalk carries an agent-to-agent message (Worker<->Lead or
	// Worker<->Worker) that does not alter task phase. Deduplicated by
	// (task, from, request_id).
	MailboxTalk = "talk"
)

// TalkPayload is the typed payload of a MailboxTalk message. Any topic is
// allowed: Message preserves case and multiline text verbatim.
type TalkPayload struct {
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// TalkResult is the idempotent outcome of queuing a MailboxTalk message.
type TalkResult struct {
	MessageID int64
	// Status is the persisted mailbox status of the message: pending for a
	// fresh insert, or the current status of a replayed committed row.
	Status string
}

// LeadReply is the typed payload of a MailboxHumanReply message. Phase records
// the task phase the reply was submitted in, ResumePhase the phase the task
// would resume after human intervention, and AttentionID the linked blocker,
// if any. Older entries can refer to a blocker resolved by the reply.
type LeadReply struct {
	Message     string `json:"message"`
	Phase       string `json:"phase,omitempty"`
	ResumePhase string `json:"resume_phase,omitempty"`
	AttentionID *int64 `json:"attention_id,omitempty"`
	Channel     string `json:"channel,omitempty"`
}

type ActorMessage struct {
	ID          int64           `json:"id"`
	TaskID      string          `json:"task_id"`
	ToActorID   string          `json:"to_actor_id"`
	FromActorID string          `json:"from_actor_id,omitempty"`
	Kind        string          `json:"kind"`
	Interrupt   bool            `json:"interrupt,omitempty"`
	Payload     json.RawMessage `json:"payload"`
	Status      string          `json:"status"`
	CreatedAt   time.Time       `json:"created_at"`
	DeliveredAt time.Time       `json:"delivered_at"`
}

const actorMessageFields = `id,task_id,to_actor_id,from_actor_id,kind,interrupt,payload_json,status,
	created_at,delivered_at`

const pendingActorMessages = `SELECT ` + actorMessageFields + ` FROM actor_mailbox
	WHERE task_id=? AND to_actor_id=? AND status='pending' ORDER BY id`

// ListActorMessages returns the newest messages for a task across all states,
// in ascending ID order.
func (s *Store) ListActorMessages(ctx context.Context, taskID string, limit int) ([]ActorMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+actorMessageFields+` FROM (
		SELECT `+actorMessageFields+` FROM actor_mailbox WHERE task_id=? ORDER BY id DESC LIMIT ?
	) ORDER BY id`, taskID, limit)
	if err != nil {
		return nil, err
	}
	return collectActorMessages(rows)
}

func (s *Store) PendingActorMessages(ctx context.Context, taskID, actorID string) ([]ActorMessage, error) {
	var messages []ActorMessage
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		messages, err = tx.PendingActorMessages(taskID, actorID)
		return err
	})
	return messages, err
}

func (tx *Tx) PendingActorMessages(taskID, actorID string) ([]ActorMessage, error) {
	rows, err := tx.Query(pendingActorMessages, taskID, actorID)
	if err != nil {
		return nil, err
	}
	return collectActorMessages(rows)
}

// HasPendingLeadReply reports whether an undelivered MailboxHumanReply is
// queued for the task's Lead actor.
func (tx *Tx) HasPendingLeadReply(taskID string) (bool, error) {
	var count int
	err := tx.QueryRow(`SELECT COUNT(*) FROM actor_mailbox
		WHERE task_id=? AND to_actor_id=? AND kind=? AND status='pending'`,
		taskID, LeadActorID(taskID), MailboxHumanReply).Scan(&count)
	return count > 0, err
}

// WorkerInputBoundary returns the newest human input to Lead across all
// dispositions and whether any such input still awaits receipt.
func (tx *Tx) WorkerInputBoundary(taskID string) (latestID int64, pending bool, err error) {
	err = tx.QueryRow(`SELECT COALESCE(MAX(id),0), COALESCE(MAX(status='pending'),0)
		FROM actor_mailbox WHERE task_id=? AND to_actor_id=? AND kind IN (?,?)`,
		taskID, LeadActorID(taskID), MailboxHumanReply, MailboxSteer).Scan(&latestID, &pending)
	return latestID, pending, err
}

// MatchesLatestLeadReply verifies the exact natural reply associated with an
// attention. A later mailbox-only reply supersedes it even with identical text.
func (tx *Tx) MatchesLatestLeadReply(attention Attention) (bool, error) {
	var matches bool
	err := tx.QueryRow(`SELECT COALESCE((
		SELECT status IN ('pending','delivered')
			AND json_extract(payload_json,'$.attention_id')=?
			AND json_extract(payload_json,'$.message')=?
		FROM actor_mailbox WHERE task_id=? AND to_actor_id=? AND kind=?
		ORDER BY id DESC LIMIT 1
	),0)`, attention.ID, attention.Response, attention.TaskID, LeadActorID(attention.TaskID), MailboxHumanReply).Scan(&matches)
	return matches, err
}

// RoutePendingLeadReply promotes a Reviewing task with a reply or a review
// coordination event still owed to Lead (for example after a stage drain).
// The caller must save the task when this returns true.
func (tx *Tx) RoutePendingLeadReply(task *Task) (bool, error) {
	if task.State != Reviewing {
		return false, nil
	}
	var pending bool
	err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM actor_mailbox WHERE task_id=? AND to_actor_id=? AND status='pending'
		AND (kind=? OR (kind=? AND json_extract(payload_json,'$.lead_coordination')=1))
	)`, task.ID, LeadActorID(task.ID), MailboxHumanReply, MailboxReviewOutcome).Scan(&pending)
	if err != nil || !pending {
		return false, err
	}
	task.State, task.ResumeState = Running, Reviewing
	return true, nil
}

// IsNoChangesConfirmation is the exact existing human closure vocabulary.
func IsNoChangesConfirmation(text string) bool {
	return text == "无需继续改动，结单" || text == "暂不修复"
}

// IsPartialDeliveryWithdrawal is the exact human vocabulary that ends a
// partial delivery. Withdrawing lets the next merge close the source Issue
// again, so it is held to the human's own words like a no-changes closure.
func IsPartialDeliveryWithdrawal(text string) bool {
	return text == "取消部分交付"
}

func (tx *Tx) LatestLeadReply(taskID string) (LeadReply, error) {
	return tx.latestLeadReply(taskID, " AND status IN ('pending','delivered')")
}

// LastDeliveredLeadReply returns the newest delivered MailboxHumanReply payload
// for the task's Lead actor, or ErrNotFound when none has been delivered.
func (tx *Tx) LastDeliveredLeadReply(taskID string) (LeadReply, error) {
	return tx.latestLeadReply(taskID, " AND status='delivered'")
}

// DeliveredLeadInput reads an original reply already delivered to a recorded
// Lead turn. A review handoff may reference it but does not deliver it again.
func (tx *Tx) DeliveredLeadInput(taskID string, id int64) (ActorMessage, error) {
	rows, err := tx.Query("SELECT "+actorMessageFields+` FROM actor_mailbox
		WHERE id=? AND task_id=? AND to_actor_id=? AND kind=? AND status='delivered'
		AND EXISTS (SELECT 1 FROM lead_turn_inputs WHERE message_id=actor_mailbox.id)`,
		id, taskID, LeadActorID(taskID), MailboxHumanReply)
	if err != nil {
		return ActorMessage{}, err
	}
	messages, err := collectActorMessages(rows)
	if err != nil {
		return ActorMessage{}, err
	}
	if len(messages) == 0 {
		return ActorMessage{}, ErrNotFound
	}
	return messages[0], nil
}

func (tx *Tx) latestLeadReply(taskID, filter string) (LeadReply, error) {
	var data string
	err := tx.QueryRow(`SELECT payload_json FROM actor_mailbox
		WHERE task_id=? AND to_actor_id=? AND kind=?`+filter+` ORDER BY id DESC LIMIT 1`,
		taskID, LeadActorID(taskID), MailboxHumanReply).Scan(&data)
	if err != nil {
		return LeadReply{}, ifMissing(err)
	}
	var reply LeadReply
	if err := json.Unmarshal([]byte(data), &reply); err != nil {
		return LeadReply{}, err
	}
	return reply, nil
}

// LegacyLeadReplyForTurn is used for a turn whose live session predates
// delivery correlation. It cannot reach a reply delivered in an older turn.
func (tx *Tx) LegacyLeadReplyForTurn(taskID string, turnID int64) (LeadReply, error) {
	var data string
	err := tx.QueryRow(`SELECT m.payload_json FROM actor_mailbox m JOIN actor_turns t
		ON t.task_id=m.task_id AND t.actor_id=m.to_actor_id
		WHERE t.task_id=? AND t.id=? AND m.to_actor_id=? AND m.kind=? AND m.status='delivered'
		AND m.delivered_at>=t.started_at AND m.delivered_at<=t.finished_at
		ORDER BY m.id DESC LIMIT 1`, taskID, turnID, LeadActorID(taskID), MailboxHumanReply).Scan(&data)
	if err == sql.ErrNoRows {
		return LeadReply{}, nil
	}
	if err != nil {
		return LeadReply{}, err
	}
	var reply LeadReply
	err = json.Unmarshal([]byte(data), &reply)
	return reply, err
}

func collectActorMessages(rows *sql.Rows) ([]ActorMessage, error) {
	defer rows.Close()
	messages := make([]ActorMessage, 0)
	for rows.Next() {
		var message ActorMessage
		var payload string
		var createdAt, deliveredAt int64
		if err := rows.Scan(&message.ID, &message.TaskID, &message.ToActorID, &message.FromActorID, &message.Kind,
			&message.Interrupt, &payload, &message.Status, &createdAt, &deliveredAt); err != nil {
			return nil, err
		}
		message.Payload = json.RawMessage(payload)
		message.CreatedAt, message.DeliveredAt = fromNS(createdAt), fromNS(deliveredAt)
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func (s *Store) EnqueueActorMessage(ctx context.Context, message ActorMessage) (ActorMessage, error) {
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		message, err = tx.EnqueueActorMessage(message)
		return err
	})
	return message, err
}

func (tx *Tx) EnqueueActorMessage(message ActorMessage) (ActorMessage, error) {
	if message.Kind == "" || !json.Valid(message.Payload) {
		return ActorMessage{}, fmt.Errorf("actor message requires a kind and JSON payload")
	}
	to, err := tx.Actor(message.TaskID, message.ToActorID)
	if err != nil {
		return ActorMessage{}, err
	}
	if to.State == ActorClosed {
		return ActorMessage{}, fmt.Errorf("%w: recipient is closed", ErrConflict)
	}
	if message.FromActorID != "" {
		if _, err := tx.Actor(message.TaskID, message.FromActorID); err != nil {
			return ActorMessage{}, err
		}
	}
	message.CreatedAt = time.Now().UTC()
	message.DeliveredAt = time.Time{}
	message.Status = "pending"
	result, err := tx.Exec(`INSERT INTO actor_mailbox(task_id,to_actor_id,from_actor_id,kind,interrupt,payload_json,created_at)
		VALUES(?,?,?,?,?,?,?)`, message.TaskID, message.ToActorID, message.FromActorID,
		message.Kind, message.Interrupt, string(message.Payload), ns(message.CreatedAt))
	if err != nil {
		return ActorMessage{}, err
	}
	message.ID, err = result.LastInsertId()
	if err != nil {
		return ActorMessage{}, err
	}
	tx.signalTask(message.TaskID)
	return message, nil
}

func (s *Store) MarkActorMessagesDelivered(ctx context.Context, taskID, actorID string, ids []int64) error {
	return s.Change(ctx, func(tx *Tx) error { return tx.MarkActorMessagesDelivered(taskID, actorID, ids) })
}

func (tx *Tx) MarkActorMessagesDelivered(taskID, actorID string, ids []int64) error {
	now := ns(time.Now().UTC())
	for _, id := range ids {
		result, err := tx.Exec(`UPDATE actor_mailbox SET status='delivered',delivered_at=?
			WHERE task_id=? AND to_actor_id=? AND id=? AND status='pending'`, now, taskID, actorID, id)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) DropActorMessages(ctx context.Context, taskID, actorID string) error {
	return s.Change(ctx, func(tx *Tx) error { return tx.DropActorMessages(taskID, actorID) })
}

func (tx *Tx) DropActorMessages(taskID, actorID string) error {
	_, err := tx.Exec("UPDATE actor_mailbox SET status='dropped' WHERE task_id=? AND to_actor_id=? AND status='pending'", taskID, actorID)
	return err
}

// DropWorkerMessages removes exactly these pending messages from automatic
// dispatch. The caller either supersedes them or reserves them before sending.
func (tx *Tx) DropWorkerMessages(taskID, actorID string, ids []int64) error {
	for _, id := range ids {
		result, err := tx.Exec(`UPDATE actor_mailbox SET status='dropped'
			WHERE task_id=? AND to_actor_id=? AND id=? AND status='pending'`, taskID, actorID, id)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
	}
	return nil
}

// SettleIssuedWorkerMessages resolves dropped messages after their outbound
// send. delivered=true acknowledges delivery: dropped becomes delivered and
// stamped with a delivery time. delivered=false rewinds dropped back to
// pending so the mailbox replays the message — only valid when the caller can
// prove the send never reached the session; anything less certain must stay
// dropped for explicit reconciliation. Every restore signals the task so
// watchers rescan the re-pended messages.
func (tx *Tx) SettleIssuedWorkerMessages(taskID, actorID string, ids []int64, delivered bool) error {
	now := ns(time.Now().UTC())
	status := "delivered"
	if !delivered {
		status, now = "pending", 0
	}
	for _, id := range ids {
		result, err := tx.Exec(`UPDATE actor_mailbox SET status=?,delivered_at=?
			WHERE task_id=? AND to_actor_id=? AND id=? AND status='dropped'`, status, now, taskID, actorID, id)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
	}
	if !delivered && len(ids) != 0 {
		tx.signalTask(taskID)
	}
	return nil
}

// EnqueueTalk queues a MailboxTalk message from one actor to another inside
// the caller's transaction. It validates the task phase, resolves and checks
// actors, and deduplicates on (task, from, request_id) before inserting:
// replaying the same request returns the committed message id and current
// status, while a different recipient or payload for the same key is rejected.
func (tx *Tx) EnqueueTalk(task *Task, fromActorID, toActorID string, payload TalkPayload) (TalkResult, error) {
	if fromActorID == "" {
		fromActorID = LeadActorID(task.ID)
	}
	if toActorID == "" || payload.RequestID == "" {
		return TalkResult{}, fmt.Errorf("%w: talk requires a recipient and request id", ErrConflict)
	}
	if fromActorID == toActorID {
		return TalkResult{}, fmt.Errorf("%w: talk cannot target the sender", ErrConflict)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return TalkResult{}, err
	}
	result, found, err := tx.lookupTalk(task.ID, fromActorID, payload.RequestID, toActorID, string(data))
	if err != nil || found {
		return result, err
	}
	if task.State != Running && task.State != NeedsInput {
		return TalkResult{}, fmt.Errorf("%w: task %s is not accepting talk in %s", ErrConflict, task.ID, task.State)
	}
	sender, err := tx.Actor(task.ID, fromActorID)
	if err != nil {
		return TalkResult{}, fmt.Errorf("%w: talk sender %q is not a valid actor of this task", err, fromActorID)
	}
	recipient, err := tx.Actor(task.ID, toActorID)
	if err != nil {
		return TalkResult{}, fmt.Errorf("%w: talk recipient %q is not a valid actor of this task", err, toActorID)
	}
	if err := checkTalkActors(sender, recipient); err != nil {
		return TalkResult{}, err
	}
	message, err := tx.EnqueueActorMessage(ActorMessage{
		TaskID: task.ID, ToActorID: toActorID, FromActorID: fromActorID, Kind: MailboxTalk, Payload: data,
	})
	if err != nil {
		return TalkResult{}, err
	}
	return TalkResult{MessageID: message.ID, Status: message.Status}, nil
}

// lookupTalk finds an existing MailboxTalk for the (task, from, request_id)
// dedup key. A stray row with a different recipient or payload is a conflict.
func (tx *Tx) lookupTalk(taskID, fromActorID, requestID, toActorID, payload string) (TalkResult, bool, error) {
	var id int64
	var status, actualTo, actualPayload string
	err := tx.QueryRow(`SELECT id,status,to_actor_id,payload_json FROM actor_mailbox
		WHERE task_id=? AND from_actor_id=? AND kind=?
		AND json_extract(payload_json,'$.request_id')=? ORDER BY id LIMIT 1`,
		taskID, fromActorID, MailboxTalk, requestID).Scan(&id, &status, &actualTo, &actualPayload)
	if err == sql.ErrNoRows {
		return TalkResult{}, false, nil
	}
	if err != nil {
		return TalkResult{}, false, err
	}
	if actualTo != toActorID || actualPayload != payload {
		return TalkResult{}, false, fmt.Errorf("%w: request id %q was already used for a different talk", ErrConflict, requestID)
	}
	return TalkResult{MessageID: id, Status: status}, true, nil
}

// checkTalkActors requires open actors with a supported in-task direction:
// Workers may talk to the Lead or another Worker, and the Lead only to Workers.
func checkTalkActors(sender, recipient Actor) error {
	if sender.State == ActorClosed {
		return fmt.Errorf("%w: talk sender %q is closed", ErrConflict, sender.ID)
	}
	if recipient.State == ActorClosed {
		return fmt.Errorf("%w: talk recipient %q is closed", ErrConflict, recipient.ID)
	}
	if sender.Role != "lead" && sender.Role != "worker" {
		return fmt.Errorf("%w: talk sender %q has an unsupported role", ErrConflict, sender.ID)
	}
	if recipient.Role != "lead" && recipient.Role != "worker" {
		return fmt.Errorf("%w: talk recipient %q has an unsupported role", ErrConflict, recipient.ID)
	}
	if sender.Role == "lead" && recipient.Role != "worker" {
		return fmt.Errorf("%w: lead may only talk to a worker", ErrConflict)
	}
	return nil
}
