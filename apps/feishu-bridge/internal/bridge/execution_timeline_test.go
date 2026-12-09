package bridge

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// timelineHarness seeds a delivered open running execution card (message
// receipt om_card) for testIssue and returns the service with a compact
// route binding.
func timelineHarness(t *testing.T) (*Service, *store.Store, string) {
	t.Helper()
	svc, st := newTestService(t, testRoute("compact"))
	binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	anchor := executionCardKey(testIssue)
	// The seeded observation predates the fake clock's frames so late-frame
	// staleness checks treat the card's history as older evidence.
	seededAt := time.Date(2025, 5, 31, 12, 0, 0, 0, time.UTC)
	card := store.IntakeCard{
		Anchor: anchor, Phase: stateRunning, CardOnly: true, LastExecutionEvent: 20,
		Workers: []store.ExecutionWorker{{RunID: 8, ActorID: "w-1", Label: "组件接入",
			Title: "🛠️ 组件接入", Status: "running", Activity: "正在分析", UpdatedAt: seededAt}},
	}
	payload, err := json.Marshal(executionSnapshot{
		OutboundPayload: store.OutboundPayload{ReplyTo: binding.RootMessageID, IntakeCard: &card, ExecutionTaskID: "t1"},
		TaskRevision:    20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{
		Key: anchor, IssueKey: testIssue, Bot: binding.Bot, ChatID: binding.ChatID,
		RootMessageID: binding.RootMessageID, ThreadID: binding.ThreadID, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteOutbox(t.Context(), anchor, "om_card"); err != nil {
		t.Fatal(err)
	}
	return svc, st, anchor
}

// deliverVisible records one visible non-progress topic message below the
// card: the durable evidence an inbound reply or a bot hint leaves behind.
func deliverVisible(t *testing.T, st *store.Store, messageID string) {
	t.Helper()
	if err := st.RecordTopicMessage(t.Context(), store.TopicMessage{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: messageID, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// TestTimelineVisibleMessageStartsNewCard: once a visible non-progress
// message sits below the card, coalesced run.progress activity, a usage-only
// refresh and a lifecycle snapshot each stop patching the old message and
// open a new card (or checkpoint counters) instead. A card message below the
// card never counts, and other topics stay scoped out.
func TestTimelineVisibleMessageStartsNewCard(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	ctx := t.Context()
	// Indexed progress (no local reconnect proof) converts the patch into
	// a new resume card carrying the card's history.
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "omroot_7",
		mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7"}
	deliverVisible(t, st, "om_user_reply")

	// Coalesced progress: the below-card rule converts the patch into
	// a new resume card carrying the card's history.
	worker := executionWorker("worker", 8, "w-1", 1, "组件接入", "🛠️ 组件接入", "running", "正在分析", time.Now())
	enqueued, err := svc.enqueueExecutionLine(ctx, ref, "30", "🛠️ 组件接入 · 正在分析", "", time.Now(),
		worker, &executionDetail{role: "worker", actorID: "w-1", runID: 8, title: "🛠️ 组件接入", text: "正在分析"},
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !enqueued {
		t.Fatal("progress below newer conversation wrote nothing")
	}
	items, err := st.PendingOutbox(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	var resume *store.Outbox
	for i := range items {
		if len(items[i].Key) > len(anchor+"/resume/") && items[i].Key[:len(anchor+"/resume/")] == anchor+"/resume/" {
			resume = &items[i]
		}
	}
	if resume == nil {
		t.Fatalf("progress patched the old card instead of opening a new one: %v", pendingKeys(t, st))
	}
	snapshot := decodePayload(t, *resume)
	if snapshot.IntakeCard.Anchor != resume.Key || len(snapshot.IntakeCard.Workers) != 1 ||
		snapshot.IntakeCard.Workers[0].RunID != 8 {
		t.Fatalf("resume card = %+v", snapshot.IntakeCard)
	}

	// The next progress frame patches the new card (it sits at the topic
	// bottom until another visible message arrives).
	nextWorker := executionWorker("worker", 8, "w-1", 1, "组件接入", "🛠️ 组件接入", "running", "运行构建", time.Now().Add(time.Minute))
	enqueued, err = svc.enqueueExecutionLine(ctx, ref, "31", "🛠️ 组件接入 · 运行构建", "", time.Now().Add(time.Minute),
		nextWorker, &executionDetail{role: "worker", actorID: "w-1", runID: 8, title: "🛠️ 组件接入", text: "运行构建"},
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("follow-up progress = %v, %v", enqueued, err)
	}
	if n := countKeys(t, st, resume.Key+"/update/"); n != 1 {
		t.Fatalf("new card did not receive the follow-up patch: %d (%v)", n, pendingKeys(t, st))
	}
}

func TestTimelineUsageOnlyChecksPointsWithoutPatching(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	ctx := t.Context()
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "omroot_7",
		mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7", localProgress: false}
	deliverVisible(t, st, "om_user_reply")

	// A usage-only refresh checkpoints its counters and never patches the
	// card that is no longer at the topic bottom.
	usage := executionUsageDelta{runID: 8, RunUsage: store.RunUsage{Role: "worker", ActorID: "w-1",
		TokensIn: ptrInt64(1200), TokensOut: ptrInt64(20)}}
	enqueued, err := svc.enqueueExecutionLine(ctx, ref, "32", "", "", time.Time{}, nil, nil,
		store.ExecutionNotice{}, nil, nil, usage, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if enqueued {
		t.Fatalf("usage refresh patched the covered card: %v", pendingKeys(t, st))
	}
	checkpoint, err := st.LatestExecutionUsageCheckpoint(ctx, executionUsageKey(ref))
	if err != nil || !containsJSON(checkpoint.Payload, `"tokens_in":1200`) {
		t.Fatalf("usage checkpoint lost counters: %s %v", checkpoint.Payload, err)
	}
	if n := countKeys(t, st, anchor+"/update/"); n != 0 {
		t.Fatalf("usage refresh patched the covered card: %v", pendingKeys(t, st))
	}
}

func TestTimelineLifecycleSnapshotStartsNewCard(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	ctx := t.Context()
	deliverVisible(t, st, "om_user_reply")

	// A reviewing transition below newer conversation opens a new card that
	// carries the frozen card's open history instead of patching it.
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateReviewing, rootMessage: "omroot_7",
		mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7", revision: 21}
	enqueued, err := svc.enqueueExecutionLine(ctx, ref, "state/reviewing/21", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("reviewing transition = %v, %v", enqueued, err)
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	card := decodePayload(t, item).IntakeCard
	if card.Anchor == anchor || item.Key != card.Anchor || card.Phase != stateReviewing ||
		len(card.Workers) != 1 || card.Finished {
		t.Fatalf("transition card = %s %+v", item.Key, card)
	}

	// Without intervening conversation the same transition stays a patch.
	without := timelineHarness
	_ = without
	svc2, st2, anchor2 := timelineHarness(t)
	ref2 := ref
	ref2.state = stateReviewing
	enqueued, err = svc2.enqueueExecutionLine(ctx, ref2, "state/reviewing/21", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("plain transition = %v, %v", enqueued, err)
	}
	item2, err := st2.LatestExecutionCardProgress(ctx, anchor2)
	if err != nil || item2.Key != anchor2+"/update/state/reviewing/21" {
		t.Fatalf("transition without conversation must patch in place: %s %v", item2.Key, err)
	}
}

func TestTimelineOtherTopicsAndCardsDoNotInterrupt(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	ctx := t.Context()
	// Evidence from another topic and another card row must not interrupt.
	if err := st.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBot, ChatID: testChat, RootID: "om_other_topic", MessageID: "om_elsewhere",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_card_below", Card: true,
	}); err != nil {
		t.Fatal(err)
	}
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateReviewing, rootMessage: "omroot_7",
		mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7", revision: 21}
	enqueued, err := svc.enqueueExecutionLine(ctx, ref, "state/reviewing/21", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("uninterrupted transition = %v, %v", enqueued, err)
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || item.Key != anchor+"/update/state/reviewing/21" {
		t.Fatalf("foreign evidence interrupted the card: %s %v", item.Key, err)
	}
}

// TestTimelineHeartbeatFlushOpensNewCard: the coalescing window flush opens
// a new card when conversation arrived below the old one, and keeps the
// existing patch cadence when nothing intervenes.
func TestTimelineHeartbeatFlushOpensNewCard(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	ctx := t.Context()
	node := &nodeState{
		taskIndex: map[string]taskRef{"t1": {
			taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "omroot_7",
			mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7",
		}},
		progress: map[string]*progressWindow{},
	}
	deliverVisible(t, st, "om_user_reply")
	frame := daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1",
		Label: "组件接入", Type: "thinking", AnalysisSummary: "检查改动", TS: clock.Now()}
	sendRunFrame(t, svc, node, "40", "run.progress", frame)
	clock.Advance(store.ExecutionHeartbeatInterval)
	if err := svc.flushExecutionWindows(ctx, node, clock.Now()); err != nil {
		t.Fatal(err)
	}
	items, err := st.PendingOutbox(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	resumeAnchor := ""
	for _, item := range items {
		if rest, ok := cutResumeSuffix(item.Key, anchor+"/resume/"); ok && rest != "" {
			resumeAnchor = item.Key
		}
	}
	if resumeAnchor == "" {
		t.Fatalf("heartbeat patched the covered card instead of opening a new one: %v", pendingKeys(t, st))
	}
	if len(node.execution) != 1 {
		t.Fatalf("window lost after the new card: %v", node.execution)
	}

	// Once the new card is delivered, the next burst patches it at the
	// topic bottom — the cadence is unchanged.
	if err := st.CompleteOutbox(ctx, resumeAnchor, "om_new_card"); err != nil {
		t.Fatal(err)
	}
	sendRunFrame(t, svc, node, "41", "run.progress", daemonclient.Progress{TaskID: "t1", Role: "worker",
		RunID: 8, ActorID: "w-1", Label: "组件接入", Type: "tool_result", AnalysisSummary: "运行构建",
		TS: clock.Now().Add(2 * time.Second)})
	clock.Advance(store.ExecutionHeartbeatInterval)
	if err := svc.flushExecutionWindows(ctx, node, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if n := countKeys(t, st, resumeAnchor+"/update/"); n != 1 {
		t.Fatalf("follow-up heartbeat rows = %d (%v)", n, pendingKeys(t, st))
	}
}

func cutResumeSuffix(key, prefix string) (string, bool) {
	if len(key) <= len(prefix) || key[:len(prefix)] != prefix {
		return "", false
	}
	return key[len(prefix):], true
}

func containsJSON(payload []byte, fragment string) bool {
	return len(payload) > 0 && len(fragment) > 0 && indexOf(string(payload), fragment) >= 0
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func ptrInt64(v int64) *int64 { return &v }

// TestClosureAfterConversationAppearsAtBottom: a needs_input closure that
// arrives after a visible topic message opened below the card must itself
// appear at bottom — it opens the new card carrying the final state instead
// of patching the covered card.
func TestClosureAfterConversationAppearsAtBottom(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	ctx := t.Context()
	deliverVisible(t, st, "om_user_reply")
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateNeedsInput, rootMessage: "omroot_7",
		mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7", revision: 21,
		lastNotifiedState: stateRunning, lastAttentionID: 22}
	enqueued, err := svc.enqueueExecutionLine(ctx, ref, "state/needs_input/21", "", executionWaitingText,
		time.Now(), nil, nil, store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("closure = %v, %v", enqueued, err)
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	snap := decodePayload(t, item)
	if item.Key != snap.IntakeCard.Anchor || snap.IntakeCard.Anchor == anchor ||
		!snap.IntakeCard.Finished || !snap.IntakeCard.WaitingForInput {
		t.Fatalf("closure must open its own bottom card: %s %+v", item.Key, snap.IntakeCard)
	}
}

// TestFlushProbeFailureKeepsWindowRetryable: a topic-timeline read failure
// during the heartbeat flush neither patches nor drops the window — the
// error surfaces and the same burst retries on the next tick.
func TestFlushProbeFailureKeepsWindowRetryable(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	ctx := t.Context()
	node := &nodeState{
		taskIndex: map[string]taskRef{"t1": {
			taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "omroot_7",
			mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7",
		}},
		progress: map[string]*progressWindow{},
	}
	deliverVisible(t, st, "om_user_reply")
	frame := daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1",
		Label: "组件接入", Type: "thinking", AnalysisSummary: "检查改动", TS: clock.Now()}
	sendRunFrame(t, svc, node, "40", "run.progress", frame)
	// Break the probe: the timeline table is gone, so the below-read fails.
	if err := st.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("DROP TABLE topic_messages")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(store.ExecutionHeartbeatInterval)
	if err := svc.flushExecutionWindows(ctx, node, clock.Now()); err == nil {
		t.Fatal("probe failure must surface")
	}
	window := node.execution["t1"]
	if window == nil || !window.dirty {
		t.Fatalf("window dropped or cleared on a probe failure: %+v", window)
	}
	if n := countKeys(t, st, anchor+"/update/") + countKeys(t, st, anchor+"/resume/"); n != 0 {
		t.Fatalf("probe failure wrote rows: %d (%v)", n, pendingKeys(t, st))
	}
	// Recovery: the table returns and the next tick patches normally.
	if err := st.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(store.TopicMessagesSchemaRecovery())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(store.ExecutionHeartbeatInterval)
	if err := svc.flushExecutionWindows(ctx, node, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if n := countKeys(t, st, anchor+"/update/"); n != 1 {
		t.Fatalf("recovered flush rows = %d (%v)", n, pendingKeys(t, st))
	}
}

// TestFlushResumeDropsStaleWindow: a lifecycle snapshot enqueued while the
// burst was pending invalidates the resume create — the window is dropped
// instead of opening a stale second card (the snapshot itself stays).
func TestFlushResumeDropsStaleWindow(t *testing.T) {
	svc, st, anchor := timelineHarness(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	ctx := t.Context()
	node := &nodeState{
		taskIndex: map[string]taskRef{"t1": {
			taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "omroot_7",
			mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7",
		}},
		progress: map[string]*progressWindow{},
	}
	deliverVisible(t, st, "om_user_reply")
	frame := daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1",
		Label: "组件接入", Type: "thinking", AnalysisSummary: "检查改动", TS: clock.Now()}
	sendRunFrame(t, svc, node, "40", "run.progress", frame)
	// A lifecycle snapshot lands before the flush: the window's base is stale.
	ref := node.taskIndex["t1"]
	ref.state, ref.revision, ref.lastNotifiedState = stateReviewing, 21, stateRunning
	enqueued, err := svc.enqueueExecutionLine(ctx, ref, "state/reviewing/21", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("transition = %v, %v", enqueued, err)
	}
	clock.Advance(store.ExecutionHeartbeatInterval)
	if err := svc.flushExecutionWindows(ctx, node, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if window := node.execution["t1"]; window != nil {
		t.Fatalf("stale window survived: %+v", window)
	}
	if n := countKeys(t, st, anchor+"/resume/"); n != 1 {
		t.Fatalf("resume created despite the stale base: %d (%v)", n, pendingKeys(t, st))
	}
}
