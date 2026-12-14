package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ActorIdle    = "idle"
	ActorRunning = "running"
	ActorFailed  = "failed"
	ActorClosed  = "closed"

	TurnRunning = "running"
	TurnDone    = "done"
	TurnAborted = "aborted"
	TurnFailed  = "failed"
)

type Actor struct {
	ID               string
	WorkerIdentity   string
	TaskID           string
	Role             string
	Label            string
	Backend          string
	Model            string
	SessionID        string
	SessionDir       string
	WorktreePath     string
	BaseSHA          string
	TargetFiles      []string
	State            string
	PID              int
	ProcessStartTime string
	LastAction       string
	LastSummary      string
	ChangedFiles     []string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	ClosedAt         time.Time

	// VerificationIssueDigest is an immutable Worker assignment snapshot.
	VerificationIssueDigest string
}

// LeadActorID distinguishes the stable Lead actor across task mailboxes.
func LeadActorID(taskID string) string { return taskID + ":lead" }

const actorFields = `id,task_id,role,label,backend,model,session_id,session_dir,worktree_path,base_sha,target_files_json,
	state,pid,process_start_time,last_action,last_summary,changed_files_json,created_at,updated_at,closed_at,verification_issue_digest,worker_identity`

func (s *Store) Actor(ctx context.Context, taskID, id string) (Actor, error) {
	return readActor(s.db.QueryRowContext(ctx, "SELECT "+actorFields+" FROM task_actors WHERE task_id=? AND id=?", taskID, id))
}

func (tx *Tx) Actor(taskID, id string) (Actor, error) {
	return readActor(tx.QueryRow("SELECT "+actorFields+" FROM task_actors WHERE task_id=? AND id=?", taskID, id))
}

func (s *Store) Actors(ctx context.Context, taskID string) ([]Actor, error) {
	query, args := actorListQuery(taskID)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return collectActors(rows)
}

func (tx *Tx) Actors(taskID string) ([]Actor, error) {
	query, args := actorListQuery(taskID)
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return collectActors(rows)
}

func actorListQuery(taskID string) (string, []any) {
	query := "SELECT " + actorFields + " FROM task_actors"
	var args []any
	if taskID != "" {
		query += " WHERE task_id=?"
		args = append(args, taskID)
	}
	return query + " ORDER BY created_at,id", args
}

func collectActors(rows *sql.Rows) ([]Actor, error) {
	defer rows.Close()
	out := make([]Actor, 0)
	for rows.Next() {
		actor, err := readActor(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, actor)
	}
	return out, rows.Err()
}

func readActor(row rowScanner) (Actor, error) {
	var a Actor
	var targets, changed string
	var createdAt, updatedAt, closedAt int64
	err := row.Scan(&a.ID, &a.TaskID, &a.Role, &a.Label, &a.Backend, &a.Model, &a.SessionID, &a.SessionDir,
		&a.WorktreePath, &a.BaseSHA, &targets, &a.State, &a.PID, &a.ProcessStartTime, &a.LastAction,
		&a.LastSummary, &changed, &createdAt, &updatedAt, &closedAt, &a.VerificationIssueDigest, &a.WorkerIdentity)
	if err != nil {
		return Actor{}, ifMissing(err)
	}
	a.CreatedAt, a.UpdatedAt, a.ClosedAt = fromNS(createdAt), fromNS(updatedAt), fromNS(closedAt)
	if err := decode("actor target files", targets, &a.TargetFiles); err != nil {
		return Actor{}, err
	}
	if err := decode("actor changed files", changed, &a.ChangedFiles); err != nil {
		return Actor{}, err
	}
	return a, nil
}

func (tx *Tx) CreateActor(a *Actor) error {
	if a.State == "" {
		a.State = ActorIdle
	}
	if a.State != ActorIdle || a.ID == "" || a.TaskID == "" {
		return fmt.Errorf("%w: a new actor requires an identity and idle state", ErrConflict)
	}
	if a.Role == "lead" && a.ID != LeadActorID(a.TaskID) {
		return fmt.Errorf("%w: lead actor must use its task lead ID", ErrConflict)
	}
	a.CreatedAt = time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	targets, err := encode(fileList(a.TargetFiles))
	if err != nil {
		return err
	}
	changed, err := encode(fileList(a.ChangedFiles))
	if err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO task_actors (`+actorFields+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		a.ID, a.TaskID, a.Role, a.Label, a.Backend, a.Model, a.SessionID,
		a.SessionDir, a.WorktreePath, a.BaseSHA, targets, a.State, 0, "",
		a.LastAction, a.LastSummary, changed, ns(a.CreatedAt), ns(a.UpdatedAt), 0, a.VerificationIssueDigest, a.WorkerIdentity)
	if err != nil {
		return err
	}
	return requireOne(res)
}

// SaveActor updates mutable session and activity state. Worktree identity and
// base SHA are tied to actor creation. Running state must match an open turn.
func (tx *Tx) SaveActor(a *Actor) error {
	a.UpdatedAt = time.Now().UTC()
	if a.State == ActorClosed {
		a.PID, a.ProcessStartTime = 0, ""
		if a.ClosedAt.IsZero() {
			a.ClosedAt = a.UpdatedAt
		}
	}
	changed, err := encode(fileList(a.ChangedFiles))
	if err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE task_actors SET session_id=COALESCE(NULLIF(?,''),session_id),
		session_dir=?,state=?,pid=?,process_start_time=?,last_action=?,last_summary=?,changed_files_json=?,updated_at=?,
		closed_at=CASE WHEN closed_at=0 THEN ? ELSE closed_at END
		WHERE task_id=? AND id=? AND (state<>'closed' OR ?='closed')
		AND EXISTS(SELECT 1 FROM actor_turns WHERE actor_id=? AND status='running') = ?`,
		a.SessionID, a.SessionDir, a.State, a.PID, a.ProcessStartTime, a.LastAction, a.LastSummary,
		changed, ns(a.UpdatedAt), ns(a.ClosedAt), a.TaskID, a.ID, a.State, a.ID, a.State == ActorRunning)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	if a.State == ActorRunning {
		_, err = tx.Exec(`UPDATE actor_turns SET pid=?,process_start_time=?,
			session_id=COALESCE(NULLIF(?,''),session_id) WHERE task_id=? AND actor_id=? AND status='running'`,
			a.PID, a.ProcessStartTime, a.SessionID, a.TaskID, a.ID)
	}
	return err
}

// ResolveActorModel records the actual model for a running actor, guarded by
// the exact turn that reported it. Actor-backed history reads this same row.
// Live resolution publishes run.model_resolved in the same transaction.
// When the caller supplies the terminal status it is about to persist,
// run.finished carries the resolved model.
func (tx *Tx) ResolveActorModel(turn ActorTurn, reported string) (string, error) {
	reported = strings.TrimSpace(reported)
	var model string
	const active = ` WHERE task_id=? AND id=? AND state='running'
		AND EXISTS(SELECT 1 FROM actor_turns WHERE id=? AND task_id=? AND actor_id=? AND status='running')`
	err := tx.QueryRow("UPDATE task_actors SET model=?"+active+" AND trim(model) IN ('','default') AND ? NOT IN ('','default') RETURNING model",
		reported, turn.TaskID, turn.ActorID,
		turn.ID, turn.TaskID, turn.ActorID, reported).Scan(&model)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow("SELECT model FROM task_actors"+active,
			turn.TaskID, turn.ActorID, turn.ID, turn.TaskID, turn.ActorID).Scan(&model)
		return model, ifMissing(err)
	}
	if err != nil {
		return "", err
	}
	switch turn.Status {
	case TurnDone, TurnAborted, TurnFailed:
		return model, nil
	}
	return model, tx.emitRunModelResolved(turn.TaskID, turn.ID, model)
}

// ResetActorSession drops the durable backend session identity of the Lead
// actor so its next turn starts a fresh backend session. SaveActor
// deliberately preserves an existing session when handed an empty ID (its
// COALESCE guard), so session rotation cannot clear identity through it;
// this narrowly scoped helper exists only for the Lead control-round reset
// and is called inside the same Store.Change transaction that begins the
// fresh turn, before any driver can start against the old identity. It only
// matches an idle or failed Lead actor — never a running or closed one —
// and turn history is preserved: past actor_turns rows keep the session IDs
// they ran with.
func (tx *Tx) ResetActorSession(taskID, id string) error {
	result, err := tx.Exec(`UPDATE task_actors SET session_id='', pid=0, process_start_time='', updated_at=?
		WHERE task_id=? AND id=? AND role='lead' AND state IN (?, ?)`,
		ns(time.Now().UTC()), taskID, id, ActorIdle, ActorFailed)
	if err != nil {
		return err
	}
	return requireOne(result)
}

// ResetLeadActorForNewRound turns a task's Lead actor row into a fresh idle
// actor for the next delivery round (issue #478), inside the caller's
// continue transaction. The row keeps its canonical ID — actor_turns
// references it and the unique one_task_lead index admits exactly one Lead —
// and its turn history, but drops everything a session carries: backend
// binding, model, session, session directory, worktree, base SHA, last
// action and summary, changed files and process identity. The resulting
// blank idle row is the same shape a new task's Lead starts from, so the
// controller binds the current round's configured identity and opens a fresh
// backend session instead of resuming the closed round's session. Pending
// mailbox input is dropped with the closed round as well: the merge's
// terminal close already drops it and a closed actor accepts no new mail, so
// this only catches input left behind by a close that did not drop it. A
// missing Lead row stays a no-op: the controller creates the fresh Lead
// itself. A non-canonical identity is refused.
func (tx *Tx) ResetLeadActorForNewRound(taskID string) error {
	now := time.Now().UTC()
	if _, err := tx.Exec(`UPDATE task_actors SET backend='', model='', session_id='', session_dir='',
		worktree_path='', base_sha='', target_files_json='[]', state=?, pid=0, process_start_time='',
		last_action='', last_summary='', changed_files_json='[]', updated_at=?, closed_at=0
		WHERE task_id=? AND id=? AND role='lead'`,
		ActorIdle, ns(now), taskID, LeadActorID(taskID)); err != nil {
		return err
	}
	return tx.DropActorMessages(taskID, LeadActorID(taskID))
}

// HydrateLeadActor binds the configured Lead identity to an existing legacy
// idle placeholder actor: a canonical Lead row created by an older HITL
// transaction with an empty worktree path and backend. The explicit UPDATE
// matches only that blank idle placeholder on the canonical task lead ID, so
// the actor's session identity, turn history and mailbox are preserved while
// the configured backend, model, session directory, worktree and base SHA are
// bound. A missing placeholder, a non-idle actor, a non-canonical identity or
// an incomplete new identity is refused.
func (tx *Tx) HydrateLeadActor(a *Actor) error {
	if a.ID == "" || a.TaskID == "" || a.ID != LeadActorID(a.TaskID) {
		return fmt.Errorf("%w: lead hydration requires the canonical lead actor identity", ErrConflict)
	}
	if a.State != ActorIdle || strings.TrimSpace(a.Backend) == "" || strings.TrimSpace(a.WorktreePath) == "" {
		return fmt.Errorf("%w: lead hydration requires an idle actor with a backend and worktree", ErrConflict)
	}
	now := time.Now().UTC()
	result, err := tx.Exec(`UPDATE task_actors SET backend=?, model=?, session_dir=?, worktree_path=?, base_sha=?, updated_at=?
		WHERE task_id=? AND id=? AND role='lead' AND state=? AND TRIM(backend)='' AND TRIM(worktree_path)=''`,
		a.Backend, a.Model, a.SessionDir, a.WorktreePath, a.BaseSHA, ns(now),
		a.TaskID, a.ID, ActorIdle)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	a.UpdatedAt = now
	return nil
}

func fileList(paths []string) []string {
	if paths == nil {
		return []string{}
	}
	return paths
}
