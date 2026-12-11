package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestExecutionUsageMergedSSEPatchDisposition(t *testing.T) {
	const (
		root        = "om_root1"
		thread      = "om_thread"
		mergedKey   = execCardAnchor + "/update/state/merged/2"
		workerUsage = "已派发 · （worker-model，入 1.2K / 出 20）"
	)
	for _, tc := range []struct {
		name    string
		dropAck bool
	}{
		{name: "definite rejection"},
		{name: "acknowledgement loss", dropAck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{
				patchAccept: mergedCardHeader, patchStatus: http.StatusBadRequest, dropFirst: tc.dropAck,
				patchBody: `{"code":230099,"msg":"fixture rejection Bearer private-response-token"}`,
			}
			uuid := fmt.Sprintf("%x", sha256.Sum256([]byte(mergedKey)))[:50]
			var fallbackRequests atomic.Int32
			fx.onTextReply = func(ctx context.Context, db *store.Store, gotUUID, text string) {
				if gotUUID != uuid {
					return
				}
				fallbackRequests.Add(1)
				row, err := db.OutboxItem(ctx, mergedKey)
				if err != nil {
					t.Errorf("read fallback during Feishu text request: %v", err)
					return
				}
				var p store.OutboundPayload
				if err := json.Unmarshal(row.Payload, &p); err != nil {
					t.Errorf("decode fallback during Feishu text request: %v", err)
					return
				}
				if row.Status != store.OutboxPending || row.MessageID != "" ||
					row.Bot != testBotName || row.ChatID != testChatID || row.ThreadID != thread ||
					row.RootMessageID != root || p.ReplyTo != root || p.Text != text ||
					p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" ||
					p.ArchivedExecutionCard == nil || p.ArchivedExecutionCard.RunUsage[8].Model != "worker-model" ||
					p.ArchivedExecutionCard.RunUsage[9].Model != "lead-model" {
					t.Errorf("fallback was not durably converted with its text, history and routing before send: %+v %s", row, row.Payload)
				}
			}
			h := newExecCardHarness(t, fx)
			ctx, stop := context.WithCancel(t.Context())
			running := daemonclient.Task{
				ID: testTaskID, Repo: testRepo, IssueKey: testRepo + "#17", IssueNumber: 17,
				State: "running", Revision: 1, Title: "交付验证", UpdatedAt: time.Now(),
			}
			const rootKey = "fixture-established-execution-topic"
			if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
				IssueKey: running.IssueKey, TaskID: running.ID, DaemonNodeID: testNodeID,
				Bot: testBotName, ChatID: testChatID, RootMessageID: root, ThreadID: thread,
			}, store.Outbox{Key: rootKey, Bot: testBotName, ChatID: testChatID}); err != nil {
				t.Fatal(err)
			}
			if err := h.db.CompleteOutbox(ctx, rootKey, root, thread); err != nil {
				t.Fatal(err)
			}
			merged := running
			merged.State, merged.Revision = "merged", 2
			h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(daemonclient.TaskDetail{Task: merged})
			})
			done := make(chan error, 1)
			go func() { done <- h.app.Bridge.RunNode(ctx, h.app.Nodes[testNodeID]) }()
			defer func() { stop(); <-done }()
			waitCursor := func(want string) {
				t.Helper()
				waitFor(t, "execution SSE "+want, func() bool {
					got, err := h.db.Cursor(ctx, testNodeID)
					return err == nil && got == want
				})
			}

			h.daemon.sendTaskUpdated(t, "1", running)
			h.daemon.sse <- "id: 2\nevent: run.started\ndata: " +
				`{"task_id":"t1","run_id":8,"actor_id":"worker-a","role":"worker","label":"交付验证","model":"worker-model","tokens_in":1200,"tokens_out":20}` + "\n\n"
			waitCursor("2")
			h.pollOutbox(t, ctx)
			if fx.createdCard() == "" || fx.textReplies.Load() != 1 {
				t.Fatalf("running execution did not create its card and ordinary start notice: replies=%q", fx.texts())
			}
			h.daemon.sse <- "id: 3\nevent: run.started\ndata: " +
				`{"task_id":"t1","run_id":9,"role":"lead","model":"lead-model","tokens_in":900}` + "\n\n"
			// A model-less Review run joins before the merge: its
			// output-only counters must reach the merged PATCH and the
			// rejection fallback through the bare counters bucket, without a
			// named model.
			h.daemon.sse <- "id: 4\nevent: run.started\ndata: " +
				`{"task_id":"t1","run_id":12,"role":"reviewer","tokens_out":60}` + "\n\n"
			h.daemon.sendTaskUpdated(t, "5", merged)
			waitCursor("5")
			row, err := h.db.OutboxItem(ctx, mergedKey)
			if err != nil {
				t.Fatal(err)
			}
			var snapshot store.OutboundPayload
			if err := json.Unmarshal(row.Payload, &snapshot); err != nil {
				t.Fatal(err)
			}
			if row.Status != store.OutboxPending || snapshot.ExecutionTaskID != running.ID ||
				snapshot.IntakeCard == nil || !snapshot.IntakeCard.CardOnly || !snapshot.IntakeCard.Finished {
				t.Fatalf("expected a production merged execution card snapshot: %+v %s", row, row.Payload)
			}

			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)
			status, receipt, marker := execCardRowState(t, ctx, h, mergedKey)
			texts := fx.texts()
			// Issue #440: the card renders the Worker row's model and
			// counters; the Lead/Review evidence stays in the persisted
			// RunUsage ledger the fallback carries (asserted onTextReply).
			if fx.patches.Load() != 1 || fx.reads.Load() != 0 ||
				!strings.Contains(fx.lastPatchContent(), workerUsage) {
				t.Fatalf("wrong Feishu PATCH activity: PATCH=%d GET=%d body=%q", fx.patches.Load(), fx.reads.Load(), fx.lastPatchContent())
			}
			// The Lead/Review evidence leaves the visible card with the
			// standalone run summary but stays in the persisted projection.
			mergedRow, err := h.db.OutboxItem(ctx, mergedKey)
			if err != nil {
				t.Fatal(err)
			}
			var mergedPayload store.OutboundPayload
			if err := json.Unmarshal(mergedRow.Payload, &mergedPayload); err != nil {
				t.Fatal(err)
			}
			projected := mergedPayload.IntakeCard
			if projected == nil {
				projected = mergedPayload.ArchivedExecutionCard
			}
			if projected == nil ||
				projected.RunUsage[9].Model != "lead-model" ||
				projected.RunUsage[9].TokensIn == nil || *projected.RunUsage[9].TokensIn != 900 ||
				projected.RunUsage[12].TokensOut == nil || *projected.RunUsage[12].TokensOut != 60 {
				t.Fatalf("merged projection lost Lead/Review usage evidence: %s", mergedRow.Payload)
			}
			if !strings.Contains(strings.Join(texts, "\n"), "🎉 已合并交付，本次需求完成。") {
				t.Fatalf("ordinary merge notice missing: %q", texts)
			}
			if tc.dropAck {
				if status != store.OutboxParked || receipt != "" || marker != execCardMessage ||
					fallbackRequests.Load() != 0 || len(texts) != 2 {
					t.Fatalf("ack loss disposition: status=%q receipt=%q marker=%q fallback=%d texts=%q",
						status, receipt, marker, fallbackRequests.Load(), texts)
				}
				requireSafeExecCardLog(t, fx, []string{"phase=merged", "feishu patch execution card: connection"}, "parked for human verification")
			} else {
				if status != store.OutboxSent || receipt != "om_sent_new" || marker != "" ||
					fallbackRequests.Load() != 1 || len(texts) != 3 {
					t.Fatalf("rejection disposition: status=%q receipt=%q marker=%q fallback=%d texts=%q",
						status, receipt, marker, fallbackRequests.Load(), texts)
				}
				var matching int
				for _, text := range texts {
					if strings.Contains(text, workerUsage) {
						matching++
					}
				}
				if matching != 1 {
					t.Fatalf("expected one durable text with the Worker usage row: %q", texts)
				}
				requireSafeExecCardLog(t, fx, []string{"phase=merged", "status=400", "code=230099"}, "execution card patch rejected")
			}
			if log := fx.logs.String(); strings.Contains(log, "private-response-token") || strings.Contains(log, workerUsage) {
				t.Fatalf("PATCH diagnostics exposed an HTTP body: %q", log)
			}
			t.Logf("Feishu PATCH=%d readback GET=%d ordinary text=2 fallback text=%d, outbox=%s",
				fx.patches.Load(), fx.reads.Load(), fallbackRequests.Load(), status)
		})
	}
}

func TestExecutionUsageProgressSSEWithoutModel(t *testing.T) {
	fx := &execCardFixture{patchAccept: "正在思考"}
	h := newExecCardHarness(t, fx)
	clockStart := time.Now()
	var advance atomic.Int64
	h.app.Bridge.Now = func() time.Time { return clockStart.Add(time.Duration(advance.Load())) }
	ctx, stop := context.WithCancel(t.Context())
	running := daemonclient.Task{
		ID: testTaskID, Repo: testRepo, IssueKey: testRepo + "#17", IssueNumber: 17,
		State: "running", Revision: 1, Title: "交付验证", UpdatedAt: time.Now(),
	}
	const rootKey = "fixture-counters-execution-topic"
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: running.IssueKey, TaskID: running.ID, DaemonNodeID: testNodeID,
		Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1",
	}, store.Outbox{Key: rootKey, Bot: testBotName, ChatID: testChatID}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, rootKey, "om_root1"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.app.Bridge.RunNode(ctx, h.app.Nodes[testNodeID]) }()
	defer func() { stop(); <-done }()
	waitCursor := func(want string) {
		t.Helper()
		waitFor(t, "execution SSE "+want, func() bool {
			got, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && got == want
		})
	}

	h.daemon.sendTaskUpdated(t, "1", running)
	h.daemon.sse <- "id: 2\nevent: run.started\ndata: " +
		`{"task_id":"t1","run_id":8,"actor_id":"worker-a","role":"worker","label":"交付验证"}` + "\n\n"
	waitCursor("2")
	h.pollOutbox(t, ctx)
	if fx.createdCard() == "" {
		t.Fatal("running execution did not create its card")
	}

	textReplies := fx.textReplies.Load()
	send := func(id, event, data string) {
		t.Helper()
		h.daemon.sse <- "id: " + id + "\nevent: " + event + "\ndata: " + data + "\n\n"
		waitCursor(id)
	}
	send("3", "run.progress", `{"task_id":"t1","run_id":8,"actor_id":"worker-a","role":"worker","type":"thinking","tokens_in":1200}`)
	send("4", "run.progress", `{"task_id":"t1","run_id":8,"actor_id":"worker-a","role":"worker","type":"thinking","tokens_out":20}`)
	send("5", "run.model_resolved", `{"task_id":"t1","run_id":8,"actor_id":"worker-a","role":"worker","model":"worker-model"}`)
	h.pollOutbox(t, ctx)
	if fx.patches.Load() != 0 {
		t.Fatal("progress or model metadata escaped the 45s enqueue window")
	}
	advance.Store(int64(store.ExecutionHeartbeatInterval))
	waitFor(t, "coalesced execution usage heartbeat", func() bool {
		_, err := h.db.OutboxItem(ctx, execCardAnchor+"/update/5")
		return err == nil
	})
	h.pollOutbox(t, ctx)
	body := fx.lastPatchContent()
	if fx.patches.Load() != 1 || fx.reads.Load() != 0 || fx.cardReplies.Load() != 1 || fx.textReplies.Load() != textReplies ||
		strings.Count(body, "（worker-model，入 1.2K / 出 20）") != 1 ||
		!strings.Contains(body, "正在思考") || !strings.Contains(body, "处理过程") {
		t.Fatalf("PATCH=%d GET=%d card replies=%d body=%q", fx.patches.Load(), fx.reads.Load(), fx.cardReplies.Load(), body)
	}
}

func TestExecutionUsageReconnectAfterDraftDelivery(t *testing.T) {
	fx := &execCardFixture{patchAccept: "正在思考"}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	task := daemonclient.Task{
		ID: testTaskID, Repo: testRepo, IssueKey: testRepo + "#17", IssueNumber: 17,
		State: "running", Revision: 1, Title: "交付验证", UpdatedAt: time.Now(),
	}
	const rootKey, root, thread = "fixture-execution-topic-before-root", "om_root1", "om_thread"
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: task.IssueKey, TaskID: task.ID, DaemonNodeID: testNodeID,
		Bot: testBotName, ChatID: testChatID,
	}, store.Outbox{Key: rootKey, Bot: testBotName, ChatID: testChatID, Root: true}); err != nil {
		t.Fatal(err)
	}
	runNode := func(cursor string, send func()) {
		t.Helper()
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- h.app.Bridge.RunNode(runCtx, h.app.Nodes[testNodeID]) }()
		defer func() { cancel(); <-done }()
		send()
		waitFor(t, "execution SSE "+cursor, func() bool {
			got, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && got == cursor
		})
	}
	readCard := func(key string) (store.Outbox, store.OutboundPayload) {
		t.Helper()
		row, err := h.db.OutboxItem(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		var p store.OutboundPayload
		if err := json.Unmarshal(row.Payload, &p); err != nil {
			t.Fatal(err)
		}
		return row, p
	}
	requireDraftLocators := func(row store.Outbox, p store.OutboundPayload) {
		t.Helper()
		if row.RootMessageID != "" || row.ThreadID != "" || p.ReplyTo != "" {
			t.Fatalf("expected raw draft locators to stay blank: root=%q thread=%q reply=%q",
				row.RootMessageID, row.ThreadID, p.ReplyTo)
		}
	}

	runNode("2", func() {
		h.daemon.sendTaskUpdated(t, "1", task)
		h.daemon.sse <- "id: 2\nevent: run.started\ndata: " +
			`{"task_id":"t1","run_id":8,"actor_id":"a","role":"worker","model":"m","label":"交付验证"}` + "\n\n"
	})
	row, p := readCard(execCardAnchor)
	requireDraftLocators(row, p)
	if row.Status != store.OutboxPending || !row.FirstAttemptAt.IsZero() {
		t.Fatalf("expected a card queued before its topic receipt: status=%q first attempt=%v", row.Status, row.FirstAttemptAt)
	}
	if err := h.db.CompleteOutbox(ctx, rootKey, root, thread); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	row, p = readCard(execCardAnchor)
	requireDraftLocators(row, p)
	if row.Status != store.OutboxSent || row.MessageID != execCardMessage || fx.createdCard() == "" {
		t.Fatalf("missing Feishu card create receipt: status=%q receipt=%q", row.Status, row.MessageID)
	}

	var details atomic.Int32
	h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
		details.Add(1)
		http.Error(w, "unexpected task detail GET", http.StatusServiceUnavailable)
	})
	resume := func(id, data, suffix string, wantPatches int32) {
		t.Helper()
		runNode(id, func() { h.daemon.sse <- "id: " + id + "\nevent: run.progress\ndata: " + data + "\n\n" })
		h.pollOutbox(t, ctx)
		if id == "4" {
			row, p := readCard(execCardAnchor + "/update/4")
			if fx.patches.Load() != 1 || row.Status != store.OutboxPending || p.ExecutionCardPatchMessageID != "" {
				t.Fatal("metadata PATCH bypassed the durable heartbeat cooldown")
			}
			// Move the persisted deadline to the simulated dispatch boundary.
			raw, err := sql.Open("sqlite", h.app.Config.Database)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			past := time.Now().Add(-store.ExecutionHeartbeatInterval).UnixMilli()
			if _, err := raw.ExecContext(ctx, `UPDATE outbox SET payload=json_set(CAST(payload AS TEXT), '$.execution_heartbeat_dispatch_ms', ?) WHERE key=?`,
				past, execCardAnchor+"/update/3"); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, `UPDATE outbox SET payload=json_set(CAST(payload AS TEXT), '$.execution_heartbeat_not_before_ms', ?) WHERE key=?`,
				time.Now().UnixMilli(), execCardAnchor+"/update/4"); err != nil {
				t.Fatal(err)
			}
			h.pollOutbox(t, ctx)
		}
		row, p := readCard(execCardAnchor + "/update/" + id)
		body := fx.lastPatchContent()
		var card struct {
			Body struct {
				Elements []json.RawMessage
			}
		}
		if err := json.Unmarshal([]byte(body), &card); err != nil {
			t.Fatalf("decode Feishu PATCH body: %v", err)
		}
		occurrences := strings.Count(body, suffix)
		t.Logf("event %s: task detail GET=%d Feishu GET=%d cumulative PATCH=%d visible suffix=%q occurrences=%d",
			id, details.Load(), fx.reads.Load(), fx.patches.Load(), suffix, occurrences)
		if details.Load() != 0 || fx.reads.Load() != 0 || fx.patches.Load() != wantPatches || occurrences != 1 ||
			row.Status != store.OutboxSent || row.MessageID != execCardMessage || p.ExecutionCardPatchMessageID != execCardMessage ||
			row.RootMessageID != root || row.ThreadID != thread || p.ReplyTo != root {
			t.Fatalf("expected one acknowledged update to the original card: row=%+v body=%q", row, body)
		}
		elements := card.Body.Elements
		if len(elements) < 2 || strings.Count(string(elements[0]), suffix) != 1 ||
			!strings.Contains(string(elements[1]), "处理过程") {
			t.Fatalf("expected the usage suffix once in the Worker summary row: %s", body)
		}
	}
	resume("3", `{"task_id":"t1","run_id":8,"actor_id":"a","role":"worker","type":"thinking","tokens_in":1200,"tokens_out":20}`,
		"（m，入 1.2K / 出 20）", 1)
	// The latest snapshot now has explicit locators, but its anchor still
	// depends on the binding for its topic. Reconnect with counters only.
	row, p = readCard(execCardAnchor)
	requireDraftLocators(row, p)
	resume("4", `{"task_id":"t1","run_id":8,"actor_id":"a","role":"worker","type":"turn","tokens_out":30}`,
		"（m，入 1.2K / 出 30）", 2)
}
