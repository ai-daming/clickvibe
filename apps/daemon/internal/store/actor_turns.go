package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type ActorTurn struct {
	ID          int64
	TaskID      string
	ActorID     string
	TurnIndex   int
	TriggerKind string
	Status      string
	SessionID   string
	TokensIn    int
	TokensOut   int
	DurationMS  int64
	Summary     string
	LastAction  string
	LogPath     string
	PromptPath  string
	ParentRunID *int64
	ResumedFrom *int64
	StartedAt   time.Time
	FinishedAt  time.Time
	// QueueStartedAt marks when the turn entered the executor queue. It is
	// best-effort and survives a late queue event that lands after execution.
	QueueStartedAt     time.Time
	ExecutionStartedAt time.Time
	ExecutionDeadline  time.Time
}

const turnFields = `id,task_id,actor_id,turn_index,trigger_kind,status,session_id,tokens_in,tokens_out,duration_ms,summary,
	last_action,log_path,prompt_path,parent_run_id,resumed_from,started_at,finished_at,queue_started_at,execution_started_at,
	execution_deadline`

func readActorTurn(row rowScanner) (ActorTurn, error) {
	var t ActorTurn
	var parent, resumed sql.NullInt64
	var startedAt, finishedAt, queueStartedAt, executionStartedAt, executionDeadline int64
	err := row.Scan(&t.ID, &t.TaskID, &t.ActorID, &t.TurnIndex, &t.TriggerKind, &t.Status, &t.SessionID, &t.TokensIn, &t.TokensOut,
		&t.DurationMS, &t.Summary, &t.LastAction, &t.LogPath, &t.PromptPath, &parent, &resumed, &startedAt, &finishedAt,
		&queueStartedAt, &executionStartedAt, &executionDeadline)
	if err != nil {
		return ActorTurn{}, ifMissing(err)
	}
	if parent.Valid {
		t.ParentRunID = &parent.Int64
	}
	if resumed.Valid {
		t.ResumedFrom = &resumed.Int64
	}
	t.StartedAt, t.FinishedAt = fromNS(startedAt), fromNS(finishedAt)
	t.QueueStartedAt, t.ExecutionStartedAt, t.ExecutionDeadline =
		fromNS(queueStartedAt), fromNS(executionStartedAt), fromNS(executionDeadline)
	return t, nil
}

func (s *Store) ActiveActorTurn(ctx context.Context, taskID, actorID string) (ActorTurn, error) {
	return readActorTurn(s.db.QueryRowContext(ctx, "SELECT "+turnFields+
		" FROM actor_turns WHERE task_id=? AND actor_id=? AND status='running'", taskID, actorID))
}

func (tx *Tx) ActiveActorTurn(taskID, actorID string) (ActorTurn, error) {
	return readActorTurn(tx.QueryRow("SELECT "+turnFields+
		" FROM actor_turns WHERE task_id=? AND actor_id=? AND status='running'", taskID, actorID))
}

func (s *Store) ActorTurns(ctx context.Context, taskID, actorID string) ([]ActorTurn, error) {
	query, args := turnListQuery(taskID, actorID)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return collectActorTurns(rows)
}

func (tx *Tx) ActorTurns(taskID, actorID string) ([]ActorTurn, error) {
	query, args := turnListQuery(taskID, actorID)
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return collectActorTurns(rows)
}

// RecentActorTurns returns up to two turns, newest first.
func (tx *Tx) RecentActorTurns(taskID, actorID string) ([]ActorTurn, error) {
	rows, err := tx.Query("SELECT "+turnFields+
		" FROM actor_turns WHERE task_id=? AND actor_id=? ORDER BY turn_index DESC LIMIT 2", taskID, actorID)
	if err != nil {
		return nil, err
	}
	return collectActorTurns(rows)
}

func turnListQuery(taskID, actorID string) (string, []any) {
	query := "SELECT " + turnFields + " FROM actor_turns WHERE task_id=?"
	args := []any{taskID}
	if actorID != "" {
		query += " AND actor_id=?"
		args = append(args, actorID)
	}
	return query + " ORDER BY id", args
}

func collectActorTurns(rows *sql.Rows) ([]ActorTurn, error) {
	defer rows.Close()
	out := make([]ActorTurn, 0)
	for rows.Next() {
		turn, err := readActorTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, turn)
	}
	return out, rows.Err()
}

// StartActorTurn creates the only active turn and updates the actor together.
// prepare can open that turn's logs once the ID is assigned.
func (tx *Tx) StartActorTurn(turn *ActorTurn, prepare func(*ActorTurn) error) error {
	actor, err := tx.Actor(turn.TaskID, turn.ActorID)
	if err != nil {
		return err
	}
	if actor.State != ActorIdle && actor.State != ActorFailed {
		return fmt.Errorf("%w: actor %s is %s", ErrConflict, actor.ID, actor.State)
	}
	if err := tx.checkRunLinks(turn.TaskID, turn.ParentRunID); err != nil {
		return err
	}

	previous, err := readActorTurn(tx.QueryRow("SELECT "+turnFields+
		" FROM actor_turns WHERE task_id=? AND actor_id=? ORDER BY turn_index DESC LIMIT 1", turn.TaskID, turn.ActorID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	turn.TurnIndex = 1
	turn.ResumedFrom = nil
	if err == nil {
		turn.TurnIndex = previous.TurnIndex + 1
		turn.ResumedFrom = &previous.ID
		if turn.ParentRunID == nil {
			turn.ParentRunID = previous.ParentRunID
		}
	}
	turn.ID, err = tx.nextRunID()
	if err != nil {
		return err
	}
	turn.StartedAt = time.Now().UTC()
	turn.Status = TurnRunning
	if prepare != nil {
		if err := prepare(turn); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO actor_turns(id,task_id,actor_id,turn_index,trigger_kind,status,
		started_at,log_path,prompt_path,parent_run_id,resumed_from,session_id,pid,process_start_time)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		turn.ID, turn.TaskID, turn.ActorID, turn.TurnIndex, turn.TriggerKind, turn.Status, ns(turn.StartedAt),
		turn.LogPath, turn.PromptPath, turn.ParentRunID, turn.ResumedFrom, actor.SessionID, actor.PID, actor.ProcessStartTime); err != nil {
		return err
	}
	actor.State, actor.LastAction = ActorRunning, ""
	if err := tx.SaveActor(&actor); err != nil {
		return err
	}
	run, err := tx.run(turn.TaskID, turn.ID)
	if err != nil {
		return err
	}
	if err := tx.emitRun("run.started", run); err != nil {
		return err
	}
	if turn.ResumedFrom != nil {
		return tx.emitRun("run.resumed", run)
	}
	return nil
}

// FinishActorTurn updates actor and turn together. Callers can enqueue the
// corresponding lead event in this transaction before committing.
func (tx *Tx) FinishActorTurn(turn *ActorTurn, actor Actor) error {
	if turn.TaskID != actor.TaskID || turn.ActorID != actor.ID || actor.State == ActorRunning {
		return ErrConflict
	}
	switch turn.Status {
	case TurnDone, TurnAborted, TurnFailed:
	default:
		return fmt.Errorf("%w: cannot finish actor turn in %q state", ErrConflict, turn.Status)
	}
	changed, err := encode(fileList(actor.ChangedFiles))
	if err != nil {
		return err
	}
	turn.FinishedAt = time.Now().UTC()
	now := ns(turn.FinishedAt)
	result, err := tx.Exec(`UPDATE actor_turns SET status=?,session_id=COALESCE(NULLIF(?,''),session_id),
		tokens_in=MAX(tokens_in,?),tokens_out=MAX(tokens_out,?),duration_ms=CASE
			WHEN execution_started_at>0 THEN MAX(0,(?-execution_started_at)/1000000)
			WHEN queue_started_at>0 THEN 0
			ELSE MAX(0,(?-started_at)/1000000) END,
		summary=?,finished_at=?,changed_files_json=?,last_action=COALESCE(NULLIF(?,''),last_action)
		WHERE task_id=? AND actor_id=? AND id=? AND status='running'`,
		turn.Status, actor.SessionID, turn.TokensIn, turn.TokensOut, now, now,
		turn.Summary, now, changed, turn.LastAction, turn.TaskID, turn.ActorID, turn.ID)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	persisted, err := readActorTurn(tx.QueryRow("SELECT "+turnFields+
		" FROM actor_turns WHERE id=?", turn.ID))
	if err != nil {
		return err
	}
	*turn = persisted
	if actor.LastAction == "" {
		actor.LastAction = turn.LastAction
	}
	actor.LastSummary = turn.Summary
	if err := tx.SaveActor(&actor); err != nil {
		return err
	}
	run, err := tx.run(turn.TaskID, turn.ID)
	if err != nil {
		return err
	}
	return tx.emitRun("run.finished", run)
}

// RecordActorTurnExecution stamps the first execution start and its deadline
// on the exact running turn. A turn that already started keeps its original
// clock and deadline.
func (tx *Tx) RecordActorTurnExecution(taskID, actorID string, turnID int64, startedAt, deadline time.Time) error {
	result, err := tx.Exec(`UPDATE actor_turns SET execution_started_at=?,execution_deadline=?
		WHERE task_id=? AND actor_id=? AND id=? AND status='running' AND execution_started_at=0`,
		ns(startedAt), ns(deadline), taskID, actorID, turnID)
	if err != nil {
		return err
	}
	return requireOne(result)
}

// RecordActorTurnQueueStart stamps the first queue admission on the exact
// running turn. The queue event can arrive after execution started, so this
// only touches queue_started_at and never the execution clocks.
func (tx *Tx) RecordActorTurnQueueStart(taskID, actorID string, turnID int64, queuedAt time.Time) error {
	result, err := tx.Exec(`UPDATE actor_turns SET queue_started_at=CASE WHEN queue_started_at=0 THEN ? ELSE queue_started_at END
		WHERE task_id=? AND actor_id=? AND id=? AND status='running'`,
		ns(queuedAt), taskID, actorID, turnID)
	if err != nil {
		return err
	}
	return requireOne(result)
}

func (tx *Tx) UpdateActorTurnFiles(taskID string, id int64, files []string) error {
	changed, err := encode(fileList(files))
	if err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE actor_turns SET changed_files_json=?
		WHERE task_id=? AND id=? AND status<>'running'`, changed, taskID, id)
	if err != nil {
		return err
	}
	return requireOne(result)
}

func (s *Store) RecordActorProgress(ctx context.Context, turn ActorTurn, action string, in, out int, payload any) error {
	return s.RecordActorProgressAt(ctx, turn, action, in, out, payload, 0, 0)
}

func (s *Store) RecordActorProgressAt(ctx context.Context, turn ActorTurn, action string, in, out int, payload any, seq uint64, index uint32) error {
	return s.recordProgressAt(ctx, turn.ID, seq, index, func(tx *Tx) error {
		return tx.RecordActorProgress(turn, action, in, out, payload)
	})
}

func (s *Store) CheckpointActorTrace(ctx context.Context, turn ActorTurn, in, out int, seq uint64, index uint32) error {
	if seq == 0 && in <= 0 && out <= 0 {
		return nil
	}
	return s.recordProgressAt(ctx, turn.ID, seq, index, func(tx *Tx) error {
		if in <= 0 && out <= 0 {
			return nil
		}
		result, err := tx.Exec(`UPDATE actor_turns SET tokens_in=MAX(tokens_in,?),tokens_out=MAX(tokens_out,?)
			WHERE task_id=? AND actor_id=? AND id=? AND status='running'`, in, out, turn.TaskID, turn.ActorID, turn.ID)
		if err != nil {
			return err
		}
		return requireOne(result)
	})
}

func (tx *Tx) RecordActorProgress(turn ActorTurn, action string, in, out int, payload any) error {
	result, err := tx.Exec(`UPDATE actor_turns SET last_action=?,tokens_in=MAX(tokens_in,?),
		tokens_out=MAX(tokens_out,?) WHERE task_id=? AND actor_id=? AND id=? AND status='running'`,
		action, in, out, turn.TaskID, turn.ActorID, turn.ID)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE task_actors SET last_action=?,updated_at=? WHERE task_id=? AND id=?",
		action, ns(time.Now().UTC()), turn.TaskID, turn.ActorID); err != nil {
		return err
	}
	return tx.RunEvent("run.progress", turn.TaskID, turn.ID, payload)
}

// RecordReplyRecap verifies the exact active Lead turn and task state in the
// same transaction as the public progress event.
func (s *Store) RecordReplyRecap(ctx context.Context, turn ActorTurn, action string, payload any, claimed bool) error {
	return s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(turn.TaskID)
		if err != nil {
			return err
		}
		if task.State != Running || turn.ActorID != LeadActorID(task.ID) {
			return ErrConflict
		}
		active, err := tx.ActiveActorTurn(task.ID, turn.ActorID)
		if err != nil {
			return err
		}
		if active.ID != turn.ID {
			return ErrConflict
		}
		if active.LastAction == action && !claimed {
			return nil
		}
		if active.LastAction != "" || !claimed {
			return ErrConflict
		}
		return tx.RecordActorProgress(turn, action, 0, 0, payload)
	})
}
