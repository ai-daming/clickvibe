package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

type WorkerSpec struct {
	Identity    string
	Label       string
	Prompt      string
	TargetFiles []string
}

type WorkerStatus struct {
	Identity     string   `json:"identity,omitempty"`
	WorkerID     string   `json:"worker_id"`
	Label        string   `json:"label"`
	State        string   `json:"state"`
	WorktreePath string   `json:"worktree_path"`
	BaseSHA      string   `json:"base_sha"`
	LogPath      string   `json:"log_path,omitempty"`
	Delivery     string   `json:"delivery,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	LastAction   string   `json:"last_action,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	TurnID       int64    `json:"turn_id,omitempty"`
	Phase        string   `json:"phase,omitempty"`
	QueueWaitMS  int64    `json:"queue_wait_ms,omitempty"`
}

type workerCall struct {
	ctx       context.Context
	requestID string
	evidence  WorkerVerification
	turnID    int64
	action    string
	id        string
	spec      WorkerSpec
	from      string
	to        string
	message   string
	interrupt bool
	reply     chan workerResponse
}

type workerResponse struct {
	recordID int64
	status   WorkerStatus
	list     []WorkerStatus
	talk     TalkReceipt
	team     TeamSnapshot
	err      error
}

// ReportReplyRecap submits optional public progress from the task's authenticated Lead endpoint.
func (c *TaskController) ReportReplyRecap(ctx context.Context, turnID int64, message string) error {
	return c.callWorker(ctx, workerCall{action: "reply-recap", turnID: turnID, message: message}).err
}

func (c *TaskController) Spawn(ctx context.Context, spec WorkerSpec) (WorkerStatus, error) {
	result := c.callWorker(ctx, workerCall{action: "spawn", spec: spec})
	return result.status, result.err
}

func (c *TaskController) Send(ctx context.Context, id, message string, interrupt bool) (WorkerStatus, error) {
	result := c.callWorker(ctx, workerCall{action: "send", id: id, message: message, interrupt: interrupt})
	if result.status.WorkerID != "" && workerDispatchDeferred(result.err) {
		// The interrupt was admitted separately from its replacement prompt.
		result.status.Delivery, result.err = "queued", nil
	}
	return result.status, result.err
}

func (c *TaskController) Abort(ctx context.Context, id string) (WorkerStatus, error) {
	result := c.callWorker(ctx, workerCall{action: "abort", id: id})
	return result.status, result.err
}

func (c *TaskController) Close(ctx context.Context, id string) (WorkerStatus, error) {
	result := c.callWorker(ctx, workerCall{action: "close", id: id})
	return result.status, result.err
}

func (c *TaskController) List(ctx context.Context) ([]WorkerStatus, error) {
	result := c.callWorker(ctx, workerCall{action: "list"})
	return result.list, result.err
}

func (c *TaskController) Status(ctx context.Context, id string) (WorkerStatus, error) {
	result := c.callWorker(ctx, workerCall{action: "status", id: id})
	return result.status, result.err
}

func (c *TaskController) callWorker(ctx context.Context, call workerCall) workerResponse {
	call.reply = make(chan workerResponse, 1)
	select {
	case c.requests <- call:
	case <-c.done:
		return workerResponse{err: errors.New("task controller is closed")}
	case <-ctx.Done():
		return workerResponse{err: ctx.Err()}
	}
	select {
	case result := <-call.reply:
		return result
	case <-c.done:
		select {
		case result := <-call.reply:
			return result
		default:
			return workerResponse{err: errors.New("task controller is closed")}
		}
	case <-ctx.Done():
		return workerResponse{err: ctx.Err()}
	}
}

func answerWorker(reply chan workerResponse, result workerResponse) {
	if reply != nil {
		reply <- result
	}
}

func (c *TaskController) handleWorkerCall(call workerCall) {
	if call.action == "reply-recap" {
		answerWorker(call.reply, workerResponse{err: c.reportReplyRecap(call.turnID, call.message)})
		return
	}
	if c.handoffRequested() && (call.action == "spawn" || call.action == "send" || call.action == "abort" || call.action == "close" || call.action == "talk") {
		// Hot hand-off: new writes are rejected with an actionable error so
		// the caller is never left hung; the next daemon owns new turns.
		answerWorker(call.reply, workerResponse{err: errors.New("task controller is handing off for a hot restart; retry this request against the next daemon")})
		return
	}
	if err := c.reloadTask(); err != nil {
		answerWorker(call.reply, workerResponse{err: err})
		return
	}
	if c.task.State != store.Running && c.task.State != store.NeedsInput {
		answerWorker(call.reply, workerResponse{err: errors.New("task is not accepting Worker requests")})
		return
	}
	if call.action == "record" {
		id, err := c.recordWorkerVerification(call)
		answerWorker(call.reply, workerResponse{recordID: id, err: err})
		return
	}
	if call.action == "talk" || call.action == "team" {
		answerWorker(call.reply, c.handleTeamCall(call))
		return
	}
	if (call.action == "spawn" || call.action == "send") && c.drainStage(c.ctx) {
		answerWorker(call.reply, workerResponse{err: errors.New("task is draining; new Worker spawn and send requests are paused")})
		return
	}
	switch call.action {
	case "list":
		actors, err := c.config.Store.Actors(c.ctx, c.task.ID)
		if err != nil {
			answerWorker(call.reply, workerResponse{err: err})
			return
		}
		list := make([]WorkerStatus, 0)
		for _, actor := range actors {
			if rt := c.actors[actor.ID]; actor.Role == "worker" && rt != nil {
				rt.actor.LastAction = actor.LastAction
				list = append(list, rt.status(""))
			}
		}
		slices.SortFunc(list, func(a, b WorkerStatus) int { return strings.Compare(a.WorkerID, b.WorkerID) })
		answerWorker(call.reply, workerResponse{list: list})
		return
	case "spawn":
		rt, err := c.spawnWorker(call.spec)
		if err != nil {
			answerWorker(call.reply, workerResponse{err: err})
		} else {
			answerWorker(call.reply, workerResponse{status: rt.status("")})
		}
		return
	}
	rt := c.actors[call.id]
	if rt == nil || rt.actor.Role != "worker" {
		answerWorker(call.reply, workerResponse{err: fmt.Errorf("worker %q was not found in this task", call.id)})
		return
	}
	switch call.action {
	case "status":
		actor, err := c.config.Store.Actor(c.ctx, c.task.ID, rt.actor.ID)
		if err == nil {
			rt.actor.LastAction = actor.LastAction
		}
		answerWorker(call.reply, workerResponse{status: rt.status(""), err: err})
	case "send":
		err := c.sendWorker(rt, call)
		if err != nil {
			answerWorker(call.reply, workerResponse{err: err})
		}
	case "abort":
		if rt.turn == nil {
			answerWorker(call.reply, workerResponse{status: rt.status("")})
		} else if rt.stop != nil {
			answerWorker(call.reply, workerResponse{err: errors.New("worker turn is already stopping")})
		} else {
			c.stopActor(rt, actorStop{reason: "worker turn aborted", eventKind: "worker_failed", reply: call.reply})
		}
	case "close":
		switch {
		case rt.stop != nil:
			answerWorker(call.reply, workerResponse{err: errors.New("worker turn is already stopping")})
		case rt.turn != nil:
			c.stopActor(rt, actorStop{reason: "worker closed", closing: true, reply: call.reply})
		default:
			err := c.closeActor(c.ctx, rt)
			answerWorker(call.reply, workerResponse{status: rt.status(""), err: err})
		}
	default:
		answerWorker(call.reply, workerResponse{err: errors.New("unknown worker operation")})
	}
}

func (rt *controllerActor) status(delivery string) WorkerStatus {
	a := rt.actor
	status := WorkerStatus{
		Identity: a.WorkerIdentity,
		WorkerID: a.ID, Label: a.Label, State: a.State, WorktreePath: a.WorktreePath,
		BaseSHA: a.BaseSHA, Delivery: delivery, Summary: a.LastSummary, LastAction: a.LastAction,
		ChangedFiles: a.ChangedFiles,
	}
	if turn := rt.latest; turn != nil {
		status.TurnID, status.LogPath = turn.ID, turn.LogPath
		if !turn.QueueStartedAt.IsZero() {
			until := turn.ExecutionStartedAt
			if until.IsZero() {
				until = turn.FinishedAt
			}
			if until.IsZero() {
				until = time.Now()
			}
			status.QueueWaitMS = max(0, until.Sub(turn.QueueStartedAt).Milliseconds())
		}
		if rt.turn != nil {
			switch {
			case !turn.ExecutionStartedAt.IsZero():
				status.Phase = "executing"
			case !turn.QueueStartedAt.IsZero():
				status.Phase = "queued"
			}
		}
	}
	return status
}

type replyRecapState uint8

const (
	replyRecapNone replyRecapState = iota
	replyRecapPending
	replyRecapPublished
	replyRecapClosed
)

func (c *TaskController) reportReplyRecap(turnID int64, message string) error {
	rt := c.actors[c.leadID]
	if c.handoffRequested() || rt == nil || rt.turn == nil || rt.turn.ID != turnID || rt.stop != nil ||
		rt.replyRecap == replyRecapNone || rt.replyRecap == replyRecapClosed {
		return errors.New("reply recap is unavailable for this turn")
	}
	summary := runlog.PublicReplyRecap(message)
	if summary == "" {
		return errors.New("invalid reply recap")
	}
	if rt.replyRecap == replyRecapPublished {
		return nil
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Second)
	defer cancel()
	if err := rt.log.RecordReplyRecap(ctx, c.config.Store, summary); err != nil {
		rt.replyRecap = replyRecapClosed
		return err
	}
	rt.replyRecap = replyRecapPublished
	return nil
}

func checkWorkerAdmission(tx *store.Tx, task store.Task) error {
	if task.State != store.Running && task.State != store.NeedsInput {
		return store.ErrConflict
	}
	_, err := checkWorkerDispatch(tx, task.ID, 0)
	return err
}

func (c *TaskController) spawnWorker(spec WorkerSpec) (*controllerActor, error) {
	if strings.TrimSpace(spec.Prompt) == "" || strings.TrimSpace(spec.Label) == "" {
		return nil, errors.New("worker label and assignment are required")
	}
	if c.config.CreateWorker == nil {
		return nil, errors.New("worker worktree factory is unavailable")
	}
	if err := c.canRunWorker("", spec.TargetFiles); err != nil {
		return nil, err
	}
	var latest int64
	var actors []store.Actor
	if err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		var err error
		if latest, err = checkWorkerDispatch(tx, c.task.ID, 0); err != nil {
			return err
		}
		if spec.Identity != "" {
			if err := tx.CheckWorkerRecall(c.task.Repo, spec.Identity); err != nil {
				return err
			}
		}
		actors, err = tx.Actors(c.task.ID)
		return err
	}); err != nil {
		return nil, workerDispatchError{phase: "Worker spawn admission", cause: err}
	}
	id := "w-" + uuid.NewString()
	if spec.Identity == "" {
		spec.Identity = "W-" + rand.Text()[:16]
	}
	self := TeamMember{
		ActorID: id, Role: "worker", Label: strings.TrimSpace(spec.Label), State: store.ActorRunning,
		TargetFiles: append([]string{}, spec.TargetFiles...),
	}
	snapshotJSON, err := json.Marshal(c.snapshotForActors(actors, self))
	if err != nil {
		return nil, fmt.Errorf("prepare Worker team snapshot: %w", err)
	}
	ws, err := c.config.CreateWorker(c.ctx, id)
	if err != nil {
		return nil, workerDispatchError{phase: "Worker worktree preparation", cause: err}
	}
	role := c.config.Repo.Roles.Worker
	issueDigest := c.workerIssueDigest
	if lead := c.actors[c.leadID]; lead != nil && lead.operation != nil &&
		lead.operation.issueDigest != nil && *lead.operation.issueDigest != issueDigest {
		// The Lead may see the replacement snapshot before the driver
		// acknowledges delivery. Avoid binding during that window.
		issueDigest = ""
	}
	rt := &controllerActor{actor: store.Actor{
		ID: id, WorkerIdentity: spec.Identity, TaskID: c.task.ID, Role: "worker", Label: strings.TrimSpace(spec.Label),
		Backend: role.Backend, Model: role.Model, SessionDir: c.workerSessionDir(id),
		WorktreePath: ws.Dir, BaseSHA: ws.BaseSHA, TargetFiles: spec.TargetFiles, State: store.ActorIdle,
		VerificationIssueDigest: issueDigest,
	}}
	prompt := workerAssignmentPrompt(spec, role)
	if c.config.Repo.BaseBranch != "" {
		prompt = fmt.Sprintf("Task target branch: %s.\n\n%s", c.config.Repo.BaseBranch, prompt)
	}
	prompt += "\n\nCurrent team snapshot:\n" + string(snapshotJSON)
	worker := &workerTurnDispatch{spawnAfter: latest, taskID: c.task.ID, actorID: id}
	if err := c.beginTurn(rt, "initial", &prompt, true, false, worker); err != nil {
		if errors.Is(err, errStageDrain) {
			err = errors.New("task is draining; new Worker spawn is paused")
		}
		if c.config.RemoveWorker != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), actorCommandTimeout)
			defer cancel()
			if cleanupErr := c.config.RemoveWorker(cleanup, rt.actor); cleanupErr != nil {
				err = fmt.Errorf("%w (prepared Worker worktree cleanup failed: %s)", err,
					summarizeExecutionError(github.RedactDiagnostic(cleanupErr.Error())))
			}
		}
		return nil, err
	}
	c.actors[id] = rt
	if err := c.launchTurn(rt, prompt, worker.ids, false, worker); err != nil {
		return nil, err
	}
	c.noProgress = 0
	return rt, nil
}

func (c *TaskController) sendWorker(rt *controllerActor, call workerCall) error {
	if rt.actor.State == store.ActorClosed || (rt.stop != nil && rt.stop.closing) {
		return errors.New("worker is closed; use spawn to start a new worker")
	}
	if strings.TrimSpace(call.message) == "" {
		return errors.New("worker message is required")
	}
	if rt.turn == nil {
		if err := c.canRunWorker(rt.actor.ID, rt.actor.TargetFiles); err != nil {
			return err
		}
	}
	if err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		task, err := tx.Task(c.task.ID)
		if err != nil {
			return err
		}
		if err := checkWorkerAdmission(tx, task); err != nil {
			return err
		}
		return c.enqueueTx(tx, rt.actor.ID, c.leadID, store.MailboxWorkerCommand, call.interrupt, map[string]string{"message": call.message})
	}); err != nil {
		return workerDispatchError{phase: "Worker send admission", cause: err}
	}
	rt.blocked = false
	if rt.operation != nil || rt.stop != nil {
		answerWorker(call.reply, workerResponse{status: rt.status("queued")})
		return nil
	}
	pending, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, rt.actor.ID)
	if err != nil {
		return workerDispatchError{phase: "Worker send mailbox read", cause: err}
	}
	wasIdle := rt.turn == nil
	if err := c.deliver(rt, pending, false, call.reply); err != nil {
		if workerDispatchDeferred(err) {
			// The steer message was admitted before the turn was blocked.
			rt.mailDirty = true
			answerWorker(call.reply, workerResponse{status: rt.status("queued")})
			return nil
		}
		return err
	}
	if wasIdle {
		answerWorker(call.reply, workerResponse{status: rt.status("resumed")})
	}
	c.noProgress = 0
	return nil
}

func (c *TaskController) canRunWorker(candidate string, files []string) error {
	designReset := isDesignTripReport(c.task.ReviewReport)
	running := 0
	for id, rt := range c.actors {
		if id == candidate || rt.actor.Role != "worker" || rt.turn == nil {
			continue
		}
		running++
		if designReset {
			return fmt.Errorf("DESIGN_TRIPPED design reset rework allows one active worker (running %d, limit 1); finish or close the active worker before starting another", running)
		}
		if targetsOverlap(files, rt.actor.TargetFiles) {
			return errors.New("target files overlap a running worker; choose disjoint files or handle that worker first")
		}
	}
	limit := c.config.Repo.MaxWorkersPerTask
	if limit <= 0 {
		limit = 3
	}
	if running >= limit {
		return fmt.Errorf("worker concurrency limit reached (%d/%d); let a turn finish or close or abort a worker", running, limit)
	}
	return nil
}

func targetsOverlap(left, right []string) bool {
	if len(left) == 0 || len(right) == 0 {
		return true
	}
	for _, a := range left {
		for _, b := range right {
			if runtime.GOOS == "darwin" {
				// The same checkout may reside on a case-insensitive volume.
				a, b = strings.ToLower(a), strings.ToLower(b)
			}
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return true
			}
		}
	}
	return false
}

func (c *TaskController) runningWorkerIDs() []string {
	var ids []string
	for id, rt := range c.actors {
		if rt.actor.Role == "worker" && rt.turn != nil {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (c *TaskController) activePeerScopes(excludeID string) []PeerScope {
	var peers []PeerScope
	for id, rt := range c.actors {
		if id == excludeID || rt.actor.Role != "worker" || rt.turn == nil {
			continue
		}
		peers = append(peers, PeerScope{
			WorkerID:    rt.actor.ID,
			Label:       rt.actor.Label,
			TargetFiles: append([]string{}, rt.actor.TargetFiles...),
		})
	}
	slices.SortFunc(peers, func(a, b PeerScope) int { return strings.Compare(a.WorkerID, b.WorkerID) })
	return peers
}

type workerSnapshot struct {
	WorkerID   string `json:"worker_id"`
	Label      string `json:"label"`
	State      string `json:"state"`
	ElapsedMS  int64  `json:"elapsed_ms"`
	LastAction string `json:"last_action"`
}

type workerEventPayload struct {
	WorkerID        string   `json:"worker_id"`
	Label           string   `json:"label"`
	State           string   `json:"state"`
	WorktreePath    string   `json:"worktree_path"`
	ChangedFiles    []string `json:"changed_files"`
	OutOfScopeFiles []string `json:"out_of_scope_files,omitempty"`
	Summary         string   `json:"summary"`
	LogPath         string   `json:"log_path"`
	// RunID is the exact managed run (ActorTurn.ID) the summary and
	// log_path belong to; it stays zero only for failures recorded before
	// any turn ran. The Lead reads the full bounded evidence of that run
	// with cv-worker logs WORKER_ID --run-id RUN_ID.
	RunID      int64            `json:"run_id,omitempty"`
	TokensIn   int              `json:"tokens_in"`
	TokensOut  int              `json:"tokens_out"`
	DurationMS int64            `json:"duration_ms"`
	Workers    []workerSnapshot `json:"workers"`
}

func workerExecutionElapsed(turn store.ActorTurn, now time.Time) int64 {
	if !turn.ExecutionStartedAt.IsZero() {
		return max(0, now.Sub(turn.ExecutionStartedAt).Milliseconds())
	}
	if !turn.QueueStartedAt.IsZero() {
		return 0
	}
	return max(0, now.Sub(turn.StartedAt).Milliseconds())
}

func (c *TaskController) workerFinished(ctx context.Context, rt *controllerActor, event SessionEvent, kind, state, action string, dropInputs ...int64) error {
	if rt.turn == nil {
		return nil
	}
	ok := event.Err == nil && !event.Aborted
	var outOfScope []string
	changesFailed := false
	if c.config.WorkerChanges != nil {
		changesStart := time.Now()
		changed, extra, err := c.config.WorkerChanges(ctx, rt.actor, ok, c.activePeerScopes(rt.actor.ID))
		if rt.timing != nil {
			rt.timing.ChangesDuration = time.Since(changesStart)
		}
		rt.actor.ChangedFiles = changed
		outOfScope = extra
		if ok && err != nil {
			event.Err = err
			ok = false
			changesFailed = true
		}
	}
	if !ok {
		state = store.ActorFailed
	}
	if kind == "" {
		kind = "worker_finished"
		if !ok {
			kind = "worker_failed"
		}
	}
	if action == "" {
		action = kind
	}
	turn := *rt.turn
	payload := workerEventPayload{
		WorkerID: rt.actor.ID, Label: rt.actor.Label, State: state, WorktreePath: rt.actor.WorktreePath,
		ChangedFiles: append([]string{}, rt.actor.ChangedFiles...), OutOfScopeFiles: append([]string{}, outOfScope...),
		Summary: workerHandoffSummary(action, changesFailed, event), LogPath: turn.LogPath, RunID: turn.ID,
		TokensIn: max(turn.TokensIn, event.Usage.In), TokensOut: max(turn.TokensOut, event.Usage.Out),
		DurationMS: workerExecutionElapsed(turn, time.Now()),
	}
	return c.finishTurn(ctx, rt, event, state, action, func(tx *store.Tx) error {
		if err := tx.DropWorkerMessages(c.task.ID, rt.actor.ID, dropInputs); err != nil {
			return err
		}
		return c.enqueueWorkerResult(tx, kind, payload)
	})
}

func (c *TaskController) enqueueWorkerResult(tx *store.Tx, kind string, payload workerEventPayload) error {
	actors, err := tx.Actors(c.task.ID)
	if err != nil {
		return err
	}
	payload.Workers = make([]workerSnapshot, 0)
	for _, actor := range actors {
		if actor.Role != "worker" || actor.State == store.ActorClosed {
			continue
		}
		elapsed := int64(0)
		if worker := c.actors[actor.ID]; worker != nil && actor.State == store.ActorRunning && worker.turn != nil {
			elapsed = workerExecutionElapsed(*worker.turn, time.Now())
		}
		payload.Workers = append(payload.Workers, workerSnapshot{
			WorkerID: actor.ID, Label: actor.Label, State: actor.State, ElapsedMS: elapsed, LastAction: actor.LastAction,
		})
	}
	c.noProgress = 0
	return c.enqueueTx(tx, c.leadID, payload.WorkerID, kind, false, payload)
}

func (c *TaskController) replacementCouldNotStart(rt *controllerActor, cause error) error {
	if workerDispatchDeferred(cause) {
		rt.mailDirty = true
		return nil
	}
	actor := rt.actor
	actor.State, actor.LastAction = store.ActorFailed, "worker_failed"
	actor.LastSummary = failureSummary("Worker replacement turn admission: " + cause.Error())
	rt.blocked = true
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		if err := tx.SaveActor(&actor); err != nil {
			return err
		}
		previous := rt.latest
		return c.enqueueWorkerResult(tx, "worker_failed", workerEventPayload{
			WorkerID: actor.ID, Label: actor.Label, State: actor.State, WorktreePath: actor.WorktreePath,
			ChangedFiles: append([]string{}, actor.ChangedFiles...), Summary: actor.LastSummary, LogPath: previous.LogPath,
			RunID: previous.ID, TokensIn: previous.TokensIn, TokensOut: previous.TokensOut, DurationMS: previous.DurationMS,
		})
	})
	if err == nil {
		rt.actor = actor
	}
	return err
}

func (c *TaskController) closeActor(ctx context.Context, rt *controllerActor) error {
	if rt.actor.State == store.ActorClosed {
		return nil
	}
	if err := c.releaseDriver(ctx, rt); err != nil {
		return err
	}
	if c.config.RemoveWorker != nil {
		if err := c.config.RemoveWorker(ctx, rt.actor); err != nil {
			return errors.Join(err, c.workerFinished(ctx, rt, SessionEvent{Err: err, Aborted: true}, "worker_failed", store.ActorFailed, "cleanup_failed"))
		}
	}
	drop := func(tx *store.Tx) error { return tx.DropActorMessages(c.task.ID, rt.actor.ID) }
	if rt.turn != nil {
		return c.finishTurn(ctx, rt, SessionEvent{Aborted: true, Text: "worker closed"}, store.ActorClosed, "closed", drop)
	}
	actor := rt.actor
	actor.State, actor.ClosedAt, actor.LastAction = store.ActorClosed, time.Now(), "closed"
	if err := c.config.Store.Change(ctx, func(tx *store.Tx) error {
		if err := tx.SaveActor(&actor); err != nil {
			return err
		}
		return drop(tx)
	}); err != nil {
		return err
	}
	rt.actor = actor
	return nil
}
