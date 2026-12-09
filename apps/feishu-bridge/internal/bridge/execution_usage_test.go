package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestExecutionUsageProjectionKeepsExactIdentityAndBoundedModels(t *testing.T) {
	card := &store.IntakeCard{}
	add := func(id int64, actor, model string, in, out *int64) {
		t.Helper()
		upsertExecutionUsage(card, executionLifecycleUsage("run.finished", daemonclient.RunLifecycle{
			RunID: id, Role: "worker", ActorID: actor, Model: model, TokensIn: in, TokensOut: out,
		}))
	}
	add(1, "", "a", new(int64(1200)), nil)
	add(2, "other", "a", new(int64(3000)), nil)
	add(3, "actor", "default", new(int64(25)), nil)
	if got := ExecutionUsageSuffix(card, "worker", "actor", 3); got != "（入 25）" {
		t.Fatalf("unresolved model lost or misattributed its counters: %q", got)
	}
	if got := ExecutionUsageSuffix(card, "worker", "", 1); got != "（a，入 1.2K）" {
		t.Fatalf("legacy exact-run usage = %q", got)
	}
	// An exact run can gain its identity from metadata. Conflicting
	// identities cannot move it or replace its counters/models.
	upsertExecutionUsage(card, executionLifecycleUsage("run.model_resolved", daemonclient.RunLifecycle{
		RunID: 1, Role: "worker", ActorID: "actor", Model: "a",
	}))
	add(1, "other", "wrong", new(int64(9999)), nil)
	add(4, "actor", "b", nil, new(int64(0)))
	add(5, "actor", "c", nil, nil)
	add(6, "actor", "d", new(int64(25)), nil)
	if got := ExecutionUsageSuffix(card, "worker", "actor", 6); got != "（a，入 1.2K；b；c；入 25；+1）" {
		t.Fatalf("bounded aggregate with the reserved bare bucket = %q", got)
	}
	if got := ExecutionUsageSuffix(card, "worker", "other", 2); got != "（a，入 3K）" {
		t.Fatalf("same model of a different worker = %q", got)
	}
	card.Workers = []store.ExecutionWorker{{RunID: 1}, {RunID: 6, ActorID: "actor"}}
	if got := ExecutionUsageSuffix(card, "worker", "", 1); got != "" {
		t.Fatalf("legacy placeholder duplicated the resolved actor's usage: %q", got)
	}

	secret := "ghp_" + strings.Repeat("a", 30)
	add(7, "untrusted", "model\n"+secret+"\u202e", new(int64(50)), nil)
	add(8, "untrusted", strings.Repeat("x", 80)+"1", new(int64(70)), nil)
	add(9, "untrusted", strings.Repeat("x", 80)+"2", new(int64(80)), nil)
	got := ExecutionUsageSuffix(card, "worker", "untrusted", 9)
	payload, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), secret) || strings.ContainsAny(got, "\n\u202e") ||
		!strings.Contains(got, "model [REDACTED]，入 50") {
		t.Fatalf("unsafe model label projected: %q, ledger %s", got, payload)
	}
	parts := strings.Split(strings.TrimSuffix(got, "）"), "；")
	if len(parts) != 3 || !slices.ContainsFunc(parts, func(s string) bool { return strings.HasSuffix(s, "，入 70") }) ||
		!slices.ContainsFunc(parts, func(s string) bool { return strings.HasSuffix(s, "，入 80") }) {
		t.Fatalf("distinct clipped models combined their totals: %q", got)
	}
}

func TestExecutionUsageLedgerOutlivesWorkerActivityWindow(t *testing.T) {
	svc, db := newTestService(t, testRoute("compact"))
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref}}
	const runs = 64
	for id := int64(1); id <= runs; id++ {
		run := daemonclient.RunLifecycle{
			TaskID: ref.taskID, RunID: id, Role: "worker", ActorID: "a", Attempt: id,
			Label: "同名", Model: "m", StartedAt: time.Unix(id*2, 0),
		}
		sendRunFrame(t, svc, node, strconv.FormatInt(id*2, 10), "run.started", run)
		run.Status, run.FinishedAt, run.TokensIn = "done", time.Unix(id*2+1, 0), new(int64(100))
		sendRunFrame(t, svc, node, strconv.FormatInt(id*2+1, 10), "run.finished", run)
	}
	_, payload := latestExecutionCard(t, db, executionCardKey(testIssue))
	card := payload.IntakeCard
	group := findExecutionGroup(card, "worker", "a", runs)
	if len(card.RunUsage) != runs || group == nil || len(group.Events) != store.ExecutionGroupDetailLimit ||
		ExecutionUsageSuffix(card, "worker", "a", runs) != "（m，入 6.4K）" {
		t.Fatalf("activity capacity truncated accounting: runs=%d group=%+v suffix=%q",
			len(card.RunUsage), group, ExecutionUsageSuffix(card, "worker", "a", runs))
	}
}

func TestExecutionUsageMergedHistoryUsesExactRunAndMissingCounters(t *testing.T) {
	svc, db := newTestService(t, testRoute("compact"))
	ctx := t.Context()
	running := testTask(stateRunning)
	seedBinding(t, db, testIssue, testRequester, stateRunning)
	if err := db.UpdateBindingTask(ctx, testIssue, testNode, running.ID); err != nil {
		t.Fatal(err)
	}
	merged := running
	merged.State = stateMerged
	merged.Revision++
	gets := 0
	client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
		Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
			gets++
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+running.ID {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id": merged.ID, "issue_key": merged.IssueKey,
				"runs": []map[string]any{
					{"id": 7, "role": "worker", "actor_id": "a", "status": "failed", "model": "alpha", "tokens_in": 1200},
					{"id": 8, "role": "worker", "actor_id": "a", "status": "done", "model": "beta", "tokens_out": 600},
					{"id": 9, "role": "worker", "actor_id": "a", "status": "running", "model": "active", "tokens_in": 800},
					{"id": 10, "role": "lead", "status": "done", "model": "alpha", "tokens_out": 1800},
					{"id": 11, "role": "worker", "actor_id": "a", "status": "done", "model": "silent", "tokens_in": 0, "tokens_out": 0},
				},
			})
		}),
	})
	svc.Owners[testRepo] = client
	node := &nodeState{
		client: client, taskIndex: make(map[string]taskRef),
		revs: make(map[string]int64), progress: make(map[string]*progressWindow),
	}
	// Cold, unindexed metadata uses the local binding. Its optional
	// counters do not participate in accounting.
	sendRunFrame(t, svc, node, "11", "run.model_resolved", map[string]any{
		"task_id": running.ID, "run_id": 8, "role": "worker", "actor_id": "a", "model": "beta", "tokens_in": 99900,
	})
	sendRunFrame(t, svc, node, "12", "task.updated", running)
	sendRunFrame(t, svc, node, "13", "run.started", daemonclient.RunLifecycle{
		TaskID: running.ID, RunID: 8, Role: "worker", ActorID: "a", Label: "组", Attempt: 2,
	})
	sendRunFrame(t, svc, node, "14", "run.progress", map[string]any{
		"task_id": running.ID, "run_id": 8, "role": "worker", "tokens_in": 2000, "tokens_out": 900,
	})
	if gets != 0 {
		t.Fatalf("run frames triggered %d task detail GETs", gets)
	}
	anchor := executionCardKey(testIssue)
	_, before := latestExecutionCard(t, db, anchor)
	sendRunFrame(t, svc, node, "15", "task.updated", merged)
	_, after := latestExecutionCard(t, db, anchor)
	card := after.IntakeCard
	group := findExecutionGroup(card, "worker", "a", 8)
	if gets != 1 || !card.Finished || group == nil || !slices.Equal(groupTexts(*group), []string{"已派发"}) ||
		!slices.Equal(before.IntakeCard.Workers, card.Workers) {
		t.Fatalf("merged hydration changed activities or added GETs: gets=%d %+v", gets, card)
	}
	if got := ExecutionUsageSuffix(card, "worker", "a", 8); got != "（alpha，入 1.2K；beta，入 2K / 出 600；silent）" {
		t.Fatalf("merged Worker usage = %q", got)
	}
	if got := ExecutionUsageSuffix(card, "lead", "", 0); got != "（alpha，出 1.8K）" {
		t.Fatalf("merged Lead usage = %q", got)
	}
	for _, want := range []string{"🧑‍✈️ Lead(alpha) 出 1.8K", "🛠️ Worker(alpha) 入 1.2K"} {
		if !strings.Contains(card.MergedTokens, want) {
			t.Errorf("merged role/model overview missing %q in %q", want, card.MergedTokens)
		}
	}
}

func TestExecutionUsageProducerZeroCounters(t *testing.T) {
	card := &store.IntakeCard{}
	const model = "m"
	readProgress := func(id int64, counters string) {
		t.Helper()
		var frame daemonclient.ProgressFrame
		wire := fmt.Sprintf(`{"run_id":%d,"role":"worker","actor_id":"a",%s}`, id, counters)
		if err := json.Unmarshal([]byte(wire), &frame); err != nil {
			t.Fatal(err)
		}
		upsertExecutionUsage(card, executionProgressUsage(frame))
	}
	readFinished := func(id int64, counters string) {
		t.Helper()
		var frame daemonclient.RunLifecycle
		wire := fmt.Sprintf(`{"run_id":%d,"role":"worker","actor_id":"a","status":"done","model":"m",%s}`, id, counters)
		if err := json.Unmarshal([]byte(wire), &frame); err != nil {
			t.Fatal(err)
		}
		upsertExecutionUsage(card, executionLifecycleUsage("run.finished", frame))
	}
	assertCounts := func(id int64, in, out *int64) {
		t.Helper()
		run := card.RunUsage[id]
		if !reflect.DeepEqual(run.TokensIn, in) || !reflect.DeepEqual(run.TokensOut, out) {
			t.Fatalf("run %d counter presence or values differ: %+v", id, run)
		}
	}

	upsertExecutionUsage(card, executionLifecycleUsage("run.started", daemonclient.RunLifecycle{
		RunID: 1, Role: "worker", ActorID: "a", Model: model,
	}))
	readProgress(1, `"tokens_in":0,"tokens_out":0`)
	assertCounts(1, nil, nil)
	readFinished(1, `"tokens_in":0,"tokens_out":0`)
	assertCounts(1, nil, nil)
	var history []daemonclient.TaskRun
	if err := json.Unmarshal([]byte(`[
		{"id":1,"role":"worker","actor_id":"a","status":"done","model":"m","tokens_in":0,"tokens_out":0},
		{"id":2,"role":"worker","actor_id":"a","status":"done","model":"m","tokens_in":0,"tokens_out":0},
		{"id":3,"role":"worker","actor_id":"a","status":"failed","model":"m","tokens_out":0},
		{"id":4,"role":"worker","actor_id":"a","status":"done","model":"m","tokens_in":0,"tokens_out":0}
	]`), &history); err != nil {
		t.Fatal(err)
	}
	applyTerminalExecutionUsage(card, history[:3])
	assertCounts(2, nil, nil)
	assertCounts(3, nil, nil)
	if got := ExecutionUsageSuffix(card, "worker", "a", 1); got != "（m）" {
		t.Fatalf("zero-only producer frames should render model alone, got %q", got)
	}

	readProgress(4, `"tokens_in":1200,"tokens_out":0`)
	readFinished(4, `"tokens_in":0,"tokens_out":0`)
	assertCounts(4, new(int64(1200)), new(int64(0)))
	applyTerminalExecutionUsage(card, history[3:])
	assertCounts(4, new(int64(1200)), new(int64(0)))
	readProgress(5, `"tokens_in":1400,"tokens_out":10`)
	readFinished(5, `"tokens_in":0,"tokens_out":20`)
	assertCounts(5, new(int64(1400)), new(int64(20)))
	readProgress(6, `"tokens_in":0`)
	assertCounts(6, nil, nil)
	readFinished(6, `"tokens_out":18`)
	assertCounts(6, nil, new(int64(18)))
	if got := ExecutionUsageSuffix(card, "worker", "a", 4); got != "（m，入 2.6K / 出 38）" {
		t.Fatalf("partial and known-zero aggregation = %q", got)
	}
	readProgress(7, `"tokens_in":700,"tokens_out":0`)
	readFinished(7, `"tokens_in":750,"tokens_out":0`)
	readProgress(7, `"tokens_in":800,"tokens_out":20`)
	assertCounts(7, new(int64(750)), new(int64(0)))
}

func TestExecutionUsageLegacyZeroOnlySnapshot(t *testing.T) {
	card := &store.IntakeCard{RunUsage: map[int64]store.RunUsage{
		1: {Role: "worker", ActorID: "a", Model: "m", TokensIn: new(int64(0)), TokensOut: new(int64(0)),
			TerminalIn: true, TerminalOut: true},
	}}
	if got := ExecutionUsageSuffix(card, "worker", "a", 1); got != "（m）" {
		t.Fatalf("legacy zero-only usage rendered as observed: %q", got)
	}
	upsertExecutionUsage(card, executionProgressUsage(daemonclient.ProgressFrame{
		Progress: daemonclient.Progress{RunID: 1, Role: "worker", ActorID: "a"},
		TokensIn: new(int64(1200)), TokensOut: new(int64(0)),
	}))
	if got := ExecutionUsageSuffix(card, "worker", "a", 1); got != "（m，入 1.2K / 出 0）" {
		t.Fatalf("legacy zero-only terminal flags blocked observed usage: %q", got)
	}
}

func TestExecutionUsageBareCountersBucket(t *testing.T) {
	card := &store.IntakeCard{}
	add := func(id int64, role, actor, model string, in, out *int64) {
		t.Helper()
		upsertExecutionUsage(card, executionLifecycleUsage("run.finished", daemonclient.RunLifecycle{
			RunID: id, Role: role, ActorID: actor, Model: model, TokensIn: in, TokensOut: out,
		}))
	}
	// Absent and unresolved models share one bare counters bucket, and a
	// zero-only producer pair adds no placeholder to it.
	add(1, "worker", "a", "default", new(int64(25)), nil)
	add(2, "worker", "a", "", nil, new(int64(600)))
	add(3, "worker", "a", "default", new(int64(0)), new(int64(0)))
	if got := ExecutionUsageSuffix(card, "worker", "a", 1); got != "（入 25 / 出 600）" {
		t.Fatalf("bare counters bucket = %q", got)
	}
	if got := ExecutionUsageSuffix(card, "lead", "", 0); got != "" {
		t.Fatalf("worker bare counters leaked into Lead: %q", got)
	}

	// A named model keeps rendering alone, and another actor's bare
	// counters stay out of this projection.
	add(4, "worker", "a", "m", new(int64(0)), new(int64(0)))
	add(5, "worker", "b", "", new(int64(70)), nil)
	if got := ExecutionUsageSuffix(card, "worker", "a", 4); got != "（m；入 25 / 出 600）" {
		t.Fatalf("model-only beside the bare bucket or leaked actor = %q", got)
	}
	if got := ExecutionUsageSuffix(card, "worker", "b", 5); got != "（入 70）" {
		t.Fatalf("other actor's own bucket = %q", got)
	}

	// Resolving the exact run's model folds its existing evidence into
	// the named total once, leaving no duplicated bare bucket.
	upsertExecutionUsage(card, executionLifecycleUsage("run.model_resolved", daemonclient.RunLifecycle{
		RunID: 1, Role: "worker", ActorID: "a", Model: "m",
	}))
	if got := ExecutionUsageSuffix(card, "worker", "a", 4); got != "（m，入 25；出 600）" {
		t.Fatalf("resolved exact run duplicated its evidence: %q", got)
	}

	// Named overflow keeps its limit and indication, while every bare run
	// still folds into the single reserved bucket.
	add(6, "worker", "a", "p", new(int64(1)), nil)
	add(7, "worker", "a", "q", new(int64(2)), nil)
	add(8, "worker", "a", "r", new(int64(3)), nil)
	add(9, "worker", "a", "s", new(int64(4)), nil)
	add(10, "worker", "a", "", new(int64(30)), new(int64(0)))
	if got := ExecutionUsageSuffix(card, "worker", "a", 10); got != "（m，入 25；p，入 1；q，入 2；入 30 / 出 600；+2）" {
		t.Fatalf("bounded overflow with the reserved bucket = %q", got)
	}

	// Task-wide roles project their own bare counters, and a legacy
	// anonymous exact run resolves only through its bare evidence.
	add(11, "review", "", "", new(int64(90)), nil)
	if got := ExecutionUsageSuffix(card, "reviewer", "", 0); got != "（入 90）" {
		t.Fatalf("reviewer bare counters = %q", got)
	}
	add(12, "worker", "", "", new(int64(40)), nil)
	if got := ExecutionUsageSuffix(card, "worker", "", 12); got != "（入 40）" {
		t.Fatalf("anonymous exact-run bare counters = %q", got)
	}
}
