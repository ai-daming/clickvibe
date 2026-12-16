package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	actorIdleReclaim     = time.Minute
	leadAdmissionHandoff = "lead_admission_handoff"
	actorCommandTimeout  = 30 * time.Second
	leadDone             = "lead_done"
	leadWaiting          = "lead_waiting"
)

// errStageDrain is the private sentinel returned by beginTurn when the
// persisted node override demands a stage drain. It is raised inside the
// Store.Change transaction before any actor, turn or log write so no partial
// execution evidence is committed.
var errStageDrain = errors.New("node is draining; new turns are paused")

type ControllerConfig struct {
	Store           *store.Store
	Task            store.Task
	Repo            config.Repo
	Workspace       Workspace
	LeadPrompt      string
	DispatchPrompt  string
	WorkerIssueText string
	LeadBefore      string
	// LeadIssueUnavailable marks a hot takeover without a full Issue snapshot.
	LeadIssueUnavailable bool
	LeadReplyContext     func(context.Context) (string, *workerIssueSnapshot)
	LeadSessionDir       string
	DiscussionRoot       string
	LeadEnv              map[string]string
	LogRoot              string
	NewDriver            func(config.Role) (SessionDriver, error)
	CreateWorker         func(context.Context, string) (Workspace, error)
	RemoveWorker         func(context.Context, store.Actor) error
	WorkerChanges        func(context.Context, store.Actor, bool) ([]string, error)
	NeedsInput           func(*store.Tx, leadResult) error
	// Answer routes an explicit Lead answer verdict inside the same
	// turn-finish transaction. It may transition the task out of Running
	// (restoring a paused, reviewing or merge-approval phase); when it does,
	// the controller ends its control round instead of reporting Done.
	Answer func(*store.Tx, leadResult) error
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

	// VerificationIssueDigest belongs to LeadPrompt. A resumed controller
	// without a delivered Issue snapshot leaves new Worker bindings empty.
	VerificationIssueDigest string

	// DeclaredEvidence is the CI and Manual evidence the Issue declares, as
	// read with the Lead prompt. A partial-delivery decision may defer only a
	// declared name; nil means the declarations are unknown to this controller.
	DeclaredEvidence []review.Requirement

	// LeadClosingCommits lists the abbreviated SHAs of the workspace commits
	// over the given base whose message carries a closing keyword for the
	// Issue. A done verdict under a partial delivery is checked against it
	// before the turn settles; without it no such verdict is accepted.
	LeadClosingCommits func(context.Context, string, int) ([]string, error)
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
	config     ControllerConfig
	ctx        context.Context
	task       store.Task
	leadID     string
	actors     map[string]*controllerActor
	requests   chan workerCall
	updates    chan actorUpdate
	done       chan struct{}
	seedLead   bool
	result     *ControllerResult
	noProgress int
	// deliveryRetryTurn is the Lead turn that consumed a human reply while
	// a recording attempt on it was refused or superseded. The very next
	// turn may record the corrected decision against that same reply, and
	// passes the slot on only when its own recording meets the same fate.
	deliveryRetryTurn int64
	workerIdleLimit   time.Duration
	workerTurnLimit   time.Duration
	idleReclaimLimit  time.Duration
	drain             func(context.Context) (string, error)
	drainMode         string
	readyDone         bool
	adoptionFailed    bool
	initFailed        bool
	handoffSignal     <-chan struct{}
	handoffAck        chan struct{}
	handoffAckClosed  bool
	quiescing         bool

	workerEnv          func(store.Actor) map[string]string
	workerIssue        workerIssueSnapshot
	pendingIntegration bool
}

type controllerActor struct {
	actor  store.Actor
	turn   *store.ActorTurn
	latest *store.ActorTurn
	// lastDone is the most recent completed and successful turn observed
	// for this actor; it is captured during the initialize history scan and
	// refreshed on completion, so the Lead seed boundary never needs a
	// second turn-history read.
	lastDone     *store.ActorTurn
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
	// resetSession is armed by deliver at the seeded Lead control-round
	// boundary and consumed by the next beginTurn, which then drops the
	// durable session identity inside the turn-start transaction.
	resetSession bool
	replyRecap   replyRecapState
	// timing accumulates controller hot-path timings for the active turn.
	// It is nil for adopted turns started before this build and reset by
	// beginTurn; all methods are nil-safe.
	timing *turnTiming
	// lastTimedWorkerResultID is the highest worker_finished/worker_failed
	// mailbox message ID already correlated into a Lead wake measurement;
	// it prevents the same durable item from being timed twice.
	lastTimedWorkerResultID int64
	// traceCtx is c.ctx wrapped once per turn with the runlog trace timing
	// observer; used for all runlog writes of the active turn.
	traceCtx context.Context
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

// SetWorkerEnv installs the Worker-only IPC credentials before Run starts.
func (c *TaskController) SetWorkerEnv(env func(store.Actor) map[string]string) {
	c.workerEnv = env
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
			// An in-flight SQLite operation can report its own interrupt
			// instead of the controller's cancellation. Keep both causes
			// and classify only the operation error, before joining detach errors.
			if dbErr, ok := errors.AsType[*sqlite.Error](runErr); ok && dbErr.Code() == sqlite3.SQLITE_INTERRUPT {
				runErr = errors.Join(ctx.Err(), runErr)
			}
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
	// A continued delivery round (issue #478) reset its Lead row to a blank
	// idle actor carrying the earlier rounds' turn history; that round seeds
	// a fresh Lead control round like a new task.
	var continuedLead bool
	for _, actor := range actors {
		turns, err := c.config.Store.ActorTurns(c.ctx, c.task.ID, actor.ID)
		if err != nil {
			return c.initFailure(err)
		}
		// A legacy HITL transaction can leave an idle Lead placeholder with a
		// blank setup, and a continued round's Lead row is reset to that same
		// blank idle shape with its turn history retained. Hydrate that same
		// row in place — never a replacement — so its mailbox and identity are
		// preserved, binding the configured backend, model, session directory,
		// worktree and base of the current round.
		blankIdle := actor.Role == roleLead && actor.State == store.ActorIdle &&
			actor.Backend == "" && actor.WorktreePath == "" && actor.SessionID == ""
		if blankIdle && (len(turns) == 0 || len(c.task.DeliveryHistory) > 0) {
			continuedLead = continuedLead || len(turns) > 0
			hydrated := newLeadActor(c.task.ID, c.config.Repo, c.config.LeadSessionDir, c.config.Workspace)
			if hydrated.Backend == "" {
				return c.initFailure(errors.New("lead placeholder hydration refused: no Lead backend is configured"))
			}
			if err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
				return tx.HydrateLeadActor(&hydrated)
			}); err != nil {
				return c.initFailure(err)
			}
			actor = hydrated
		}
		rt := &controllerActor{actor: actor, mailDirty: true}
		rt.blocked = actor.State == store.ActorFailed && (actor.LastAction == "worker_aborted" || actor.LastAction == "worker_stalled")
		if len(turns) > 0 {
			rt.latest = &turns[len(turns)-1]
			for i := len(turns) - 1; i >= 0; i-- {
				if turns[i].Status == store.TurnDone {
					done := turns[i]
					rt.lastDone = &done
					break
				}
			}
		}
		if actor.State == store.ActorRunning {
			if _, adopted := c.config.Adopted[actor.ID]; adopted && c.config.Detached != nil && c.task.State != store.Cancelled {
				// A live adopted actor keeps its running turn; its raw log is
				// reopened append-only during the attach below.
				if rt.latest == nil || rt.latest.Status != store.TurnRunning {
					return c.initFailure(fmt.Errorf("adopted actor %s is running without an active persisted turn", actor.ID))
				}
				if c.config.CheckPendingDelivery {
					// Current Worker pending rows are durably unissued.
					// Lead and legacy rows can still reflect a crash before
					// acknowledgement, so refuse to adopt those sessions.
					messages, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, actor.ID)
					if err != nil {
						return c.initFailure(err)
					}
					uncertain := 0
					for _, msg := range messages {
						// Durable pending talk is queued, never pre-sent, so it is
						// safe to leave for the next turn.
						if actor.Role != "worker" || (msg.Kind != store.MailboxWorkerCommand && msg.Kind != store.MailboxTalk) {
							uncertain++
						}
					}
					if uncertain > 0 {
						return c.initFailure(fmt.Errorf("task %s actor %s has %d undelivered mailbox messages from an unclean hand-off; delivery cannot be replayed safely, inspect the actor and retry the resume", c.task.ID, actor.ID, uncertain))
					}
				}
				if actor.ID == c.leadID {
					raw, err := readLeadSubmission(rt.latest.LogPath)
					if err != nil {
						return c.initFailure(err)
					}
					rt.deferSteer = raw != ""
				}
				log, err := runlog.ResumeActorLog(c.config.LogRoot, c.task, actor, rt.latest)
				if err != nil {
					return c.initFailure(err)
				}
				rt.turn, rt.log = rt.latest, log
				if actor.ID == c.leadID && log.PromptHasPrefix(c.config.LogRoot, leadReplyRecapPrompt(rt.turn.ID, "")) {
					switch {
					case rt.turn.LastAction == "reply_recap":
						rt.replyRecap = replyRecapPublished
					case rt.turn.LastAction != "" || log.ReplyRecapClaimed():
						rt.replyRecap = replyRecapClosed
					default:
						rt.replyRecap = replyRecapPending
					}
				}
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
	if err := c.continueDiscussion(lead); err != nil {
		return c.initFailure(fmt.Errorf("resume discussion Lead: %w", err))
	}
	decision, err := c.config.Store.UnsettledLeadDecision(c.ctx, c.task.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return c.initFailure(err)
	}
	if err == nil && decision.Status != store.LeadDecisionPending {
		return c.initFailure(errors.New("Lead action is awaiting recovery"))
	}
	if err == nil && decision.Status == store.LeadDecisionPending && c.task.State == store.Running {
		if lead.latest == nil || lead.latest.ID != decision.TurnID || lead.actor.State != store.ActorIdle {
			return c.initFailure(errors.New("accepted Lead decision has no matching settled turn"))
		}
		plan, err := decodeLeadDecision(decision)
		if err != nil {
			return c.initFailure(err)
		}
		if err := c.attachAdopted(); err != nil {
			c.adoptionFailed = true
			return c.initFailure(err)
		}
		c.result = &ControllerResult{Verdict: plan.Verdict, LeadTurnID: decision.TurnID}
		return nil
	}
	c.seedLead = lead.latest == nil || lead.actor.LastAction == leadDone ||
		lead.actor.LastAction == "lead_failed" || lead.actor.LastAction == leadAdmissionHandoff ||
		continuedLead
	// A takeover can resume between the initial dispatch and the first
	// Worker event. Re-send integration guidance on that controller's first result.
	c.pendingIntegration = !c.seedLead
	if err := c.attachAdopted(); err != nil {
		c.adoptionFailed = true
		return c.initFailure(err)
	}
	if c.task.State == store.Running && !c.seedLead && lead.driver == nil {
		messages, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, c.leadID)
		if err != nil {
			return err
		}
		if !c.config.LeadIssueUnavailable && hasHumanReply(messages) {
			// A newly admitted Lead phase has fresh GitHub context. Supply
			// it alongside the queued reply even when the last turn was an
			// answer that restored a waiting phase.
			c.seedLead = true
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
		dispatchAt := time.Now()
		pending, err := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, id)
		if err != nil {
			return err
		}
		initial := id == c.leadID && c.seedLead
		if len(pending) == 0 && !initial {
			continue
		}
		if id != c.leadID && rt.turn == nil {
			if c.canRunWorker(rt.actor.ID) != nil {
				continue
			}
		}
		if err := c.deliver(rt, pending, initial, nil); err != nil {
			if errors.Is(err, errUndeliveredLeadInput) || errors.Is(err, errWorkerDispatchSuperseded) {
				// Recheck mail that raced admission. Superseded rows are dropped
				// at the next scan, while current rows wait for Lead receipt.
				rt.mailDirty = true
				continue
			}
			if errors.Is(err, errStageDrain) {
				// A committed stage drain is a safe paused condition: restore
				// the mailbox flag so the input is retried after undrain.
				rt.mailDirty = true
				return nil
			}
			return err
		}
		if id == c.leadID && rt.timing != nil {
			// Observable lead wake: correlated once per actual
			// worker_finished/worker_failed mailbox dispatch, measured only
			// after the delivery succeeded so an idle Lead wake is captured.
			if msg, ok := newestWorkerResultAfter(pending, rt.lastTimedWorkerResultID); ok {
				rt.timing.markLeadWake(dispatchAt, msg.CreatedAt, msg.ID)
				rt.lastTimedWorkerResultID = msg.ID
			}
		}
	}
	return nil
}

func (c *TaskController) markMailDirty() {
	for _, rt := range c.actors {
		rt.mailDirty = true
	}
}

func (c *TaskController) beginTurn(rt *controllerActor, trigger string, prompt *string, create, recap bool, worker *workerTurnDispatch) error {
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
	resetSession := rt.resetSession
	rt.resetSession = false
	var clearedTask *store.Task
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
		if worker != nil {
			firstID := worker.spawnAfter + 1
			if !create {
				// Admission orders against the first formal command, not a
				// leading talk row that carries no issue step.
				firstID = worker.firstCommandID
			}
			if _, err := checkWorkerDispatch(tx, task.ID, firstID); err != nil {
				return workerDispatchError{phase: "Worker turn admission", cause: err}
			}
			if task.State != store.Running && task.State != store.NeedsInput {
				return store.ErrConflict
			}
		}
		if identity := rt.actor.WorkerIdentity; rt.actor.Role == "worker" && identity != "" {
			name, approved, err := tx.WorkerName(identity)
			if err != nil {
				return err
			}
			switch {
			case name != "" && create:
				*prompt += fmt.Sprintf("\n\n你的名字是 %q，编号是 %s。可以用 cv-worker intro TEXT 维护公开个人介绍。", name, identity)
			case approved && name == "":
				*prompt += "\n\n你已转正，编号是 " + identity + "。可以用 cv-worker name NAME 为自己取名，之后可以用 cv-worker intro TEXT 维护公开个人介绍。"
			case create:
				*prompt += "\n\n你的实习编号是 " + identity + "。"
			}
			if create {
				*prompt += "\n$CLICKVIBE_WORKER_HOME 是你的持久个人目录。可用 cv-worker history 和 cv-worker session list 查阅自己的经历和会话。留言板开放时可用 cv-board read --mine 查看自己的留言。如何使用由你决定。"
			}
		}
		if create {
			if err := tx.CreateActor(&rt.actor); err != nil {
				return err
			}
			payload, err := json.Marshal(map[string]string{"message": *prompt})
			if err != nil {
				return err
			}
			msg, err := tx.EnqueueActorMessage(store.ActorMessage{
				TaskID: task.ID, ToActorID: rt.actor.ID, FromActorID: c.leadID, Kind: store.MailboxWorkerCommand, Payload: payload,
			})
			if err != nil {
				return err
			}
			worker.ids = []int64{msg.ID}
			worker.firstCommandID = msg.ID
			worker.commandIDs = worker.ids
		}
		if resetSession {
			// Fresh Lead control round: drop the previous backend session
			// atomically with the new turn row, before any driver can start
			// against the old identity. Turn history is preserved; the new
			// session ID is persisted by the existing saveDriverIdentity flow
			// once the backend reports it.
			if err := tx.ResetActorSession(task.ID, rt.actor.ID); err != nil {
				return err
			}
			if task.LeadSessionID != "" {
				task.LeadSessionID = ""
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				clearedTask = &task
			}
		}
		return tx.StartActorTurn(&turn, func(turn *store.ActorTurn) error {
			if rt.actor.Role == roleLead {
				*prompt = leadTurnPrompt(turn.ID, *prompt, c.workerCapacity("", 0))
			}
			if recap {
				*prompt = leadReplyRecapPrompt(turn.ID, *prompt)
			}
			log, err = runlog.PrepareActorLog(c.config.LogRoot, task, rt.actor, turn, *prompt)
			return err
		})
	})
	if err != nil {
		return errors.Join(err, log.Close())
	}
	if clearedTask != nil {
		// Only the committed cleared task version updates the controller's
		// view; a failed transaction leaves the previous state untouched.
		c.task = *clearedTask
	}
	rt.turn, rt.latest, rt.log, rt.replyRecap = &turn, &turn, log, replyRecapNone
	rt.timing = newTurnTiming(c.task.ID, rt.actor.ID, turn.ID, rt.actor.Backend, rt.actor.Role, trigger)
	// Turn-start windows are anchored on the durable ActorTurn.StartedAt.
	rt.timing.TurnStartedAt = turn.StartedAt
	// The wrapped context is cached per active turn so per-event trace
	// writes reuse one observer attachment instead of allocating per event.
	rt.traceCtx = runlog.WithTraceObserver(c.ctx, rt.timing.observeTrace)
	if recap {
		rt.replyRecap = replyRecapPending
	}
	rt.actor.State, rt.deferSteer, rt.lastActivity = store.ActorRunning, false, time.Now()
	if resetSession {
		// The in-memory identity must reflect the committed fresh state
		// until saveDriverIdentity persists the new backend session.
		rt.actor.SessionID, rt.actor.PID, rt.actor.ProcessStartTime = "", 0, ""
	}
	return nil
}

type mailboxInput struct {
	ID          int64           `json:"id"`
	Kind        string          `json:"kind"`
	FromActorID string          `json:"from_actor_id,omitempty"`
	Payload     json.RawMessage `json:"payload"`
}

func mailboxPrompt(messages []store.ActorMessage, initial string) (string, string, []int64, bool) {
	inputs := make([]mailboxInput, 0, len(messages))
	ids := make([]int64, 0, len(messages))
	interrupt, ciWake, queueWake := false, false, false
	trigger := "steer"
	for _, msg := range messages {
		if msg.Kind == store.MailboxWorkerCommand {
			msg.Kind = store.MailboxSteer
		}
		input := mailboxInput{ID: msg.ID, Kind: msg.Kind, Payload: msg.Payload}
		if msg.Kind == store.MailboxTalk {
			input.FromActorID = msg.FromActorID
		}
		inputs = append(inputs, input)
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
		case store.MailboxCIChecksFailed, mailboxGitQueueRepair:
			ciWake = ciWake || msg.Kind == store.MailboxCIChecksFailed
			queueWake = queueWake || msg.Kind == mailboxGitQueueRepair
			switch trigger {
			case "human_input", "base_drift":
			default:
				trigger = "ci_repair"
			}
		case "worker_stalled":
			switch trigger {
			case "human_input", "base_drift", "ci_repair":
			default:
				trigger = "watchdog"
			}
		case "worker_finished", "worker_failed":
			switch trigger {
			case "human_input", "base_drift", "ci_repair", "watchdog":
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
		if queueWake {
			prompt += "\n\nFetch the target branch named in the Git queue event, merge it into the task branch if needed, " +
				"then delegate the reproduction and fix to a cv-worker dispatch, and integrate the verified change " +
				"before reporting done. Preserve existing commits and verify the affected behavior."
		} else if ciWake && initial == "" {
			prompt += "\n\n" + ciRepairBrief
		}
	}
	if initial != "" && trigger != "human_input" && trigger != "base_drift" && trigger != "ci_repair" {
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
	raw, readErr := readLeadSubmission(rt.turn.LogPath)
	if readErr != nil {
		event.Text = ""
		event.Err = readErr
		return errors.Join(readErr, c.finishTurn(c.ctx, rt, event, store.ActorFailed, "lead_failed", nil))
	}
	if raw != "" {
		if event.leadSubmission != "" && raw != event.leadSubmission {
			event.Text, event.Err = "", errLeadSubmissionConflict
			return errors.Join(errLeadSubmissionConflict, c.finishTurn(c.ctx, rt, event, store.ActorFailed, "lead_failed", nil))
		}
		event.leadSubmission = raw
	}
	verdict, err := parseLeadResult(event.leadSubmission)
	var rejected *leadVerdictRejectionError
	if errors.As(err, &rejected) {
		// The request excerpt is diagnostic context for the private-channel
		// appendix only; the turn text itself is cleared before persistence.
		rejected.request = rejectedLeadRequest(event.leadSubmission)
	}
	if err != nil {
		// Unstructured output can contain private scratchpad or plan data.
		event.Text = ""
	}
	running := c.runningWorkerIDs()
	switch {
	case verdict.Status == "answer" || verdict.Status == "needs_input":
		return c.acceptLeadDecision(rt, event, verdict)
	case verdict.Status == "done" || verdict.Status == "review" || verdict.Status == "no_changes":
		if len(running) == 0 {
			return c.acceptLeadDecision(rt, event, verdict)
		}
		event.Text = "Lead decision deferred while Workers were running"
		return c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, func(tx *store.Tx) error {
			return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]any{
				"message":         "The " + verdict.Status + " decision was rejected while Workers were running. End this Lead turn to receive their events, or explicitly stop those Workers before proposing it again.",
				"running_workers": running,
			})
		})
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
			if rejected != nil {
				// A rejected verdict explains itself: the fixed validation
				// reason and the valid shape replace the generic idle nudge so
				// the Lead can correct within one turn.
				return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]string{
					"message": rejected.nudge(),
				})
			}
			return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]string{
				"message": "No Worker is running. Continue with spawn or send, integrate and verify the work before reporting done, or report needs_input if a human decision is required.",
			})
		})
		if err == nil && exhausted {
			if rejected != nil {
				// The bounded three-turn pause reports the last rejection; the
				// typed cause keeps its FreshCause provenance public-safe.
				return rejected
			}
			return errors.New("Lead ended three turns without a verdict or active work")
		}
		return err
	}
}

var errUndeliveredLeadInput = errors.New("Lead has undelivered mailbox input")

func (c *TaskController) workerSessionDir(id string) string {
	if c.config.LogRoot != "" {
		return filepath.Join(c.config.LogRoot, "sessions", c.task.ID, id)
	}
	return filepath.Join(filepath.Dir(c.config.LeadSessionDir), id)
}

func shortActorSummary(text string) string {
	return safeAttentionReport(strings.TrimSpace(text))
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

// Keep mailbox data at the end and the optional human reply recap first.
func leadTurnPrompt(turnID int64, prompt string, current WorkerCapacity) string {
	return fmt.Sprintf("Current Lead turn %d. Worker concurrency limit for this task is %d (currently active: %d, available slots: %d). Start only the Workers the task needs. Use cv-worker team to refresh these numbers as needed. To submit a decision, write your message in a temporary file outside Git and run cv-worker decide STATUS --turn %d --message-file PATH. Use done, answer, needs_input, no_changes or review. Check for a successful command receipt before reporting submission. Ordinary text does not submit decisions. To wait for active Workers, end the turn.\n\n%s", turnID, current.Limit, current.Running, current.Available, turnID, prompt)
}
