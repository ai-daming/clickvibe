package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// nodeState is the per-RunNode in-memory bookkeeping. Both maps are bounded:
// taskIndex entries are pruned when tasks reach a terminal state, progress
// windows are deleted on every flush tick.
type nodeState struct {
	client         *daemonclient.Client
	resynced       bool
	taskIndex      map[string]taskRef          // daemon task id -> bound task reference
	progress       map[string]*progressWindow  // issue key -> aggregation window
	execution      map[string]*executionWindow // daemon task id -> current card projection
	snapshotCursor int64                       // resume floor for progress without a run start
	// Keep the burst window bounded even during a long-running task.
	transport     [128]recentTransportNotice
	transportNext int
	// revs tracks the highest task revision observed per task id within the
	// active run so stale frames can never regress a fresh state decision.
	revs map[string]int64
}

const transportNoticeWindow = 5 * time.Second

type transportNoticeKey struct {
	notice store.ExecutionNotice
	kind   transportNoticeKind
}

type recentTransportNotice struct {
	key transportNoticeKey
	at  time.Time
}

type taskRef struct {
	taskID            string
	revision          int64
	issueKey          string
	repo              string
	issueNumber       int
	title             string
	branchHighlight   string
	prURL             string
	state             string
	mode              string // route notify mode snapshot for progress gating
	bot               string
	chatID            string
	threadID          string
	rootMessage       string
	lastAttentionID   int64
	lastNotifiedState string
	localProgress     bool // local reconnect proof required before a card write
	partialDelivery   bool // merged task with a recorded partial delivery (issue #478)
}

// nodeWork is one unit of serialized work. All store mutations for a node —
// events, snapshot processing, maintenance ticks — flow through a single
// coordinator goroutine, so no locking is needed and cursors only advance
// after their event was fully handled (ack).
type nodeWork struct {
	run  func(ctx context.Context) error
	done chan error
}

// RunNode consumes one daemon node's event stream until ctx is cancelled.
// Clean bootstraps and resyncs pull a snapshot first; persisted cursors
// resume via Last-Event-ID.
func (s *Service) RunNode(ctx context.Context, client *daemonclient.Client) error {
	return s.RunDrain(ctx, ctx, client)
}

// RunDrain is the drain-aware entry: drain is the admission context (its
// cancellation promptly stops the SSE subscription and the ticker loops),
// while op is the operation context handed to the coordinator so an already
// admitted event runs to completion — outbox enqueue and durable cursor
// write included — even after drain begins.
func (s *Service) RunDrain(drain, op context.Context, client *daemonclient.Client) error {
	if client == nil {
		return errors.New("bridge: nil daemon client")
	}
	st := &nodeState{
		client:    client,
		taskIndex: make(map[string]taskRef),
		progress:  make(map[string]*progressWindow),
		revs:      make(map[string]int64),
	}

	work := make(chan nodeWork)
	// The coordinator never has work closed underneath producers: shutdown
	// is signalled via stopCoord while ticking producers unblock through
	// their own drain.Done branch. Closures execute on the operation
	// context: admitted events and maintenance closures settle through
	// store writes even after the SSE subscription stopped.
	stopCoord := make(chan struct{})
	coordDone := make(chan error, 1)
	go func() {
		for {
			select {
			case w := <-work:
				// select with both cases ready picks randomly, so a work
				// item can be received after drain began: never execute new
				// work then — hand the cancellation back over w.done.
				if err := drain.Err(); err != nil {
					w.done <- err
					continue
				}
				w.done <- w.run(op)
			case <-stopCoord:
				coordDone <- nil
				return
			}
		}
	}()

	// Ticking producers stop with their own tick context (derived from the
	// admission context); their queued closures still run on the operation
	// context via the coordinator.
	tickCtx, stopTicks := context.WithCancel(drain)
	defer stopTicks()
	go s.tickLoop(tickCtx, work, s.progressFlushEvery(), func(ctx context.Context) error {
		return s.flushProgressWindows(ctx, st)
	})
	go s.tickLoop(tickCtx, work, s.deferredRetryEvery(), func(ctx context.Context) error {
		return s.retryDeferredTasks(ctx, st)
	})

	err := s.streamLoop(drain, st, work)
	// Stop the ticking producers first, then signal the coordinator to
	// drain whatever is queued and exit — the work channel is never closed
	// while a producer may still be sending.
	stopTicks()
	close(stopCoord)
	<-coordDone
	if drain.Err() != nil {
		return drain.Err()
	}
	return err
}

// streamLoop reconnects forever: clean bootstraps and resyncs snapshot
// first, everything else resumes from the persisted cursor. Transient
// stream/handler errors back off and reconnect; failed events are replayed
// by the daemon because their cursor was never advanced.
func (s *Service) streamLoop(ctx context.Context, st *nodeState, work chan nodeWork) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Clean bootstraps and resyncs always snapshot first; persisted
		// cursors resume via Last-Event-ID. A failed resync retains the flag
		// so the retry keeps snapshotting instead of resuming a stale cursor.
		if st.resynced {
			if err := s.bootstrap(ctx, st, work); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				s.logger().Warn("snapshot resync failed; retrying", "node", st.client.ID(), "cause", st.client.ErrorSummary(err))
				s.sleep(ctx, defaultReconnectBackoff)
				continue
			}
			st.resynced = false
		} else if cursor, err := s.Store.Cursor(ctx, st.client.ID()); err != nil {
			return err
		} else if cursor == "" {
			if err := s.bootstrap(ctx, st, work); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				s.logger().Warn("snapshot bootstrap failed; retrying", "node", st.client.ID(), "cause", st.client.ErrorSummary(err))
				s.sleep(ctx, defaultReconnectBackoff)
				continue
			}
		}
		cursor, err := s.Store.Cursor(ctx, st.client.ID())
		if err != nil {
			return err
		}
		streamErr := st.client.Stream(ctx, cursor, func(ev daemonclient.Event) error {
			if ev.Type == "resync" {
				st.resynced = true
				if err := s.submit(ctx, work, func(context.Context) error {
					st.execution = nil
					st.progress = make(map[string]*progressWindow)
					return nil
				}); err != nil {
					return err
				}
				// Resync reception wakes the dashboard too: the following
				// snapshot may change what the card should show.
				s.NotifyDashboardRefresh()
				s.logger().Info("daemon requested resync; pulling snapshot", "node", st.client.ID())
				return nil
			}
			return s.submitEvent(ctx, st, work, ev)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if streamErr != nil {
			s.logger().Warn("event stream interrupted; reconnecting", "node", st.client.ID(),
				"phase", "SSE", "cause", st.client.ErrorSummary(streamErr))
			s.sleep(ctx, defaultReconnectBackoff)
		}
		// Clean EOF or handled resync: loop immediately (resync triggers a
		// fresh snapshot at the top).
	}
}

// submitEvent serializes one event through the coordinator: the handler runs
// to completion (outbox + dedup writes included) and only then does the
// cursor advance. If the handler fails or drain prevents admission, the
// cursor stays in place so the daemon replays the event after reconnect.
func (s *Service) submitEvent(ctx context.Context, st *nodeState, work chan nodeWork, ev daemonclient.Event) error {
	w := nodeWork{done: make(chan error, 1), run: func(ctx context.Context) error {
		err := s.handleEvent(ctx, st, ev)
		if isPromotionPending(err) {
			// Persist the deferred marker BEFORE advancing the SSE cursor; the
			// periodic retry reconciles once the blocking intake resolves.
			s.logger().Info("task deferred behind pending intake promotion",
				"task_id", evTaskID(ev), "node", st.client.ID())
			if markErr := s.Store.MarkDeferredTask(ctx, st.client.ID(), evTaskID(ev)); markErr != nil {
				return markErr
			}
			err = nil
		}
		if err != nil {
			return err
		}
		if !validEventID(ev.ID) {
			return nil // frames without valid monotonic ids (never advance onto them)
		}
		return s.Store.SetCursor(ctx, st.client.ID(), ev.ID)
	}}
	select {
	case work <- w:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// submit runs one closure on the coordinator and waits for it.
func (s *Service) submit(ctx context.Context, work chan nodeWork, run func(ctx context.Context) error) error {
	w := nodeWork{done: make(chan error, 1), run: run}
	select {
	case work <- w:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bootstrap pulls the task snapshot, processes genuine transitions for bound
// threads, and only then persists the snapshot cursor (crash-safe: replays
// are idempotent; the snapshot cursor may rewind on resync by design). The
// in-memory task index and progress windows are reset so stale entries from
// the previous run cannot leak into the fresh snapshot.
func (s *Service) bootstrap(ctx context.Context, st *nodeState, work chan nodeWork) error {
	snap, err := st.client.Snapshot(ctx)
	if err != nil {
		return err
	}
	return s.submit(ctx, work, func(ctx context.Context) error {
		st.taskIndex = make(map[string]taskRef)
		st.progress = make(map[string]*progressWindow)
		st.execution = nil
		st.revs = make(map[string]int64)
		for i := range snap.Tasks {
			if err := s.recoverLeadReplies(ctx, st, &snap.Tasks[i]); err != nil {
				return fmt.Errorf("Lead reply backfill: %w", err)
			}
			if err := s.processSnapshotTask(ctx, st, &snap.Tasks[i]); err != nil {
				if isPromotionPending(err) {
					// Defer the task and keep the snapshot crash-safe: the
					// periodic retry reconciles, the cursor still advances.
					s.logger().Info("snapshot task deferred behind pending intake promotion",
						"task_id", snap.Tasks[i].ID, "node", st.client.ID())
					if markErr := s.Store.MarkDeferredTask(ctx, st.client.ID(), snap.Tasks[i].ID); markErr != nil {
						return markErr
					}
					continue
				}
				return err
			}
		}
		// The dashboard refresh pass re-reads authoritative state after the
		// snapshot, so one coalesced signal per bootstrap (startup or SSE
		// resync) is enough.
		s.NotifyDashboardRefresh()
		if !validEventID(snap.Cursor) {
			return nil // daemon did not expose a valid snapshot cursor yet
		}
		if err := s.Store.SetCursor(ctx, st.client.ID(), snap.Cursor); err != nil {
			return err
		}
		st.snapshotCursor, _ = strconv.ParseInt(snap.Cursor, 10, 64)
		return nil
	})
}

// handleEvent dispatches one decoded SSE frame.
func (s *Service) handleEvent(ctx context.Context, st *nodeState, ev daemonclient.Event) error {
	switch ev.Type {
	case "task.lead_reply":
		var reply daemonclient.LeadReply
		if !validEventID(ev.ID) || decodeEventPayload(ev.Data, &reply) != nil {
			return nil
		}
		return s.deliverLeadReply(ctx, st, reply)
	case "task.updated":
		var task daemonclient.TaskUpdated
		if err := decodeEventPayload(ev.Data, &task); err != nil {
			s.logger().Warn("malformed task.updated payload dropped", "err", err)
			return nil
		}
		// A task state change may move a dashboard item; the refresh pass
		// filters by route and re-reads live state, so the signal itself is
		// cheap and nonblocking.
		s.NotifyDashboardRefresh()
		var reply *executionReply
		if task.HumanReply != nil && task.Revision > 0 && (task.State == stateQueued || task.State == stateRunning) {
			if id, err := strconv.ParseInt(ev.ID, 10, 64); err == nil && id > 0 {
				reply = &executionReply{eventID: ev.ID, metadata: *task.HumanReply}
			}
		}
		return s.processTaskUpdate(ctx, st, &task.Task, reply)
	case "attention.changed":
		var attention daemonclient.Attention
		if err := decodeEventPayload(ev.Data, &attention); err != nil {
			s.logger().Warn("malformed attention.changed payload dropped", "err", err)
			return nil
		}
		// Resolution frames must also wake the dashboard: an empty item list
		// is what PATCHes the card to its green empty view.
		s.NotifyDashboardRefresh()
		return s.handleAttentionEvent(ctx, st, &attention)
	case "run.progress":
		var frame daemonclient.ProgressFrame
		if err := decodeEventPayload(ev.Data, &frame); err != nil {
			s.logger().Warn("progress payload dropped", "phase", "run.progress", "cause", "invalid progress JSON or fields")
			return nil
		}
		progress := frame.Progress
		usage := executionProgressUsage(frame)
		kind, activity := transportUnknown, ""
		if progress.Type == transportNoticeType {
			kind, activity = transportNotice(progress.Action)
			if kind == transportUnknown {
				// Unknown transport actions stay silent; any counters are
				// still valid usage evidence for an already bound task.
				if !hasUsageEvidence(usage.RunUsage) {
					return nil
				}
				return s.recordExecutionMetadata(ctx, st, ev.ID, progress.TaskID, usage)
			}
		} else {
			activity = executionActivity(progress)
		}
		// The daemon attaches counters to real actions as well as usage
		// updates. Codex usage notifications also carry a timestamp and action.
		action := strings.TrimSpace(progress.Action)
		timedAction := !progress.TS.IsZero() && strings.TrimSpace(progress.Type) != "" && action != ""
		unprojectedWithCounters := activity == "" && (frame.TokensIn != nil || frame.TokensOut != nil)
		if action == "thread/tokenUsage/updated" || (unprojectedWithCounters && !timedAction) {
			return s.recordExecutionMetadata(ctx, st, ev.ID, progress.TaskID, usage)
		}
		var line string
		var worker *store.ExecutionWorker
		var detail *executionDetail
		if activity != "" {
			actor := executionRole(progress.Role, progress.RunID, progress.Label)
			turn := executionActorTurn(progress.ActorID, progress.Attempt)
			if progress.Role == "worker" {
				actor = executionWorkerTitle(progress.Label, turn)
			}
			line = actor + " · " + activity
			worker = executionWorker(progress.Role, progress.RunID, progress.ActorID, turn, progress.Label, actor, "running", activity, progress.TS)
			detail = &executionDetail{
				role: executionGroupRole(progress.Role), actorID: progress.ActorID,
				runID: progress.RunID, title: actor, text: activity,
			}
		}
		if _, ok := st.taskIndex[progress.TaskID]; !ok {
			handled, err := s.resumeExecutionProgress(ctx, st, ev.ID, progress, kind, activity, line, worker, detail, usage)
			if handled || err != nil {
				return err
			}
			if unprojectedWithCounters {
				// A verified card can observe these frames locally.
				// Otherwise keep collecting usage without task discovery.
				return s.recordExecutionMetadata(ctx, st, ev.ID, progress.TaskID, usage)
			}
			// Preserve cold discovery for legacy and projected activity.
			if err := s.hydrateProgressTask(ctx, st, progress.TaskID); err != nil {
				return err
			}
		}
		ref := st.taskIndex[progress.TaskID]
		if kind == transportUnknown {
			if executionActive(ref.state) && ref.mode != config.NotifyQuiet {
				return s.recordExecutionProgress(ctx, st, ref, ev.ID, progress, activity, usage)
			}
			if ref.state != stateNeedsInput || activity == "" || executionEmptyThinking(activity) {
				return s.recordExecutionMetadata(ctx, st, ev.ID, progress.TaskID, usage)
			}
		}
		if kind != transportUnknown {
			return s.recordTransportNotice(ctx, st, ev.ID, progress, kind, line, worker, detail, usage)
		}
		return s.recordExecutionRun(ctx, st, ev.ID, progress.TaskID, line, progress.TS, worker, detail, usage, nil)
	case "task.wait_notice", "task.wait_needs_human", "task.wait_needs_human_members":
		return s.handleWaitEvent(ctx, st, ev)
	case "run.started", "run.finished", "run.model_resolved":
		var run daemonclient.RunLifecycle
		if err := decodeEventPayload(ev.Data, &run); err != nil || run.TaskID == "" {
			return nil
		}
		usage := executionLifecycleUsage(ev.Type, run)
		if ev.Type == "run.model_resolved" {
			return s.recordExecutionMetadata(ctx, st, ev.ID, run.TaskID, usage)
		}
		if _, ok := st.taskIndex[run.TaskID]; !ok {
			if err := s.hydrateProgressTask(ctx, st, run.TaskID); err != nil {
				return err
			}
		}
		if ev.Type == "run.finished" {
			run.Summary = s.recoveryRunSummary(run.Summary)
		}
		line, at, worker, detail := executionRunUpdate(ev.Type, run)
		return s.recordExecutionRun(ctx, st, ev.ID, run.TaskID, line, at, worker, detail, usage, executionRunObservation(run, ev.Type))
	default:
		return nil // heartbeat, wave and unknown frames carry no notification
	}
}

// validTask reports whether the task carries a coherent key/repo/id triple
// (issue key "owner/repo#N" whose repo matches task.Repo case-insensitively).
func validTask(task *daemonclient.Task) bool {
	if task == nil || task.ID == "" || task.IssueKey == "" || task.Repo == "" || task.IssueNumber <= 0 {
		return false
	}
	repo, num, ok := strings.Cut(strings.TrimSpace(task.IssueKey), "#")
	return ok && strings.EqualFold(strings.TrimSpace(repo), task.Repo) && strings.TrimSpace(num) == strconv.Itoa(task.IssueNumber)
}

// ownedByThisNode reports whether this node's stream may act on the task:
// the owners map (lower-case repo -> client) must map the task's repo to the
// running client. Nodes without any mapped route are fine to run, they just
// never own a task.
func (s *Service) ownedByThisNode(st *nodeState, task *daemonclient.Task) bool {
	client, ok := s.Owners[strings.ToLower(strings.TrimSpace(task.Repo))]
	return ok && client != nil && client.ID() == st.client.ID()
}

// observeRevision records the highest revision seen for a task and reports
// whether the given revision is stale (strictly older than what we already
// acted on). Equal revisions are allowed: frames are idempotent via the
// notification baseline and outbox keys.
func observeRevision(st *nodeState, id string, revision int64) bool {
	if revision <= 0 {
		return false
	}
	if last, ok := st.revs[id]; ok && revision < last {
		return true
	}
	if revision > st.revs[id] {
		st.revs[id] = revision
	}
	return false
}

// processTask is the shared bound/external path for task.updated events and
// deferred retries.
func (s *Service) processTask(ctx context.Context, st *nodeState, task *daemonclient.Task) error {
	return s.processTaskUpdate(ctx, st, task, nil)
}

func (s *Service) processTaskUpdate(ctx context.Context, st *nodeState, task *daemonclient.Task, reply *executionReply) error {
	if !validTask(task) {
		s.logger().Warn("task with invalid key/repo/id dropped", "task_id", taskID(task))
		return nil
	}
	if !s.ownedByThisNode(st, task) {
		return nil // mismatched owner: another node owns this repo
	}
	if observeRevision(st, task.ID, task.Revision) {
		return nil // stale event older than the fresh state already applied
	}
	binding, err := s.Store.BindingByIssue(ctx, task.IssueKey)
	if isNotFound(err) {
		return s.processExternalTask(ctx, st, task)
	}
	if err != nil {
		return err
	}
	route, err := s.boundRoute(binding, task)
	if err != nil {
		return err
	}
	if route == nil {
		return nil // logged inside boundRoute
	}
	if binding.DaemonNodeID != st.client.ID() && binding.DaemonNodeID != "" {
		return nil // another node owns this thread
	}
	if binding.TaskID == "" || binding.DaemonNodeID == "" {
		// Placeholder binding (intake promoted, task just discovered):
		// claimable only after the ownership check above passed.
		if err := s.Store.UpdateBindingTask(ctx, task.IssueKey, st.client.ID(), task.ID); err != nil {
			if isConflict(err) {
				s.logger().Warn("binding task link conflicted; skipping",
					"issue_key", binding.IssueKey, "err", err)
				return nil
			}
			return err // real DB errors propagate
		}
		binding.TaskID = task.ID
		binding.DaemonNodeID = st.client.ID()
	} else if binding.TaskID != task.ID {
		return nil // stale event for a superseded task
	}
	// The root-topic reaction is a projection of ordered task observations:
	// every revision-checked task.updated frame refreshes it after the
	// eligibility/ownership checks, independent of the notification
	// baselines applied by notifyIndexedTask below.
	s.syncRootReaction(ctx, task)
	return s.notifyIndexedTask(ctx, st, *route, binding, *task, reply)
}

// boundRoute resolves the authoritative route for a bound thread: the
// binding's own bot+chat route (mode, approvers, requester), never the
// canonical repo route. It also rejects route/repo mismatches.
func (s *Service) boundRoute(binding *store.Binding, task *daemonclient.Task) (*config.Route, error) {
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok {
		s.logger().Warn("bound task has no route; skipping notification", "issue_key", binding.IssueKey)
		return nil, nil
	}
	if !strings.EqualFold(strings.TrimSpace(route.Repo), task.Repo) {
		s.logger().Warn("bound route repo mismatch; skipping notification",
			"issue_key", binding.IssueKey, "route_repo", route.Repo, "task_repo", task.Repo)
		return nil, nil
	}
	return &route, nil
}

// processSnapshotTask applies one snapshot entry. Only genuine transitions
// for existing bindings are processed; unbound snapshot entries never open
// topics for old running/merged history — a detached task only gets a topic
// during bootstrap when it currently carries an actual open attention whose
// kind matches its state (the notice itself becomes the root message).
func (s *Service) processSnapshotTask(ctx context.Context, st *nodeState, task *daemonclient.Task) error {
	if !validTask(task) {
		s.logger().Warn("snapshot task with invalid key/repo/id dropped", "task_id", taskID(task))
		return nil
	}
	if !s.ownedByThisNode(st, task) {
		return nil // mismatched owner: another node owns this repo
	}
	_, err := s.Store.BindingByIssue(ctx, task.IssueKey)
	if isNotFound(err) {
		if task.State == stateMerged || task.State == stateCancelled {
			return nil // historical closed task: never create an unbound root
		}
		if !s.ownedByThisNode(st, task) || !requiresAttention(task.State) {
			return nil // old unbound running/queued history stays silent
		}
		return s.processExternalTask(ctx, st, task)
	}
	if err != nil {
		return err
	}
	// An existing binding (including a promoted intake placeholder with an
	// empty node/task) is handled by the shared normal path so placeholder
	// claiming is consistent between cold snapshots and live events.
	return s.processTask(ctx, st, task)
}

// sameTask reports whether a fetched detail still describes the same task
// identity the event carried.
func sameTask(a, b *daemonclient.Task) bool {
	return a.ID == b.ID && strings.EqualFold(a.IssueKey, b.IssueKey)
}

func taskID(task *daemonclient.Task) string {
	if task == nil {
		return ""
	}
	return task.ID
}

// validEventID reports whether a SSE frame id is a non-empty decimal number
// (the daemon's strictly monotonic cursor domain).
func validEventID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// evTaskID extracts the affected task id of an event for deferred marking.
func evTaskID(ev daemonclient.Event) string {
	switch ev.Type {
	case "task.updated":
		var task daemonclient.Task
		if err := decodeEventPayload(ev.Data, &task); err == nil {
			return task.ID
		}
	case "attention.changed":
		var attention daemonclient.Attention
		if err := decodeEventPayload(ev.Data, &attention); err == nil {
			return attention.TaskID
		}
	}
	return ""
}

// isConflict reports store-level optimistic conflicts that may be skipped.
func isConflict(err error) bool { return errors.Is(err, store.ErrConflict) }

// processExternalTask reserves a topic for a detached external task when its
// state requires a notification and this node owns the repo route. When the
// reservation returns an existing binding (e.g. an intake-created topic) the
// binding stays authoritative: its bot+chat route, approvers and notify mode
// drive the notification, never the canonical repo route. The root message
// and the follow-up notification share the same semantic outbox key, so the
// outbox uniqueness guarantees a detached topic is never answered by a
// duplicate reply. ErrPromotionPending propagates to the caller, which marks
// the task deferred outside this function.
func (s *Service) processExternalTask(ctx context.Context, st *nodeState, task *daemonclient.Task) error {
	route, ok := s.Config.RepoRoute(task.Repo)
	if !ok {
		return nil
	}
	root, ok, err := s.externalRootOutbox(ctx, route, task, st.client)
	if isMissingTask(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ok {
		return nil // state warrants no topic (quiet running, resolved attention)
	}
	if s.RemoteIntake {
		pending, err := st.client.IntakePending(ctx, task.Repo, task.IssueKey)
		if err != nil {
			s.logger().Warn("remote Intake status unavailable; delaying new topic", "issue_key", task.IssueKey, "cause", store.RootReactionPersistenceCause(err))
		}
		if err != nil || pending {
			return store.ErrPromotionPending
		}
	}
	binding, err := s.Store.ReserveExternalBinding(ctx, store.Binding{
		IssueKey:     task.IssueKey,
		TaskID:       task.ID,
		DaemonNodeID: st.client.ID(),
		Bot:          route.Bot,
		ChatID:       route.ChatID,
	}, root)
	if err != nil {
		return err // including store.ErrPromotionPending
	}
	if binding.DaemonNodeID != "" && binding.DaemonNodeID != st.client.ID() {
		return nil // another node owns this thread; reuse never applies
	}
	// The stored binding is authoritative: resolve the route from its own
	// bot+chat (it may be an existing intake topic with a different route).
	route, ok = s.Config.Route(binding.Bot, binding.ChatID)
	if !ok {
		s.logger().Warn("external binding has no route; skipping notification", "issue_key", binding.IssueKey)
		return nil
	}
	if binding.TaskID == "" || binding.DaemonNodeID == "" {
		if err := s.Store.UpdateBindingTask(ctx, task.IssueKey, st.client.ID(), task.ID); err != nil {
			if isConflict(err) {
				s.logger().Warn("external binding task link conflicted; skipping",
					"issue_key", binding.IssueKey, "err", err)
				return nil
			}
			return err
		}
		binding.TaskID = task.ID
		binding.DaemonNodeID = st.client.ID()
	} else if binding.TaskID != task.ID {
		return nil
	}
	// Same ordered-observation projection as processTask: the reservation
	// path already validated identity and ownership.
	s.syncRootReaction(ctx, task)
	return s.notifyIndexedTask(ctx, st, route, binding, *task, nil)
}

// externalRootOutbox selects the initial root message for a detached topic:
// urgent or merged states root on the corresponding actual notice, while a
// compact/verbose running/reviewing task roots on the short start ping
// (quiet stays silent until a real notification is due). ok=false reports
// that no topic should be opened at all.
func (s *Service) externalRootOutbox(ctx context.Context, route config.Route,
	task *daemonclient.Task, client *daemonclient.Client) (store.Outbox, bool, error) {
	if !startCandidatesFor(route.NotifyMode, task.State) {
		return store.Outbox{}, false, nil
	}
	placeholder := store.Binding{
		IssueKey: task.IssueKey, Bot: route.Bot, ChatID: route.ChatID,
		TaskID: task.ID, DaemonNodeID: client.ID(),
	}
	switch {
	case task.State == stateMerged:
		return s.mergedOutbox(&placeholder, *task), true, nil
	case requiresAttention(task.State):
		// The root must be the actual notice: verify the current open
		// attention against live detail before opening anything.
		detail, err := client.Task(ctx, task.ID)
		if err != nil {
			return store.Outbox{}, false, err
		}
		if !taskMatchesBinding(&detail.Task, &placeholder, route, client.ID()) ||
			detail.State != task.State || detail.Revision < task.Revision ||
			!validStateAttention(detail.Attention, detail.ID, detail.State) {
			return store.Outbox{}, false, nil // attention already resolved
		}
		return s.attentionOutbox(&placeholder, detail, *detail.Attention), true, nil
	default:
		return s.startOutbox(&placeholder, *task), true, nil
	}
}

// handleAttentionEvent verifies the event against the task's *current*
// attention before notifying, so stale or resolved frames never attach a
// wrong prompt to a task.
func (s *Service) handleAttentionEvent(ctx context.Context, st *nodeState, attention *daemonclient.Attention) error {
	if attention.Status != "open" {
		return nil // resolution frames carry no notification
	}
	detail, err := st.client.Task(ctx, attention.TaskID)
	if err != nil {
		if isMissingTask(err) {
			s.logger().Warn("attention event for vanished task dropped", "task_id", attention.TaskID)
			return nil
		}
		return err
	}
	if detail.ID != attention.TaskID || !validStateAttention(attention, detail.ID, detail.State) ||
		!sameOpenAttention(detail.Attention, attention) {
		return nil // stale event; the current attention (if any) will notify
	}
	if !s.ownedByThisNode(st, &detail.Task) {
		return nil // mismatched owner
	}
	binding, err := s.Store.BindingByIssue(ctx, detail.IssueKey)
	if isNotFound(err) {
		return nil // unbound; the task.updated path owns external reservation
	}
	if err != nil {
		return err
	}
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok || !taskMatchesBinding(&detail.Task, binding, route, st.client.ID()) {
		return nil
	}
	// Use this exact event-matched open attention for both the progress
	// projection and the notice. A second Task read could select its replacement.
	var final string
	switch detail.State {
	case stateNeedsInput:
		final = executionWaitingText
	case stateReadyMerge:
		final = "验证结束 · 等待合并审批"
	case stateReconcile:
		final = "本轮执行暂停 · 等待人工核对"
	}
	ref := s.executionTaskRef(route, binding, &detail.Task)
	if _, err := s.enqueueExecutionLine(ctx, ref, fmt.Sprintf("state/%s/%d", detail.State, detail.Revision), "", final,
		detail.UpdatedAt, nil, nil, store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, st.execution[ref.taskID]); err != nil {
		return err
	}
	s.indexTask(st, route, binding, &detail.Task)
	return s.recordAttentionNotification(ctx, binding, detail)
}

// indexTask records the bound task reference and prunes terminal state.
func (s *Service) indexTask(st *nodeState, route config.Route, binding *store.Binding, task *daemonclient.Task) {
	prior := st.taskIndex[task.ID]
	if prior.state != task.State || prior.rootMessage != binding.RootMessageID || prior.threadID != binding.ThreadID ||
		prior.bot != binding.Bot || prior.chatID != binding.ChatID || prior.mode != route.NotifyMode {
		delete(st.execution, task.ID)
	}
	if task.State == stateMerged || task.State == stateCancelled {
		delete(st.taskIndex, task.ID)
		delete(st.progress, task.IssueKey)
		return
	}
	ref := s.executionTaskRef(route, binding, task)
	st.taskIndex[task.ID] = ref
	window := st.progress[task.IssueKey]
	if ref.mode != config.NotifyVerbose || (task.State != stateRunning && task.State != stateReviewing) ||
		(window != nil && !window.matches(ref)) {
		delete(st.progress, task.IssueKey)
	} else if window != nil && ref.title != "" {
		window.title = ref.title
	}
}

func (s *Service) executionTaskRef(route config.Route, binding *store.Binding, task *daemonclient.Task) taskRef {
	ref := boundTaskRef(route, binding, task)
	ref.branchHighlight = s.taskBranchHighlight(*task)
	return ref
}

func boundTaskRef(route config.Route, binding *store.Binding, task *daemonclient.Task) taskRef {
	return taskRef{
		taskID:            task.ID,
		revision:          task.Revision,
		issueKey:          task.IssueKey,
		repo:              task.Repo,
		issueNumber:       task.IssueNumber,
		title:             task.Title,
		prURL:             task.PRURL,
		state:             task.State,
		mode:              route.NotifyMode,
		bot:               binding.Bot,
		chatID:            binding.ChatID,
		threadID:          binding.ThreadID,
		rootMessage:       binding.RootMessageID,
		lastAttentionID:   binding.LastAttentionID,
		lastNotifiedState: binding.LastNotifiedState,
		partialDelivery:   task.PartialDelivery != nil,
	}
}

// retryDeferredTasks reconciles deferred tasks: each retry queries the live
// task and runs the same bound-aware processTask (the intake flow may have
// bound the thread meanwhile), only clearing the marker after real work
// succeeded. Promotion-pending keeps the marker; other failures are logged
// and skipped so one bad task never starves unrelated retries. Failures
// never block the event cursor.
func (s *Service) retryDeferredTasks(ctx context.Context, st *nodeState) error {
	nodeID := st.client.ID()
	tasks, err := s.Store.DeferredTasks(ctx, nodeID)
	if err != nil {
		return err
	}
	var firstErr error
	for _, deferredID := range tasks {
		detail, err := st.client.Task(ctx, deferredID)
		if err != nil {
			if isMissingTask(err) {
				// The task is gone; nothing left to reconcile.
				if err := s.Store.ClearDeferredTask(ctx, nodeID, deferredID); err != nil {
					return err
				}
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		err = s.processTask(ctx, st, &detail.Task)
		if isPromotionPending(err) {
			continue // preserve the deferred marker while promotion is pending
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue // keep retrying unrelated deferred tasks
		}
		if err := s.Store.ClearDeferredTask(ctx, nodeID, deferredID); err != nil {
			return err
		}
	}
	return firstErr
}

// hydrateProgressTask lazily indexes a task that progress frames reference
// before any task.updated event arrived (resumed stream without snapshot).
func (s *Service) hydrateProgressTask(ctx context.Context, st *nodeState, id string) error {
	if st.client == nil || id == "" {
		return nil
	}
	detail, err := st.client.Task(ctx, id)
	if err != nil {
		if isMissingTask(err) {
			return nil
		}
		return err
	}
	task := detail.Task
	if !validTask(&task) || !s.ownedByThisNode(st, &task) {
		return nil
	}
	binding, err := s.Store.BindingByIssue(ctx, task.IssueKey)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if binding.DaemonNodeID != st.client.ID() || (binding.TaskID != "" && binding.TaskID != task.ID) {
		return nil
	}
	route, err := s.boundRoute(binding, &task)
	if err != nil {
		return err
	}
	if route == nil {
		return nil
	}
	s.indexTask(st, *route, binding, &task)
	return nil
}

// Metadata can arrive before lazy task hydration or after the live index
// drops a terminal task. Use the binding's persisted scope and phase to
// verify any existing card refresh without a task detail request.
func (s *Service) recordExecutionMetadata(ctx context.Context, st *nodeState, eventID, taskID string, usage executionUsageDelta) error {
	if !usage.valid() || (!hasUsageEvidence(usage.RunUsage) && !usage.Finished) {
		return nil
	}
	ref, indexed := st.taskIndex[taskID]
	if ref.taskID != "" && ref.taskID != taskID {
		return nil
	}
	if ref.taskID == "" {
		ref.taskID = taskID
	}
	if window := st.execution[taskID]; window != nil {
		if !indexed && window.ref.localProgress {
			ref = window.ref
		}
		if window.matches(ref) {
			id, _ := strconv.ParseInt(eventID, 10, 64)
			return s.foldExecutionWindowUsage(ctx, window, ref, eventID, id, usage)
		}
	}
	if !indexed {
		if !hasUsageEvidence(usage.RunUsage) && !usage.Finished {
			return nil
		}
		var err error
		ref, err = s.boundExecutionRef(ctx, st, taskID)
		if err != nil || ref.issueKey == "" {
			return err
		}
		if (usage.TokensIn != nil || usage.TokensOut != nil) &&
			ref.rootMessage == "" && ref.threadID == "" && executionActive(ref.lastNotifiedState) {
			if err := s.restoreDraftExecutionRef(ctx, &ref); err != nil {
				return err
			}
		}
	}
	_, err := s.enqueueExecutionLine(ctx, ref, eventID, "", "", time.Time{}, nil, nil, store.ExecutionNotice{}, nil, nil, usage, nil, nil)
	return err
}

// foldExecutionWindowUsage checkpoints metadata before the stream cursor can
// advance. The next heartbeat carries it without changing the activity cursor.
func (s *Service) foldExecutionWindowUsage(ctx context.Context, window *executionWindow, ref taskRef, eventID string, id int64, usage executionUsageDelta) error {
	card := window.snapshot.IntakeCard
	if !hasUsageEvidence(usage.RunUsage) || id <= card.LastUsageEvent || id < card.LastExecutionEvent ||
		!executionUsageMatchesRun(card, usage) {
		return nil
	}
	updated := store.IntakeCard{RunUsage: maps.Clone(card.RunUsage), LastUsageEvent: id}
	if !upsertExecutionUsage(&updated, usage) {
		return nil
	}
	if err := s.checkpointExecutionUsage(ctx, executionUsageKey(ref), ref, eventID, updated); err != nil {
		return fmt.Errorf("execution heartbeat phase %s: usage checkpoint: %s", ref.state, store.RootReactionPersistenceCause(err))
	}
	card.RunUsage, card.LastUsageEvent, window.dirty = updated.RunUsage, id, true
	return nil
}

// boundExecutionRef supplies only the durable task and recipient scope.
func (s *Service) boundExecutionRef(ctx context.Context, st *nodeState, taskID string) (taskRef, error) {
	if st.client == nil || taskID == "" {
		return taskRef{}, nil
	}
	binding, err := s.Store.BindingByDaemonTask(ctx, st.client.ID(), taskID)
	if isNotFound(err) {
		return taskRef{}, nil
	}
	if err != nil {
		return taskRef{}, err
	}
	repo, number, _ := strings.Cut(binding.IssueKey, "#")
	issueNumber, _ := strconv.Atoi(number)
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok || !strings.EqualFold(strings.TrimSpace(route.Repo), repo) {
		return taskRef{}, nil
	}
	if owner, ok := s.Owners[strings.ToLower(repo)]; ok && (owner == nil || owner.ID() != st.client.ID()) {
		return taskRef{}, nil
	}
	return taskRef{
		taskID: taskID, issueKey: binding.IssueKey, repo: repo, issueNumber: issueNumber, mode: route.NotifyMode,
		bot: binding.Bot, chatID: binding.ChatID, threadID: binding.ThreadID,
		rootMessage: binding.RootMessageID, lastNotifiedState: binding.LastNotifiedState,
	}, nil
}

// Resume from a locally proven card when possible. Only an unknown card with
// actual activity falls through to live task discovery.
func (s *Service) resumeExecutionProgress(ctx context.Context, st *nodeState, eventID string, progress daemonclient.Progress, kind transportNoticeKind, activity, line string, worker *store.ExecutionWorker, detail *executionDetail, usage executionUsageDelta) (bool, error) {
	timedActivity := kind == transportUnknown && !progress.TS.IsZero()
	if !usage.valid() || (!timedActivity && !hasUsageEvidence(usage.RunUsage)) {
		return false, nil
	}
	if window := st.execution[progress.TaskID]; timedActivity && window != nil && window.ref.localProgress {
		return true, s.recordExecutionProgress(ctx, st, window.ref, eventID, progress, activity, usage)
	}
	ref, err := s.boundExecutionRef(ctx, st, progress.TaskID)
	if err != nil || ref.issueKey == "" {
		return false, err
	}
	if ref.mode == config.NotifyQuiet {
		return true, nil
	}
	if timedActivity && ref.rootMessage != "" && executionActive(ref.lastNotifiedState) {
		handled, err := s.resumeExecutionHeartbeat(ctx, st, ref, eventID, progress, activity, usage)
		if handled || err != nil {
			return handled, err
		}
	}
	if !hasUsageEvidence(usage.RunUsage) {
		return false, nil
	}
	ref.localProgress = true
	if kind != transportUnknown {
		err = s.enqueueTransportNotice(ctx, st, ref, eventID, progress, kind, line, worker, detail, usage)
	} else {
		_, err = s.enqueueExecutionLine(ctx, ref, eventID, line, "", progress.TS, worker, detail, store.ExecutionNotice{}, nil, nil, usage, nil, nil)
	}
	if errors.Is(err, errNoBoundExecutionCard) {
		return false, nil
	}
	return true, err
}

func (s *Service) resumeExecutionHeartbeat(ctx context.Context, st *nodeState, ref taskRef, eventID string, progress daemonclient.Progress, activity string, usage executionUsageDelta) (bool, error) {
	latest, err := s.Store.LatestExecutionCardProgress(ctx, executionCardKey(ref.issueKey))
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var snapshot executionSnapshot
	if err := json.Unmarshal(latest.Payload, &snapshot); err != nil {
		return false, err
	}
	proven, err := s.proveBoundExecutionCard(ctx, ref, latest, snapshot)
	if err != nil || !proven {
		if err == nil && hasUsageEvidence(usage.RunUsage) {
			// The ordinary reconnect path preserves usage locally even when
			// the current delivery or topic cannot be proved.
			return true, s.recordExecutionMetadata(ctx, st, eventID, progress.TaskID, usage)
		}
		return false, err
	}
	if err := s.restoreExecutionUsage(ctx, executionUsageKey(ref), ref.taskID, latest.ID, snapshot.IntakeCard); err != nil {
		return false, err
	}
	ref.state, ref.branchHighlight, ref.localProgress = snapshot.IntakeCard.Phase, snapshot.BranchHighlight, true
	if st.execution == nil {
		st.execution = make(map[string]*executionWindow)
	}
	st.execution[ref.taskID] = &executionWindow{ref: ref, baseID: latest.ID, since: s.now(), snapshot: snapshot}
	return true, s.recordExecutionProgress(ctx, st, ref, eventID, progress, activity, usage)
}

// A topic awaiting its root receipt can have an execution card draft. Recover
// its active context only from undispatched rows in the exact binding scope.
func (s *Service) restoreDraftExecutionRef(ctx context.Context, ref *taskRef) error {
	firstAnchor := executionCardKey(ref.issueKey)
	latest, err := s.Store.LatestExecutionCardProgress(ctx, firstAnchor)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var snapshot executionSnapshot
	if err := json.Unmarshal(latest.Payload, &snapshot); err != nil {
		return err
	}
	if ok, err := s.proveDraftExecutionCard(ctx, *ref, latest, snapshot); !ok || err != nil {
		return err
	}
	ref.state = snapshot.IntakeCard.Phase
	ref.branchHighlight = snapshot.BranchHighlight
	return nil
}

func (s *Service) proveDraftExecutionCard(ctx context.Context, ref taskRef, latest store.Outbox, snapshot executionSnapshot) (bool, error) {
	firstAnchor := executionCardKey(ref.issueKey)
	draft := func(row store.Outbox, snapshot executionSnapshot) bool {
		return row.Status == store.OutboxPending &&
			boundExecutionCardScope(ref, row, snapshot) && reusableExecutionCardRow(row, snapshot) &&
			snapshot.IntakeCard.Anchor == firstAnchor && snapshot.Text == ""
	}
	card := snapshot.IntakeCard
	if ref.rootMessage != "" || ref.threadID != "" || !draft(latest, snapshot) ||
		card.Finished || card.WaitingForInput || card.Phase != ref.lastNotifiedState || !executionActive(card.Phase) {
		return false, nil
	}
	if latest.Key == firstAnchor {
		return true, nil
	}
	if !strings.HasPrefix(latest.Key, firstAnchor+"/update/") {
		return false, nil
	}
	anchor, err := s.Store.OutboxItem(ctx, firstAnchor)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var original executionSnapshot
	if err := json.Unmarshal(anchor.Payload, &original); err != nil {
		return false, err
	}
	return draft(anchor, original), nil
}

func (s *Service) recordExecutionRun(ctx context.Context, st *nodeState, eventID, taskID, line string, at time.Time, worker *store.ExecutionWorker, detail *executionDetail, usage executionUsageDelta, run *store.ExecutionRun) error {
	ref, indexed := st.taskIndex[taskID]
	if !indexed {
		return s.recordExecutionMetadata(ctx, st, eventID, taskID, usage)
	}
	if ref.taskID != "" && ref.taskID != taskID {
		return nil
	}
	ref.taskID = taskID
	_, err := s.recordExecutionCheckpoint(ctx, st, ref, eventID, line, at, worker, detail, store.ExecutionNotice{}, run, usage)
	return err
}

func (s *Service) recordTransportNotice(ctx context.Context, st *nodeState, eventID string, progress daemonclient.Progress, kind transportNoticeKind, line string, worker *store.ExecutionWorker, detail *executionDetail, usage executionUsageDelta) error {
	ref, indexed := st.taskIndex[progress.TaskID]
	if !indexed {
		return s.recordExecutionMetadata(ctx, st, eventID, progress.TaskID, usage)
	}
	if ref.taskID != "" && ref.taskID != progress.TaskID {
		return nil
	}
	ref.taskID = progress.TaskID
	return s.enqueueTransportNotice(ctx, st, ref, eventID, progress, kind, line, worker, detail, usage)
}

func (s *Service) enqueueTransportNotice(ctx context.Context, st *nodeState, ref taskRef, eventID string, progress daemonclient.Progress, kind transportNoticeKind, line string, worker *store.ExecutionWorker, detail *executionDetail, usage executionUsageDelta) error {
	notice := executionNoticeIdentity(progress.TaskID, progress.ActorID, progress.Role, progress.RunID)
	key := transportNoticeKey{notice: notice, kind: kind}
	now := s.now()
	for _, last := range st.transport {
		if last.key == key && now.Sub(last.at) < transportNoticeWindow {
			return s.recordExecutionMetadata(ctx, st, eventID, progress.TaskID, usage)
		}
	}
	stored, err := s.recordExecutionCheckpoint(ctx, st, ref, eventID, line, progress.TS, worker, detail, notice, nil, usage)
	if err == nil && stored {
		st.transport[st.transportNext] = recentTransportNotice{key: key, at: now}
		st.transportNext = (st.transportNext + 1) % len(st.transport)
	}
	return err
}

// tickLoop periodically submits a maintenance closure to the coordinator.
func (s *Service) tickLoop(ctx context.Context, work chan nodeWork, every time.Duration, run func(context.Context) error) {
	if every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := s.submit(ctx, work, run); err != nil && ctx.Err() == nil {
			s.logger().Warn("maintenance tick failed", "err", err)
		}
	}
}

// sleep waits for d or ctx cancellation.
func (s *Service) sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *Service) progressFlushEvery() time.Duration { return defaultProgressFlushEvery }
func (s *Service) deferredRetryEvery() time.Duration { return defaultDeferredRetryEvery }

func isPromotionPending(err error) bool { return errors.Is(err, store.ErrPromotionPending) }

// isMissingTask reports terminal 404s so callers can drop instead of retry.
func isMissingTask(err error) bool {
	var apiErr *daemonclient.Error
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusGone
	}
	return false
}
