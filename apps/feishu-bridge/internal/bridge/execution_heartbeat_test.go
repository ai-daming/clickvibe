package bridge

import (
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestExecutionHeartbeatActionlessRefreshesExistingCard(t *testing.T) {
	svc, st := newTestService(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	anchor := executionCardKey(testIssue)
	node := &nodeState{taskIndex: map[string]taskRef{"t1": {
		taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact",
	}}, progress: map[string]*progressWindow{}}
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	sendRunFrame(t, svc, node, "11", "run.started", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1, StartedAt: at,
	})
	sendRunFrame(t, svc, node, "12", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1,
		Type: "tool_result", TS: at.Add(time.Minute), ElapsedMS: 60000,
	})
	clock.Advance(time.Minute)
	if err := svc.flushProgressWindows(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	item, payload := latestExecutionCard(t, st, anchor)
	if item.Key == anchor || payload.IntakeCard.Anchor != anchor || payload.IntakeCard.LastExecutionEvent != 12 {
		t.Fatalf("actionless observation did not refresh existing card: %s %+v", item.Key, payload.IntakeCard)
	}
}

func TestExecutionHeartbeatBurstReplayAndSilence(t *testing.T) {
	for _, role := range []string{"lead", "worker", "reviewer"} {
		t.Run(role, func(t *testing.T) {
			svc, st := newTestService(t)
			clock := newFakeClock()
			svc.Now = clock.Now
			anchor := executionCardKey(testIssue)
			node := &nodeState{taskIndex: map[string]taskRef{"t1": {
				taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "verbose",
			}}, progress: map[string]*progressWindow{}}
			at := clock.Now()
			start := daemonclient.RunLifecycle{
				TaskID: "t1", Role: role, RunID: 8, ActorID: role + "-a", Attempt: 1, StartedAt: at,
			}
			sendRunFrame(t, svc, node, "10", "run.started", start)
			flush := func() {
				t.Helper()
				if err := svc.flushProgressWindows(t.Context(), node); err != nil {
					t.Fatal(err)
				}
			}
			activity := daemonclient.Progress{
				TaskID: "t1", Role: role, RunID: 8, ActorID: role + "-a", Attempt: 1,
				Type: "bash", Action: "bash go test ./...",
			}
			for i := 1; i <= 60; i++ {
				offset := time.Duration(i) * 100 * time.Millisecond
				activity.TS, activity.ElapsedMS = at.Add(offset), offset.Milliseconds()
				frame := activity
				if i%2 != 0 {
					frame.Type, frame.Action, frame.AnalysisSummary = "thinking", "", "检查测试结果"
				}
				sendRunFrame(t, svc, node, strconv.Itoa(10+i), "run.progress", frame)
			}
			clock.Advance(44 * time.Second)
			flush()
			if n := countKeys(t, st, anchor); n != 1 {
				t.Fatalf("burst created %d snapshots before first cadence window", n)
			}
			clock.Advance(time.Second)
			flush()
			_, afterBurst := latestExecutionCard(t, st, anchor)
			if afterBurst.IntakeCard.LastExecutionEvent != 70 {
				t.Fatalf("trailing flush lost newest event: %+v", afterBurst.IntakeCard)
			}
			if n := countKeys(t, st, "progress:"); n != 0 {
				t.Fatalf("verbose card generated %d standalone replies", n)
			}
			count := countKeys(t, st, anchor)
			if count != 2 {
				t.Fatalf("one burst must produce one update, got %d total snapshots", count)
			}

			// Same event time with either the same or a newly assigned ID is
			// replay evidence. A higher ID cannot turn an older time new.
			sendRunFrame(t, svc, node, "70", "run.progress", activity)
			sendRunFrame(t, svc, node, "71", "run.progress", activity)
			activity.TS = at.Add(time.Second)
			sendRunFrame(t, svc, node, "72", "run.progress", activity)
			clock.Advance(90 * time.Second)
			flush()
			if n := countKeys(t, st, anchor); n != count {
				t.Fatalf("silence/replay created %d extra snapshots", n-count)
			}

			// The exact same public projection with a genuinely newer
			// observation advances liveness.
			activity.TS, activity.ElapsedMS = at.Add(20*time.Second), 20000
			sendRunFrame(t, svc, node, "73", "run.progress", activity)
			clock.Advance(45 * time.Second)
			flush()
			_, repeated := latestExecutionCard(t, st, anchor)
			if repeated.IntakeCard.LastExecutionEvent != 73 || countKeys(t, st, anchor) != count+1 {
				t.Fatalf("same action at a newer time did not refresh: %+v", repeated.IntakeCard)
			}
		})
	}
}

func flushDueExecutionProgress(t *testing.T, svc *Service, node *nodeState) {
	t.Helper()
	now := svc.now()
	for _, window := range node.execution {
		if due := window.since.Add(store.ExecutionHeartbeatInterval); due.After(now) {
			now = due
		}
	}
	if err := svc.flushExecutionWindows(t.Context(), node, now); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionHeartbeatColdReplayAndUntimedFallback(t *testing.T) {
	svc, st := newTestService(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	at := clock.Now()
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateReviewing, rootMessage: "om_root", mode: "compact"}
	newNode := func() *nodeState {
		return &nodeState{taskIndex: map[string]taskRef{"t1": ref}, progress: map[string]*progressWindow{}}
	}
	node := newNode()
	anchor := executionCardKey(testIssue)
	start := daemonclient.RunLifecycle{TaskID: "t1", Role: "reviewer", RunID: 12, StartedAt: at}
	p := daemonclient.Progress{TaskID: start.TaskID, Role: start.Role, RunID: start.RunID,
		Type: "thinking", AnalysisSummary: "检查改动", TS: at.Add(time.Second), ElapsedMS: 1000}

	open := func() store.ExecutionRun {
		t.Helper()
		_, payload := latestExecutionCard(t, st, anchor)
		if len(payload.IntakeCard.ActiveRuns) != 1 {
			t.Fatalf("expected tracked reviewer: %+v", payload.IntakeCard.ActiveRuns)
		}
		return payload.IntakeCard.ActiveRuns[0]
	}
	sendRunFrame(t, svc, node, "10", "run.started", start)
	sendRunFrame(t, svc, node, "11", "run.progress", p)
	flushDueExecutionProgress(t, svc, node)
	want := open()
	if want.Activity != "正在思考 · 检查改动" || !want.LastObservedAt.Equal(p.TS) || want.ElapsedMS != 1000 {
		t.Fatalf("initial projection = %+v", want)
	}

	node = newNode() // coordinator restart, same persisted card
	sendRunFrame(t, svc, node, "11", "run.progress", p)
	sendRunFrame(t, svc, node, "12", "run.progress", p) // timestamp replay with a newer SSE id
	clock.Advance(store.ExecutionHeartbeatInterval)
	flushDueExecutionProgress(t, svc, node)
	if n := countKeys(t, st, anchor); n != 2 {
		t.Fatalf("cold replays grew outbox to %d rows", n)
	}

	p.TS, p.ElapsedMS, p.AnalysisSummary = time.Time{}, 12000, ""
	sendRunFrame(t, svc, node, "13", "run.progress", p)
	flushDueExecutionProgress(t, svc, node)
	got := open()
	if got.Activity != want.Activity || !got.LastObservedAt.Equal(want.LastObservedAt) || got.ElapsedMS != 12000 {
		t.Fatalf("untimed fallback replaced event time or action: %+v", got)
	}

	p.TS, p.ElapsedMS = at.Add(time.Minute), 41000
	sendRunFrame(t, svc, node, "14", "run.progress", p)
	flushDueExecutionProgress(t, svc, node)
	got = open()
	if got.Activity != want.Activity || !got.LastObservedAt.Equal(p.TS) || got.ElapsedMS != 60000 {
		t.Fatalf("actionless liveness lost meaningful action or event timing: %+v", got)
	}
}

func TestExecutionHeartbeatDropsPendingOnInactivePhases(t *testing.T) {
	for _, phase := range []string{stateQueued, stateWaitingDeps, stateNeedsInput, stateReadyMerge, stateReconcile, stateMerged, stateCancelled} {
		t.Run(phase, func(t *testing.T) {
			svc, st := newTestService(t)
			clock := newFakeClock()
			svc.Now = clock.Now
			ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
			node := &nodeState{taskIndex: map[string]taskRef{"t1": ref}, progress: map[string]*progressWindow{}}
			anchor := executionCardKey(testIssue)
			at := clock.Now()
			run := daemonclient.RunLifecycle{TaskID: "t1", Role: "lead", RunID: 8, StartedAt: at}
			p := daemonclient.Progress{TaskID: run.TaskID, Role: run.Role, RunID: run.RunID,
				Type: "tool_result", TS: at.Add(time.Second)}
			sendRunFrame(t, svc, node, "11", "run.started", run)
			sendRunFrame(t, svc, node, "12", "run.progress", p)
			if window := node.execution[run.TaskID]; window == nil || !window.dirty {
				t.Fatal("expected pending heartbeat")
			}
			task := testTask(phase)
			binding := store.Binding{IssueKey: testIssue, TaskID: run.TaskID, RootMessageID: ref.rootMessage}
			svc.indexTask(node, testRoute("compact"), &binding, &task)
			p.TS = at.Add(2 * time.Second)
			sendRunFrame(t, svc, node, "13", "run.progress", p)
			flushDueExecutionProgress(t, svc, node)
			if n := countKeys(t, st, anchor); n != 1 || len(node.execution) != 0 {
				t.Fatalf("inactive phase appended heartbeat: %d rows, %d active projections", n, len(node.execution))
			}
		})
	}
}

func TestExecutionHeartbeatActionlessCannotOpenCardOrSendSummary(t *testing.T) {
	svc, st := newTestService(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	node := &nodeState{taskIndex: map[string]taskRef{"t1": {
		taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "verbose",
	}}, progress: map[string]*progressWindow{}}
	for i, kind := range []string{"tool_result", "thinking"} {
		sendRunFrame(t, svc, node, strconv.Itoa(i+1), "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: 8, Type: kind, TS: clock.Now(), ElapsedMS: 1000,
		})
	}
	clock.Advance(time.Minute)
	if err := svc.flushProgressWindows(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	if countKeys(t, st, executionCardKey(testIssue)) != 0 || countKeys(t, st, "progress:") != 0 {
		t.Fatalf("cardless liveness queued outbound work: %v", pendingKeys(t, st))
	}
}

func TestExecutionHeartbeatRecoversMissingActorStartsAfterResync(t *testing.T) {
	originalTick := defaultProgressFlushEvery
	defaultProgressFlushEvery = 5 * time.Millisecond
	t.Cleanup(func() { defaultProgressFlushEvery = originalTick })
	svc, db := newTestService(t, testRoute("verbose"))
	clock := newFakeClock()
	svc.Now = clock.Now
	daemon := newMockDaemon()
	task := testTask(stateReviewing)
	seedBinding(t, db, testIssue, testRequester, task.State)
	if err := db.UpdateBindingTask(t.Context(), testIssue, testNode, task.ID); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(task, nil)
	daemon.setSnapshot([]daemonclient.Task{task}, "10")
	startRunNode(t, svc, daemon)
	cursor := func(id string) {
		t.Helper()
		waitFor(t, db, func() bool {
			current, err := db.Cursor(t.Context(), testNode)
			return err == nil && current == id
		}, "SSE cursor "+id)
	}
	send := func(id, kind string, payload any) {
		t.Helper()
		if err := daemon.sendEvent(id, kind, payload); err != nil {
			t.Fatal(err)
		}
		cursor(id)
	}
	cursor("10")
	at := clock.Now()
	old := daemonclient.RunLifecycle{TaskID: task.ID, RunID: 30, Role: "worker", ActorID: "worker-a", Attempt: 1, StartedAt: at}
	send("11", "run.started", old)
	old.Status, old.FinishedAt = "completed", at.Add(time.Second)
	send("12", "run.finished", old)
	anchor := executionCardKey(testIssue)
	baseCount := countKeys(t, db, anchor)

	daemon.setSnapshot([]daemonclient.Task{task}, "20")
	if err := daemon.sendFrame("event: resync\ndata: {\"reason\":\"cursor_outside_window\",\"stream_cursor\":\"20\"}\n\n"); err != nil {
		t.Fatal(err)
	}
	cursor("20")
	daemon.setFailure("/tasks/"+task.ID, 503) // recovery should only use the card and SSE frame
	worker := daemonclient.Progress{TaskID: task.ID, RunID: 31, Role: "worker", ActorID: old.ActorID, Attempt: 2,
		TS: at.Add(5 * time.Second), ElapsedMS: 3000, Type: "thinking", AnalysisSummary: "继续执行测试"}
	reviewer := daemonclient.Progress{TaskID: task.ID, RunID: 32, Role: "reviewer", ActorID: "review-new", Attempt: 1,
		TS: at.Add(6 * time.Second), ElapsedMS: 2000, Type: "thinking", AnalysisSummary: "检查审查结果"}
	send("21", "run.progress", reviewer)
	send("22", "run.progress", worker)
	late := worker
	late.RunID, late.Attempt, late.TS, late.AnalysisSummary = old.RunID, old.Attempt, at.Add(9*time.Second), "旧回合"
	send("23", "run.progress", late)
	sameTurn := worker
	sameTurn.RunID, sameTurn.TS = 33, at.Add(10*time.Second)
	send("24", "run.progress", sameTurn)
	olderObservation := worker
	olderObservation.RunID, olderObservation.Attempt, olderObservation.TS = 34, 3, at.Add(4*time.Second)
	send("25", "run.progress", olderObservation)
	clock.Advance(store.ExecutionHeartbeatInterval)
	key := anchor + "/update/22"
	waitFor(t, db, func() bool {
		_, err := db.OutboxItem(t.Context(), key)
		return err == nil
	}, "heartbeat from both runs whose starts the snapshot skipped")
	_, p := latestExecutionCard(t, db, anchor)
	card := p.IntakeCard
	if card.Anchor != anchor || p.Text != "" || !card.Heartbeat || len(card.ActiveRuns) != 2 ||
		countKeys(t, db, anchor) != baseCount+1 || countKeys(t, db, "progress:") != 0 {
		t.Fatalf("unexpected recovery card or outbox: %+v, %v", card, pendingKeys(t, db))
	}
	for _, got := range card.ActiveRuns {
		want := worker
		if got.Role == "reviewer" {
			want = reviewer
		}
		if got.RunID != want.RunID || got.Finished || !got.LastObservedAt.Equal(want.TS) ||
			got.ElapsedMS != want.ElapsedMS || got.Activity != "正在思考 · "+want.AnalysisSummary {
			t.Fatalf("recovered run = %+v, want %+v", got, want)
		}
	}

	send("26", "run.finished", daemonclient.RunLifecycle{
		TaskID: task.ID, RunID: reviewer.RunID, Role: reviewer.Role, ActorID: reviewer.ActorID, Attempt: reviewer.Attempt,
		Status: "completed", FinishedAt: at.Add(11 * time.Second),
	})
	reviewer.TS = at.Add(12 * time.Second)
	send("27", "run.progress", reviewer)
	worker.TS, worker.ElapsedMS = at.Add(13*time.Second), 11000
	send("28", "run.progress", worker)
	clock.Advance(store.ExecutionHeartbeatInterval)
	waitFor(t, db, func() bool {
		_, err := db.OutboxItem(t.Context(), anchor+"/update/28")
		return err == nil
	}, "heartbeat from the still-active worker")
	_, p = latestExecutionCard(t, db, anchor)
	for _, run := range p.IntakeCard.ActiveRuns {
		if run.RunID == reviewer.RunID && (!run.Finished || !run.LastObservedAt.Equal(at.Add(11*time.Second))) {
			t.Fatalf("late reviewer progress changed completed run: %+v", run)
		}
	}
	if countKeys(t, db, anchor) != baseCount+3 || countKeys(t, db, "progress:") != 0 {
		t.Fatalf("unexpected snapshots after reviewer completion: %v", pendingKeys(t, db))
	}
}

func TestExecutionHeartbeatCarriesUsageWithoutCountingMetadataAsActivity(t *testing.T) {
	svc, db := newTestService(t)
	clock := newFakeClock()
	svc.Now = clock.Now
	ref := taskRef{
		taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "verbose",
	}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref}, progress: map[string]*progressWindow{}}
	started := clock.Now()
	run := daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1, StartedAt: started,
	}
	sendRunFrame(t, svc, node, "10", "run.started", run)
	activity := daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1,
		Type: "bash", Action: "bash go test ./...", TS: started.Add(time.Second), ElapsedMS: 1000,
	}
	sendRunFrame(t, svc, node, "11", "run.progress", activity)
	run.Model = `resolved-model "/private/runner data/model"`
	sendRunFrame(t, svc, node, "12", "run.model_resolved", run)
	metadata := activity
	metadata.Type, metadata.Action = "turn", ""
	metadata.TS, metadata.ElapsedMS, metadata.TokensIn = started.Add(time.Minute), 60000, 1200
	sendRunFrame(t, svc, node, "13", "run.progress", metadata)
	run.ActorID, run.Model = "wrong-actor", "wrong-model"
	sendRunFrame(t, svc, node, "14", "run.model_resolved", run)

	checkpoint, err := db.LatestExecutionUsageCheckpoint(t.Context(), executionUsageKey(ref))
	if err != nil || !strings.HasSuffix(checkpoint.Key, "/13") {
		t.Fatalf("usage checkpoint before heartbeat = %q, %v", checkpoint.Key, err)
	}
	anchor := executionCardKey(testIssue)
	clock.Advance(44 * time.Second)
	if err := svc.flushProgressWindows(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	if n := countKeys(t, db, anchor); n != 1 {
		t.Fatalf("metadata bypassed the pending heartbeat: %d snapshots", n)
	}
	clock.Advance(time.Second)
	if err := svc.flushProgressWindows(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	_, snapshot := latestExecutionCard(t, db, anchor)
	card := snapshot.IntakeCard
	if !card.Heartbeat || card.LastExecutionEvent != 11 || len(card.ActiveRuns) != 1 ||
		!card.ActiveRuns[0].LastObservedAt.Equal(activity.TS) ||
		ExecutionUsageSuffix(card, "worker", "worker-a", 8) != `（resolved-model "[REDACTED]"，入 1.2K）` {
		t.Fatalf("metadata changed activity or disappeared from its heartbeat: %+v", card)
	}
	if n := countKeys(t, db, "progress:"); n != 0 {
		t.Fatalf("metadata or heartbeat produced %d standalone summaries", n)
	}
}

func TestExecutionHeartbeatReconnectCoalescesTimedActivity(t *testing.T) {
	route := testRoute("verbose")
	svc, db := newTestService(t, route)
	clock := newFakeClock()
	svc.Now = clock.Now
	task := testTask(stateRunning)
	binding := seedBinding(t, db, testIssue, testRequester, stateRunning)
	if err := db.UpdateBindingTask(t.Context(), testIssue, testNode, task.ID); err != nil {
		t.Fatal(err)
	}
	ref := svc.executionTaskRef(route, binding, &task)
	warm := &nodeState{taskIndex: map[string]taskRef{task.ID: ref}}
	started := clock.Now()
	sendRunFrame(t, svc, warm, "10", "run.started", daemonclient.RunLifecycle{
		TaskID: task.ID, Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1, StartedAt: started, Model: "m",
	})
	anchor := executionCardKey(testIssue)
	if err := db.CompleteOutbox(t.Context(), anchor, "om_card"); err != nil {
		t.Fatal(err)
	}
	client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
		Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("heartbeat made an unexpected daemon request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusServiceUnavailable)
		}),
	})
	svc.Owners[testRepo] = client
	cold := &nodeState{client: client}
	activity := daemonclient.Progress{
		TaskID: task.ID, Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1,
		Type: "bash", Action: "bash go test ./...", TS: started.Add(time.Second), ElapsedMS: 1000,
	}
	sendRunFrame(t, svc, cold, "11", "run.progress", activity)
	activity.TS, activity.ElapsedMS, activity.TokensIn = started.Add(2*time.Second), 2000, 1400
	sendRunFrame(t, svc, cold, "12", "run.progress", activity)
	clock.Advance(44 * time.Second)
	if err := svc.flushProgressWindows(t.Context(), cold); err != nil {
		t.Fatal(err)
	}
	if n := countKeys(t, db, anchor); n != 0 {
		t.Fatalf("reconnect queued %d card updates before the cadence boundary", n)
	}
	clock.Advance(time.Second)
	if err := svc.flushProgressWindows(t.Context(), cold); err != nil {
		t.Fatal(err)
	}
	_, snapshot := latestExecutionCard(t, db, anchor)
	card := snapshot.IntakeCard
	if !card.Heartbeat || card.LastExecutionEvent != 12 || len(card.ActiveRuns) != 1 ||
		!card.ActiveRuns[0].LastObservedAt.Equal(activity.TS) ||
		ExecutionUsageSuffix(card, "worker", "worker-a", 8) != "（m，入 1.4K）" ||
		len(cold.taskIndex) != 0 || countKeys(t, db, "progress:") != 0 {
		t.Fatalf("unexpected reconnected heartbeat projection: %+v", card)
	}
}

func TestExecutionHeartbeatDaemonProgressWithCounters(t *testing.T) {
	for _, cold := range []bool{false, true} {
		name := "indexed card"
		if cold {
			name = "cold reconnect"
		}
		t.Run(name, func(t *testing.T) {
			route := testRoute("verbose")
			svc, db := newTestService(t, route)
			clock := newFakeClock()
			svc.Now = clock.Now
			ctx := t.Context()
			task := testTask(stateRunning)
			binding := seedBinding(t, db, testIssue, testRequester, stateRunning)
			if err := db.UpdateBindingTask(ctx, testIssue, testNode, task.ID); err != nil {
				t.Fatal(err)
			}
			ref := svc.executionTaskRef(route, binding, &task)
			anchor := executionCardKey(testIssue)
			node := &nodeState{taskIndex: map[string]taskRef{task.ID: ref}}
			started := clock.Now()
			run := daemonclient.RunLifecycle{
				TaskID: task.ID, Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1, StartedAt: started,
			}
			sendRunFrame(t, svc, node, "10", "run.started", run)
			sendRunFrame(t, svc, node, "11", "run.progress", daemonclient.Progress{
				TaskID: task.ID, Role: "worker", RunID: 8, ActorID: "worker-a", Attempt: 1,
				Type: "bash", Action: "bash go test ./...", TS: started.Add(time.Second), ElapsedMS: 1000,
			})
			clock.Advance(store.ExecutionHeartbeatInterval)
			if err := svc.flushProgressWindows(ctx, node); err != nil {
				t.Fatal(err)
			}
			before, original := latestExecutionCard(t, db, anchor)
			for _, key := range []string{anchor, before.Key} {
				if err := db.CompleteOutbox(ctx, key, "om_card"); err != nil {
					t.Fatal(err)
				}
			}
			if cold {
				client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
					Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
						t.Errorf("heartbeat made an unexpected daemon request: %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusServiceUnavailable)
					}),
				})
				svc.Owners[testRepo] = client
				node = &nodeState{client: client}
			}

			flush := func(elapsed time.Duration) {
				t.Helper()
				clock.Advance(elapsed)
				if err := svc.flushProgressWindows(ctx, node); err != nil {
					t.Fatal(err)
				}
			}
			for _, tc := range []struct {
				id                        int64
				frameType, action, suffix string
				offset                    time.Duration
				in, out                   int64
			}{
				{12, "message", "message_update", "", 2 * time.Second, 0, 0},
				{13, "result", "turn/completed", "（入 1.2K / 出 20）", 3 * time.Second, 1200, 20},
			} {
				at := started.Add(tc.offset)
				// Mirror Writer.progressPayload, including both explicit counters.
				sendRunFrame(t, svc, node, strconv.FormatInt(tc.id, 10), "run.progress", map[string]any{
					"task_id": task.ID, "run_id": 8, "parent_run_id": nil,
					"role": "worker", "actor_id": "worker-a", "attempt": 1, "label": "",
					"type": tc.frameType, "action": tc.action, "ts": at, "elapsed_ms": tc.offset.Milliseconds(),
					"tokens_in": tc.in, "tokens_out": tc.out,
				})
				flush(44 * time.Second)
				if row, _ := latestExecutionCard(t, db, anchor); row.Key != before.Key {
					t.Errorf("event %d queued %s before the heartbeat interval, prior row %s", tc.id, row.Key, before.Key)
				}
				flush(time.Second)
				row, snapshot := latestExecutionCard(t, db, anchor)
				card := snapshot.IntakeCard
				if !card.Heartbeat || card.LastExecutionEvent != tc.id ||
					len(card.ActiveRuns) != 1 || !card.ActiveRuns[0].LastObservedAt.Equal(at) ||
					card.ActiveRuns[0].ElapsedMS != tc.offset.Milliseconds() {
					t.Errorf("event %d did not advance real activity at 45s, row %s, cursor %d, runs %+v",
						tc.id, row.Key, card.LastExecutionEvent, card.ActiveRuns)
				}
				if !reflect.DeepEqual(card.Groups, original.IntakeCard.Groups) ||
					!reflect.DeepEqual(card.Workers, original.IntakeCard.Workers) ||
					len(card.ActiveRuns) != 1 || card.ActiveRuns[0].Activity != original.IntakeCard.ActiveRuns[0].Activity {
					t.Errorf("event %d changed the projected action or history: %+v", tc.id, card)
				}
				if suffix := ExecutionUsageSuffix(card, "worker", "worker-a", 8); suffix != tc.suffix {
					t.Errorf("event %d usage = %q, want %q", tc.id, suffix, tc.suffix)
				}
				before = row
			}
			// Codex reports historic totals using a native action and a fresh
			// timestamp. The usage update must stay separate from run activity.
			counters := map[string]any{
				"task_id": task.ID, "run_id": 8, "parent_run_id": nil,
				"role": "worker", "actor_id": "worker-a", "attempt": 1, "label": "",
				"type": "turn", "action": "thread/tokenUsage/updated",
				"ts": started.Add(time.Minute), "elapsed_ms": 60000, "tokens_in": 1500, "tokens_out": 30,
			}
			sendRunFrame(t, svc, node, "14", "run.progress", counters)
			flush(store.ExecutionHeartbeatInterval)
			_, updated := latestExecutionCard(t, db, anchor)
			card := updated.IntakeCard
			if card.LastExecutionEvent != 13 || len(card.ActiveRuns) != 1 ||
				!card.ActiveRuns[0].LastObservedAt.Equal(started.Add(3*time.Second)) {
				t.Errorf("token usage backfill changed activity, cursor %d, runs %+v", card.LastExecutionEvent, card.ActiveRuns)
			}
			if suffix := ExecutionUsageSuffix(card, "worker", "worker-a", 8); suffix != "（入 1.5K / 出 30）" {
				t.Errorf("token usage backfill = %q", suffix)
			}
			if cold {
				counters["task_id"], counters["type"], counters["action"] = "unbound", "message", "message_update"
				sendRunFrame(t, svc, node, "15", "run.progress", counters)
			}
			if n := countKeys(t, db, "progress:"); n != 0 {
				t.Fatalf("observations queued %d standalone summaries", n)
			}
			if cold && len(node.taskIndex) != 0 {
				t.Fatalf("heartbeat unexpectedly hydrated the live index: %+v", node.taskIndex)
			}
		})
	}
}
