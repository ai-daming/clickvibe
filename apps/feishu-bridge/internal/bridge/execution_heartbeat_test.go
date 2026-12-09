package bridge

import (
	"strconv"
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
