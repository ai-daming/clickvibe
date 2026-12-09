package bridge

import (
	"encoding/json"
	"net/http"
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
	if got := ExecutionUsageSuffix(card, "worker", "actor", 3); got != "" {
		t.Fatalf("unresolved or anonymous run attributed to another Worker: %q", got)
	}
	if got := ExecutionUsageSuffix(card, "worker", "", 1); got != " · 🪙 a 入 1.2K" {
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
	if got := ExecutionUsageSuffix(card, "worker", "actor", 6); got != " · 🪙 a 入 1.2K, b 出 0, c, +1" {
		t.Fatalf("bounded aggregate = %q", got)
	}
	if got := ExecutionUsageSuffix(card, "worker", "other", 2); got != " · 🪙 a 入 3K" {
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
		!strings.Contains(got, "model [REDACTED] 入 50") {
		t.Fatalf("unsafe model label projected: %q, ledger %s", got, payload)
	}
	parts := strings.Split(got, ", ")
	if len(parts) != 3 || !slices.ContainsFunc(parts, func(s string) bool { return strings.HasSuffix(s, " 入 70") }) ||
		!slices.ContainsFunc(parts, func(s string) bool { return strings.HasSuffix(s, " 入 80") }) {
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
		ExecutionUsageSuffix(card, "worker", "a", runs) != " · 🪙 m 入 6.4K" {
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
	if got := ExecutionUsageSuffix(card, "worker", "a", 8); got != " · 🪙 alpha 入 1.2K, beta 2K/600" {
		t.Fatalf("merged Worker usage = %q", got)
	}
	if got := ExecutionUsageSuffix(card, "lead", "", 0); got != " · 🪙 alpha 出 1.8K" {
		t.Fatalf("merged Lead usage = %q", got)
	}
	for _, want := range []string{"🧑‍✈️ Lead(alpha) 出 1.8K", "🛠️ Worker(alpha) 入 1.2K"} {
		if !strings.Contains(card.MergedTokens, want) {
			t.Errorf("merged role/model overview missing %q in %q", want, card.MergedTokens)
		}
	}
}
