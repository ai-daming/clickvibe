package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// progressWindow aggregates run.progress frames for one bound task. Verbose
// mode must never forward raw progress lines (design §4): frames fold into a
// periodic ≥45s summary counting unique runs and elapsed time. firstEventID
// gives the flush a stable outbox key so crash replays cannot double-send.
type progressWindow struct {
	taskID       string
	issueKey     string
	repo         string
	issueNumber  int
	bot          string
	chatID       string
	threadID     string
	rootMessage  string
	title        string
	since        time.Time
	firstEventID string
	runs         map[int64]struct{}
	moreRuns     bool
	maxElapsedMS int64
}

// matches reports whether ref still describes the task and delivery scope
// this window was opened for; a scope change must not fold into old frames.
func (w *progressWindow) matches(ref taskRef) bool {
	return w.taskID == ref.taskID &&
		w.bot == ref.bot &&
		w.chatID == ref.chatID &&
		w.threadID == ref.threadID &&
		w.rootMessage == ref.rootMessage
}

// recordProgress folds one run.progress frame into the per-task window.
// Only verbose routes with tasks currently running/reviewing aggregate;
// everything else is ignored without touching the store.
func (s *Service) recordProgress(st *nodeState, eventID string, progress *daemonclient.Progress, ref taskRef) {
	if ref.mode != config.NotifyVerbose {
		return
	}
	if ref.state != stateRunning && ref.state != stateReviewing {
		return
	}
	window := st.progress[ref.issueKey]
	if window != nil && !window.matches(ref) {
		// The binding moved to a different task or delivery scope: start a
		// fresh window instead of folding frames across the boundary.
		window = nil
	}
	if window == nil {
		window = &progressWindow{
			taskID:       ref.taskID,
			issueKey:     ref.issueKey,
			repo:         ref.repo,
			issueNumber:  ref.issueNumber,
			bot:          ref.bot,
			chatID:       ref.chatID,
			threadID:     ref.threadID,
			rootMessage:  ref.rootMessage,
			title:        ref.title,
			since:        s.now(),
			firstEventID: eventID,
			runs:         make(map[int64]struct{}),
		}
		st.progress[ref.issueKey] = window
	} else if ref.title != "" {
		window.title = ref.title
	}
	if progress.Role == "worker" && progress.RunID != 0 {
		// Count only worker-role execution units by unique run id.
		if len(window.runs) < 128 {
			window.runs[progress.RunID] = struct{}{}
		} else if _, counted := window.runs[progress.RunID]; !counted {
			window.moreRuns = true
		}
	}
	if progress.ElapsedMS > window.maxElapsedMS {
		window.maxElapsedMS = progress.ElapsedMS
	}
}

// flushProgressWindows runs on the coordinator tick: every window older than
// the aggregation threshold becomes one grouped summary per task. Windows
// drop after a successful enqueue; failures stay for the next tick while the
// stable outbox key keeps retries idempotent.
func (s *Service) flushProgressWindows(ctx context.Context, st *nodeState) error {
	now := s.now()
	firstErr := s.flushExecutionWindows(ctx, st, now)
	fail := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for issueKey, window := range st.progress {
		if now.Sub(window.since) < defaultProgressAfter {
			continue
		}
		title := oneLine(window.title, 120)
		if title == "" {
			title = window.issueKey
		}
		units := strconv.Itoa(len(window.runs))
		if window.moreRuns {
			units = "至少 " + units
		}
		body := fmt.Sprintf("⏳ 《%s》：本轮已有 %s 个执行单元投入运行，累计约 %d 秒。",
			title, units, window.maxElapsedMS/1000)
		link := "https://github.com/" + window.repo + "/issues/" + strconv.Itoa(window.issueNumber)
		payload := composeOutbound(body, link, nil)
		encoded, err := encodePayload(payload)
		if err != nil {
			fail(err)
			continue
		}
		item := store.Outbox{
			Key:           outboxKey("progress", issueKey, window.firstEventID),
			Bot:           window.bot,
			ChatID:        window.chatID,
			ThreadID:      window.threadID,
			RootMessageID: window.rootMessage,
			IssueKey:      issueKey,
			Payload:       encoded,
		}
		if _, err := s.Store.EnqueueOutbox(ctx, item); err != nil {
			fail(err)
			continue
		}
		delete(st.progress, issueKey)
	}
	return firstErr
}

// A coordinator-owned projection keeps progress frames off the outbox
// read/write path. baseID changes only on a committed snapshot.
type executionWindow struct {
	ref      taskRef
	baseID   int
	since    time.Time
	snapshot executionSnapshot
	dirty    bool
}

func executionRunObservation(run daemonclient.RunLifecycle, event string) *store.ExecutionRun {
	role := activityRole(run.Role)
	if role == "" || run.RunID == 0 {
		return nil
	}
	finished := event == "run.finished"
	at := run.StartedAt
	if finished {
		at = run.FinishedAt
	}
	turn := executionActorTurn(run.ActorID, run.Attempt)
	return &store.ExecutionRun{
		Role: role, ActorID: run.ActorID, RunID: run.RunID, Turn: turn,
		Title:     activityTitle(role, run.Label, turn),
		StartedAt: run.StartedAt, LastObservedAt: at, Finished: finished,
	}
}

func activityRole(role string) string {
	switch role {
	case "lead", "worker", "reviewer":
		return role
	case "review":
		return "reviewer"
	default:
		return ""
	}
}

func activityTitle(role, label string, turn int) string {
	if role == "worker" && label != "" {
		return executionWorkerTitle(label, turn)
	}
	if role == "worker" {
		return ""
	}
	return executionRole(role, 0, "")
}

func (s *Service) recordExecutionCheckpoint(ctx context.Context, st *nodeState, ref taskRef, eventID, line string, at time.Time, worker *store.ExecutionWorker, detail *executionDetail, notice store.ExecutionNotice, run *store.ExecutionRun, usage executionUsageDelta) (bool, error) {
	window := st.execution[ref.taskID]
	enqueued, err := s.enqueueExecutionLine(ctx, ref, eventID, line, "", at, worker, detail, notice, nil, nil, usage, run, window)
	if enqueued {
		delete(st.execution, ref.taskID)
		delete(st.progress, ref.issueKey)
	}
	return enqueued, err
}

func (s *Service) executionProgressWindow(ctx context.Context, st *nodeState, ref taskRef) (*executionWindow, error) {
	if window := st.execution[ref.taskID]; window != nil {
		return window, nil
	}
	window := &executionWindow{ref: ref, since: s.now()}
	latest, err := s.Store.LatestExecutionCardProgress(ctx, executionCardKey(ref.issueKey))
	if err != nil && !isNotFound(err) {
		return nil, err
	}
	if err == nil {
		window.baseID = latest.ID
		if err := json.Unmarshal(latest.Payload, &window.snapshot); err != nil {
			return nil, err
		}
		if card := window.snapshot.IntakeCard; card != nil && window.snapshot.ExecutionTaskID == ref.taskID {
			if err := s.restoreExecutionUsage(ctx, executionUsageKey(ref), ref.taskID, latest.ID, card); err != nil {
				return nil, err
			}
		}
	}
	if st.execution == nil {
		st.execution = make(map[string]*executionWindow)
	}
	st.execution[ref.taskID] = window
	return window, nil
}

func (s *Service) recordExecutionProgress(ctx context.Context, st *nodeState, ref taskRef, eventID string, progress daemonclient.Progress, activity string, usage executionUsageDelta) error {
	if ref.issueKey == "" || ref.taskID != "" && ref.taskID != progress.TaskID {
		return nil
	}
	// Old coordinator callers and legacy fixtures may have indexed a
	// binding before storing the task ID on the reference.
	if ref.taskID == "" {
		ref.taskID = progress.TaskID
	}
	id, err := strconv.ParseInt(eventID, 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	role := activityRole(progress.Role)
	window, err := s.executionProgressWindow(ctx, st, ref)
	if err != nil {
		return fmt.Errorf("execution heartbeat phase %s: card snapshot unavailable: %s", ref.state, store.RootReactionPersistenceCause(err))
	}
	card := window.snapshot.IntakeCard
	turn := executionActorTurn(progress.ActorID, progress.Attempt)
	update := store.ExecutionRun{
		Role: role, ActorID: progress.ActorID, RunID: progress.RunID, Turn: turn,
		Title: activityTitle(role, progress.Label, turn), Activity: activity,
		LastObservedAt: progress.TS, ElapsedMS: progress.ElapsedMS,
	}
	if executionEmptyThinking(update.Activity) {
		update.Activity = ""
	}
	title := executionRole(progress.Role, progress.RunID, progress.Label)
	if progress.Role == "worker" {
		title = executionWorkerTitle(progress.Label, turn)
	}
	line := title + " · " + activity
	worker := executionWorker(progress.Role, progress.RunID, progress.ActorID, turn, progress.Label, title, "running", activity, progress.TS)
	detail := &executionDetail{role: executionGroupRole(progress.Role), actorID: progress.ActorID,
		runID: progress.RunID, title: title, text: activity}
	if card == nil {
		// Keep existing meaningful progress admission for daemons that
		// did not replay the start. Actionless activity can only patch.
		if window.baseID == 0 && update.Activity != "" {
			var run *store.ExecutionRun
			if role != "" && progress.RunID != 0 {
				run = &update
			}
			_, err := s.recordExecutionCheckpoint(ctx, st, ref, eventID, line, progress.TS, worker, detail, store.ExecutionNotice{}, run, usage)
			return err
		}
		if window.baseID == 0 && progress.TS.IsZero() {
			s.recordProgress(st, eventID, &progress, ref)
		}
		return s.recordExecutionMetadata(ctx, st, eventID, progress.TaskID, usage)
	}
	delete(st.progress, ref.issueKey)
	if !window.matches(ref) || id <= max(card.LastExecutionEvent, st.snapshotCursor) || role == "" || progress.RunID <= 0 {
		return nil
	}
	if !executionUsageMatchesRun(card, usage) {
		return nil
	}
	if err := s.foldExecutionWindowUsage(ctx, window, ref, eventID, id, usage); err != nil {
		return err
	}
	known := card.RunUsage[progress.RunID]
	if conflictingRunIdentity(known, usage.RunUsage) {
		return nil
	}
	if worker != nil && reconcileExecutionOutcome(card, *worker, *detail) {
		card.LastExecutionEvent, window.dirty = id, true
		return nil
	}
	if known.Finished {
		return nil
	}
	recovered := false
	if !seedExecutionProgressRun(card, update) {
		if update.ActorID != "" {
			recovered = canRecoverExecutionRun(card, update)
			if !recovered {
				return nil
			}
		} else if activity == "" || !legacyExecutionProgressCanStart(card, update) {
			return nil
		}
	}
	observed := foldExecutionRun(card, update, !recovered)
	if !observed {
		// Untimed legacy commentary can fill grouped history without
		// creating an observation timestamp or extending run liveness.
		if !progress.TS.IsZero() || activity == "" || worker == nil ||
			matchExecutionWorker(card.Workers, *worker).sameRun.RunID != update.RunID {
			return nil
		}
	}
	if activity != "" {
		// Keep the thinking marker in history without replacing a usable
		// action in the worker summary.
		if worker != nil && executionEmptyThinking(activity) {
			match := matchExecutionWorker(card.Workers, *worker)
			if old := match.sameRun.Activity; match.sameRun.RunID == worker.RunID && old != "" && !executionEmptyThinking(old) {
				worker.Activity, worker.UpdatedAt = old, match.sameRun.UpdatedAt
			}
		}
		if !applyExecutionLine(card, line, progress.TS, worker, detail, store.ExecutionNotice{}) && !observed {
			return nil
		}
	} else if recovered && worker != nil {
		updateExecutionWorker(card, *worker)
	}
	syncExecutionWorkerRun(card, update.RunID)
	card.LastExecutionEvent = id
	window.dirty = true
	return nil
}

// A snapshot can skip run.started. Admit a missing actor run from ordered,
// timed progress only when the retained lifecycle evidence permits it.
func canRecoverExecutionRun(card *store.IntakeCard, run store.ExecutionRun) bool {
	if run.RunID <= card.RetiredRunID || run.Turn <= 0 || run.LastObservedAt.IsZero() ||
		run.ElapsedMS < 0 || run.ElapsedMS > int64((1<<63-1)/time.Millisecond) {
		return false
	}
	start := run.LastObservedAt.Add(-time.Duration(run.ElapsedMS) * time.Millisecond)
	follows := func(id int64, turn int, at time.Time) bool {
		return run.RunID > id && run.Turn > turn && run.LastObservedAt.After(at) && !start.Before(at)
	}
	for _, previous := range card.ActiveRuns {
		if run.RunID == previous.RunID || previous.ActorID == run.ActorID &&
			(previous.Role != run.Role || !follows(previous.RunID, previous.Turn, previous.LastObservedAt)) {
			return false
		}
	}
	for _, worker := range card.Workers {
		if run.RunID == worker.RunID || worker.ActorID == run.ActorID &&
			(run.Role != "worker" || !follows(worker.RunID, worker.Turn, worker.UpdatedAt)) {
			return false
		}
	}
	for _, group := range card.Groups {
		if group.RunID == run.RunID {
			if group.Role != run.Role || group.ActorID != "" && group.ActorID != run.ActorID {
				return false
			}
			for _, step := range group.Events {
				head, _, _ := strings.Cut(step.Text, " · ")
				if head == "已完成" || head == "未完成" {
					return false
				}
			}
		} else if group.Role == run.Role && group.ActorID == run.ActorID &&
			!follows(group.RunID, 0, executionGroupLastAt(group)) {
			return false
		}
	}
	return true
}

func reconcileExecutionOutcome(card *store.IntakeCard, worker store.ExecutionWorker, detail executionDetail) bool {
	match := matchExecutionWorker(card.Workers, worker)
	if !match.hasTerminalOutcome(worker.RunID) || match.superseded ||
		(match.duplicate == -1 && (worker.ActorID == "" || card.Workers[match.index].ActorID != "")) {
		return false
	}
	if _, changed := updateExecutionWorker(card, worker); !changed {
		return false
	}
	detail.text = ""
	index := matchExecutionWorker(card.Workers, worker).index
	appendExecutionDetail(card, detail, time.Time{}, card.Workers[index].Title)
	syncExecutionWorkerRun(card, worker.RunID)
	return true
}

func seedExecutionProgressRun(card *store.IntakeCard, run store.ExecutionRun) bool {
	for _, old := range card.ActiveRuns {
		if old.Role == run.Role && old.RunID == run.RunID &&
			(old.ActorID == "" || run.ActorID == "" || old.ActorID == run.ActorID) {
			return !old.Finished
		}
	}
	if run.Role == "worker" {
		match := matchExecutionWorker(card.Workers, store.ExecutionWorker{RunID: run.RunID, ActorID: run.ActorID, Turn: run.Turn})
		if match.superseded || match.sameRun.RunID != run.RunID || match.hasTerminalOutcome(run.RunID) {
			return false
		}
		previous := match.sameRun
		run.Title, run.ActorID, run.Turn = previous.Title, previous.ActorID, previous.Turn
		run.LastObservedAt, run.ElapsedMS, run.Activity = previous.UpdatedAt, 0, previous.Activity
		if executionEmptyThinking(run.Activity) {
			run.Activity = ""
		}
		return foldExecutionRun(card, run, false)
	}
	index := matchExecutionGroup(card.Groups, run.Role, run.ActorID, run.RunID)
	if index < 0 || card.Groups[index].RunID != run.RunID || len(card.Groups[index].Events) == 0 {
		return false
	}
	run.LastObservedAt, run.Activity, run.ElapsedMS = time.Time{}, "", 0
	for _, step := range card.Groups[index].Events {
		if step.At.After(run.LastObservedAt) {
			run.LastObservedAt = step.At
		}
		head, _, _ := strings.Cut(step.Text, " · ")
		switch head {
		case "已完成", "未完成":
			return false
		case "已开始":
			run.StartedAt = step.At
		default:
			if !executionEmptyThinking(step.Text) && step.Notice == (store.ExecutionNotice{}) {
				run.Activity = SanitizeSummary(RedactExecutionPaths(step.Text), 160)
			}
		}
	}
	return foldExecutionRun(card, run, false)
}

func legacyExecutionProgressCanStart(card *store.IntakeCard, run store.ExecutionRun) bool {
	if run.RunID <= card.RetiredRunID || run.ActorID != "" || len(card.ActiveRuns) >= store.ExecutionRunLimit {
		return false
	}
	for _, previous := range card.ActiveRuns {
		if previous.Role == run.Role && run.RunID <= previous.RunID {
			return false
		}
	}
	if run.Role == "worker" {
		match := matchExecutionWorker(card.Workers, store.ExecutionWorker{RunID: run.RunID, ActorID: run.ActorID, Turn: run.Turn})
		return match.index == -1 && !match.superseded
	}
	index := matchExecutionGroup(card.Groups, run.Role, run.ActorID, run.RunID)
	return index == -1 || card.Groups[index].RunID < run.RunID
}

func (window *executionWindow) matches(ref taskRef) bool {
	card := window.snapshot.IntakeCard
	return card != nil && !card.Finished && !card.WaitingForInput && card.CardOnly &&
		executionActive(ref.state) && ref.mode != config.NotifyQuiet &&
		(window.snapshot.ExecutionTaskID == "" || window.snapshot.ExecutionTaskID == ref.taskID) &&
		(card.Phase == "" || card.Phase == ref.state) && window.ref.state == ref.state &&
		window.ref.issueKey == ref.issueKey && window.ref.bot == ref.bot && window.ref.chatID == ref.chatID &&
		window.ref.threadID == ref.threadID && window.ref.rootMessage == ref.rootMessage &&
		(window.snapshot.ReplyTo == "" || window.snapshot.ReplyTo == ref.rootMessage)
}

func (s *Service) flushExecutionWindows(ctx context.Context, st *nodeState, now time.Time) error {
	var firstErr error
	for taskID, window := range st.execution {
		if !window.dirty || now.Sub(window.since) < store.ExecutionHeartbeatInterval {
			continue
		}
		ref, indexed := st.taskIndex[taskID]
		if !indexed && window.ref.localProgress {
			ref = window.ref
		}
		if ref.taskID == "" {
			ref.taskID = taskID
		}
		if !window.matches(ref) {
			delete(st.execution, taskID)
			continue
		}
		window.snapshot.TaskRevision = max(window.snapshot.TaskRevision, ref.revision)
		card := window.snapshot.IntakeCard
		card.Phase = ref.state
		card.Heartbeat = true
		window.snapshot.OutboundPayload = store.OutboundPayload{
			ReplyTo: ref.rootMessage, IntakeCard: card, ExecutionTaskID: ref.taskID,
		}
		// Issue #417: a newer visible topic message below the card makes the
		// coalesced burst open a fresh anchor instead of patching the old
		// message above that conversation. The 45s coalescing window and
		// dispatch cadence are unchanged; the next flush patches the new
		// anchor. The visibility read is handled on its own: a probe failure
		// keeps the window retryable and never falls through to a patch.
		below, err := s.executionCardBelowVisible(ctx, ref, card.Anchor)
		if err != nil {
			window.since = now
			if firstErr == nil {
				firstErr = fmt.Errorf("execution heartbeat phase %s: timeline probe: %s", ref.state, store.RootReactionPersistenceCause(err))
			}
			continue
		}
		resumeBase := ""
		payloadCard := card
		key := fmt.Sprintf("%s/update/%d", card.Anchor, max(card.LastExecutionEvent, card.LastUsageEvent))
		if below {
			// Build the fresh anchor on an isolated copy: the window keeps
			// its working card until the enqueue actually succeeded.
			resumeBase = fmt.Sprintf("%s/resume/%d", executionCardKey(ref.issueKey), window.baseID)
			cloned := cloneExecutionCard(card)
			payloadCard = &cloned
			payloadCard.Anchor, payloadCard.Heartbeat = resumeBase, false
			key = resumeBase
		}
		window.snapshot.OutboundPayload.IntakeCard = payloadCard
		encoded, err := json.Marshal(window.snapshot)
		if err != nil {
			window.since = now
			if firstErr == nil {
				firstErr = fmt.Errorf("execution heartbeat phase %s: snapshot encode: %s", ref.state, store.RootReactionPersistenceCause(err))
			}
			continue
		}
		item := store.Outbox{
			Key: key, IssueKey: ref.issueKey, Bot: ref.bot, ChatID: ref.chatID,
			RootMessageID: ref.rootMessage, ThreadID: ref.threadID, Payload: encoded,
		}
		var nextID int
		if resumeBase != "" {
			// Atomic stale-window, shape and binding validation inside the
			// enqueue; a lost race leaves the window retryable.
			nextID, err = s.Store.EnqueueExecutionResume(ctx, executionCardKey(ref.issueKey), window.baseID, item)
		} else {
			nextID, err = s.Store.EnqueueExecutionHeartbeat(ctx, executionCardKey(ref.issueKey), window.baseID, item)
		}
		if err == nil && nextID == 0 {
			delete(st.execution, taskID)
			continue
		}
		if err == nil {
			if resumeBase != "" {
				// Switch the working card onto the fresh anchor only after
				// the create committed; queued reply continuity fields
				// (steps, revisions) travel inside the same snapshot.
				card.Anchor = resumeBase
			}
			window.baseID, window.since, window.dirty = nextID, now, false
			continue
		}
		window.since = now
		if firstErr == nil {
			firstErr = fmt.Errorf("execution heartbeat phase %s: snapshot enqueue: %s", ref.state, store.RootReactionPersistenceCause(err))
		}
	}
	return firstErr
}
