package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	actorIdleReclaim    = time.Minute
	actorCommandTimeout = 30 * time.Second
	leadDone            = "lead_done"
	leadWaiting         = "lead_waiting"
)

// errStageDrain is the private sentinel returned by beginTurn when the
// persisted node override demands a stage drain. It is raised inside the
// Store.Change transaction before any actor, turn or log write so no partial
// execution evidence is committed.
var errStageDrain = errors.New("node is draining; new turns are paused")

type ControllerConfig struct {
	Store          *store.Store
	Task           store.Task
	Repo           config.Repo
	Workspace      Workspace
	LeadPrompt     string
	LeadSessionDir string
	LeadEnv        map[string]string
	LogRoot        string
	NewDriver      func(config.Role) (SessionDriver, error)
	CreateWorker   func(context.Context, string) (Workspace, error)
	RemoveWorker   func(context.Context, store.Actor) error
	WorkerChanges  func(context.Context, store.Actor, bool, []PeerScope) ([]string, []string, error)
	NeedsInput     func(*store.Tx, leadResult) error
	// DrainMode optionally reports the node drain mode: "" when not
	// draining, otherwise "stage" or "task".
	DrainMode func(context.Context) (string, error)
	// Detached, when configured, routes fresh Lead/Worker sessions through
	// detached shim processes so a daemon restart can re-attach to them.
	Detached *DetachedSessions
	// Adopted holds the shim meta of processes left running by a previous
	// daemon, keyed by persisted actor ID.
	Adopted map[string]shim.Meta
	// CheckPendingDelivery marks an unclean replay resume: the previous
	// daemon crashed without settling mailbox delivery. Initialization then
	// refuses adopted active actors that still hold pending messages, so no
	// message is silently redelivered into a live turn.
	CheckPendingDelivery bool
	// Ready is fired exactly once after controller initialization and
	// adoption attach completed (or failed with the original error).
	Ready func(error)
}

type ControllerResult struct {
	Verdict    leadResult
	LeadTurnID int64
	Cancelled  bool
	// Parked reports a drain park: every session was closed and the task
	// was left in a safe persisted state (queued with its resume state, or
	// still waiting at NeedsInput) with mailboxes and worktrees retained.
	Parked bool
}

// TaskController serializes state transitions and mailbox delivery for a task.
// Backend calls use asynchronous operations so a tool on one actor never
// prevents the daemon from receiving output or controlling another actor.
type TaskController struct {
	config           ControllerConfig
	ctx              context.Context
	task             store.Task
	leadID           string
	actors           map[string]*controllerActor
	requests         chan workerCall
	updates          chan actorUpdate
	done             chan struct{}
	seedLead         bool
	result           *ControllerResult
	noProgress       int
	workerIdleLimit  time.Duration
	idleReclaimLimit time.Duration
	drain            func(context.Context) (string, error)
	drainMode        string
	readyDone        bool
	adoptionFailed   bool
	initFailed       bool
	handoffSignal    <-chan struct{}
	handoffAck       chan struct{}
	handoffAckClosed bool
	quiescing        bool
}

type controllerActor struct {
	actor        store.Actor
	turn         *store.ActorTurn
	latest       *store.ActorTurn
	log          *runlog.ActorLog
	driver       SessionDriver
	stopEvents   context.CancelFunc
	operation    *actorOperation
	events       []SessionEvent
	lastActivity time.Time
	idleSince    time.Time
	deferSteer   bool
	mailDirty    bool
	blocked      bool
	stop         *actorStop
}

func NewTaskController(cfg ControllerConfig) *TaskController {
	return &TaskController{
		config: cfg, task: cfg.Task, leadID: store.LeadActorID(cfg.Task.ID),
		actors: make(map[string]*controllerActor), requests: make(chan workerCall),
		updates: make(chan actorUpdate, 128), done: make(chan struct{}),
	}
}

// SetLeadEnv installs the task IPC environment before Run starts.
func (c *TaskController) SetLeadEnv(env map[string]string) {
	c.config.LeadEnv = env
}

// notifyReady fires the optional Ready callback exactly once.
func (c *TaskController) notifyReady(err error) {
	if c.config.Ready == nil || c.readyDone {
		return
	}
	c.readyDone = true
	c.config.Ready(err)
}

// hotDetach releases this daemon's ownership of every session without
// killing the underlying processes: subscriptions are cancelled, drivers
// are detached (not closed), and only log handles are closed. Persisted
// actor PIDs, active turns, worktrees and mailboxes stay untouched so the
// next daemon can adopt the live processes again.
func (c *TaskController) hotDetach(ctx context.Context) error {
	var errs error
	for _, rt := range c.actors {
		if rt.stopEvents != nil {
			rt.stopEvents()
			rt.stopEvents = nil
		}
		if rt.operation != nil {
			rt.operation.cancel()
			select {
			case <-rt.operation.done:
			case <-ctx.Done():
			}
			rt.operation = nil
		}
		if d, ok := rt.driver.(DetachableSession); ok && rt.driver != nil {
			errs = errors.Join(errs, d.Detach())
		}
		rt.driver = nil
		// Only the log handle is closed; the active turn and actor PID stay
		// persisted for re-attach.
		errs = errors.Join(errs, rt.log.Close())
		rt.log = nil
	}
	return errs
}

func (c *TaskController) Run(ctx context.Context) (_ ControllerResult, runErr error) {
	c.ctx = ctx
	c.drain = c.config.DrainMode
	// Direct Run joins the hand-off registry idempotently; a Lead engine
	// that already called joinHandoff keeps its registration. A controller
	// rejected by a closed registry never reconciles state on its own: it
	// waits for the (hot-detach) cancellation, reports it through Ready and
	// returns it so no known clean restart produces a false reconcile.
	if !c.joinHandoff(ctx) {
		<-ctx.Done()
		err := ctx.Err()
		c.notifyReady(err)
		return ControllerResult{}, err
	}
	defer c.leaveHandoff()
	defer close(c.done)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), actorCommandTimeout)
		defer cancel()
		switch {
		case c.adoptionFailed || c.initFailed:
			// Attached drivers were already detached without killing the
			// running processes; the persisted state stays untouched.
		case ctx.Err() != nil && errors.Is(context.Cause(ctx), ErrHotDetach):
			runErr = errors.Join(runErr, c.hotDetach(cleanupCtx))
		case ctx.Err() != nil:
			runErr = errors.Join(runErr, c.suspend(cleanupCtx, ""))
		case c.result != nil && c.result.Parked:
			// Sessions were already closed by the drain path; pending mailboxes
			// and Worker worktrees stay intact for the next driver.
		case c.result != nil:
			runErr = errors.Join(runErr, c.finishResources(cleanupCtx, c.result.Cancelled))
		default:
			runErr = errors.Join(runErr, c.suspend(cleanupCtx, "Task orchestration paused for reconciliation"))
		}
	}()
	watch, unsubscribe := c.config.Store.WatchTask(c.task.ID)
	defer unsubscribe()
	if err := c.reloadTask(); err != nil {
		c.notifyReady(err)
		return ControllerResult{}, err
	}
	if err := c.initialize(); err != nil {
		c.notifyReady(err)
		return ControllerResult{}, err
	}
	c.notifyReady(nil)

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	var drainTick <-chan time.Time
	if c.drain != nil {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		drainTick = ticker.C
	}
	for {
		select {
		case <-c.handoffSignal:
			c.startHandoff()
			drainTick = nil // hot quiesce: no further drain observation
		default:
		}
		if c.quiescing {
			c.ackHandoffIfSettled()
		}
		if c.task.State == store.Cancelled {
			c.result = &ControllerResult{Cancelled: true}
		}
		if c.result != nil {
			return *c.result, nil
		}
		if err := ctx.Err(); err != nil {
			return ControllerResult{}, err
		}
		if err := c.dispatch(); err != nil {
			if errors.Is(err, store.ErrConflict) && c.task.State == store.Cancelled {
				continue
			}
			return ControllerResult{}, err
		}
		var alarm <-chan time.Time
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if at := c.nextDeadline(); !at.IsZero() {
			timer.Reset(max(time.Until(at), 0))
			alarm = timer.C
		}
		select {
		case <-ctx.Done():
			return ControllerResult{}, ctx.Err()
		case <-watch:
			c.markMailDirty()
			if err := c.reloadTask(); err != nil {
				return ControllerResult{}, err
			}
		case update := <-c.updates:
			if err := c.receive(update); err != nil {
				if errors.Is(err, store.ErrConflict) && c.task.State == store.Cancelled {
					continue
				}
				return ControllerResult{}, err
			}
		case call := <-c.requests:
			c.handleWorkerCall(call)
		case now := <-alarm:
			if err := c.onDeadline(now); err != nil {
				return ControllerResult{}, err
			}
		case <-c.handoffSignal:
			// An otherwise idle controller must still observe a quiesce
			// requested while it was parked here.
			c.startHandoff()
			drainTick = nil
		case <-drainTick:
			if err := c.observeDrain(); err != nil {
				return ControllerResult{}, err
			}
		}
		if c.quiescing {
			c.ackHandoffIfSettled()
		}
	}
}

// initFailure marks an initialization failure and detaches every already
// opened log or driver handle without writing any actor state, so a failed
// resume never disturbs the adopted processes for the next attempt.
func (c *TaskController) initFailure(err error) error {
	c.initFailed = true
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), actorCommandTimeout)
	defer cancel()
	return errors.Join(err, c.hotDetach(cleanupCtx))
}

func (c *TaskController) reloadTask() error {
	task, err := c.config.Store.Task(c.ctx, c.task.ID)
	if err == nil {
		c.task = task
	}
	return err
}

// newLeadActor builds the canonical idle Lead actor row for a task at the
// given workspace. Controller recovery and the strict-baseline drift path
// share it so a legacy task without a Lead always gets the same identity and
// session layout, whichever route creates it first.
func newLeadActor(taskID string, repo config.Repo, sessionDir string, ws Workspace) store.Actor {
	role := repo.Roles.Lead
	return store.Actor{
		ID: store.LeadActorID(taskID), TaskID: taskID, Role: roleLead, Label: "lead",
		Backend: role.Backend, Model: role.Model, SessionDir: sessionDir,
		WorktreePath: ws.Dir, BaseSHA: ws.BaseSHA, State: store.ActorIdle,
	}
}

func (c *TaskController) initialize() error {
	actors, err := c.config.Store.Actors(c.ctx, c.task.ID)
	if err != nil {
		return c.initFailure(err)
	}
	for _, actor := range actors {
		turns, err := c.config.Store.ActorTurns(c.ctx, c.task.ID, actor.ID)
		if err != nil {
			return c.initFailure(err)
		}
		rt := &controllerActor{actor: actor, mailDirty: true}
		rt.blocked = actor.State == store.ActorFailed && (actor.LastAction == "worker_aborted" || actor.LastAction == "worker_stalled")
		if len(turns) > 0 {
			rt.latest = &turns[len(turns)-1]
		}
		if actor.State == store.ActorRunning {
			if _, adopted := c.config.Adopted[actor.ID]; adopted && c.config.Detached != nil && c.task.State != store.Cancelled {
				// A live adopted actor keeps its running turn; its raw log is
				// reopened append-only during the attach below.
				if rt.latest == nil || rt.latest.Status != store.TurnRunning {
					return c.initFailure(fmt.Errorf("adopted actor %s is running without an active persisted turn", actor.ID))
				}
				if c.config.CheckPendingDelivery {
					// Unclean replay: an active actor with undelivered mailbox
					// input means the previous daemon crashed before settling
					// delivery; refuse before adopting or redelivering anything.
					messages, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, actor.ID)
					if err != nil {
						return c.initFailure(err)
					}
					if len(messages) > 0 {
						return c.initFailure(fmt.Errorf("task %s actor %s has %d undelivered mailbox messages from an unclean hand-off; delivery cannot be replayed safely, inspect the actor and retry the resume", c.task.ID, actor.ID, len(messages)))
					}
				}
				log, err := runlog.ResumeActorLog(c.config.LogRoot, c.task, actor, rt.latest)
				if err != nil {
					return c.initFailure(err)
				}
				rt.turn, rt.log = rt.latest, log
			} else if c.task.State != store.Cancelled {
				return c.initFailure(fmt.Errorf("actor %s still has a running turn after recovery", actor.ID))
			} else {
				rt.turn = rt.latest
			}
		}
		c.actors[actor.ID] = rt
	}
	if c.task.State == store.Cancelled {
		return nil
	}
	lead := c.actors[c.leadID]
	if lead == nil {
		actor := newLeadActor(c.task.ID, c.config.Repo, c.config.LeadSessionDir, c.config.Workspace)
		if err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
			return tx.CreateActor(&actor)
		}); err != nil {
			return c.initFailure(err)
		}
		lead = &controllerActor{actor: actor, mailDirty: true}
		c.actors[actor.ID] = lead
	}
	c.seedLead = lead.latest == nil || lead.actor.LastAction == leadDone || lead.actor.LastAction == "lead_failed"
	if err := c.attachAdopted(); err != nil {
		c.adoptionFailed = true
		return c.initFailure(err)
	}
	if c.task.State == store.Running && !c.seedLead && lead.driver == nil {
		messages, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, c.leadID)
		if err != nil {
			return err
		}
		if len(messages) == 0 {
			if err := c.enqueue(c.ctx, c.leadID, "", "system_nudge", false, map[string]string{
				"message": "The daemon resumed orchestration. Inspect the retained worktree and workers, then continue from their recorded state.",
			}); err != nil {
				return c.initFailure(err)
			}
		}
	}
	return nil
}

func (c *TaskController) dispatch() error {
	if c.handoffRequested() {
		// Hot hand-off: no new turns or steering; pending mailbox input is
		// retained for the next daemon.
		return nil
	}
	if c.drainStage(c.ctx) {
		// Stage drain: stop sending any new turns or steering; pending
		// mailbox input is preserved for the next driver.
		return nil
	}
	ids := make([]string, 0, len(c.actors))
	for id := range c.actors {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		rt := c.actors[id]
		if !rt.mailDirty || rt.actor.State == store.ActorClosed || rt.operation != nil || rt.stop != nil || rt.blocked {
			continue
		}
		if id == c.leadID && c.task.State != store.Running {
			continue
		}
		rt.mailDirty = false
		pending, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, id)
		if err != nil {
			return err
		}
		initial := id == c.leadID && c.seedLead
		if len(pending) == 0 && !initial {
			continue
		}
		if id != c.leadID && rt.turn == nil {
			if c.canRunWorker(rt.actor.ID, rt.actor.TargetFiles) != nil {
				continue
			}
		}
		if err := c.deliver(rt, pending, initial, nil); err != nil {
			if errors.Is(err, errStageDrain) {
				// A committed stage drain is a safe paused condition: restore
				// the mailbox flag so the input is retried after undrain.
				rt.mailDirty = true
				return nil
			}
			return err
		}
	}
	return nil
}

func (c *TaskController) markMailDirty() {
	for _, rt := range c.actors {
		rt.mailDirty = true
	}
}

func (c *TaskController) beginTurn(rt *controllerActor, trigger, prompt string, create bool) error {
	if err := c.ctx.Err(); err != nil {
		// No new turn is accepted once the controller context is cancelled;
		// during a hot detach the running processes stay owned by the shim.
		return fmt.Errorf("task controller is stopping: %w", err)
	}
	turn := store.ActorTurn{TaskID: c.task.ID, ActorID: rt.actor.ID, TriggerKind: trigger}
	if rt.actor.Role == "worker" {
		if lead := c.actors[c.leadID]; lead != nil && lead.latest != nil {
			id := lead.latest.ID
			turn.ParentRunID = &id
		}
	}
	var log *runlog.ActorLog
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		task, err := tx.Task(c.task.ID)
		if err != nil {
			return err
		}
		c.task = task
		if task.State == store.Cancelled {
			return store.ErrConflict
		}
		if rt.actor.Role == roleLead && task.State != store.Running {
			return store.ErrConflict
		}
		// The persisted stage-drain check shares this transaction so no
		// actor, turn or log row is written once the drain is committed.
		settings, err := tx.NodeOverride()
		if err != nil {
			return err
		}
		if settings.Draining && settings.DrainMode == store.DrainStage {
			return errStageDrain
		}
		if create {
			if err := tx.CreateActor(&rt.actor); err != nil {
				return err
			}
		}
		return tx.StartActorTurn(&turn, func(turn *store.ActorTurn) error {
			log, err = runlog.PrepareActorLog(c.config.LogRoot, task, rt.actor, turn, prompt)
			return err
		})
	})
	if err != nil {
		return errors.Join(err, log.Close())
	}
	rt.turn, rt.latest, rt.log = &turn, &turn, log
	rt.actor.State, rt.deferSteer, rt.lastActivity = store.ActorRunning, false, time.Now()
	return nil
}

type mailboxInput struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

func mailboxPrompt(messages []store.ActorMessage, initial string) (string, string, []int64, bool) {
	inputs := make([]mailboxInput, 0, len(messages))
	ids := make([]int64, 0, len(messages))
	interrupt := false
	trigger := "steer"
	for _, msg := range messages {
		inputs = append(inputs, mailboxInput{Kind: msg.Kind, Payload: msg.Payload})
		ids = append(ids, msg.ID)
		interrupt = interrupt || msg.Interrupt
		switch msg.Kind {
		case "human_reply":
			trigger = "human_input"
		case store.MailboxBaseBranchStale:
			if trigger != "human_input" {
				// Human replies outrank baseline sync, and sync outranks
				// worker wake-ups: a stale candidate cannot enter review.
				trigger = "base_drift"
			}
		case "worker_stalled":
			switch trigger {
			case "human_input", "base_drift":
			default:
				trigger = "watchdog"
			}
		case "worker_finished", "worker_failed":
			switch trigger {
			case "human_input", "base_drift", "watchdog":
			default:
				trigger = "worker_event"
			}
		case "system_nudge":
			if trigger == "steer" {
				trigger = "system_nudge"
			}
		}
	}
	prompt := initial
	if len(inputs) == 1 && inputs[0].Kind == "steer" {
		var message struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(inputs[0].Payload, &message) == nil && message.Message != "" && initial == "" {
			return message.Message, trigger, ids, interrupt
		}
	}
	if len(inputs) > 0 {
		data, _ := json.Marshal(inputs)
		if prompt != "" {
			prompt += "\n\n"
		}
		prompt += "Daemon mailbox events in delivery order:\n" + string(data)
	}
	if initial != "" && trigger != "human_input" && trigger != "base_drift" {
		// A seeded Lead whose mailbox carries a human reply or a baseline
		// stale event records that specific trigger; other seeds stay initial.
		trigger = "initial"
	}
	return prompt, trigger, ids, interrupt
}

func (c *TaskController) enqueue(ctx context.Context, actorID, from, kind string, interrupt bool, payload any) error {
	return c.config.Store.Change(ctx, func(tx *store.Tx) error {
		return c.enqueueTx(tx, actorID, from, kind, interrupt, payload)
	})
}

func (c *TaskController) enqueueTx(tx *store.Tx, actorID, from, kind string, interrupt bool, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.EnqueueActorMessage(store.ActorMessage{
		TaskID: c.task.ID, ToActorID: actorID, FromActorID: from, Kind: kind, Interrupt: interrupt, Payload: data,
	})
	return err
}

func (c *TaskController) leadFinished(rt *controllerActor, event SessionEvent) error {
	if event.Err != nil || event.Aborted {
		if event.Err == nil {
			event.Err = errors.New("Lead execution was interrupted")
		}
		return errors.Join(event.Err, c.finishTurn(c.ctx, rt, event, store.ActorFailed, "lead_failed", nil))
	}
	verdict, _ := parseLeadResult(event.Text)
	running := c.runningWorkerIDs()
	switch {
	case verdict.Status == "done" && len(running) == 0:
		return c.acceptLeadDone(rt, event, verdict)
	case verdict.Status == "done":
		return c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, func(tx *store.Tx) error {
			return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]any{
				"message":         "Completion was rejected while Workers were running. End this Lead turn to receive their events, or explicitly stop those Workers before reporting done.",
				"running_workers": running,
			})
		})
	case verdict.Status == "needs_input":
		event.Text = verdict.Question
		if c.config.NeedsInput == nil {
			return errors.New("needs_input callback is unavailable")
		}
		if err := c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, func(tx *store.Tx) error {
			err := c.config.NeedsInput(tx, verdict)
			if errors.Is(err, store.ErrConflict) {
				if task, readErr := tx.Task(c.task.ID); readErr == nil {
					c.task = task
				}
			}
			return err
		}); err != nil {
			return err
		}
		return c.reloadTask()
	case len(running) > 0:
		c.noProgress = 0
		return c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, nil)
	default:
		exhausted := false
		err := c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, func(tx *store.Tx) error {
			messages, err := tx.PendingActorMessages(c.task.ID, c.leadID)
			if err != nil || len(messages) > 0 {
				return err
			}
			c.noProgress++
			if c.noProgress >= 3 {
				exhausted = true
				return nil
			}
			return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]string{
				"message": "No Worker is running. Continue with spawn or send, integrate and verify the work before reporting done, or report needs_input if a human decision is required.",
			})
		})
		if err == nil && exhausted {
			return errors.New("Lead ended three turns without a verdict or active work")
		}
		return err
	}
}

var errUndeliveredLeadInput = errors.New("Lead has undelivered mailbox input")

func (c *TaskController) acceptLeadDone(rt *controllerActor, event SessionEvent, verdict leadResult) error {
	id := rt.turn.ID
	event.Text = verdict.Summary
	err := c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadDone, func(tx *store.Tx) error {
		task, err := tx.Task(c.task.ID)
		if err != nil {
			return err
		}
		c.task = task
		if task.State != store.Running {
			return store.ErrConflict
		}
		pending, err := tx.PendingActorMessages(c.task.ID, c.leadID)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			return errUndeliveredLeadInput
		}
		task.PRBody = verdict.PRBody
		if strings.TrimSpace(task.PRBody) == "" {
			task.PRBody = strings.TrimSpace(verdict.Summary)
		}
		return tx.SaveTask(&task)
	})
	if errors.Is(err, errUndeliveredLeadInput) {
		// The remaining Worker results or human input can race the Lead's
		// verdict. Preserve artifacts until the Lead gets that information.
		return c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, nil)
	}
	if err != nil {
		return err
	}
	c.result = &ControllerResult{Verdict: verdict, LeadTurnID: id}
	return nil
}

func (c *TaskController) workerSessionDir(id string) string {
	if c.config.LogRoot != "" {
		return filepath.Join(c.config.LogRoot, "sessions", c.task.ID, id)
	}
	return filepath.Join(filepath.Dir(c.config.LeadSessionDir), id)
}

func shortActorSummary(text string) string {
	return safeAttentionReport(strings.TrimSpace(text))
}

// failureSummaryLimit matches the GitHub CLI stderr summary rune limit.
const failureSummaryLimit = 240

// Failure summaries reuse the GitHub CLI stderr sanitizing patterns:
// authorization material in real Authorization/Proxy-Authorization fields
// (scheme plus value, spanning to end of line), standalone "Bearer <token>"
// values, gh token families, and proxy-style URL userinfo. "Token" is only
// recognized as a scheme inside such a field, so plain prose such as
// "401 Unauthorized: access token expired" survives while credentials with
// purely alphabetic values stay covered. Named credential keys are also
// redacted in common header, JSON, Go-map and assignment forms, before the
// standalone-Bearer, gh-token and URL-userinfo fallback passes: those insert
// "[REDACTED]" brackets, which would otherwise end the named value match
// early and leave a value suffix behind. The value spans a quoted string
// (with escape handling), a bracketed Go header list, or an unquoted run
// that may contain opaque punctuation such as %, :,&, ?, # or ,, so a value
// suffix can never leak past an allowlisted prefix. Assignment values still
// end at '&', '?' and '#', keeping adjacent query parameters and prose
// visible.
var (
	// Authorization/Proxy-Authorization fields: everything after the scheme
	// is credential material (digest values can contain spaces and commas,
	// so keep only the field name).
	failureOtherAuthPattern   = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization[ \t]*:[ \t]*)(?:basic|digest|negotiate|bearer|token)[ \t]+[^\r\n\x{0085}\x{2028}\x{2029}]+`)
	failureGHTokenPattern     = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	failureURLUserinfoPattern = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)[^/\s?#"<>]+@`)
	// Standalone Bearer values, regardless of alphabet.
	failureAuthHeaderPattern = regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/=%:-]+`)
)

// failureNamedKeys is the credential key alternation shared by the
// colon-delimited and equals-delimited named-key patterns.
const failureNamedKeys = `(?i)\b((?:x[-_])?api[-_]?keys?|access[-_]?tokens?|refresh[-_]?tokens?|auth[-_]?tokens?|client[-_]?secrets?|authorization|passwords?|passwds?|credentials?|secrets?|tokens?)`

var (
	// Go renders header maps as "map[Name:[v1 v2]]". This list form is
	// matched first among the named-key passes (before plain header and
	// assignment forms, and before the fallback passes that insert their own
	// "[REDACTED]" brackets, which would close this matcher early and let
	// later list values escape.
	failureHeaderListPattern = regexp.MustCompile(failureNamedKeys + `(["']??\s*:\s*)(\[[^\]]*\])`)
	// Header form "Name: value": raw values may contain opaque punctuation
	// such as '&', '?', '#' or ',', so they span until whitespace, quotes or
	// structural delimiters (a comma joins opaque runs rather than ending
	// them).
	failureNamedHeaderPattern = regexp.MustCompile(failureNamedKeys + `(["']??\s*:\s*)(?:"((?:[^"\\]|\\.)*)"?|'((?:[^'\\]|\\.)*)'?|([^\s"')\]}\[{]+))`)
	// Assignment form "key=value": '&', '?' and '#' separate adjacent query
	// or body parameters, so they stay value boundaries.
	failureNamedAssignPattern = regexp.MustCompile(failureNamedKeys + `(["']??\s*=\s*)(?:"((?:[^"\\]|\\.)*)"?|'((?:[^'\\]|\\.)*)'?|([^\s"',;)\]}\[{<>?&#]+))`)
)

const failureRedactedMarker = "[REDACTED]"

// failureNamedKeyRedact redacts the value span of one matched credential
// field, keeping its label, delimiters and surrounding quotes intact. For
// authorization fields the whole quoted value (scheme plus credential) is
// redacted, so no scheme exemption can leave a credential tail behind.
func failureNamedKeyRedact(pattern *regexp.Regexp) func(string) string {
	return func(match string) string {
		parts := pattern.FindStringSubmatchIndex(match)
		if parts == nil {
			return match
		}
		start, end := -1, -1
		for group := 3; 2*group+1 < len(parts); group++ {
			if start = parts[2*group]; start >= 0 {
				end = parts[2*group+1]
				break
			}
		}
		if end < 0 {
			return match
		}
		return match[:start] + failureRedactedMarker + match[end:]
	}
}

// failureSummary renders an error cause as a safe failure summary: control
// characters and whitespace fold to one line, credential-looking material is
// redacted before truncation, and long output is rune-truncated with an
// ellipsis (consistent with the GitHub CLI stderr sanitizing). It is for
// failed turns only; successful prose keeps shortActorSummary.
func failureSummary(text string) string {
	// Redact authorization field values before folding newlines: scheme
	// values can contain spaces and commas, so keep only the field name.
	text = failureOtherAuthPattern.ReplaceAllString(text, "${1}"+failureRedactedMarker)
	line := strings.Join(strings.Fields(safeAttentionReport(text)), " ")
	// Bracketed Go header lists go first: later passes insert their own
	// "[REDACTED]" brackets, which would close the list matcher early.
	line = failureHeaderListPattern.ReplaceAllStringFunc(line, failureNamedKeyRedact(failureHeaderListPattern))
	// Named header/assignment passes precede the token/URL fallbacks: the
	// fallbacks insert "[REDACTED]" brackets, and the named value classes
	// exclude brackets, so running the fallbacks first would leave suffixes
	// such as "&sig=..." outside the inserted marker unrecovered.
	line = failureNamedHeaderPattern.ReplaceAllStringFunc(line, failureNamedKeyRedact(failureNamedHeaderPattern))
	line = failureNamedAssignPattern.ReplaceAllStringFunc(line, failureNamedKeyRedact(failureNamedAssignPattern))
	line = failureAuthHeaderPattern.ReplaceAllString(line, "$1 [REDACTED]")
	line = failureGHTokenPattern.ReplaceAllString(line, "[REDACTED]")
	line = failureURLUserinfoPattern.ReplaceAllString(line, "${1}[REDACTED]@")
	runes := []rune(line)
	if len(runes) > failureSummaryLimit {
		return string(runes[:failureSummaryLimit]) + "..."
	}
	return line
}

// actorTurnSummary selects the shared summary for a terminal session event:
// a nonnil Err (diagnostic even when the event is marked aborted) renders as
// the single-line, redacted, length-bounded failure summary, so the root
// cause is never overwritten by midway model text; successful and nil-error
// aborted turns keep their existing event text summary. The persisted actor
// turn, the actor LastSummary, the derived run.finished event and the worker
// mailbox payload all render it.
func actorTurnSummary(event SessionEvent) string {
	if event.Err != nil {
		return failureSummary(event.Err.Error())
	}
	return shortActorSummary(event.Text)
}
