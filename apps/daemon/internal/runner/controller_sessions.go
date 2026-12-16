package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	actorLaunch = "launch"
	actorSteer  = "steer"
	actorAbort  = "abort"
)

type actorOperation struct {
	kind             string
	ids              []int64
	reply            chan workerResponse
	cancel           context.CancelFunc
	cancelAdmission  context.CancelFunc
	worker           *workerTurnDispatch
	seedLead         bool
	issue            *workerIssueSnapshot
	integrationBrief bool
	done             chan struct{}
}

type actorStop struct {
	reason      string
	eventKind   string
	reply       chan workerResponse
	interrupted bool
	closing     bool
	dropInputs  []int64
}

type actorUpdate struct {
	id        string
	driver    SessionDriver
	operation *actorOperation
	event     *SessionEvent
	err       error

	// Slot timing is sent by the launch operation before the prompt crosses
	// the wire. The event loop owns the matching actor turn.
	piTurnID           int64
	queueStartedAt     time.Time
	executionStartedAt time.Time
	executionDeadline  time.Time
}

// actorRole builds the runtime Role for a Lead or Worker actor, keeping its
// persisted backend/model while preserving configured execution settings such
// as Sandbox, DelegatePi and the Worker-only Pi fallback model when the
// backend still matches the repo role.
func (c *TaskController) actorRole(actor store.Actor) config.Role {
	role := config.Role{Backend: actor.Backend, Model: actor.Model}
	var configured config.Role
	switch actor.Role {
	case roleLead:
		configured = c.config.Repo.Roles.Lead
	case "worker":
		configured = c.config.Repo.Roles.Worker
	default:
		return role
	}
	if configured.Backend == "" || configured.Backend == actor.Backend {
		role.Sandbox = configured.Sandbox
		role.DelegatePi = configured.DelegatePi
		role.FallbackModel = configured.FallbackModel
		// The provider rides with the same backend-match rule: a resumed
		// session against a changed route is rejected by bindSessionRoute,
		// never silently rerouted.
		role.Provider = configured.Provider
	}
	return role
}

// sessionConfig builds the driver start configuration shared by fresh
// launches and adopted attach paths.
func (c *TaskController) sessionConfig(rt *controllerActor) SessionConfig {
	cfg := SessionConfig{
		Role:    c.actorRole(rt.actor),
		WorkDir: rt.actor.WorktreePath, SessionID: rt.actor.SessionID, SessionDir: rt.actor.SessionDir,
		Resume: rt.actor.SessionID != "",
	}
	if rt.actor.ID == c.leadID {
		cfg.Env = c.config.LeadEnv
	} else if rt.actor.Role == "worker" {
		if c.workerEnv != nil {
			cfg.Env = maps.Clone(c.workerEnv(rt.actor))
		}
		if rt.actor.WorkerIdentity != "" {
			if cfg.Env == nil {
				cfg.Env = make(map[string]string)
			}
			cfg.Env["CLICKVIBE_WORKER_HOME"] = c.config.Store.WorkerHome(rt.actor.WorkerIdentity)
		}
	}
	cfg.BoardIdentity = BoardIdentity{TaskID: c.task.ID, Role: rt.actor.Role, ActorID: rt.actor.ID}
	return cfg
}

// watch starts forwarding driver events into the controller loop.
func (c *TaskController) watch(rt *controllerActor, driver SessionDriver) {
	eventsCtx, stop := context.WithCancel(c.ctx)
	rt.stopEvents = stop
	go c.readSessionEvents(eventsCtx, rt.actor.ID, driver)
}

// turnAnchor renders the persisted turn ID used as the shim turn anchor.
func turnAnchor(turn *store.ActorTurn) string {
	if turn == nil {
		return ""
	}
	return strconv.FormatInt(turn.ID, 10)
}

// newDriver creates the session driver for a fresh launch: a detached shim
// session when configured, the injected constructor otherwise.
func (c *TaskController) newDriver(rt *controllerActor) (SessionDriver, error) {
	if c.config.Detached != nil {
		if c.config.Detached.New == nil {
			return nil, errors.New("runner: detached session support configured without a session constructor")
		}
		identity := ShimIdentity{TaskID: c.task.ID, ActorID: rt.actor.ID, Role: rt.actor.Role, RunID: turnAnchor(rt.turn)}
		return c.config.Detached.New(identity), nil
	}
	if c.config.NewDriver != nil {
		return c.config.NewDriver(c.actorRole(rt.actor))
	}
	return NewSessionDriver(""), nil
}

// attachAdopted re-attaches the drivers of processes left running by a
// previous daemon. Active turns get their existing raw log reopened
// append-only; idle actors attach without starting a new turn. On any
// partial failure every already attached driver is detached again without
// killing the running processes, and the original error is returned.
func (c *TaskController) attachAdopted() error {
	if c.config.Detached == nil || len(c.config.Adopted) == 0 {
		return nil
	}
	// Watch live actors once and in a deterministic order: shims that
	// already completed are drained synchronously (terminal state applied
	// before Ready), Workers before the Lead, then by actor ID.
	type adoptedEntry struct {
		id      string
		meta    shim.Meta
		offline bool
	}
	entries := make([]adoptedEntry, 0, len(c.config.Adopted))
	for id, meta := range c.config.Adopted {
		_, exitErr := shim.ReadExit(meta.Dir)
		entries = append(entries, adoptedEntry{id: id, meta: meta, offline: exitErr == nil})
	}
	slices.SortFunc(entries, func(a, b adoptedEntry) int {
		if a.offline != b.offline {
			if a.offline {
				return -1
			}
			return 1
		}
		rank := func(e adoptedEntry) int {
			switch {
			case e.offline && e.id != c.leadID:
				return 0
			case e.offline:
				return 1
			case e.id != c.leadID:
				return 2
			default:
				return 3
			}
		}
		if rank(a) != rank(b) {
			return rank(a) - rank(b)
		}
		return strings.Compare(a.id, b.id)
	})
	var attached []*controllerActor
	var errs error
	for _, entry := range entries {
		id, meta := entry.id, entry.meta
		rt := c.actors[id]
		if rt == nil {
			errs = errors.Join(errs, fmt.Errorf("adopted shim has no persisted actor %q", id))
			continue
		}
		if meta.TaskID != c.task.ID || meta.ActorID != id || meta.Role != rt.actor.Role {
			errs = errors.Join(errs, fmt.Errorf("adopted shim %q does not match persisted actor identity (task=%s actor=%s role=%s)", id, meta.TaskID, meta.ActorID, meta.Role))
			continue
		}
		if rt.actor.State == store.ActorClosed {
			errs = errors.Join(errs, fmt.Errorf("adopted shim %q targets a closed actor", id))
			continue
		}
		cfg := c.sessionConfig(rt)
		// A live adopted shim keeps its established route: the child process
		// already carries the launch environment.
		if pinned, err := loadSessionRoute(rt.actor.SessionDir); err == nil && pinned != nil && pinned.Provider != "" {
			cfg.Role.Provider = pinned.Provider
		}
		driver, err := c.config.Detached.Attach(c.ctx, cfg, meta, turnAnchor(rt.turn))
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("adopt shim %q: %w", id, err))
			continue
		}
		rt.driver = driver
		// Idle adopted sessions must not be instantly reclaimed by the
		// watchdog: anchor their activity clocks at the attach moment.
		now := time.Now()
		rt.lastActivity, rt.idleSince = now, now
		attached = append(attached, rt)
		if entry.offline {
			// The attach was verified; read the exit record again so an exit
			// that landed during the attach window is included, and a corrupt
			// exit record is rejected with its cause instead of being ignored.
			if _, err := shim.ReadExit(meta.Dir); err != nil {
				errs = errors.Join(errs, fmt.Errorf("adopted shim %q exit after attach: %w", id, err))
				continue
			}
			// The shim already exited: consume the already-buffered driver
			// events through the existing state machine until SessionExited
			// so the terminal state is applied before Ready. The driver is
			// not watched: its whole buffered stream is drained here.
			if err := c.drainExited(rt, driver); err != nil {
				errs = errors.Join(errs, fmt.Errorf("drain exited shim %q: %w", id, err))
			}
		} else {
			c.watch(rt, driver)
		}
	}
	if errs != nil {
		for _, rt := range attached {
			if rt.stopEvents != nil {
				rt.stopEvents()
				rt.stopEvents = nil
			}
			if d, ok := rt.driver.(DetachableSession); ok {
				errs = errors.Join(errs, d.Detach())
			}
			rt.driver = nil
		}
	}
	return errs
}

// drainExited processes the buffered events of an already completed shim
// through the normal controller state machine until SessionExited, bounded
// by the controller context.
func (c *TaskController) drainExited(rt *controllerActor, driver SessionDriver) error {
	events := driver.Events()
	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case event, ok := <-events:
			if !ok {
				// A missing terminal event must not silently pass (and let
				// Ready report a healthy adopt): the persisted actor would
				// stay running forever without anyone noticing.
				return fmt.Errorf("adopted actor %s ended its buffered events without a terminal exit event", rt.actor.ID)
			}
			exited := event.Kind == SessionExited
			if err := c.receive(actorUpdate{id: rt.actor.ID, driver: driver, event: &event}); err != nil {
				return err
			}
			if exited {
				return nil
			}
		}
	}
}

// leadSessionResetDue decides once at the seeded Lead control-round
// boundary whether the new round must start a fresh backend session instead
// of resuming the previous one. The full issue/review/reply prompt re-seeds
// the whole context, so dropping the session loses nothing durable. A hot
// takeover without the Issue snapshot defers rotation to ordinary Lead entry.
// With the snapshot, rotation fires unconditionally for DESIGN_TRIPPED rework, and
// otherwise when the last completed successful Lead turn belongs to the
// actor session that sessionConfig will resume and carries a
// trustworthy Codex native reading (thread/tokenUsage/updated
// last.inputTokens — never the cumulative total) at or above
// Repo.LeadSessionResetTokens. Missing, unreadable or invalid evidence and a
// zero threshold fall back to reusing the existing session. It is never
// evaluated for same-round continuations (worker, watchdog, human or
// steering wakes), and never for an adopted shim: a live takeover owns its
// running session, and the strict attach checks compare persisted IDs
// against the shim, so rotation is confined to fresh launches at this
// boundary.
func (c *TaskController) leadSessionResetDue(rt *controllerActor) bool {
	if c.config.LeadIssueUnavailable || rt.actor.ID != c.leadID || rt.driver != nil {
		return false
	}
	if rt.actor.SessionID == "" && c.task.LeadSessionID == "" {
		return false
	}
	if isDesignTripReport(c.task.ReviewReport) {
		return true
	}
	// Token-based rotation reads Codex native usage evidence only; other
	// backends never produce the thread/tokenUsage/updated frame and must
	// not rotate by threshold.
	if threshold := c.config.Repo.LeadSessionResetTokens; threshold > 0 && rt.actor.Backend == config.BackendCodex {
		done := rt.lastDone
		if done == nil || done.SessionID == "" || done.SessionID != rt.actor.SessionID {
			return false
		}
		return runlog.LastCodexInputTokens(c.config.LogRoot, *done) >= threshold
	}
	return false
}

func (c *TaskController) deliver(rt *controllerActor, messages []store.ActorMessage, initial bool, reply chan workerResponse) error {
	if rt.actor.Role == "worker" {
		var err error
		messages, err = c.prepareWorkerDispatch(rt, messages)
		if rt.turn != nil && reply == nil &&
			(errors.Is(err, errUndeliveredLeadInput) || errors.Is(err, errWorkerDispatchSuperseded)) {
			// The mailbox can deliver ordinary talk while formal commands
			// are gated. A direct send waiter must still get its own receipt.
			messages = slices.DeleteFunc(messages, func(message store.ActorMessage) bool {
				return message.Kind != store.MailboxTalk
			})
			if len(messages) > 0 {
				err = nil
			}
		}
		if err != nil || len(messages) == 0 {
			return err
		}
		if rt.turn == nil && !hasWorkerCommand(messages) {
			// An idle Worker with only talk has no issue step to start: leave
			// the rows queued so a later live turn steers or a command opens one.
			return nil
		}
	}
	var initialPrompt string
	if initial {
		initialPrompt = c.config.LeadPrompt
		if c.config.LeadIssueUnavailable {
			initialPrompt = resumeLeadPrompt(c.config.Repo, c.task, c.config.Workspace.BaseSHA)
		} else {
			c.workerIssue = workerIssueSnapshot{digest: c.config.VerificationIssueDigest, text: c.config.WorkerIssueText}
			if rt.latest == nil && len(messages) == 0 && c.config.DispatchPrompt != "" {
				initialPrompt = c.config.DispatchPrompt
				c.pendingIntegration = true
			}
		}
	}
	prompt, trigger, ids, interrupt := mailboxPrompt(messages, initialPrompt)
	if rt.actor.ID == c.leadID && hasHumanReply(messages) {
		prompt += "\n\n" + leadReplyContinuation
	}
	var worker *workerTurnDispatch
	if rt.actor.Role == "worker" {
		worker = &workerTurnDispatch{
			ids: ids, firstCommandID: firstWorkerCommandID(messages), taskID: c.task.ID, actorID: rt.actor.ID, handoff: c.handoffSignal,
		}
		for _, message := range messages {
			if message.Kind == store.MailboxWorkerCommand {
				worker.commandIDs = append(worker.commandIDs, message.ID)
			}
		}
	}
	var refreshedIssue *workerIssueSnapshot
	if rt.actor.ID == c.leadID && !initial && c.config.LeadReplyContext != nil && hasHumanReply(messages) {
		refreshCtx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		replyContext, snapshot := c.config.LeadReplyContext(refreshCtx)
		prompt += replyContext
		refreshedIssue = snapshot
		cancel()
	}
	if rt.turn != nil {
		if interrupt {
			c.stopActor(rt, actorStop{reason: "worker turn interrupted by steering", interrupted: true, reply: reply})
			return nil
		}
		if rt.deferSteer {
			answerWorker(reply, workerResponse{status: rt.status("queued")})
			return nil
		}
	}
	includeIntegration := false
	if rt.actor.ID == c.leadID {
		digest := c.workerIssue.digest
		if refreshedIssue != nil {
			digest = refreshedIssue.digest
		}
		if c.pendingIntegration && !initial && needsIntegrationBrief(messages) {
			prompt += "\n\n" + leadIntegrationPrompt(c.config.Workspace.BaseSHA)
			includeIntegration = true
		}
		prompt += c.leadWorkerHandoff(messages, digest)
		// A recorded partial delivery changes what every later done verdict
		// must declare, so each Lead turn carries the reminder.
		prompt += partialDeliveryContext(&c.task)
	}
	if rt.turn == nil {
		var recap bool
		if rt.actor.ID == c.leadID {
			recap = hasHumanReply(messages)
			if !recap && trigger == "initial" && c.task.ReplyText != "" {
				var err error
				recap, err = c.hasFreshLeadReply(rt.latest)
				if err != nil {
					return err
				}
			}
		}
		// The seeded Lead control round is the only session-reset boundary:
		// a new round can arrive with mailbox input, so the decision keys on
		// the seed boundary, never on the mailbox trigger alone.
		rt.resetSession = initial && c.leadSessionResetDue(rt)
		if err := c.beginTurn(rt, trigger, &prompt, false, recap, worker); err != nil {
			return err
		}
		if initial {
			c.seedLead = false
		}
		if rt.actor.ID == c.leadID && trigger != "system_nudge" {
			c.noProgress = 0
		}
		err := c.launchTurn(rt, prompt, ids, initial, worker)
		if err == nil && rt.operation != nil {
			rt.operation.issue = refreshedIssue
			rt.operation.integrationBrief = includeIntegration
		}
		return err
	}
	c.startOperation(rt, actorSteer, ids, reply, func(ctx context.Context, driver SessionDriver) error {
		if steer, ok := driver.(interface {
			SendRunning(context.Context, string, SendMode) error
		}); ok {
			return c.sendActorPrompt(ctx, driver, worker, func(ctx context.Context) error {
				return steer.SendRunning(ctx, prompt, SendSteer)
			})
		}
		// A driver without a strict running-turn operation must defer the
		// message to avoid accidentally opening a second, unrecorded turn.
		return ErrSteerUnsupported
	})
	rt.operation.worker = worker
	rt.operation.issue = refreshedIssue
	rt.operation.integrationBrief = includeIntegration
	return nil
}

func hasWorkerCommand(messages []store.ActorMessage) bool {
	return firstWorkerCommandID(messages) > 0
}

// leadWorkerHandoff is the one Lead handoff composition and recovery
// decision, taken at actual dispatch and shared by starts and steers. It
// first collects every applicable observation — exact-run retained-artifact
// discovery and each verification record's artifact resolution, including the
// records of legacy events without a run_id — then takes one recovery
// decision for the whole wake from the typed root failures those observations
// already carry, and renders prose once from that decision. No section can
// reintroduce a log read, artifact listing or fresh evidence rerun once the
// root is known unavailable, machine-readable evidence and binding stay
// separate from the recovery prose, and a wake whose events name neither a
// run nor a managed record keeps the legacy reporting without inventing an
// exact-run locator. The guidance precedes the per-worker advisories so a
// failure diagnostic stays the wake's final line.
func (c *TaskController) leadWorkerHandoff(messages []store.ActorMessage, digest string) string {
	artifacts := c.collectWorkerArtifactWake(messages)
	verification := c.collectWorkerVerificationWake(messages, digest)
	rootUnavailable := artifacts.rootUnavailable || verification.rootUnavailable
	return workerHandoffGuidanceFor(messages, rootUnavailable) +
		artifacts.render(rootUnavailable) +
		verification.render(rootUnavailable)
}

func hasHumanReply(messages []store.ActorMessage) bool {
	for _, message := range messages {
		if message.Kind != "human_reply" {
			continue
		}
		var reply struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(message.Payload, &reply) == nil && hasReplyText(reply.Message) {
			return true
		}
	}
	return false
}

func hasReplyText(reply string) bool {
	return strings.ContainsFunc(reply, func(r rune) bool {
		return unicode.IsGraphic(r) && !unicode.IsSpace(r)
	})
}

// A setup or reviewer pause may be resolved before a Lead mailbox exists.
// ReplyText is retained across rounds, so correlate it with the latest
// Attention and compare its resolution against actual execution history.
func (c *TaskController) hasFreshLeadReply(previous *store.ActorTurn) (bool, error) {
	var attention store.Attention
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		var err error
		attention, err = tx.LatestAttention(c.task.ID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if attention.Kind != store.NeedsInput || attention.Status != "resolved" || attention.ResolvedByChannel == "" ||
		attention.Response != c.task.ReplyText || !hasReplyText(attention.Response) || attention.ResolvedAt == nil ||
		(previous != nil && !attention.ResolvedAt.After(previous.StartedAt)) {
		return false, nil
	}
	runs, err := c.config.Store.LegacyRuns(c.ctx, c.task.ID, false)
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		// WAIT replies can resume review before a later Lead rework round.
		// A setup retry itself is still followed by the first Lead recap.
		if (run.Role == roleReview || run.Role == roleLead && run.Label != "worktree setup") &&
			!run.StartedAt.Before(*attention.ResolvedAt) {
			return false, nil
		}
	}
	return true, nil
}

func prepareWorkerHome(home string) error {
	root := filepath.Dir(home)
	state, err := openManagedState(filepath.Dir(root), config.Proxy{})
	if err != nil {
		return err
	}
	defer state.Close()
	homes, err := openManagedDir(state, filepath.Base(root), true, config.Proxy{})
	if err != nil {
		return err
	}
	defer homes.Close()
	personal, err := openManagedDir(homes, filepath.Base(home), true, config.Proxy{})
	if err != nil {
		return err
	}
	return personal.Close()
}

func (c *TaskController) launchTurn(rt *controllerActor, prompt string, ids []int64, seedLead bool, worker *workerTurnDispatch) error {
	if worker != nil {
		worker.handoff = c.handoffSignal
	}
	var initialize bool
	cfg := c.sessionConfig(rt)
	if rt.driver == nil {
		if err := c.bindSessionRoute(rt, &cfg); err != nil {
			rt.blocked = true
			return c.finishFromEvent(rt, SessionEvent{Err: err})
		}
		driver, err := c.newDriver(rt)
		if err != nil {
			rt.blocked = true
			return c.finishFromEvent(rt, SessionEvent{Err: err})
		}
		if rt.actor.Backend == "codex" {
			if raw, ok := driver.(*stdioDriver); ok {
				driver = newCodexRetryDriver(raw)
			}
		}
		rt.driver = driver
		c.watch(rt, driver)
		initialize = true
	}
	anchor := turnAnchor(rt.turn)
	rawDriver, raw := rt.driver.(*stdioDriver)
	pi := raw && cfg.Role.Backend == "pi" && rawDriver.cli.PiTurns != nil
	work := func(ctx context.Context, driver SessionDriver) error {
		if initialize {
			if home := cfg.Env["CLICKVIBE_WORKER_HOME"]; home != "" {
				if err := prepareWorkerHome(home); err != nil {
					return workerDispatchError{phase: "Worker personal directory", cause: err}
				}
			}
			startCtx := ctx
			if pi {
				var cancel context.CancelFunc
				startCtx, cancel = context.WithTimeout(ctx, actorCommandTimeout)
				defer cancel()
			}
			if err := driver.Start(startCtx, cfg); err != nil {
				if worker != nil {
					return workerDispatchError{phase: "Worker session startup", cause: err}
				}
				return err
			}
		}
		// Anchor the shim journal at the persisted turn before the send that
		// opens it, so a restarted daemon can attribute replayed frames to
		// this exact turn.
		if d, ok := driver.(DetachableSession); ok {
			d.SetTurnAnchor(anchor)
		}
		return c.sendActorPrompt(ctx, driver, worker, func(ctx context.Context) error {
			return driver.Send(ctx, prompt, SendSteer)
		})
	}
	if pi {
		if worker != nil {
			worker.piTurnID, worker.piBudget = rt.turn.ID, c.workerTurnTimeout()
		}
		c.startOperationTimeout(rt, actorLaunch, ids, nil, 0, work)
		rt.operation.seedLead = seedLead
		rt.operation.worker = worker
		return nil
	}
	if initialize {
		if _, retry := rt.driver.(*retryDriver); retry {
			// The retry wrapper owns its split handshake budgets; the 30s
			// actor command window must not cut it off, so a fresh Codex
			// launch runs without that extra cap (Send still bounds turns).
			c.startOperationTimeout(rt, actorLaunch, ids, nil, 0, work)
			rt.operation.worker = worker
			return nil
		}
	}
	c.startOperation(rt, actorLaunch, ids, nil, work)
	rt.operation.worker = worker
	return nil
}

// bindSessionRoute pins or verifies the model route of a session before a
// driver launches. Fresh sessions with a named connection pin that route.
// A resuming session must match its pinned route: a legacy session cannot be pointed
// at a newly selected custom route, and a pinned route cannot resume after
// its profile changed or disappeared. The session either resumes exactly
// or fails diagnostically; there is no covert fallback.
func (c *TaskController) bindSessionRoute(rt *controllerActor, cfg *SessionConfig) error {
	var conn *config.ModelConnection
	if name := strings.TrimSpace(cfg.Role.Provider); name != "" {
		resolved, ok := c.config.Repo.ModelConnections[name]
		if !ok {
			return fmt.Errorf("%s provider %q does not match any configured model connection", cfg.Role.Backend, name)
		}
		conn = &resolved
	}
	if !cfg.Resume {
		if conn == nil {
			return removeSessionRoute(rt.actor.SessionDir)
		}
		return saveSessionRoute(rt.actor.SessionDir, cfg.Role, conn)
	}
	// A blank session directory can only be a legacy no-provider session:
	// there is no pinned route to read and nothing to drift against.
	if cfg.Role.Provider == "" && rt.actor.SessionDir == "" {
		return nil
	}
	pinned, err := loadSessionRoute(rt.actor.SessionDir)
	if err != nil {
		return fmt.Errorf("read %s session route: %w", rt.actor.Role, err)
	}
	if pinned == nil {
		if cfg.Role.Provider != "" {
			return fmt.Errorf("%s session %s predates the selected model route %q; start a fresh session",
				rt.actor.Role, rt.actor.SessionID, cfg.Role.Provider)
		}
		// Legacy generic session without a pinned route keeps resuming.
		return nil
	}
	if fingerprintRoute(cfg.Role, conn) != pinned.Fingerprint {
		return fmt.Errorf("%s session %s was started on a different model route; start a fresh session",
			rt.actor.Role, rt.actor.SessionID)
	}
	return nil
}

func (c *TaskController) readSessionEvents(ctx context.Context, id string, driver SessionDriver) {
	hadExit := false
	events := driver.Events()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				if !hadExit {
					c.deliverUpdate(ctx, actorUpdate{id: id, driver: driver, event: &SessionEvent{Kind: SessionExited}})
				}
				return
			}
			hadExit = hadExit || event.Kind == SessionExited
			if !c.deliverUpdate(ctx, actorUpdate{id: id, driver: driver, event: &event}) {
				return
			}
		}
	}
}

func (c *TaskController) startOperation(rt *controllerActor, kind string, ids []int64, reply chan workerResponse, work func(context.Context, SessionDriver) error) {
	c.startOperationTimeout(rt, kind, ids, reply, actorCommandTimeout, work)
}

// startOperationTimeout bounds the operation with the given timeout; a
// non-positive timeout inherits the controller context uncapped, for work
// that owns its own budgets (the fresh Codex retry wrapper's split
// handshake windows). The Send timeout already bounds turns.
func (c *TaskController) startOperationTimeout(rt *controllerActor, kind string, ids []int64,
	reply chan workerResponse, timeout time.Duration, work func(context.Context, SessionDriver) error,
) {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(c.ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(c.ctx)
	}
	op := &actorOperation{kind: kind, ids: ids, reply: reply, cancel: cancel, done: make(chan struct{})}
	if kind == actorLaunch && rt.actor.Backend == "pi" {
		var admission context.Context
		admission, op.cancelAdmission = context.WithCancel(ctx)
		ctx = context.WithValue(ctx, piAdmissionKey{}, admission)
	}
	rt.operation = op
	id, driver := rt.actor.ID, rt.driver
	go func() {
		err := work(ctx, driver)
		cancel()
		close(op.done)
		c.deliverUpdate(c.ctx, actorUpdate{id: id, driver: driver, operation: op, err: err})
	}()
}

func (c *TaskController) deliverUpdate(ctx context.Context, update actorUpdate) bool {
	select {
	case <-ctx.Done():
		return false
	case <-c.done:
		return false
	case c.updates <- update:
		return true
	}
}

func (c *TaskController) receive(update actorUpdate) error {
	rt := c.actors[update.id]
	if rt == nil || rt.driver != update.driver {
		return nil
	}
	if update.piTurnID != 0 {
		if rt.turn != nil && rt.turn.ID == update.piTurnID {
			if !update.queueStartedAt.IsZero() {
				rt.turn.QueueStartedAt = update.queueStartedAt
			}
			if !update.executionStartedAt.IsZero() {
				rt.turn.ExecutionStartedAt = update.executionStartedAt
				rt.turn.ExecutionDeadline = update.executionDeadline
				rt.lastActivity = update.executionStartedAt
			}
		}
		return nil
	}
	if update.event != nil {
		event := *update.event
		rt.recordActivity(event)
		rt.timing.observeEvent(event)
		if rt.operation != nil && (event.Kind == SessionTurnFinished || event.Kind == SessionExited || len(rt.events) > 0) {
			rt.events = append(rt.events, event)
			return nil
		}
		return c.sessionEvent(rt, event)
	}
	if rt.operation != update.operation {
		return nil
	}
	return c.finishOperation(rt, update.err)
}

// waitingForPiAdmission covers just the launch with a reserved controller
// turn but no execution clock. Legacy adopted turns have no launch operation.
func (rt *controllerActor) waitingForPiAdmission() bool {
	return rt.turn != nil && rt.turn.ExecutionStartedAt.IsZero() &&
		rt.operation != nil && rt.operation.worker != nil && rt.operation.worker.piTurnID == rt.turn.ID
}

func (rt *controllerActor) recordActivity(event SessionEvent) {
	if event.Kind == SessionExited || rt.waitingForPiAdmission() {
		return
	}
	if rt.turn == nil || rt.turn.ExecutionStartedAt.IsZero() {
		rt.lastActivity = time.Now()
		return
	}
	if event.Kind != SessionActivity {
		return
	}
	at := event.EmittedAt
	if at.IsZero() {
		at = time.Now()
	}
	if at.After(rt.lastActivity) {
		rt.lastActivity = at
	}
}

func (c *TaskController) finishOperation(rt *controllerActor, operationErr error) error {
	op := rt.operation
	rt.operation = nil
	c.settleWorkerIssue(op.issue, operationErr)
	if op.integrationBrief && operationErr == nil {
		c.pendingIntegration = false
	}
	eventErr := c.saveDriverIdentity(c.ctx, rt)
	switch op.kind {
	case actorLaunch:
		if rt.stop != nil && op.worker != nil && op.worker.piTurnID != 0 && !op.worker.issued {
			// Stop cancelled this launch before the mailbox issue transaction.
			// Cancel this launch's formal commands, keeping ordinary talk and newer commands.
			rt.stop.dropInputs = op.worker.commandIDs
			rt.stop.reason += " before Pi slot admission"
			return errors.Join(eventErr, c.applyStop(rt, SessionEvent{}))
		}
		if (errors.Is(operationErr, errPiAdmission) && (rt.stop != nil || c.quiescing)) ||
			(op.worker != nil && workerDispatchDeferred(operationErr)) {
			if rt.stop != nil {
				return errors.Join(eventErr, c.applyStop(rt, SessionEvent{}))
			}
			eventErr = errors.Join(eventErr, c.finishUnsentTurn(rt, op, operationErr))
			break
		}
		if operationErr != nil {
			rt.blocked = true
			// Ignore exit/terminal reports from an indeterminate launch.
			rt.events = nil
			event := SessionEvent{Err: operationErr, Model: reportedSessionModel(rt.driver)}
			eventErr = errors.Join(eventErr, c.releaseDriver(c.ctx, rt), c.finishFromEvent(rt, event))
		} else {
			eventErr = errors.Join(eventErr, c.finishActorSend(rt, op, true))
		}
	case actorSteer:
		switch {
		case operationErr == nil:
			eventErr = errors.Join(eventErr, c.finishActorSend(rt, op, true))
			answerWorker(op.reply, workerResponse{status: rt.status("steered"), err: eventErr})
		case errors.Is(operationErr, ErrSteerUnsupported), errors.Is(operationErr, ErrSessionIdle):
			eventErr = errors.Join(eventErr, c.finishActorSend(rt, op, false))
			rt.deferSteer = true
			answerWorker(op.reply, workerResponse{status: rt.status("queued")})
		case op.worker != nil && workerDispatchDeferred(operationErr):
			rt.mailDirty = true
			answerWorker(op.reply, workerResponse{status: rt.status("queued")})
		default:
			rt.deferSteer = true
			delivery := "queued"
			if op.worker != nil && op.worker.issued {
				delivery = "uncertain"
				operationErr = workerDispatchError{
					phase: "Worker steer outcome uncertain (inspect the active turn before issuing another command)",
					cause: operationErr,
				}
			}
			answerWorker(op.reply, workerResponse{status: rt.status(delivery), err: operationErr})
		}
	case actorAbort:
		if operationErr != nil && !errors.Is(operationErr, ErrSessionIdle) {
			// If the control channel failed, stop the process before completing the turn.
			eventErr = errors.Join(eventErr, c.releaseDriver(c.ctx, rt))
			rt.events = nil
			return errors.Join(eventErr, c.applyStop(rt, SessionEvent{Aborted: true, Err: operationErr}))
		}
		// The native terminal result precedes Abort's acknowledgement, but the
		// event forwarding goroutine can still deliver them in either order.
	}
	queued := rt.events
	rt.events = nil
	for _, event := range queued {
		eventErr = errors.Join(eventErr, c.sessionEvent(rt, event))
	}
	if rt.stop != nil && rt.operation == nil && op.kind != actorAbort {
		if rt.turn == nil {
			eventErr = errors.Join(eventErr, c.applyStop(rt, SessionEvent{}))
		} else {
			c.startAbort(rt)
		}
	}
	return eventErr
}

// The prompt stayed in its original mailbox position. A subsequent scan
// applies the same eligibility check even across a controller handoff.
func (c *TaskController) finishUnsentTurn(rt *controllerActor, op *actorOperation, cause error) error {
	action, summary := "worker_dispatch_deferred", "Worker prompt issue deferred: "+cause.Error()
	if c.handoffRequested() {
		action = "handoff"
		if op.worker == nil {
			summary = "Pi turn admission interrupted by daemon handoff"
		}
		if op.seedLead {
			action = leadAdmissionHandoff
		}
	}
	return c.finishTurn(c.ctx, rt, SessionEvent{
		Aborted: true, Text: summary,
	}, store.ActorIdle, action, nil)
}

func (c *TaskController) finishActorSend(rt *controllerActor, op *actorOperation, delivered bool) error {
	if len(op.ids) == 0 || (!delivered && op.worker == nil) {
		return nil
	}
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		if rt.actor.ID == c.leadID {
			if rt.turn == nil {
				return store.ErrConflict
			}
			return tx.DeliverLeadTurnInputs(*rt.turn, op.ids)
		}
		if !op.worker.issued {
			return nil
		}
		return tx.SettleIssuedWorkerMessages(c.task.ID, rt.actor.ID, op.ids, delivered)
	})
	if err != nil && op.worker != nil {
		return workerDispatchError{phase: "Worker dispatch settlement", cause: err}
	}
	return err
}

func (c *TaskController) sessionEvent(rt *controllerActor, event SessionEvent) error {
	if rt.timing != nil && event.Kind == SessionTurnFinished && !event.EmittedAt.IsZero() {
		// Terminal queue wait is exactly the terminal event's driver-stamped
		// emission time until it enters sessionEvent, before any worker work.
		rt.timing.TerminalQueueMeasured = true
		rt.timing.TerminalQueueWait = time.Since(event.EmittedAt)
	}
	switch event.Kind {
	case SessionExited:
		return errors.Join(c.releaseDriver(c.ctx, rt), c.finishExited(rt, event))
	case SessionTurnFinished:
		if rt.turn == nil {
			return nil
		}
		if rt.stop != nil {
			if rt.stop.closing {
				if err := c.saveActorModel(rt, persistedModel(rt.actor.Backend, event)); err != nil {
					return err
				}
			}
			return c.applyStop(rt, event)
		}
		return c.finishFromEvent(rt, event)
	}
	if rt.turn == nil {
		return nil
	}
	if err := c.saveActorModel(rt, persistedModel(rt.actor.Backend, event)); err != nil {
		return err
	}
	if event.Usage.In > rt.turn.TokensIn || event.Usage.Out > rt.turn.TokensOut {
		rt.turn.TokensIn = max(rt.turn.TokensIn, event.Usage.In)
		rt.turn.TokensOut = max(rt.turn.TokensOut, event.Usage.Out)
	}
	if event.Trace.Type != "" {
		entry := event.Trace
		entry.SourceSeq, entry.SourceIndex = event.SourceSeq, event.SourceIndex
		trace := rt.log.Trace
		if rt.replyRecap == replyRecapPending {
			trace = rt.log.TracePrivate
		}
		traceCtx := rt.traceCtx
		if traceCtx == nil {
			traceCtx = c.ctx
		}
		if err := trace(traceCtx, c.config.Store, entry); err != nil {
			return err
		}
	}
	if event.Kind == SessionTurnStarted || event.Kind == SessionProcessStarted || event.SessionID != "" {
		return c.saveDriverIdentity(c.ctx, rt)
	}
	return nil
}

// persistedModel requires a provider for Pi observations so an incomplete
// report leaves the model selection to Pi's saved session.
func persistedModel(backend string, event SessionEvent) string {
	if backend == "pi" {
		return event.PiModelRef
	}
	return event.Model
}

func (c *TaskController) saveActorModel(rt *controllerActor, reported string) error {
	if store.ModelUnresolved(reported) || !store.ModelUnresolved(rt.actor.Model) {
		return nil
	}
	var model string
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		var err error
		model, err = tx.ResolveActorModel(*rt.turn, reported)
		return err
	})
	if err != nil {
		return err
	}
	rt.actor.Model = model
	return nil
}

func (c *TaskController) finishExited(rt *controllerActor, event SessionEvent) error {
	if rt.turn == nil {
		return nil
	}
	if event.Err == nil {
		event.Err = errors.New("session process exited before completing its turn")
	}
	if rt.stop != nil {
		return c.applyStop(rt, event)
	}
	return c.finishFromEvent(rt, event)
}

func (c *TaskController) saveDriverIdentity(ctx context.Context, rt *controllerActor) error {
	if rt.driver == nil {
		return nil
	}
	id := rt.driver.SessionID()
	pid, marker := rt.driver.ProcessInfo()
	if (id == "" || rt.actor.SessionID == id) && rt.actor.PID == pid && rt.actor.ProcessStartTime == marker {
		return nil
	}
	return c.config.Store.Change(ctx, func(tx *store.Tx) error {
		fresh, err := tx.Actor(c.task.ID, rt.actor.ID)
		if err != nil {
			return err
		}
		if id != "" {
			fresh.SessionID = id
		}
		fresh.PID, fresh.ProcessStartTime = pid, marker
		if err := tx.SaveActor(&fresh); err != nil {
			return err
		}
		if fresh.ID == c.leadID && id != "" {
			task, err := tx.Task(c.task.ID)
			if err != nil {
				return err
			}
			if task.LeadSessionID != id {
				task.LeadSessionID = id
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				c.task = task
			}
		}
		rt.actor = fresh
		return nil
	})
}

func (c *TaskController) finishFromEvent(rt *controllerActor, event SessionEvent) error {
	if rt.actor.ID == c.leadID {
		return c.leadFinished(rt, event)
	}
	return c.workerFinished(c.ctx, rt, event, "", store.ActorIdle, "")
}

func (c *TaskController) finishTurn(ctx context.Context, rt *controllerActor, event SessionEvent, state, action string, extra func(*store.Tx) error) error {
	if rt.turn == nil {
		return nil
	}
	started := rt.turn.StartedAt
	turn := *rt.turn
	turn.DurationMS = time.Since(started).Milliseconds()
	turn.TokensIn, turn.TokensOut = max(turn.TokensIn, event.Usage.In), max(turn.TokensOut, event.Usage.Out)
	turn.Status = store.TurnDone
	switch {
	case event.Aborted:
		turn.Status = store.TurnAborted
	case event.Err != nil:
		turn.Status = store.TurnFailed
	}
	turn.Summary = actorTurnSummary(event)
	actor := rt.actor
	actor.State, actor.LastAction, actor.LastSummary = state, action, turn.Summary
	txStart := time.Now()
	err := c.config.Store.Change(ctx, func(tx *store.Tx) error {
		if reported := persistedModel(actor.Backend, event); !store.ModelUnresolved(reported) && store.ModelUnresolved(actor.Model) {
			model, err := tx.ResolveActorModel(turn, reported)
			if err != nil {
				return err
			}
			actor.Model = model
		}
		if err := tx.FinishActorTurn(&turn, actor); err != nil {
			return err
		}
		if extra != nil {
			return extra(tx)
		}
		return nil
	})
	if rt.timing != nil {
		rt.timing.StoreTxDuration = time.Since(txStart)
	}
	if err != nil {
		return err
	}
	logStart := time.Now()
	logErr := rt.log.Finish(turn, actor.SessionID, actor.ChangedFiles)
	if rt.timing != nil {
		rt.timing.FinishDuration = time.Since(logStart)
	}
	if rt.replyRecap != replyRecapNone {
		rt.log.ClearReplyRecapMarker()
		rt.replyRecap = replyRecapNone
	}
	rt.turn, rt.latest, rt.log = nil, &turn, nil
	// One slog.Info line per completed turn, after the raw log is finished.
	rt.timing.report()
	rt.timing, rt.traceCtx = nil, nil
	if turn.Status == store.TurnDone {
		// Keep the context-evidence anchor current for the next seed boundary.
		rt.lastDone = rt.latest
	}
	rt.actor, rt.deferSteer, rt.idleSince = actor, false, time.Now()
	c.markMailDirty()
	return logErr
}

func (c *TaskController) stopActor(rt *controllerActor, stop actorStop) {
	rt.stop = &stop
	if rt.operation != nil && rt.operation.cancelAdmission != nil {
		rt.operation.cancelAdmission()
	}
	if rt.operation == nil {
		c.startAbort(rt)
	}
}

func (c *TaskController) startAbort(rt *controllerActor) {
	if rt.driver == nil {
		return
	}
	c.startOperation(rt, actorAbort, nil, nil, func(ctx context.Context, driver SessionDriver) error {
		return driver.Abort(ctx)
	})
}

func (c *TaskController) applyStop(rt *controllerActor, event SessionEvent) error {
	stop := rt.stop
	rt.stop = nil
	if stop == nil {
		return nil
	}
	event.Aborted = true
	event.Text = stop.reason
	var err error
	var delivery string
	switch {
	case stop.closing:
		err = c.closeActor(c.ctx, rt)
	case stop.interrupted:
		if rt.turn != nil && c.config.WorkerChanges != nil {
			rt.actor.ChangedFiles, _ = c.config.WorkerChanges(c.ctx, rt.actor, false)
		}
		err = c.finishTurn(c.ctx, rt, event, store.ActorIdle, "worker_interrupted", func(tx *store.Tx) error {
			return tx.DropWorkerMessages(c.task.ID, rt.actor.ID, stop.dropInputs)
		})
	case rt.turn != nil:
		action := "worker_aborted"
		if stop.eventKind == "worker_stalled" {
			action = stop.eventKind
		}
		rt.blocked = true
		err = c.workerFinished(c.ctx, rt, event, stop.eventKind, store.ActorFailed, action, stop.dropInputs...)
	}
	if err == nil && stop.interrupted && !c.handoffRequested() {
		// During a hot hand-off quiesce no replacement turn may launch; the
		// pending input is retained in the mailbox for the next daemon.
		messages, readErr := c.config.Store.PendingActorMessages(c.ctx, c.task.ID, rt.actor.ID)
		switch {
		case readErr != nil:
			err = workerDispatchError{phase: "Worker replacement mailbox read", cause: readErr}
		case len(messages) == 0:
			err = errors.New("replacement steering is no longer pending")
		default:
			err = c.deliver(rt, messages, false, nil)
		}
		if err != nil && rt.turn == nil && c.task.State != store.Cancelled && c.ctx.Err() == nil {
			// A backend failure after a new turn is recorded is reported
			// through that turn's normal terminal event instead.
			noticeErr := c.replacementCouldNotStart(rt, err)
			answerWorker(stop.reply, workerResponse{status: rt.status(""), err: errors.Join(err, noticeErr)})
			return noticeErr
		}
		delivery = "interrupted"
	}
	answerWorker(stop.reply, workerResponse{status: rt.status(delivery), err: err})
	if errors.Is(err, store.ErrConflict) && c.task.State == store.Cancelled {
		return nil
	}
	return err
}

func (c *TaskController) releaseDriver(ctx context.Context, rt *controllerActor) error {
	if rt.driver == nil {
		return nil
	}
	if rt.operation != nil {
		rt.operation.cancel()
		select {
		case <-rt.operation.done:
		case <-ctx.Done():
		}
		rt.operation = nil
	}
	if rt.stopEvents != nil {
		rt.stopEvents()
		rt.stopEvents = nil
	}
	driver := rt.driver
	rt.driver, rt.stopEvents = nil, nil
	closeErr := driver.Close()
	if closeErr != nil {
		return closeErr
	}
	if rt.actor.PID == 0 && rt.actor.ProcessStartTime == "" {
		return nil
	}
	rt.actor.PID, rt.actor.ProcessStartTime = 0, ""
	return c.saveActor(ctx, rt)
}

func (c *TaskController) saveActor(ctx context.Context, rt *controllerActor) error {
	return c.config.Store.Change(ctx, func(tx *store.Tx) error { return tx.SaveActor(&rt.actor) })
}

func (c *TaskController) suspend(ctx context.Context, reason string) error {
	var errs error
	for _, rt := range c.actors {
		errs = errors.Join(errs, c.releaseDriver(ctx, rt))
		if reason != "" && rt.turn != nil {
			if rt.actor.ID == c.leadID {
				errs = errors.Join(errs, c.finishTurn(ctx, rt, SessionEvent{Aborted: true, Text: reason}, store.ActorFailed, "lead_failed", nil))
			} else {
				errs = errors.Join(errs, c.workerFinished(ctx, rt, SessionEvent{Aborted: true, Text: reason}, "worker_failed", store.ActorFailed, "aborted"))
			}
		}
		errs = errors.Join(errs, rt.log.Close())
	}
	return errs
}

func (c *TaskController) finishResources(ctx context.Context, closeLead bool) error {
	var errs error
	for _, rt := range c.actors {
		if rt.actor.ID != c.leadID {
			errs = errors.Join(errs, c.closeActor(ctx, rt))
		}
	}
	if rt := c.actors[c.leadID]; rt != nil {
		errs = errors.Join(errs, c.releaseDriver(ctx, rt))
		state := store.ActorIdle
		if closeLead {
			state = store.ActorClosed
		}
		var drop func(*store.Tx) error
		if closeLead {
			drop = func(tx *store.Tx) error { return tx.DropActorMessages(c.task.ID, rt.actor.ID) }
		}
		if rt.turn != nil {
			errs = errors.Join(errs, c.finishTurn(ctx, rt, SessionEvent{Aborted: true, Text: "Task run ended"}, state, leadWaiting, drop))
		} else if closeLead {
			errs = errors.Join(errs, c.config.Store.Change(ctx, func(tx *store.Tx) error {
				rt.actor.State, rt.actor.ClosedAt = state, time.Now()
				if err := tx.SaveActor(&rt.actor); err != nil {
					return err
				}
				return drop(tx)
			}))
		}
	}
	return errs
}

func (rt *controllerActor) canReclaim() bool {
	capability, ok := rt.driver.(interface{ CanReclaim() bool })
	return rt.driver != nil && rt.actor.SessionID != "" && (!ok || capability.CanReclaim())
}

func (c *TaskController) nextDeadline() time.Time {
	if c.quiescing {
		return time.Time{}
	}
	var at time.Time
	add := func(when time.Time) {
		if at.IsZero() || when.Before(at) {
			at = when
		}
	}
	for _, rt := range c.actors {
		if total, idle := c.workerDeadlines(rt); !total.IsZero() {
			add(total)
			add(idle)
		}
		if rt.turn == nil && rt.operation == nil && rt.canReclaim() {
			add(rt.idleSince.Add(c.reclaimAfter()))
		}
	}
	return at
}

func (c *TaskController) onDeadline(now time.Time) error {
	if err := c.reloadTask(); err != nil {
		return err
	}
	for _, rt := range c.actors {
		switch {
		case rt.turn == nil && rt.operation == nil && rt.canReclaim() && !now.Before(rt.idleSince.Add(c.reclaimAfter())):
			if err := c.releaseDriver(c.ctx, rt); err != nil {
				return err
			}
		default:
			if reason := c.workerStall(rt, now); reason != "" {
				c.stopActor(rt, actorStop{reason: reason, eventKind: "worker_stalled"})
			}
		}
	}
	return nil
}

func (c *TaskController) workerDeadlines(rt *controllerActor) (total, idle time.Time) {
	if rt.turn == nil || rt.actor.Role != "worker" || rt.stop != nil || rt.waitingForPiAdmission() {
		return time.Time{}, time.Time{}
	}
	total = rt.turn.ExecutionDeadline
	if total.IsZero() {
		total = rt.turn.StartedAt.Add(c.workerTurnTimeout())
	}
	return total, rt.lastActivity.Add(c.workerIdleTimeout())
}

func (c *TaskController) workerStall(rt *controllerActor, now time.Time) string {
	total, idle := c.workerDeadlines(rt)
	if total.IsZero() {
		return ""
	}
	if rt.turn.ExecutionStartedAt.IsZero() {
		if !now.Before(total) {
			return fmt.Sprintf("worker turn exceeded %s", c.workerTurnTimeout())
		}
		if !now.Before(idle) {
			return fmt.Sprintf("worker emitted no activity for %s", c.workerIdleTimeout())
		}
		return ""
	}
	if idle.Before(total) && !now.Before(idle) {
		return fmt.Sprintf("worker emitted no activity for %s after Pi slot admission", c.workerIdleTimeout())
	}
	if !now.Before(total) {
		return fmt.Sprintf("worker turn exceeded %s after Pi slot admission", total.Sub(rt.turn.ExecutionStartedAt))
	}
	return ""
}

func (c *TaskController) reclaimAfter() time.Duration {
	if c.idleReclaimLimit > 0 {
		return c.idleReclaimLimit
	}
	return actorIdleReclaim
}

func (c *TaskController) workerTurnTimeout() time.Duration {
	// Test harnesses fix a short deadline before Run starts; the value is
	// immutable while the controller loop owns the turn windows.
	if c.workerTurnLimit > 0 {
		return c.workerTurnLimit
	}
	minutes := c.config.Repo.WorkerTurnTimeoutMinutes
	if minutes <= 0 {
		minutes = 20
	}
	return time.Duration(minutes) * time.Minute
}

const defaultWorkerIdleTimeout = 10 * time.Minute

// drainStage reports whether the node is currently draining in stage mode,
// refreshing the cached mode from the optional callback.
func (c *TaskController) drainStage(ctx context.Context) bool {
	if c.drain == nil {
		return false
	}
	mode, err := c.drain(ctx)
	if err != nil || mode == "" {
		return false
	}
	c.drainMode = mode
	return mode == "stage"
}

// observeDrain runs on the drain ticker (only installed when a DrainMode
// callback is configured) so idle controllers observe a drain without any
// other traffic. Once everything is quiet (no running turns, no in-flight
// operations), idle sessions are suspended. In either drain mode a task
// waiting at NeedsInput parks: its sessions are closed and the controller
// returns while the waiting state, pending mailboxes and Worker worktrees
// stay intact, so the scheduler slot is released for the rest of the drain.
// In task mode the controller otherwise stays alive until the task reaches
// a terminal state; in stage mode a still-running task parks back to the
// scheduler queue after its sessions were suspended.
func (c *TaskController) observeDrain() error {
	mode, err := c.drain(c.ctx)
	if err != nil {
		return fmt.Errorf("node drain mode: %w", err)
	}
	c.drainMode = mode
	if mode == "" || !c.quiet() {
		return nil
	}
	if c.task.State == store.NeedsInput {
		// Either drain mode releases a waiting task: the controller closes
		// its sessions and parks while the NeedsInput state, pending mail
		// and worktrees are preserved for the next driver. Keeping the
		// controller alive would hold a scheduler slot for a task only a
		// human can advance.
		if err := c.suspend(c.ctx, ""); err != nil {
			return err
		}
		c.result = &ControllerResult{Parked: true}
		return nil
	}
	if mode == "task" {
		return nil
	}
	if err := c.reloadTask(); err != nil {
		return err
	}
	if c.task.PendingEffect != "" {
		return nil
	}
	if err := c.suspend(c.ctx, ""); err != nil {
		return err
	}
	return c.parkQueued(c.ctx)
}

// quiet reports whether no actor currently has a running turn, an in-flight
// operation or a pending stop; existing turns are always allowed to finish
// naturally before a drain boundary is taken.
func (c *TaskController) quiet() bool {
	for _, rt := range c.actors {
		if rt.turn != nil || rt.operation != nil || rt.stop != nil {
			return false
		}
	}
	return true
}

// parkQueued persists the drained task back to the scheduler queue after
// every session was closed, so no new claim can overlap the old driver. The
// transactional re-read skips tasks that reached a waiting/terminal state or
// still owe a remote write; the task's actual resume state is preserved.
func (c *TaskController) parkQueued(ctx context.Context) error {
	var parked bool
	err := c.config.Store.Change(ctx, func(tx *store.Tx) error {
		task, err := tx.Task(c.task.ID)
		if err != nil {
			return err
		}
		if !store.IsActive(task.State) || task.PendingEffect != "" {
			return nil
		}
		if task.ResumeState == "" {
			task.ResumeState = task.State
		}
		task.State = store.Queued
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		c.task = task
		parked = true
		return nil
	})
	if err == nil && parked {
		c.result = &ControllerResult{Parked: true}
	}
	return err
}

func (c *TaskController) workerIdleTimeout() time.Duration {
	if c.workerIdleLimit > 0 {
		return c.workerIdleLimit
	}
	return defaultWorkerIdleTimeout
}
