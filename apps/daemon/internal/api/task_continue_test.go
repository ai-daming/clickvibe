package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func seedContinueTask(t *testing.T, db *store.Store, number int, state string) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Add(time.Duration(number) * time.Second)
	repo := "example/project"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
		IssueKey: fmt.Sprintf("%s#%d", repo, number), Repo: repo, IssueNumber: number,
		Title: "continue fixture", State: state, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("seeded issue #%d not found", number)
	return store.Task{}
}

func seedMergedPartialTask(t *testing.T, db *store.Store, number int) store.Task {
	t.Helper()
	task := seedContinueTask(t, db, number, store.Merged)
	merged, err := db.UpdateTask(context.Background(), task.ID, store.Merged, func(task *store.Task) error {
		task.PRNumber = 17
		task.PRURL = "https://github.com/example/project/pull/17"
		task.PartialDelivery = &store.TaskPartialDelivery{
			TurnID: 7, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return merged
}

// The continue action runs the store transition through the ordinary action
// route: 200 with the fresh queued task snapshot, an exact replay from the
// idempotency journal, a scheduler wake on the first apply, and the typed
// 409 continue_unavailable body for every ineligible task.
func TestContinueActionRoute(t *testing.T) {
	db := openStore(t, 100)
	merged := seedMergedPartialTask(t, db, 1)
	var wakes int32
	h := New(Options{
		Store: db, Token: "test-token",
		Wake: func() { atomic.AddInt32(&wakes, 1) },
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, raw []byte) (store.Task, error) {
			return hitl.Apply(ctx, tx, id, action, hitl.ChannelControlAPI, raw)
		},
	})
	headers := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "continue-1"}

	path := "/api/v1/tasks/" + merged.ID + "/actions/continue"
	resp := request(h, http.MethodPost, path, "", headers)
	requireCode(t, resp, 200)
	var payload struct {
		Task store.Task `json:"task"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("continue response: %v\n%s", err, resp.Body)
	}
	task := payload.Task
	if task.State != store.Queued || task.PRNumber != 0 || task.PRURL != "" ||
		task.PartialDelivery != nil || len(task.Steering) != 0 ||
		len(task.DeliveryHistory) != 1 || task.DeliveryHistory[0].Round != 1 ||
		task.DeliveryHistory[0].PRNumber != 17 ||
		task.DeliveryHistory[0].PRURL != "https://github.com/example/project/pull/17" ||
		task.DeliveryHistory[0].Remaining != "- [ ] 真实机构验收" ||
		!slices.Equal(task.DeliveryHistory[0].Deferred, []string{"真实机构验收"}) {
		t.Fatalf("continue response lost the fresh round shape: %s", resp.Body)
	}
	if got := atomic.LoadInt32(&wakes); got != 1 {
		t.Fatalf("scheduler wakes = %d, want 1 after the first apply", got)
	}

	replay := request(h, http.MethodPost, path, "", headers)
	requireCode(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != resp.Body.String() {
		t.Fatalf("replay = %q header %q, want the journaled response",
			replay.Body.String(), replay.Header().Get("Idempotent-Replay"))
	}
	if got := atomic.LoadInt32(&wakes); got != 1 {
		t.Fatalf("replay woke the scheduler again (%d wakes), want no wake", got)
	}

	readBack, err := db.Task(context.Background(), merged.ID)
	if err != nil || readBack.State != store.Queued || readBack.Revision != merged.Revision+1 {
		t.Fatalf("continued row = %+v (%v), want one committed transition", readBack, err)
	}

	for _, tc := range []struct {
		number int
		state  string
		name   string
		// withoutPR leaves a merged partial delivery without a pull request
		// identity: a broken row, refused with its own line.
		withoutPR bool
	}{
		{10, store.Queued, "queued", false},
		{11, store.Running, "running", false},
		{12, store.NeedsInput, "needs_input", false},
		{13, store.Cancelled, "cancelled", false},
		// merged without a partial-delivery record
		{14, store.Merged, "merged", false},
		{15, store.Merged, "merged-without-pr-identity", true},
	} {
		t.Run("409-"+tc.name, func(t *testing.T) {
			task := seedContinueTask(t, db, tc.number, tc.state)
			if tc.state == store.Queued || tc.withoutPR {
				if _, err := db.UpdateTask(context.Background(), task.ID, tc.state, func(task *store.Task) error {
					task.PartialDelivery = &store.TaskPartialDelivery{TurnID: 3}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := db.Task(context.Background(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			// Each refusal is spelled out here on purpose instead of being
			// read back from the function under test: the contract promises
			// fixed single lines that say why the task cannot start another
			// round.
			want := "Only a merged partial delivery can start another round; this task is " + before.State + "."
			switch {
			case tc.withoutPR:
				want = "Only a merged partial delivery can start another round; this task's partial delivery carries no pull request identity, so its finished round cannot be recorded."
			case tc.state == store.Merged:
				want = "Only a merged partial delivery can start another round; this task merged without a partial-delivery record."
			}
			requireAPIError(t, request(h, http.MethodPost, "/api/v1/tasks/"+task.ID+"/actions/continue", "", headersWithoutKey(headers)),
				http.StatusConflict, "continue_unavailable", want)
			after, err := db.Task(context.Background(), task.ID)
			if err != nil || after.Revision != before.Revision {
				t.Fatalf("refused task changed: %+v (%v)", after, err)
			}
		})
	}
	if got := atomic.LoadInt32(&wakes); got != 1 {
		t.Fatalf("refusals woke the scheduler (%d wakes), want none", got)
	}
}
