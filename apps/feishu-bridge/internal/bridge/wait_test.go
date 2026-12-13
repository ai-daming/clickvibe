package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// External-wait fixtures (issue #455). The daemon owns the wait facts; the
// parked overlay travels on the task snapshot exactly as #454 emits it.
var (
	waitFailedAt = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	waitNextAt   = time.Date(2026, 12, 11, 8, 5, 0, 0, time.UTC)
	waitParkAt   = waitFailedAt
)

func parkedWait(attempts int, firstFailed, next time.Time) *daemonclient.ExternalWait {
	return &daemonclient.ExternalWait{
		Phase: stateRunning, Class: "waitable",
		Reason:   "push to remote timed out after 90s",
		Attempts: attempts, FirstFailedAt: firstFailed, NextAttemptAt: next,
	}
}

func parkedWaitTask(revision int64, attempts int, phase string) daemonclient.Task {
	task := testTask(stateQueued)
	task.Revision = revision
	task.UpdatedAt = waitParkAt
	task.ExternalWait = parkedWait(attempts, waitFailedAt, waitNextAt)
	if phase != "" {
		task.ExternalWait.Phase = phase
	}
	return task
}

// waitNode builds the coordinator state the direct handleEvent tests use.
func waitNode(client *daemonclient.Client) *nodeState {
	return &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
}

// sendTaskUpdated feeds one task.updated frame straight into the handler.
func sendTaskUpdated(t *testing.T, svc *Service, node *nodeState, id string, task daemonclient.Task) {
	t.Helper()
	data, err := json.Marshal(daemonclient.TaskUpdated{Task: task})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.handleEvent(t.Context(), node, daemonclient.Event{ID: id, Type: "task.updated", Data: data}); err != nil {
		t.Fatal(err)
	}
}

// latestWaitCard fetches the newest execution card snapshot for testIssue.
func latestWaitCard(t *testing.T, st *store.Store) (store.Outbox, store.OutboundPayload) {
	t.Helper()
	item, err := st.LatestExecutionCardProgress(t.Context(), executionCardKey(testIssue))
	if err != nil {
		t.Fatalf("latest execution card: %v", err)
	}
	return item, decodePayload(t, item)
}

// waitHarness seeds a bound topic whose task t1 is currently running, so a
// park event patches a live open card.
func waitHarness(t *testing.T, mode string) (*Service, *store.Store, *mockDaemon, *nodeState) {
	t.Helper()
	svc, st := newTestService(t, testRoute(mode))
	daemon := newMockDaemon()
	t.Cleanup(daemon.close)
	client := daemon.roundTripperClient()
	svc.Owners[testRepo] = client
	seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	return svc, st, daemon, waitNode(client)
}

// startRunningCard seeds the live open running card a park will patch:
// the task.updated frame indexes the task, the run.started frame creates
// the anchor card.
func startRunningCard(t *testing.T, svc *Service, node *nodeState, revision int64) {
	t.Helper()
	running := testTask(stateRunning)
	running.Revision = revision
	running.UpdatedAt = waitFailedAt.Add(-time.Minute)
	sendTaskUpdated(t, svc, node, fmt.Sprintf("task-running-%d", revision), running)
	sendWaitEvent(t, svc, node, fmt.Sprintf("run-started-%d", revision), "run.started", daemonclient.RunLifecycle{
		RunID: 42, TaskID: "t1", Role: "lead", Status: "running", StartedAt: running.UpdatedAt,
	})
}

func TestExternalWaitOverlayKeepsCardOpen(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)

	parked := parkedWaitTask(11, 1, stateRunning)
	parked.UpdatedAt = waitFailedAt
	sendTaskUpdated(t, svc, node, "21", parked)

	item, payload := latestWaitCard(t, st)
	card := payload.IntakeCard
	if item.Key != executionCardKey(testIssue)+"/update/state/queued/11" {
		t.Fatalf("parked overlay must patch the open card, key=%s", item.Key)
	}
	if card.Finished || card.WaitingForInput || card.ReplyCard {
		t.Fatalf("parked overlay must keep the card open: %+v", card)
	}
	if card.Phase != stateQueued {
		t.Fatalf("parked overlay phase = %q", card.Phase)
	}
	if card.WaitSummary == "" || !strings.Contains(card.WaitSummary, "自动等待中：push to remote timed out after 90s") ||
		!strings.Contains(card.WaitSummary, "第 1 次") || !strings.Contains(card.WaitSummary, "下次 16:05（北京时间）") {
		t.Fatalf("wait summary missing: %q", card.WaitSummary)
	}
	if !card.WaitSince.Equal(waitFailedAt) {
		t.Fatalf("wait since = %v, want %v", card.WaitSince, waitFailedAt)
	}
	// No @-to-do and no lifecycle notification row: the park is progress.
	for _, key := range pendingKeys(t, st) {
		if strings.HasPrefix(key, "notify:") {
			t.Fatalf("parked overlay queued a notification row: %s", key)
		}
	}
	if payload.MentionOpenIDs != nil {
		t.Fatalf("parked overlay carries mentions: %v", payload.MentionOpenIDs)
	}
	// The root reaction stays the executing emoji (queued maps to in-flight).
	if emoji, ok := desiredReaction(t, st, testBot, "omroot_7"); !ok || emoji != reactionInFlight {
		t.Fatalf("root reaction = %q ok=%v, want %q", emoji, ok, reactionInFlight)
	}
}

func TestExternalWaitOverlayMergingPhasePreservesMergeContext(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	// A card already carrying merge lifecycle context, then the merge-park.
	merging := testTask(stateMerging)
	merging.Revision = 10
	merging.UpdatedAt = waitFailedAt.Add(-time.Minute)
	sendTaskUpdated(t, svc, node, "30", merging)
	sendWaitEvent(t, svc, node, "run-started-merging", "run.started", daemonclient.RunLifecycle{
		RunID: 42, TaskID: "t1", Role: "lead", Status: "running", StartedAt: merging.UpdatedAt,
	})

	parked := parkedWaitTask(11, 2, stateMerging)
	sendTaskUpdated(t, svc, node, "31", parked)

	_, payload := latestWaitCard(t, st)
	card := payload.IntakeCard
	found := false
	for _, step := range card.ExecutionSteps {
		if step.Text == "合并交付阶段等待外部恢复" {
			found = true
		}
	}
	if !found {
		t.Fatalf("merge-phase wait lost its lifecycle step: %+v", card.ExecutionSteps)
	}
	if !strings.Contains(card.WaitSummary, "第 2 次") {
		t.Fatalf("wait summary lost the attempt count: %q", card.WaitSummary)
	}
}

func TestExternalWaitReParkAndRetryNowUpdateSummary(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)
	sendTaskUpdated(t, svc, node, "40", parkedWaitTask(11, 1, stateRunning))
	_, firstCard := latestWaitCard(t, st)
	anchor := firstCard.IntakeCard.Anchor

	// A consecutive failure re-parks with escalated attempts: the same card
	// is patched, never duplicated.
	sendTaskUpdated(t, svc, node, "41", parkedWaitTask(12, 2, stateRunning))
	_, payload := latestWaitCard(t, st)
	if payload.IntakeCard.Anchor != anchor {
		t.Fatalf("re-park moved the card anchor: %s vs %s", payload.IntakeCard.Anchor, anchor)
	}
	if !strings.Contains(payload.IntakeCard.WaitSummary, "第 2 次") {
		t.Fatalf("re-park summary = %q", payload.IntakeCard.WaitSummary)
	}

	// retry-now advances next_attempt_at on the still-parked overlay: the
	// summary updates and nothing may look like a resumption.
	retried := parkedWaitTask(13, 2, stateRunning)
	retried.ExternalWait.NextAttemptAt = waitNextAt.Add(2 * time.Minute)
	sendTaskUpdated(t, svc, node, "42", retried)
	_, payload = latestWaitCard(t, st)
	if payload.IntakeCard.Anchor != anchor {
		t.Fatalf("retry-now moved the card anchor: %s", payload.IntakeCard.Anchor)
	}
	if !strings.Contains(payload.IntakeCard.WaitSummary, "16:07（北京时间）") {
		t.Fatalf("retry-now summary = %q", payload.IntakeCard.WaitSummary)
	}
}

func TestExternalWaitResumeUpdatesOriginalCard(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)
	sendTaskUpdated(t, svc, node, "50", parkedWaitTask(11, 1, stateRunning))
	_, parkedCard := latestWaitCard(t, st)

	// Admission out of the park: same card, one auto-resume line, no
	// separate message.
	resumed := testTask(stateRunning)
	resumed.Revision = 12
	resumed.UpdatedAt = waitFailedAt.Add(65 * time.Minute)
	sendTaskUpdated(t, svc, node, "51", resumed)

	_, payload := latestWaitCard(t, st)
	card := payload.IntakeCard
	if card.Anchor != parkedCard.IntakeCard.Anchor {
		t.Fatalf("resumption must update the original open card: %s vs %s", card.Anchor, parkedCard.IntakeCard.Anchor)
	}
	if card.Finished || card.WaitSummary != "" || !card.WaitSince.IsZero() {
		t.Fatalf("resumption must clear the wait overlay: %+v", card)
	}
	var resumeSteps []string
	for _, step := range card.ExecutionSteps {
		resumeSteps = append(resumeSteps, step.Text)
	}
	if !slices.Contains(resumeSteps, "已自动恢复，等待 65 分钟") {
		t.Fatalf("auto-resume step missing: %v", resumeSteps)
	}
	if slices.Contains(resumeSteps, "开始开发") {
		t.Fatalf("auto-resume must add exactly one line, got %v", resumeSteps)
	}
	// No separate Feishu text for the resumption.
	for _, key := range pendingKeys(t, st) {
		if strings.HasPrefix(key, "notify:") || strings.HasPrefix(key, "hint:") {
			t.Fatalf("resumption queued a separate message: %s", key)
		}
	}
}

func TestOrdinaryQueuedStillClosesCard(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)
	queued := testTask(stateQueued) // no overlay
	queued.Revision = 11
	sendTaskUpdated(t, svc, node, "61", queued)
	item, payload := latestWaitCard(t, st)
	if !payload.IntakeCard.Finished || payload.IntakeCard.WaitSummary != "" {
		t.Fatalf("ordinary queued must close the card without a wait summary: %+v", payload.IntakeCard)
	}
	if item.Key != executionCardKey(testIssue)+"/update/state/queued/11" {
		t.Fatalf("ordinary queued key = %s", item.Key)
	}
}

func TestExternalWaitTerminalAndStaleFramesNeverResume(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)
	sendTaskUpdated(t, svc, node, "70", parkedWaitTask(11, 1, stateRunning))
	_, parkedCard := latestWaitCard(t, st)

	// Cancel during the wait: the card closes as cancelled, with no
	// auto-resume line and no wait summary left behind.
	cancelled := testTask(stateCancelled)
	cancelled.Revision = 12
	cancelled.UpdatedAt = waitFailedAt.Add(10 * time.Minute)
	sendTaskUpdated(t, svc, node, "71", cancelled)
	item, payload := latestWaitCard(t, st)
	if payload.IntakeCard.Anchor != parkedCard.IntakeCard.Anchor || !payload.IntakeCard.Finished {
		t.Fatalf("cancellation must close the parked card in place: %s %s", item.Key, payload.IntakeCard.Anchor)
	}
	if payload.IntakeCard.WaitSummary != "" || !payload.IntakeCard.WaitSince.IsZero() {
		t.Fatalf("cancelled card kept the wait overlay: %+v", payload.IntakeCard)
	}
	for _, step := range payload.IntakeCard.ExecutionSteps {
		if strings.Contains(step.Text, "已自动恢复") {
			t.Fatalf("terminal state mislabeled as auto-recovery: %+v", payload.IntakeCard.ExecutionSteps)
		}
	}

	// A stale parked frame older than what was already applied is dropped.
	sendTaskUpdated(t, svc, node, "72", parkedWaitTask(11, 1, stateRunning))
	if latest, _ := latestWaitCard(t, st); latest.ID != item.ID {
		t.Fatal("stale parked frame created a new snapshot")
	}
}

func TestExternalWaitOverlayQuietRouteSilent(t *testing.T) {
	svc, st, _, node := waitHarness(t, "quiet")
	sendTaskUpdated(t, svc, node, "80", parkedWaitTask(11, 1, stateRunning))
	for _, key := range pendingKeys(t, st) {
		if strings.HasPrefix(key, "execution-card:") {
			t.Fatalf("quiet route produced a card: %s", key)
		}
	}
}

// --- task.wait_notice ---

func waitNotice(attempts int, next *time.Time) daemonclient.WaitNotice {
	return daemonclient.WaitNotice{
		TaskID: "t1", Phase: stateRunning, Class: "waitable",
		Reason:   "push to remote timed out after 90s",
		Attempts: attempts, FirstFailedAt: waitFailedAt, NextAttemptAt: next,
	}
}

func sendWaitEvent(t *testing.T, svc *Service, node *nodeState, id, kind string, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.handleEvent(t.Context(), node, daemonclient.Event{ID: id, Type: kind, Data: data}); err != nil {
		t.Fatal(err)
	}
}

func TestWaitNoticeRendersOncePerEpisode(t *testing.T) {
	svc, st, daemon, node := waitHarness(t, "compact")
	daemon.setTask(parkedWaitTask(11, 3, stateRunning), nil)
	// Render time is fixed 65 minutes after the episode's first failure.
	svc.Now = func() time.Time { return waitFailedAt.Add(65 * time.Minute) }
	next := waitNextAt
	sendWaitEvent(t, svc, node, "90", "task.wait_notice", waitNotice(3, &next))

	key := waitNoticeKey(testIssue, "t1", waitFailedAt)
	item, err := st.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatalf("wait notice row: %v", err)
	}
	payload := decodePayload(t, item)
	text := payload.Text
	for _, want := range []string{
		"Issue #7", "1 小时 5 分钟", "第 3 次", "push to remote timed out after 90s",
		"16:05（北京时间）", "不需要操作，恢复后自动继续",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("notice text %q missing %q", text, want)
		}
	}
	if len(payload.MentionOpenIDs) != 0 {
		t.Fatalf("informational notice must not mention anyone: %v", payload.MentionOpenIDs)
	}
	// Replay of the same episode collapses onto the same row.
	sendWaitEvent(t, svc, node, "90", "task.wait_notice", waitNotice(3, &next))
	if _, err := st.OutboxItem(t.Context(), key); err != nil {
		t.Fatalf("notice row vanished: %v", err)
	}
	if n := countKeys(t, st, "wait-notice:"); n != 1 {
		t.Fatalf("episode replays produced %d notice rows", n)
	}
}

func TestWaitNoticeInFlightAttemptHasNoSchedule(t *testing.T) {
	svc, st, daemon, node := waitHarness(t, "compact")
	daemon.setTask(parkedWaitTask(11, 4, stateRunning), nil)
	svc.Now = func() time.Time { return waitFailedAt.Add(2 * time.Hour) }
	sendWaitEvent(t, svc, node, "91", "task.wait_notice", waitNotice(4, nil))
	text := outboxText(t, st, waitNoticeKey(testIssue, "t1", waitFailedAt))
	if !strings.Contains(text, "当前尝试进行中，暂无计划时间") {
		t.Fatalf("in-flight attempt must say so truthfully: %q", text)
	}
	if strings.Contains(text, "下次尝试：") && strings.Contains(text, "（北京时间）") &&
		!strings.Contains(text, "暂无计划时间") {
		t.Fatalf("in-flight notice invented a schedule: %q", text)
	}
	if !strings.Contains(text, "2 小时") {
		t.Fatalf("elapsed wait missing: %q", text)
	}
}

func TestWaitNoticeSuppressedAfterEpisodeEnded(t *testing.T) {
	svc, st, daemon, node := waitHarness(t, "compact")
	daemon.setTask(parkedWaitTask(11, 3, stateRunning), nil)
	svc.Now = func() time.Time { return waitFailedAt.Add(65 * time.Minute) }
	// The authoritative live read proves the episode ended: no notice.
	merged := testTask(stateMerged)
	daemon.setTask(merged, nil)
	sendWaitEvent(t, svc, node, "92", "task.wait_notice", waitNotice(3, &waitNextAt))
	if n := countKeys(t, st, "wait-notice:"); n != 0 {
		t.Fatalf("ended episode still delivered %d notices", n)
	}
	// An unavailable live read is not evidence either way: the notice stays
	// eligible and the read failure propagates so the cursor never advances
	// past an undecided delivery.
	reads := 0
	node.client = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				reads++
				rec := httptest.NewRecorder()
				writeJSON(rec, http.StatusServiceUnavailable, errBody("unavailable", "read unavailable"))
				return rec.Result(), nil
			}
			return daemon.transport(nil)(r)
		}),
	})
	// A repeated read failure never holds the cursor: the durable row and
	// its dispatch gate take responsibility.
	err := svc.handleEvent(t.Context(), node, daemonclient.Event{ID: "93", Type: "task.wait_notice",
		Data: mustJSON(t, waitNotice(3, &waitNextAt))})
	if err != nil || reads != 1 {
		t.Fatalf("undecided wait notice must not hold the cursor: err=%v reads=%d", err, reads)
	}
	item, err := st.OutboxItem(t.Context(), waitNoticeKey(testIssue, "t1", waitFailedAt))
	if err != nil {
		t.Fatalf("undecided evidence must still enqueue the responsible row: %v", err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil || payload.WaitNotice == nil ||
		payload.WaitNotice.NodeID != testNode || payload.WaitNotice.TaskID != "t1" ||
		payload.WaitNotice.EpisodeStartedAt != waitFailedAt.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("wait notice journal missing: %+v err=%v", payload.WaitNotice, err)
	}
}

func TestWaitNoticeUnboundAndMalformedFramesSkipped(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	// No binding for the task id in the payload.
	notice := waitNotice(3, &waitNextAt)
	notice.TaskID = "t-other"
	sendWaitEvent(t, svc, node, "94", "task.wait_notice", notice)
	// Malformed payloads are dropped without failing the stream.
	sendWaitEvent(t, svc, node, "95", "task.wait_notice", map[string]any{"task_id": 42})
	sendWaitEvent(t, svc, node, "96", "task.wait_needs_human", map[string]any{"group": ""})
	if n := countKeys(t, st, "wait-"); n != 0 {
		t.Fatalf("unbound/malformed wait frames queued rows: %v", pendingKeys(t, st))
	}
}

// --- task.wait_needs_human / task.wait_needs_human_members ---

func waitGroup(group, cause string, members ...daemonclient.WaitGroupMember) daemonclient.WaitNeedsHuman {
	return daemonclient.WaitNeedsHuman{Group: group, Class: "needs_human", Cause: cause, Members: members}
}

func waitMember(taskID string) daemonclient.WaitGroupMember {
	return daemonclient.WaitGroupMember{TaskID: taskID, Phase: stateRunning, Reason: "authentication failed"}
}

func TestWaitNeedsHumanScopedPerRoute(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	// A second task bound to another route (different bot/chat).
	ext := externalRoute()
	svc.Config.Routes = append(svc.Config.Routes, ext)
	if _, err := st.ReserveExternalBinding(t.Context(), store.Binding{
		IssueKey: "ai-daming/clickvibe#455", TaskID: "t2", DaemonNodeID: testNode,
		Bot: ext.Bot, ChatID: ext.ChatID, RootMessageID: "om_ext_root", ThreadID: "ot_ext",
	}, store.Outbox{Key: "root:ai-daming/clickvibe#455", Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}
	sendWaitEvent(t, svc, node, "100", "task.wait_needs_human",
		waitGroup("g1", "credential", waitMember("t1"), waitMember("t2")))

	own := outboxText(t, st, waitGroupKey("g1", "100", testBot, testChat))
	if !strings.Contains(own, "凭据失效") || !strings.Contains(own, "#7") || strings.Contains(own, "#455") {
		t.Fatalf("own-route notice leaked or lost content: %q", own)
	}
	if !slicesContains(decodeMentions(t, st, waitGroupKey("g1", "100", testBot, testChat)), testApprover) {
		t.Fatalf("own-route notice missed its approver mention")
	}
	other := outboxText(t, st, waitGroupKey("g1", "100", ext.Bot, ext.ChatID))
	if !strings.Contains(other, "#455") || strings.Contains(other, "#7") {
		t.Fatalf("other-route notice leaked across routes: %q", other)
	}
	if n := countKeys(t, st, "wait-group:"); n != 2 {
		t.Fatalf("group notice rows = %d, want exactly one per route", n)
	}
	group, err := st.WaitCauseGroup(t.Context(), waitGroupStateKey(testNode, "g1"))
	if err != nil || len(group.Members) != 2 || group.CreationEvent != "100" {
		t.Fatalf("group state = %+v err=%v", group, err)
	}
}

func TestWaitNeedsHumanReplayJoinAndOneNotice(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	bindSameChatTask(t, st, "t2", "1b-coach/mr-1b#9", "omroot_9", "ot_thread_9")
	sendWaitEvent(t, svc, node, "110", "task.wait_needs_human",
		waitGroup("g2", "certificate", waitMember("t1")))
	key := waitGroupKey("g2", "110", testBot, testChat)
	before := outboxText(t, st, key)

	// A member joins before the notice dispatched: the single notice is
	// re-rendered with the full current membership, never duplicated.
	sendWaitEvent(t, svc, node, "111", "task.wait_needs_human_members",
		waitGroup("g2", "certificate", waitMember("t1"), waitMember("t2")))
	after := outboxText(t, st, key)
	if !strings.Contains(after, "（共 2 个）") || after == before {
		t.Fatalf("membership join did not re-render the pending notice: %q", after)
	}
	if n := countKeys(t, st, "wait-group:"); n != 1 {
		t.Fatalf("join produced extra rows: %v", pendingKeys(t, st))
	}
	// An identical members redelivery (same event id, same full membership)
	// re-renders to the same payload: replays never churn the notice.
	sendWaitEvent(t, svc, node, "111", "task.wait_needs_human_members",
		waitGroup("g2", "certificate", waitMember("t1"), waitMember("t2")))
	if again := outboxText(t, st, key); again != after {
		t.Fatalf("members replay rewrote the notice: %q", again)
	}
	// The creation event replays only in stream order, never after later
	// members events; a same-order creation+members sequence stays one row.
	sendWaitEvent(t, svc, node, "112", "task.wait_needs_human",
		waitGroup("g2", "certificate", waitMember("t1")))
	if n := countKeys(t, st, "wait-group:"); n != 1 {
		t.Fatalf("replays produced extra rows: %v", pendingKeys(t, st))
	}
}

func TestWaitNeedsHumanDeliveredJoinDoesNotResend(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	bindSameChatTask(t, st, "t2", "1b-coach/mr-1b#9", "omroot_9", "ot_thread_9")
	sendWaitEvent(t, svc, node, "120", "task.wait_needs_human",
		waitGroup("g3", "proxy-auth", waitMember("t1")))
	key := waitGroupKey("g3", "120", testBot, testChat)
	// The notice dispatched: a Feishu plain text can no longer be edited.
	if err := st.CompleteOutbox(t.Context(), key, "om_delivered_1", ""); err != nil {
		t.Fatal(err)
	}
	sent := outboxText(t, st, key)
	sendWaitEvent(t, svc, node, "121", "task.wait_needs_human_members",
		waitGroup("g3", "proxy-auth", waitMember("t1"), waitMember("t2")))
	if now := outboxText(t, st, key); now != sent {
		t.Fatalf("delivered notice was rewritten: %q", now)
	}
	if n := countKeys(t, st, "wait-group:"); n != 0 {
		t.Fatalf("delivered join resent a notice: %v", pendingKeys(t, st))
	}
}

func TestWaitNeedsHumanDisbandAndRecreation(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	sendWaitEvent(t, svc, node, "130", "task.wait_needs_human",
		waitGroup("g4", "certificate", waitMember("t1")))
	key := waitGroupKey("g4", "130", testBot, testChat)

	// Disband before dispatch: the pending notice is cancelled silently and
	// the group forgotten.
	sendWaitEvent(t, svc, node, "131", "task.wait_needs_human_members", waitGroup("g4", "certificate"))
	if _, err := st.OutboxItem(t.Context(), key); err != nil {
		t.Fatalf("cancelled row must stay inspectable: %v", err)
	}
	item, _ := st.OutboxItem(t.Context(), key)
	if item.Status != store.OutboxSent || item.MessageID != "" {
		t.Fatalf("disband did not silently complete the pending notice: %+v", item)
	}
	if _, err := st.WaitCauseGroup(t.Context(), waitGroupStateKey(testNode, "g4")); !isNotFound(err) {
		t.Fatalf("disband kept the group state: %v", err)
	}
	// A genuine later re-creation notices again under its own identity.
	sendWaitEvent(t, svc, node, "132", "task.wait_needs_human",
		waitGroup("g4", "certificate", waitMember("t1")))
	reborn := outboxText(t, st, waitGroupKey("g4", "132", testBot, testChat))
	if !strings.Contains(reborn, "证书") {
		t.Fatalf("re-created group lost its notice: %q", reborn)
	}
}

func TestWaitNeedsHumanDegradesWithoutApprovers(t *testing.T) {
	route := testRoute("compact")
	route.MergeApprovers = nil
	svc, st := newTestService(t, route)
	daemon := newMockDaemon()
	t.Cleanup(daemon.close)
	client := daemon.roundTripperClient()
	svc.Owners[testRepo] = client
	seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	sendWaitEvent(t, svc, waitNode(client), "140", "task.wait_needs_human",
		waitGroup("g5", "needs-human:/etc/clickvibe/gh", waitMember("t1")))
	text := outboxText(t, st, waitGroupKey("g5", "140", testBot, testChat))
	if !strings.Contains(text, "需要人工修复") || !strings.Contains(text, "#7") {
		t.Fatalf("degraded notice lost content: %q", text)
	}
	if mentions := decodeMentions(t, st, waitGroupKey("g5", "140", testBot, testChat)); len(mentions) != 0 {
		t.Fatalf("no approvers configured, yet mentions = %v", mentions)
	}
}

// bindSameChatTask binds a second task into the same bot/chat route with
// its own topic, the way a second issue's thread exists side by side.
func bindSameChatTask(t *testing.T, st *store.Store, taskID, issueKey, root, thread string) {
	t.Helper()
	if _, err := st.ReserveExternalBinding(t.Context(), store.Binding{
		IssueKey: issueKey, TaskID: taskID, DaemonNodeID: testNode,
		Bot: testBot, ChatID: testChat, RootMessageID: root, ThreadID: thread,
	}, store.Outbox{Key: "root:" + issueKey, Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}
}

func decodeMentions(t *testing.T, st *store.Store, key string) []string {
	t.Helper()
	item, err := st.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatalf("outbox %s: %v", key, err)
	}
	return decodePayload(t, item).MentionOpenIDs
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// --- inbound waiting routing ---

func waitInboundHarness(t *testing.T, attempts int) (*Service, *store.Store, *mockDaemon) {
	t.Helper()
	svc, st, daemon, _ := waitHarness(t, "compact")
	parked := parkedWaitTask(11, attempts, stateRunning)
	daemon.setTask(parked, nil)
	// The integrated daemon's detail marker is the capability signal for
	// the wait cancel.
	daemon.setEpisode("t1", &daemonclient.ExternalWaitEpisode{FirstFailedAt: waitFailedAt})
	return svc, st, daemon
}

// waitNoticeKey mirrors the production delivery identity: node-scoped,
// full nanosecond episode precision.
func waitNoticeKey(issueKey, taskID string, firstFailed time.Time) string {
	return outboxKey("wait-notice", issueKey, testNode, taskID,
		strconv.FormatInt(firstFailed.UnixNano(), 10))
}

// waitGroupKey mirrors the production delivery identity: node, group,
// creation event, route.
func waitGroupKey(group, creation, bot, chat string) string {
	return waitGroupKeyForNode(testNode, group, creation, bot, chat)
}

func waitGroupKeyForNode(node, group, creation, bot, chat string) string {
	return outboxKey("wait-group", node, group, creation, bot, chat)
}

// taskEnvelope shapes a mutation result the way the daemon does: the flat
// task object inside the {"task": ...} envelope.
func taskEnvelope(t *testing.T, task daemonclient.Task) map[string]any {
	t.Helper()
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	var flat map[string]any
	if err := json.Unmarshal(data, &flat); err != nil {
		t.Fatal(err)
	}
	return flat
}

func TestWaitPlainTextSubmitsRetryNowOnce(t *testing.T) {
	svc, st, daemon := waitInboundHarness(t, 3)
	daemon.setMutationResult(taskEnvelope(t, parkedWaitTask(11, 3, stateRunning)))

	deliver(t, svc, testOther, "快点重试")
	if calls := daemon.countMutations("/actions/retry_now"); calls != 1 {
		t.Fatalf("retry_now calls = %d, want exactly 1", calls)
	}
	call := daemon.recorded()[0]
	if call.Key == "" {
		t.Fatal("retry_now must carry the durable idempotency key")
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(call.Body), &body); err != nil || body.Text != "" {
		t.Fatalf("retry_now body = %q err=%v", call.Body, err)
	}
	text := outboxText(t, st, testActKey)
	if !strings.Contains(text, "已收到，已把下次尝试提前到当前") || !strings.Contains(text, "第 3 次") {
		t.Fatalf("retry ack = %q", text)
	}

	// Redelivery of the same message replays the durable plan: no second POST.
	deliver(t, svc, testOther, "快点重试")
	if calls := daemon.countMutations("/actions/retry_now"); calls != 1 {
		t.Fatalf("redelivery re-submitted retry_now: %d calls", calls)
	}
	// A different message from another member submits its own retry under
	// its own idempotency key.
	daemon.setMutationResult(map[string]any{})
	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_2", SenderOpenID: testRequester, Text: "麻烦再试一次", CreatedAt: testMsgAt,
	}
	if handled, err := svc.HandleMessage(t.Context(), msg); err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if calls := daemon.countMutations("/actions/retry_now"); calls != 2 {
		t.Fatalf("second message did not submit retry_now: %d calls", calls)
	}
}

func TestWaitLegacyResponseStillAcknowledges(t *testing.T) {
	svc, st, daemon := waitInboundHarness(t, 2)
	// An older daemon returns an empty envelope: no attempts claim, but the
	// ack stays honest.
	daemon.setMutationResult(map[string]any{})
	deliver(t, svc, testOther, "再试")
	if calls := daemon.countMutations("/actions/retry_now"); calls != 1 {
		t.Fatalf("retry_now calls = %d", calls)
	}
	text := outboxText(t, st, testActKey)
	if !strings.Contains(text, "已收到，已把下次尝试提前到当前") || strings.Contains(text, "第") {
		t.Fatalf("legacy response must not invent attempt counts: %q", text)
	}
}

func TestWaitRefusedRetryNamesThePhase(t *testing.T) {
	svc, st, daemon := waitInboundHarness(t, 2)
	daemon.setFailure("/actions/retry_now", 409)
	deliver(t, svc, testOther, "再试")
	text := outboxText(t, st, testActKey)
	if !strings.HasPrefix(text, "") || !strings.Contains(text, "立即重试未生效") ||
		!strings.Contains(text, "conflict") || strings.Contains(text, "/resume") {
		t.Fatalf("refused retry notice = %q", text)
	}
	if len(daemon.recorded()) != 1 {
		t.Fatalf("refused retry must not retry the write: %+v", daemon.recorded())
	}
}

func TestWaitSlashCommandsRefusedWithoutResume(t *testing.T) {
	svc, st, daemon := waitInboundHarness(t, 1)
	for _, text := range []string{"/resume", "/resume --confirm", "/reply 继续", "/steer 看看", "/cancel?", "/unknown"} {
		deliver(t, svc, testApprover, text)
		hint := outboxText(t, st, outboxKey("hint", testIssue, "slash-invalid", testMsgID))
		if strings.Contains(strings.ReplaceAll(hint, "/cancel 取消任务", ""), "/") &&
			strings.Contains(strings.ReplaceAll(hint, "/cancel", ""), "/") {
			t.Fatalf("wait guidance offered a command: %q", hint)
		}
		if hasPlainResume(hint) {
			t.Fatalf("wait guidance offered /resume: %q", hint)
		}
		if len(daemon.recorded()) != 0 {
			t.Fatalf("refused command wrote %v", daemon.recorded())
		}
	}
	// The approver-visible refusal still names the only valid command.
	deliver(t, svc, testApprover, "/resume")
	hint := outboxText(t, st, outboxKey("hint", testIssue, "slash-invalid", testMsgID))
	if !strings.Contains(hint, "/cancel") {
		t.Fatalf("wait refusal must name /cancel: %q", hint)
	}
}

func TestWaitCancelAuthorization(t *testing.T) {
	t.Run("approver cancels", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		daemon.setMutationResult(map[string]any{"task": testTask(stateCancelled)})
		deliver(t, svc, testApprover, "/cancel")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/cancel") {
			t.Fatalf("cancel calls = %+v", calls)
		}
		if calls[0].Key == "" {
			t.Fatal("cancel must carry the durable idempotency key")
		}
		// The atomic episode identity observed at admission travels in the
		// body and survives the plan journal.
		var body struct {
			WaitFirstFailedAt string `json:"wait_first_failed_at"`
		}
		if err := json.Unmarshal([]byte(calls[0].Body), &body); err != nil ||
			body.WaitFirstFailedAt != waitFailedAt.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("cancel body lost the bound episode identity: %q err=%v", calls[0].Body, err)
		}
		if text := outboxText(t, st, testActKey); !strings.Contains(text, "已接受取消指令") {
			t.Fatalf("cancel ack = %q", text)
		}
	})
	t.Run("older daemon refuses unguarded cancel", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		daemon.setEpisode("t1", nil) // older-daemon wire: no episode marker
		deliver(t, svc, testApprover, "/cancel")
		if len(daemon.recorded()) != 0 {
			t.Fatalf("older daemon cancel wrote %v", daemon.recorded())
		}
		text := outboxText(t, st, outboxKey("hint", testIssue, "cancel-wait-unsupported", testMsgID))
		if !strings.Contains(text, "不支持在话题内取消") || strings.Contains(text, "/cancel") ||
			hasPlainResume(text) {
			t.Fatalf("older-daemon notice = %q", text)
		}
	})
	t.Run("non-approver refused", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		for _, sender := range []string{testRequester, testOther} {
			deliver(t, svc, sender, "/cancel")
		}
		if len(daemon.recorded()) != 0 {
			t.Fatalf("unauthorized cancel wrote %v", daemon.recorded())
		}
		text := outboxText(t, st, outboxKey("hint", testIssue, "not-approver", testMsgID))
		if !strings.Contains(text, "仅限项目管理员") {
			t.Fatalf("authorization notice = %q", text)
		}
	})
}

func TestWaitCancelDisqualified(t *testing.T) {
	svc, st, daemon := waitInboundHarness(t, 1)
	deliver(t, svc, testApprover, "/cancel 顺便看下", mentionOthers)
	if len(daemon.recorded()) != 0 {
		t.Fatalf("disqualified cancel wrote %v", daemon.recorded())
	}
	hint := outboxText(t, st, outboxKey("hint", testIssue, "slash-invalid", testMsgID))
	if hasPlainResume(hint) || strings.Contains(hint, "/cancel") {
		t.Fatalf("disqualified guidance offered commands: %q", hint)
	}
}

func TestWaitCancelVerifiedAgainstLiveState(t *testing.T) {
	t.Run("still parked", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		daemon.setMutationResult(map[string]any{"task": testTask(stateCancelled)})
		deliver(t, svc, testApprover, "/cancel")
		if len(daemon.recorded()) != 1 {
			t.Fatalf("parked target must dispatch: %+v", daemon.recorded())
		}
		_ = st
	})
	t.Run("recovered before dispatch", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		// The detail read at routing time still shows the parked wait, but
		// the task recovers before the dispatch verification: the cancel
		// never fires against active work.
		running := testTask(stateRunning)
		running.Revision = 20
		reads := 0
		svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
			Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					reads++
					if reads >= 2 {
						daemon.setTask(running, nil)
					}
				}
				return daemon.transport(nil)(r)
			}),
		})
		deliver(t, svc, testApprover, "/cancel")
		if len(daemon.recorded()) != 0 {
			t.Fatalf("cancel dispatched against active work: %+v", daemon.recorded())
		}
		text := outboxText(t, st, testActKey)
		if !strings.Contains(text, "已不在自动等待") || strings.Contains(text, "/resume") {
			t.Fatalf("moved-on notice = %q", text)
		}
	})
	t.Run("replacement episode before dispatch", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		// The same wait cause failed again after a claim: a NEW episode with
		// a different identity is parked. The plan's bound identity no
		// longer matches — the cancel never fires against the new episode.
		replacement := parkedWaitTask(12, 2, stateRunning)
		replacement.ExternalWait.FirstFailedAt = waitFailedAt.Add(2 * time.Hour)
		reads := 0
		svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
			Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					reads++
					if reads >= 2 {
						daemon.setTask(replacement, nil)
						daemon.setEpisode("t1", &daemonclient.ExternalWaitEpisode{
							FirstFailedAt: replacement.ExternalWait.FirstFailedAt,
						})
					}
				}
				return daemon.transport(nil)(r)
			}),
		})
		deliver(t, svc, testApprover, "/cancel")
		if len(daemon.recorded()) != 0 {
			t.Fatalf("cancel dispatched against a replacement episode: %+v", daemon.recorded())
		}
		text := outboxText(t, st, testActKey)
		if !strings.Contains(text, "新的等待期") || strings.Contains(text, "/resume") {
			t.Fatalf("replacement-episode notice = %q", text)
		}
	})
	t.Run("racing admission refused atomically", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		// The pre-send verification passes (same episode still parked), but
		// the daemon claims the task before the POST lands: its atomic
		// episode guard refuses with 409 and the bridge reports it
		// precisely — exactly one POST.
		daemon.setFailure("/actions/cancel", http.StatusConflict)
		deliver(t, svc, testApprover, "/cancel")
		calls := daemon.recorded()
		if len(calls) != 1 {
			t.Fatalf("racing cancel calls = %+v", calls)
		}
		text := outboxText(t, st, testActKey)
		if !strings.Contains(text, "已不在原等待期") || strings.Contains(text, "/resume") ||
			strings.Contains(text, "conflict") {
			t.Fatalf("racing refusal = %q", text)
		}
	})
	t.Run("verification unavailable", func(t *testing.T) {
		svc, st, daemon := waitInboundHarness(t, 1)
		reads := 0
		svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
			Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					reads++
					if reads >= 2 {
						// The routing read succeeded; the dispatch
						// verification read fails.
						rec := httptest.NewRecorder()
						writeJSON(rec, http.StatusServiceUnavailable, errBody("unavailable", "verify unavailable"))
						return rec.Result(), nil
					}
				}
				return daemon.transport(nil)(r)
			}),
		})
		deliver(t, svc, testApprover, "/cancel")
		if len(daemon.recorded()) != 0 {
			t.Fatalf("cancel dispatched without verification: %+v", daemon.recorded())
		}
		text := outboxText(t, st, testActKey)
		if !strings.Contains(text, "取消未执行") || !strings.Contains(text, "任务核对失败") ||
			strings.Contains(text, "verify unavailable") == false {
			t.Fatalf("verification failure notice = %q", text)
		}
	})
}

func TestWaitCancelRedeliveryNeverRepostsAfterRecovery(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	t.Cleanup(daemon.close)
	// POSTs fail at the transport layer (unknown outcome); reads work.
	client := daemon.postFailClient(context.DeadlineExceeded)
	svc.Owners[testRepo] = client
	seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	parked := parkedWaitTask(11, 1, stateRunning)
	daemon.setTask(parked, nil)
	daemon.setEpisode("t1", &daemonclient.ExternalWaitEpisode{FirstFailedAt: waitFailedAt})
	deliver(t, svc, testApprover, "/cancel")
	if len(daemon.recorded()) != 0 {
		t.Fatalf("failed POST must not be recorded as applied: %+v", daemon.recorded())
	}
	// The plan journal preserved the bound episode identity for replays.
	key := store.ActionKey(testBot, testMsgID)
	raw, err := st.LoadAction(t.Context(), key)
	if err != nil {
		t.Fatalf("wait cancel plan missing: %v", err)
	}
	var saved actionPlan
	if err := json.Unmarshal(raw, &saved); err != nil || !saved.WaitCancel ||
		saved.Command.WaitFirstFailedAt != waitFailedAt.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("saved plan lost the wait identity: %+v err=%v", saved, err)
	}
	// The task recovers; the redelivered message replays the recorded
	// attempt and outcome, so the cancel is never reposted against the now
	// active work.
	running := testTask(stateRunning)
	running.Revision = 30
	daemon.setTask(running, nil)
	deliver(t, svc, testApprover, "/cancel")
	if len(daemon.recorded()) != 0 {
		t.Fatalf("recovery replay cancelled active work: %+v", daemon.recorded())
	}
	text := outboxText(t, st, testActKey)
	if !strings.Contains(text, "暂勿重复发送") {
		t.Fatalf("redelivery outcome = %q", text)
	}
	// A fresh cancel message after recovery is refused in the live phase
	// terms, with zero daemon writes.
	fresh := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_fresh", SenderOpenID: testApprover, Text: "/cancel", CreatedAt: testMsgAt,
	}
	if handled, err := svc.HandleMessage(t.Context(), fresh); err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if len(daemon.recorded()) != 0 {
		t.Fatalf("post-recovery cancel wrote %v", daemon.recorded())
	}
}

func TestLegacyQueuedKeepsGenericGuidance(t *testing.T) {
	svc, st, daemon := boundRoutingHarness(t, stateQueued, nil)
	deliver(t, svc, testOther, "现在怎么样了")
	if len(daemon.recorded()) != 0 {
		t.Fatalf("legacy queued guidance wrote %v", daemon.recorded())
	}
	text := outboxText(t, st, outboxKey("hint", testIssue, "phase-guidance", testMsgID))
	if !strings.Contains(text, "任务正在排队") || strings.Contains(text, "自动等待") || hasPlainResume(text) {
		t.Fatalf("legacy queued guidance = %q", text)
	}
}

// --- gap 1: enqueue-side episode identity gates ---

func TestWaitNoticeLaterEpisodeSuppressedAtEnqueue(t *testing.T) {
	svc, st, daemon, node := waitHarness(t, "compact")
	svc.Now = func() time.Time { return waitFailedAt.Add(3 * time.Hour) }
	// The daemon's live episode moved on: a later failure formed a new
	// episode with a different identity.
	later := waitFailedAt.Add(2 * time.Hour)
	daemon.setTask(parkedWaitTask(30, 5, stateRunning), nil)
	daemon.setEpisode("t1", &daemonclient.ExternalWaitEpisode{FirstFailedAt: later})
	stale := waitNotice(3, &waitNextAt)
	sendWaitEvent(t, svc, node, "150", "task.wait_notice", stale)
	if n := countKeys(t, st, "wait-notice:"); n != 0 {
		t.Fatalf("superseded episode still queued a notice: %v", pendingKeys(t, st))
	}
	// The notice of the CURRENT episode delivers under its own identity.
	current := waitNotice(5, &waitNextAt)
	current.FirstFailedAt = later
	sendWaitEvent(t, svc, node, "151", "task.wait_notice", current)
	if _, err := st.OutboxItem(t.Context(), waitNoticeKey(testIssue, "t1", later)); err != nil {
		t.Fatalf("current episode notice missing: %v", err)
	}
}

func TestWaitNoticeActiveAttemptWithLiveEpisodeDelivers(t *testing.T) {
	svc, st, daemon, node := waitHarness(t, "compact")
	svc.Now = func() time.Time { return waitFailedAt.Add(2 * time.Hour) }
	// The notice stamped while the attempt was in flight: no overlay, but
	// the daemon still knows the live episode — deliver.
	active := testTask(stateRunning)
	active.Revision = 20
	daemon.setTask(active, nil)
	daemon.setEpisode("t1", &daemonclient.ExternalWaitEpisode{FirstFailedAt: waitFailedAt})
	sendWaitEvent(t, svc, node, "152", "task.wait_notice", waitNotice(3, nil))
	if _, err := st.OutboxItem(t.Context(), waitNoticeKey(testIssue, "t1", waitFailedAt)); err != nil {
		t.Fatalf("in-flight episode notice suppressed: %v", err)
	}
	// The same frame with the daemon reporting NO live episode is stale.
	daemon.setEpisode("t1", &daemonclient.ExternalWaitEpisode{})
	sendWaitEvent(t, svc, node, "153", "task.wait_notice", waitNotice(3, nil))
	if n := countKeys(t, st, "wait-notice:"); n != 1 {
		t.Fatalf("ended episode requeued a notice: %v", pendingKeys(t, st))
	}
}

// --- gap 2: node scoping and monotonic ordering ---

func secondNodeService(t *testing.T, st *store.Store, routes ...config.Route) (*Service, *nodeState) {
	t.Helper()
	daemon := newMockDaemon()
	t.Cleanup(daemon.close)
	second := daemon.roundTripperClientWithNode("other-node")
	svc := &Service{Config: &config.Config{Routes: routes}, Store: st, Owners: map[string]*daemonclient.Client{}}
	return svc, &nodeState{client: second, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
}

func TestWaitGroupSameCauseAcrossNodesStaysDistinct(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	// Another daemon node owns a second repo bound to another route; its
	// group hash for the same cause is identical and its event counter is
	// independent (same numeric id).
	ext := externalRoute()
	svc.Config.Routes = append(svc.Config.Routes, ext)
	if _, err := st.ReserveExternalBinding(t.Context(), store.Binding{
		IssueKey: "ai-daming/clickvibe#455", TaskID: "t2", DaemonNodeID: "other-node",
		Bot: ext.Bot, ChatID: ext.ChatID, RootMessageID: "om_ext_root", ThreadID: "ot_ext",
	}, store.Outbox{Key: "root:ai-daming/clickvibe#455", Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}
	svc2, node2 := secondNodeService(t, st, svc.Config.Routes...)

	sendWaitEvent(t, svc, node, "200", "task.wait_needs_human",
		waitGroup("g9", "credential", waitMember("t1")))
	sendWaitEvent(t, svc2, node2, "200", "task.wait_needs_human",
		waitGroup("g9", "credential", waitMember("t2")))

	if _, err := st.OutboxItem(t.Context(), waitGroupKey("g9", "200", testBot, testChat)); err != nil {
		t.Fatalf("first node notice missing: %v", err)
	}
	if _, err := st.OutboxItem(t.Context(), waitGroupKeyForNode("other-node", "g9", "200", ext.Bot, ext.ChatID)); err != nil {
		t.Fatalf("second node notice missing: %v", err)
	}
	own := outboxText(t, st, waitGroupKey("g9", "200", testBot, testChat))
	other := outboxText(t, st, waitGroupKeyForNode("other-node", "g9", "200", ext.Bot, ext.ChatID))
	if strings.Contains(own, "#455") || strings.Contains(other, "#7") {
		t.Fatalf("node group notices leaked across routes: %q / %q", own, other)
	}
	// Each node's membership moved independently.
	first, err := st.WaitCauseGroup(t.Context(), waitGroupStateKey(testNode, "g9"))
	if err != nil || len(first.Members) != 1 || first.Members[0].TaskID != "t1" {
		t.Fatalf("first node state = %+v err=%v", first, err)
	}
	second, err := st.WaitCauseGroup(t.Context(), waitGroupStateKey("other-node", "g9"))
	if err != nil || len(second.Members) != 1 || second.Members[0].TaskID != "t2" {
		t.Fatalf("second node state = %+v err=%v", second, err)
	}
	if n := countKeys(t, st, "wait-group:"); n != 2 {
		t.Fatalf("overlapping node-local ids collapsed or duplicated: %v", pendingKeys(t, st))
	}
}

func TestWaitGroupOutOfOrderReplaysAreInert(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	bindSameChatTask(t, st, "t2", "1b-coach/mr-1b#9", "omroot_9", "ot_thread_9")
	sendWaitEvent(t, svc, node, "210", "task.wait_needs_human",
		waitGroup("g8", "certificate", waitMember("t1")))
	key := waitGroupKey("g8", "210", testBot, testChat)
	// Members join (event 211): full membership rendered in the pending row.
	sendWaitEvent(t, svc, node, "211", "task.wait_needs_human_members",
		waitGroup("g8", "certificate", waitMember("t1"), waitMember("t2")))
	if after := outboxText(t, st, key); !strings.Contains(after, "（共 2 个）") {
		t.Fatalf("join did not re-render: %q", after)
	}
	// A replayed CREATION (event 210, older) is inert: no membership
	// regression, no second row, no re-render churn.
	sendWaitEvent(t, svc, node, "210", "task.wait_needs_human",
		waitGroup("g8", "certificate", waitMember("t1")))
	if again := outboxText(t, st, key); !strings.Contains(again, "（共 2 个）") {
		t.Fatalf("out-of-order creation regressed the notice: %q", again)
	}
	// A replayed DISBAND (older empty event) is inert: the live group and
	// its pending row stay untouched.
	sendWaitEvent(t, svc, node, "209", "task.wait_needs_human_members",
		waitGroup("g8", "certificate"))
	if _, err := st.OutboxItem(t.Context(), key); err != nil {
		t.Fatalf("disband replay cancelled a live notice: %v", err)
	}
	if _, err := st.WaitCauseGroup(t.Context(), waitGroupStateKey(testNode, "g8")); err != nil {
		t.Fatalf("disband replay deleted a live group: %v", err)
	}
	// A genuinely NEWER disband still works.
	sendWaitEvent(t, svc, node, "212", "task.wait_needs_human_members",
		waitGroup("g8", "certificate"))
	if n := countKeys(t, st, "wait-group:"); n != 0 {
		t.Fatalf("newer disband left pending rows: %v", pendingKeys(t, st))
	}
}

// --- gap 3: original anchor below conversation, single resume line per episode ---

func TestExternalWaitPatchKeepsOriginalAnchorBelowConversation(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)
	// A visible member message lands below the card after its creation.
	if err := st.RecordTopicMessage(t.Context(), store.TopicMessage{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_member_1", Source: "inbound",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	anchorCard := store.Outbox{}
	// Mark the anchor row's message id so the below-card probe can resolve
	// the card's timeline position.
	item, err := st.OutboxItem(t.Context(), executionCardKey(testIssue))
	if err != nil {
		t.Fatal(err)
	}
	anchorCard = item
	if err := st.CompleteOutboxCreate(t.Context(), anchorCard.Key, "om_card_anchor", "ot_thread_7",
		time.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	sendTaskUpdated(t, svc, node, "160", parkedWaitTask(11, 1, stateRunning))
	latest, payload := latestWaitCard(t, st)
	if !strings.HasPrefix(latest.Key, executionCardKey(testIssue)+"/update/") {
		t.Fatalf("wait patch must keep the original anchor with a message below: %s", latest.Key)
	}
	if payload.IntakeCard.WaitSummary == "" || payload.IntakeCard.WaitEpisode == "" {
		t.Fatalf("wait patch lost its overlay: %+v", payload.IntakeCard)
	}
}

func TestExternalWaitRepeatClaimsSingleResumeLinePerEpisode(t *testing.T) {
	svc, st, _, node := waitHarness(t, "compact")
	startRunningCard(t, svc, node, 10)
	anchor := ""
	// Episode 1: park → claim (resume line) → re-park → claim (silent).
	sendTaskUpdated(t, svc, node, "170", parkedWaitTask(11, 1, stateRunning))
	sendTaskUpdated(t, svc, node, "171", withRevision(testTask(stateRunning), 12, waitFailedAt.Add(30*time.Minute)))
	_, card := latestWaitCard(t, st)
	anchor = card.IntakeCard.Anchor
	if n := countResumeSteps(card.IntakeCard); n != 1 {
		t.Fatalf("first claim resume lines = %d", n)
	}
	sendTaskUpdated(t, svc, node, "172", parkedWaitTask(13, 2, stateRunning))
	_, card = latestWaitCard(t, st)
	if card.IntakeCard.WaitEpisode == "" || card.IntakeCard.WaitEpisode != card.IntakeCard.WaitResumed {
		t.Fatalf("re-park lost the episode identity pair: %+v", card.IntakeCard)
	}
	if !strings.Contains(card.IntakeCard.WaitSummary, "第 2 次") {
		t.Fatalf("re-park summary = %q", card.IntakeCard.WaitSummary)
	}
	sendTaskUpdated(t, svc, node, "173", withRevision(testTask(stateRunning), 14, waitFailedAt.Add(50*time.Minute)))
	_, card = latestWaitCard(t, st)
	if n := countResumeSteps(card.IntakeCard); n != 1 {
		t.Fatalf("same-episode re-claim repeated the resume line: %d lines", n)
	}
	if card.IntakeCard.Anchor != anchor {
		t.Fatalf("re-claim moved the card anchor: %s vs %s", card.IntakeCard.Anchor, anchor)
	}

	// Episode 2 (a genuinely new failure identity): its admission announces
	// itself again.
	newFailure := waitFailedAt.Add(2 * time.Hour)
	episode2 := parkedWaitTask(15, 1, stateRunning)
	episode2.ExternalWait.FirstFailedAt = newFailure
	episode2.ExternalWait.Attempts = 1
	sendTaskUpdated(t, svc, node, "174", episode2)
	_, card = latestWaitCard(t, st)
	if card.IntakeCard.WaitEpisode == card.IntakeCard.WaitResumed {
		t.Fatalf("new episode inherited the old resume marker: %+v", card.IntakeCard)
	}
	resumed := withRevision(testTask(stateRunning), 16, newFailure.Add(10*time.Minute))
	sendTaskUpdated(t, svc, node, "175", resumed)
	_, card = latestWaitCard(t, st)
	if n := countResumeSteps(card.IntakeCard); n != 2 {
		t.Fatalf("new episode admission lines = %d, want a fresh line", n)
	}
}

func countResumeSteps(card *store.IntakeCard) int {
	n := 0
	for _, step := range card.ExecutionSteps {
		if strings.HasPrefix(step.Text, "已自动恢复，等待") {
			n++
		}
	}
	return n
}

func withRevision(task daemonclient.Task, revision int64, at time.Time) daemonclient.Task {
	task.Revision = revision
	task.UpdatedAt = at
	return task
}
