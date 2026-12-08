package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestAcceptedLeadReplyDelivery(t *testing.T) {
	for _, phase := range []string{stateRunning, stateReviewing, stateNeedsInput, stateReadyMerge} {
		t.Run(phase, func(t *testing.T) {
			svc, st := newTestService(t, testRoute("quiet"))
			binding := seedBinding(t, st, testIssue, testRequester, phase)
			if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
				t.Fatal(err)
			}
			daemon := newMockDaemon()
			daemon.setTask(testTask(phase), nil)
			client := daemon.roundTripperClient()
			svc.Owners[testRepo] = client
			frame := daemonclient.Event{Type: "task.lead_reply", ID: "20", Data: []byte(
				`{"task_id":"t1","turn_id":42,"decision_id":42,"status":"answer","text":"Public answer","raw_reply":"private"}`)}
			for _, id := range []string{"20", "21"} {
				frame.ID = id
				node := &nodeState{client: client}
				if err := svc.handleEvent(t.Context(), node, frame); err != nil {
					t.Fatal(err)
				}
			}
			if got := countKeys(t, st, "lead-reply:"); got != 1 {
				t.Fatalf("accepted reply outbox rows = %d, want 1", got)
			}
			if got := countKeys(t, st, "notify:"); got != 0 {
				t.Fatalf("reply altered attention notifications: %d rows", got)
			}
			rows, err := st.PendingOutbox(t.Context(), 10)
			if err != nil {
				t.Fatal(err)
			}
			var row store.Outbox
			for _, candidate := range rows {
				if strings.HasPrefix(candidate.Key, "lead-reply:") {
					row = candidate
				}
			}
			if p := decodePayload(t, row); p.Text != "Public answer" || row.Root || row.RootMessageID != binding.RootMessageID || row.ChatID != binding.ChatID {
				t.Fatalf("wrong public reply or destination: %+v, %+v", row, p)
			}
		})
	}
}

func TestLeadReplyResyncRepairsOnlyOriginallyBoundTask(t *testing.T) {
	for _, name := range []string{"expired cursor", "cold bootstrap", "terminal snapshot"} {
		t.Run(name, func(t *testing.T) { testLeadReplyBackfill(t, name) })
	}
}

func testLeadReplyBackfill(t *testing.T, mode string) {
	svc, st := newTestService(t, testRoute("quiet"))
	snapshotState := stateRunning
	if mode == "terminal snapshot" {
		snapshotState = stateCancelled
	}
	binding := seedBinding(t, st, testIssue, testRequester, snapshotState)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	if mode != "cold bootstrap" {
		if err := st.SetCursor(ctx, testNode, "10"); err != nil {
			t.Fatal(err)
		}
	}
	daemon := newMockDaemon()
	t.Cleanup(daemon.close)
	task := testTask(snapshotState)
	daemon.setSnapshot([]daemonclient.Task{task}, "50")
	// Task detail can be newer than the task list when cancellation commits
	// between those reads. The accepted reply belongs to the same binding.
	current := task
	current.State = stateCancelled
	current.Revision++
	daemon.setTask(current, nil)
	recovered := daemonclient.LeadReply{TaskID: task.ID, TurnID: 3, DecisionID: 3,
		Status: "answer", Text: "Recovered public reply", AcceptedAt: binding.CreatedAt.Add(time.Second)}
	older := recovered
	older.DecisionID, older.AcceptedAt = 2, binding.CreatedAt.Add(-time.Second)
	foreign := recovered
	foreign.TaskID, foreign.DecisionID = "another-task", 4
	daemon.leadReplies = []daemonclient.LeadReply{older, recovered, foreign}
	client := daemon.client()
	svc.Owners[testRepo] = client
	done := make(chan error, 1)
	go func() { done <- svc.RunNode(ctx, client) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("node stream did not stop")
		}
	}()
	if mode != "cold bootstrap" {
		if err := daemon.sendFrame("event: resync\ndata: {}\n\n"); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, st, func() bool {
		cursor, _ := st.Cursor(ctx, testNode)
		return cursor == "50"
	}, "resync cursor after accepted reply recovery")
	if got := countKeys(t, st, "lead-reply:"); got != 1 {
		t.Errorf("snapshot-only outbox replies = %d, want 1", got)
	}
	if err := daemon.sendEvent("51", "task.lead_reply", recovered); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		cursor, _ := st.Cursor(ctx, testNode)
		return cursor == "51"
	}, "cursor after duplicate delivery")
	if got := countKeys(t, st, "lead-reply:"); got != 1 {
		t.Fatalf("recovered accepted replies = %d, want 1", got)
	}
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("resync changed quiet notification count: %d", got)
	}
	t.Log("reply outbox rows=1 after SSE duplicate, attention notification rows=0")
}

func TestLeadReplyBackfillFailureLeavesCursorForRetry(t *testing.T) {
	ctx := t.Context()
	svc, st := newTestService(t, testRoute("quiet"))
	binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCursor(ctx, testNode, "10"); err != nil {
		t.Fatal(err)
	}
	daemon := newMockDaemon()
	task := testTask(stateRunning)
	daemon.setSnapshot([]daemonclient.Task{task}, "50")
	daemon.setTask(task, nil)
	daemon.leadReplies = []daemonclient.LeadReply{{
		TaskID: task.ID, TurnID: 3, DecisionID: 3, Status: "answer",
		Text: "Recovered public reply", AcceptedAt: binding.CreatedAt.Add(time.Second),
	}}
	attempts := 0
	client := daemonclient.New(testNode, "http://in-memory", "fixture-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/v1/tasks/t1" {
				attempts++
				if attempts == 1 {
					rec := httptest.NewRecorder()
					writeJSON(rec, http.StatusServiceUnavailable, errBody("unavailable", "fixture-token\nupstream busy"))
					return rec.Result(), nil
				}
			}
			return daemon.transport(nil).RoundTrip(r)
		}),
	})
	svc.Owners[testRepo] = client
	work := make(chan nodeWork)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for item := range work {
			item.done <- item.run(ctx)
		}
	}()
	defer func() { close(work); <-done }()
	node := &nodeState{client: client, resynced: true}
	if err := svc.bootstrap(ctx, node, work); err == nil {
		t.Fatal("expected task read failure")
	} else if summary := client.ErrorSummary(err); !strings.Contains(summary, "Lead reply backfill") ||
		strings.ContainsAny(summary, "\r\n") || strings.Contains(summary, "fixture-token") {
		t.Fatalf("unsafe or unscoped cause: %q", summary)
	}
	if cursor, err := st.Cursor(ctx, testNode); cursor != "10" || err != nil {
		t.Fatalf("failed backfill advanced cursor to %q (%v)", cursor, err)
	}
	if got := countKeys(t, st, "lead-reply:"); got != 0 {
		t.Fatalf("failed backfill enqueued %d replies", got)
	}
	if err := svc.bootstrap(ctx, node, work); err != nil {
		t.Fatal(err)
	}
	if cursor, err := st.Cursor(ctx, testNode); cursor != "50" || err != nil {
		t.Fatalf("settled backfill cursor = %q (%v)", cursor, err)
	}
	if replies, notifications := countKeys(t, st, "lead-reply:"), countKeys(t, st, "notify:"); attempts != 2 || replies != 1 || notifications != 0 {
		t.Fatalf("detail attempts=%d reply outbox=%d attention notifications=%d", attempts, replies, notifications)
	}
}

func TestBoundConversationRoutesOrdinaryMessagesToLead(t *testing.T) {
	for _, tc := range []struct {
		state    string
		kind     string
		retained bool
	}{
		{state: stateRunning},
		{state: stateReviewing},
		{state: stateNeedsInput, kind: kindNeedsInput},
		{state: stateReadyMerge, kind: kindReadyToMerge},
		{state: stateQueued, kind: kindNeedsInput, retained: true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			var attention *daemonclient.Attention
			if tc.kind != "" {
				attention = testAttention(tc.kind, 9, 5)
			}
			svc, _, daemon := boundRoutingHarness(t, tc.state, attention)
			daemon.leadConversation = tc.retained
			daemon.setMutationResult(map[string]any{
				"id": "t1", "issue_key": testIssue, "repo": testRepo, "issue_number": 7,
				"state": tc.state, "revision": 10,
			})
			const question = "Can the Lead explain the current blocker?"
			deliver(t, svc, testOther, question)
			deliver(t, svc, testOther, question)
			calls := daemon.recorded()
			if len(calls) != 1 || calls[0].Path != "/api/v1/tasks/t1/reply" || calls[0].Key == "" {
				t.Fatalf("ordinary message did not produce one idempotent reply: %+v", calls)
			}
			var body struct {
				Text        string `json:"text"`
				Source      string `json:"reply_source"`
				AttentionID int64  `json:"attention_id"`
				Revision    int64  `json:"revision"`
			}
			if err := json.Unmarshal([]byte(calls[0].Body), &body); err != nil || body.Text != question || body.Source != "feishu" {
				t.Fatalf("unexpected bound reply body: %s (%v)", calls[0].Body, err)
			}
			if attention != nil && (body.AttentionID != attention.ID || body.Revision != attention.Revision) {
				t.Fatalf("reply lost attention id/revision: %+v", body)
			}
		})
	}
}
