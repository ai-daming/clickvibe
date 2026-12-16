package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

const (
	LeadDecisionPending    = "pending"
	LeadDecisionStarted    = "started"
	LeadDecisionCompleted  = "completed"
	LeadDecisionSuperseded = "superseded"
	LeadDecisionUncertain  = "uncertain"
)

// LeadDecision is private orchestration state. Decision is never an event payload.
type LeadDecision struct {
	TaskID   string
	TurnID   int64
	Action   string
	Decision json.RawMessage
	Status   string
	Outcome  string
	Effect   string
}

// DeliverLeadTurnInputs binds confirmed mailbox delivery to the active turn.
// Both the correlation and the delivery marker commit, or both roll back.
func (tx *Tx) DeliverLeadTurnInputs(turn ActorTurn, ids []int64) error {
	active, err := tx.ActiveActorTurn(turn.TaskID, LeadActorID(turn.TaskID))
	if err != nil {
		return err
	}
	if active.ID != turn.ID || active.ActorID != turn.ActorID {
		return ErrConflict
	}
	var prior int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(message_id),0) FROM lead_turn_inputs WHERE turn_id=?", turn.ID).Scan(&prior); err != nil {
		return err
	}
	if err := tx.MarkActorMessagesDelivered(turn.TaskID, turn.ActorID, ids); err != nil {
		return err
	}
	for _, id := range ids {
		if id <= prior {
			return ErrConflict
		}
		if _, err := tx.Exec("INSERT INTO lead_turn_inputs(turn_id,message_id) VALUES (?,?)", turn.ID, id); err != nil {
			return err
		}
		prior = id
	}
	return nil
}

func (tx *Tx) LeadTurnInputs(taskID string, turnID int64) ([]ActorMessage, error) {
	rows, err := tx.Query("SELECT "+actorMessageFields+` FROM actor_mailbox
		WHERE task_id=? AND to_actor_id=? AND id IN (SELECT message_id FROM lead_turn_inputs WHERE turn_id=?)
		ORDER BY id`, taskID, LeadActorID(taskID), turnID)
	if err != nil {
		return nil, err
	}
	return collectActorMessages(rows)
}

type LeadReplyEvent struct {
	TaskID     string `json:"task_id"`
	TurnID     int64  `json:"turn_id"`
	DecisionID int64  `json:"decision_id"`
	Status     string `json:"status"`
	Text       string `json:"text"`
}

type AcceptedLeadReply struct {
	LeadReplyEvent
	AcceptedAt time.Time `json:"accepted_at"`
}

// AcceptedLeadReplies reads the latest public replies for a single task, in
// chronological order. The decision and mailbox payloads stay private.
func (tx *Tx) AcceptedLeadReplies(taskID string) ([]AcceptedLeadReply, error) {
	rows, err := tx.Query(`SELECT turn_id,status,text,accepted_at FROM lead_public_replies
     WHERE task_id=? ORDER BY accepted_at DESC,turn_id DESC LIMIT 250`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var replies []AcceptedLeadReply
	for rows.Next() {
		var reply AcceptedLeadReply
		var acceptedAt int64
		if err := rows.Scan(&reply.TurnID, &reply.Status, &reply.Text, &acceptedAt); err != nil {
			return nil, err
		}
		reply.TaskID, reply.DecisionID, reply.AcceptedAt = taskID, reply.TurnID, fromNS(acceptedAt)
		replies = append(replies, reply)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(replies)
	return replies, nil
}

// AcceptLeadDecision is called from the transaction that finishes the Lead
// turn. Only one decision and one public reply can commit for that turn.
func (tx *Tx) AcceptLeadDecision(decision LeadDecision, publicText string) error {
	result, err := tx.Exec(`INSERT INTO lead_decisions(turn_id,task_id,action,decision_json,status,outcome)
		SELECT id,task_id,?,?,?,? FROM actor_turns
		WHERE id=? AND task_id=? AND actor_id=? AND status='done'
		ON CONFLICT(turn_id) DO NOTHING`,
		decision.Action, string(decision.Decision), decision.Status, decision.Outcome,
		decision.TurnID, decision.TaskID, LeadActorID(decision.TaskID))
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	acceptedAt := time.Now().UTC()
	if _, err := tx.Exec(`INSERT INTO lead_public_replies(turn_id,task_id,status,text,accepted_at) VALUES (?,?,?,?,?)`,
		decision.TurnID, decision.TaskID, decision.Action, publicText, ns(acceptedAt)); err != nil {
		return err
	}
	if err := tx.insertEventAt("task.lead_reply", decision.TaskID, &decision.TurnID, LeadReplyEvent{
		TaskID: decision.TaskID, TurnID: decision.TurnID, DecisionID: decision.TurnID, Status: decision.Action, Text: publicText,
	}, acceptedAt); err != nil {
		return err
	}
	if decision.Status == LeadDecisionCompleted {
		return tx.emitLeadAction(decision.TaskID, decision.TurnID, decision.Status, decision.Outcome)
	}
	return nil
}

func readLeadDecision(row *sql.Row) (LeadDecision, error) {
	var decision LeadDecision
	var raw string
	err := row.Scan(&decision.TurnID, &decision.TaskID, &decision.Action, &raw, &decision.Status, &decision.Outcome, &decision.Effect)
	decision.Decision = json.RawMessage(raw)
	return decision, ifMissing(err)
}

const leadDecisionFields = "turn_id,task_id,action,decision_json,status,outcome,effect"

const unsettledLeadDecisionFrom = " FROM lead_decisions WHERE task_id=? AND status IN ('pending','started','uncertain')"

func (s *Store) UnsettledLeadDecision(ctx context.Context, taskID string) (LeadDecision, error) {
	return readLeadDecision(s.db.QueryRowContext(ctx, "SELECT "+leadDecisionFields+unsettledLeadDecisionFrom, taskID))
}

// HasPendingLeadDecision checks for an accepted action that still awaits execution.
func (tx *Tx) HasPendingLeadDecision(taskID string) (bool, error) {
	var pending bool
	err := tx.QueryRow("SELECT COALESCE((SELECT status=?"+unsettledLeadDecisionFrom+"),0)",
		LeadDecisionPending, taskID).Scan(&pending)
	return pending, err
}

func (tx *Tx) LeadDecision(taskID string, turnID int64) (LeadDecision, error) {
	return readLeadDecision(tx.QueryRow("SELECT "+leadDecisionFields+
		" FROM lead_decisions WHERE task_id=? AND turn_id=?", taskID, turnID))
}

// MoveLeadDecision compares the expected disposition. A started decision is
// owned by the existing phase/effect journal even when another reply arrives.
func (tx *Tx) MoveLeadDecision(taskID string, turnID int64, from, to, outcome string) error {
	result, err := tx.Exec(`UPDATE lead_decisions SET status=?,outcome=?
		WHERE task_id=? AND turn_id=? AND status=?`, to, outcome, taskID, turnID, from)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	return tx.emitLeadAction(taskID, turnID, to, outcome)
}

func (tx *Tx) emitLeadAction(taskID string, turnID int64, status, outcome string) error {
	return tx.RunEvent("task.lead_action", taskID, turnID, struct {
		TaskID     string `json:"task_id"`
		TurnID     int64  `json:"turn_id"`
		DecisionID int64  `json:"decision_id"`
		Status     string `json:"status"`
		Outcome    string `json:"outcome,omitempty"`
	}{TaskID: taskID, TurnID: turnID, DecisionID: turnID, Status: status, Outcome: outcome})
}

// BindLeadDecisionEffect records the first existing effect journal record for
// this claimed decision. The task's PendingEffect owns subsequent readback.
func (tx *Tx) BindLeadDecisionEffect(taskID string, turnID int64, effect string) error {
	result, err := tx.Exec(`UPDATE lead_decisions SET effect=?
		WHERE task_id=? AND turn_id=? AND status='started' AND effect=''`, effect, taskID, turnID)
	if err != nil {
		return err
	}
	return requireOne(result)
}

// LatestGitHubScopeDecision finds the most recent completed interpretation
// of GitHub authorization. Ordinary dialogue leaves its scope untouched.
func (tx *Tx) LatestGitHubScopeDecision(taskID string) (LeadDecision, error) {
	return readLeadDecision(tx.QueryRow("SELECT "+leadDecisionFields+` FROM lead_decisions
		WHERE task_id=? AND status='completed' AND action='answer'
		AND json_type(decision_json,'$.github_scope')='object'
		ORDER BY turn_id DESC LIMIT 1`, taskID))
}

func (tx *Tx) UnsettledLeadTurnID(taskID string) (int64, error) {
	var turnID int64
	err := tx.QueryRow(`SELECT COALESCE(MAX(turn_id),0) FROM lead_decisions
		WHERE task_id=? AND status IN ('started','uncertain')`, taskID).Scan(&turnID)
	return turnID, err
}
