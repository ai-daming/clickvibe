package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type inboxDaemonTransport func(*http.Request) (*http.Response, error)

func (f inboxDaemonTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newInboxHarness(t *testing.T, transport http.RoundTripper) *harness {
	t.Helper()
	cfg := testConfig(t, "http://feishu.test", "http://daemon.test")
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	client := daemonclient.New(testNodeID, "http://daemon.test", "token", &http.Client{Transport: transport})
	svc := &bridge.Service{Config: &cfg, Store: db, Owners: map[string]*daemonclient.Client{testRepo: client}, Logger: testLogger()}
	a := &App{Config: &cfg, Store: db, Bridge: svc, topics: legacyTopics{intake.New(intake.Options{Store: db, Routes: cfg.Routes})}, Logger: testLogger()}
	return &harness{app: a, db: db}
}

type inboxFailureLog struct {
	handling atomic.Bool
	ack      atomic.Bool
}

func (l *inboxFailureLog) Write(p []byte) (int, error) {
	line := string(p)
	if strings.Contains(line, "inbound handling failed") {
		l.handling.Store(true)
	}
	if strings.Contains(line, "complete inbound failed") {
		l.ack.Store(true)
	}
	return len(p), nil
}

func runTestInbox(t *testing.T, a *App) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	drain, stop := context.WithCancel(t.Context())
	op, cancelOp := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.runInboxCtx(drain, op, func(err error) {
			t.Errorf("run inbox: %v", err)
			stop()
		})
	}()
	t.Cleanup(func() {
		stop()
		cancelOp()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("inbox worker did not exit")
		}
	})
	return stop, done
}

func TestInboxApprovalPathsUnavailableAllowsApproval(t *testing.T) {
	ctx := t.Context()
	const (
		issue       = testRepo + "#7"
		root        = "om_approval_root"
		thread      = "omt_approval"
		command     = "/approval-paths 7 2 23"
		failureJSON = `{"error":{"code":"evidence_unavailable","message":"evidence/shard-7 password=proof-secret; Bearer simulated-token"}}`
	)
	now := time.Now()
	lookup := baseMessage("lookup-event", "om_lookup", testRequester, now)
	lookup.RootID, lookup.ThreadID, lookup.Text = root, thread, command
	approval := baseMessage("approve-event", "om_approve", testApprover, now)
	approval.RootID, approval.ThreadID, approval.Text = root, thread, "/approve"
	hintKey := "hint:" + issue + ":approval-paths:" + lookup.MessageID
	task, err := json.Marshal(daemonclient.TaskDetail{
		Task: daemonclient.Task{ID: testTaskID, IssueKey: issue, Repo: testRepo, IssueNumber: 7, State: "ready_to_merge", Revision: 7},
		Attention: &daemonclient.Attention{
			ID: 12, TaskID: testTaskID, Kind: "ready_to_merge", Status: "open",
			Revision: 7, CreatedAt: now.Add(-time.Minute),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var h *harness
	var gets, posts atomic.Int32
	inboundStatus := func(ctx context.Context, event string) (string, error) {
		var status string
		err := h.db.Change(ctx, func(tx *store.Tx) error {
			return tx.QueryRow("SELECT status FROM inbound_events WHERE bot=? AND event_id=?", testBotName, event).Scan(&status)
		})
		return status, err
	}
	h = newInboxHarness(t, inboxDaemonTransport(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/tasks/t1":
			body = string(task)
		case "GET /api/v1/tasks/t1/approval-paths/7":
			gets.Add(1)
			if start := r.URL.Query().Get("start"); start != "2" {
				t.Errorf("evidence start = %q, want 2", start)
			}
			status, body = http.StatusServiceUnavailable, failureJSON
		case "POST /api/v1/tasks/t1/actions/approve_merge":
			posts.Add(1)
			headStatus, err := inboundStatus(r.Context(), lookup.EventID)
			if err != nil || headStatus != store.InboundComplete {
				t.Errorf("approval POST before evidence inbox ack: status=%q error=%v", headStatus, err)
			}
			items, err := h.db.PendingOutbox(r.Context(), 20)
			if err != nil || !slices.ContainsFunc(items, func(item store.Outbox) bool { return item.Key == hintKey }) {
				t.Errorf("approval POST before durable evidence hint: error=%v", err)
			}
			var payload daemonclient.Command
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil ||
				payload.AttentionID != 12 || payload.Revision != 7 || payload.Text != approval.Text {
				t.Errorf("approval command = %+v, error=%v", payload, err)
			}
			if key := r.Header.Get("Idempotency-Key"); key != store.ActionKey(testBotName, approval.MessageID) {
				t.Errorf("approval used the wrong idempotency key: %q", key)
			}
			status = http.StatusNoContent
		default:
			t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	bot := h.app.Config.Bots[testBotName]
	bot.AppSecret = "fixture-inbox-bot-credential"
	h.app.Config.Bots[testBotName] = bot
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: issue, TaskID: testTaskID, DaemonNodeID: testNodeID,
		Bot: testBotName, ChatID: testChatID, RootMessageID: root, ThreadID: thread, RequesterOpenID: testRequester,
	}, store.Outbox{Key: issue}); err != nil {
		t.Fatal(err)
	}
	h.admit(t, ctx, lookup)
	h.admit(t, ctx, approval)
	duplicate := lookup
	duplicate.EventID = "lookup-redelivery"
	h.admit(t, ctx, duplicate)
	if pending := h.pendingInbound(t, ctx); len(pending) != 2 || !pending[lookup.MessageID] || !pending[approval.MessageID] {
		t.Fatalf("unexpected durable admissions: %v", pending)
	}
	runTestInbox(t, h.app)
	waitFor(t, "same-topic lookup and approval acks", func() bool { return len(h.pendingInbound(t, ctx)) == 0 })
	if status, err := inboundStatus(ctx, approval.EventID); err != nil || status != store.InboundComplete {
		t.Fatalf("approval ack status=%q error=%v", status, err)
	}
	if gets.Load() != 1 || posts.Load() != 1 {
		t.Fatalf("evidence GETs=%d, approval POSTs=%d, want one each", gets.Load(), posts.Load())
	}
	items, err := h.db.PendingOutbox(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	hints := 0
	for _, item := range items {
		if !strings.HasPrefix(item.Key, "hint:"+issue+":approval-paths:") {
			continue
		}
		hints++
		var hint store.OutboundPayload
		if err := json.Unmarshal(item.Payload, &hint); err != nil {
			t.Fatal(err)
		}
		if item.Key != hintKey || item.RootMessageID != root || item.ThreadID != thread ||
			!slices.Equal(hint.MentionOpenIDs, []string{testRequester}) {
			t.Fatal("diagnostic hint has the wrong key, topic, or requester")
		}
		if !strings.Contains(hint.Text, "HTTP 503") || !strings.HasSuffix(hint.Text, "\n"+command) ||
			!strings.Contains(hint.Text, "evidence/shard-7") || strings.Contains(hint.Text, "proof-secret") ||
			strings.Contains(hint.Text, "simulated-token") || strings.Count(hint.Text, "\n") != 1 ||
			len(hint.Text) > 600 {
			t.Fatalf("unsafe or incomplete diagnostic hint: %.200q", hint.Text)
		}
	}
	if hints != 1 {
		t.Fatalf("diagnostic hints = %d, want 1", hints)
	}
}

func TestInboxLaterPollSlashWhileTaskReadBlockedAndDrain(t *testing.T) {
	var steerWrites, otherWrites, slowReads atomic.Int32
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	h := newInboxHarness(t, inboxDaemonTransport(func(r *http.Request) (*http.Response, error) {
		body := "{}"
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/tasks/t1":
			body = `{"id":"t1","issue_key":"octo/demo#7","repo":"octo/demo","issue_number":7,"state":"running","revision":1}`
		case "GET /api/v1/tasks/t2":
			op := r.Context()
			if slowReads.Add(1) == 1 {
				started <- op
			}
			select {
			case <-release:
			case <-op.Done():
				return nil, op.Err()
			}
			body = `{"id":"t2","issue_key":"octo/demo#8","repo":"octo/demo","issue_number":8,"state":"running","revision":1}`
		case "POST /api/v1/tasks/t1/steer":
			steerWrites.Add(1)
		default:
			if r.Method != http.MethodGet {
				otherWrites.Add(1)
			}
			return nil, fmt.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	ctx := t.Context()
	for _, binding := range []store.Binding{
		{IssueKey: testRepo + "#8", TaskID: "t2", RootMessageID: "om_slow", ThreadID: "omt_slow"},
		{IssueKey: testRepo + "#7", TaskID: "t1", RootMessageID: "om_fast", ThreadID: "omt_fast"},
	} {
		binding.Bot, binding.ChatID, binding.DaemonNodeID = testBotName, testChatID, testNodeID
		if _, err := h.db.ReserveExternalBinding(ctx, binding, store.Outbox{Key: binding.IssueKey}); err != nil {
			t.Fatal(err)
		}
	}
	slow := baseMessage("slow", "om_slow_reply", testRequester, time.Now())
	slow.RootID, slow.Text = "om_slow", "现在进展如何？"
	h.admit(t, ctx, slow)
	stop, done := runTestInbox(t, h.app)
	var running context.Context
	select {
	case running = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow task read did not start")
	}

	// Arrive after the first poll has already started the slow task read. The
	// reply carrying just the stored thread alias must wait for its root.
	sameTopic := baseMessage("same", "om_same_reply", testRequester, time.Now())
	sameTopic.ThreadID, sameTopic.Text = "omt_slow", "同主题后续"
	fast := baseMessage("fast", "om_fast_reply", testRequester, time.Now())
	fast.ThreadID, fast.Text = "omt_fast", "/steer 缩短标题"
	h.admit(t, ctx, sameTopic)
	// A full prefix of queued successors must not hide the independent
	// slash command on subsequent polls.
	for n := range inboxBatchLimit {
		id := fmt.Sprintf("slow-backlog-%d", n)
		msg := baseMessage(id, "om_"+id, testRequester, time.Now())
		msg.ThreadID, msg.Text = sameTopic.ThreadID, sameTopic.Text
		h.admit(t, ctx, msg)
	}
	h.admit(t, ctx, fast)
	waitFor(t, "later slash durable ack", func() bool {
		return !h.pendingInbound(t, ctx)[fast.MessageID]
	})
	pending := h.pendingInbound(t, ctx)
	if slowReads.Load() != 1 || !pending[slow.MessageID] || !pending[sameTopic.MessageID] {
		t.Fatalf("slow task reads=%d, pending=%v", slowReads.Load(), pending)
	}
	if steerWrites.Load() != 1 || otherWrites.Load() != 0 {
		t.Fatalf("daemon writes during block: steer=%d other=%d", steerWrites.Load(), otherWrites.Load())
	}

	stop()
	if err := running.Err(); err != nil {
		t.Fatalf("drain cancelled the admitted operation: %v", err)
	}
	select {
	case <-done:
		t.Fatal("inbox exited before its admitted operation finished")
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("inbox did not finish its durable ack during drain")
	}
	pending = h.pendingInbound(t, ctx)
	if pending[slow.MessageID] || !pending[sameTopic.MessageID] || slowReads.Load() != 1 {
		t.Fatalf("drain must ack the admitted row and leave its successor pending, calls=%d pending=%v", slowReads.Load(), pending)
	}
}

func TestInboxReservedSlashWithAllGeneralTaskReadsBlocked(t *testing.T) {
	const otherBot, otherChat = "other-bot", "oc_other"
	const firstSlow, queued, fast, scopedBot, scopedChat, overflow = 20, 28, 29, 30, 31, 32
	posted := make(chan int, 16)
	slowReads := make(chan int, inboxConcurrency)
	extraReads := make(chan int, 16)
	releaseReads := make(chan struct{})
	releaseSlash := make(chan struct{})
	h := newInboxHarness(t, inboxDaemonTransport(func(r *http.Request) (*http.Response, error) {
		var issue int
		if _, err := fmt.Sscanf(r.URL.Path, "/api/v1/tasks/t%d", &issue); err != nil {
			return nil, fmt.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
		}
		if r.Method == http.MethodGet {
			switch {
			case issue >= firstSlow && issue < queued:
				slowReads <- issue
				select {
				case <-releaseReads:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			case issue == queued || issue == overflow:
				extraReads <- issue
			}
		}
		body := fmt.Sprintf(`{"id":"t%d","issue_key":"%s#%d","repo":"%s","issue_number":%d,"state":"running","revision":2}`, issue, testRepo, issue, testRepo, issue)
		if r.Method == http.MethodPost {
			if !strings.HasSuffix(r.URL.Path, "/steer") {
				return nil, fmt.Errorf("unexpected daemon write %s", r.URL.Path)
			}
			posted <- issue
			if issue == scopedChat {
				select {
				case <-releaseSlash:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			body = "{}"
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	h.app.Config.Routes = append(h.app.Config.Routes,
		config.Route{Bot: otherBot, ChatID: testChatID, Repo: testRepo},
		config.Route{Bot: testBotName, ChatID: otherChat, Repo: testRepo},
	)
	ctx := t.Context()
	bind := func(issue int, bot, chat string, alias int) {
		t.Helper()
		binding := store.Binding{
			Bot: bot, ChatID: chat, DaemonNodeID: testNodeID,
			IssueKey: fmt.Sprintf("%s#%d", testRepo, issue), TaskID: fmt.Sprintf("t%d", issue),
			RootMessageID: fmt.Sprintf("om_root%d", alias), ThreadID: fmt.Sprintf("omt_thread%d", alias),
		}
		if _, err := h.db.ReserveExternalBinding(ctx, binding, store.Outbox{Key: binding.IssueKey}); err != nil {
			t.Fatal(err)
		}
	}
	admit := func(bot, chat string, msg feishu.Message) {
		t.Helper()
		msg.ChatID = chat
		if bot == testBotName && chat == testChatID {
			h.admit(t, ctx, msg)
			return
		}
		ok, err := h.db.AdmitInbound(ctx, store.Inbound{
			Bot: bot, EventID: msg.EventID, MessageID: msg.MessageID, Payload: mustJSONMsg(t, msg),
		})
		if err != nil || !ok {
			t.Fatalf("admit %s: %v (inserted=%v)", msg.EventID, err, ok)
		}
	}
	message := func(id, text string) feishu.Message {
		msg := baseMessage(id, "om_"+id, testRequester, time.Now())
		msg.Text = text
		return msg
	}
	var slowIDs []string
	for i := range inboxConcurrency {
		issue := firstSlow + i
		bind(issue, testBotName, testChatID, issue)
		msg := message(fmt.Sprintf("slow-%d", issue), "进展如何")
		msg.RootID = fmt.Sprintf("om_root%d", issue)
		admit(testBotName, testChatID, msg)
		slowIDs = append(slowIDs, msg.MessageID)
	}
	for _, issue := range []int{queued, fast, overflow} {
		bind(issue, testBotName, testChatID, issue)
	}
	bind(scopedBot, otherBot, testChatID, firstSlow)
	bind(scopedChat, testBotName, otherChat, firstSlow)
	stop, done := runTestInbox(t, h.app)
	for range inboxConcurrency {
		select {
		case <-slowReads:
		case <-time.After(5 * time.Second):
			t.Fatal("failed to fill the general slots with blocked task reads")
		}
	}

	older := message("older-attached", "/steered 缩短标题")
	older.RootID = fmt.Sprintf("om_root%d", queued)
	older.Resources = []feishu.Resource{{Kind: "image", Key: "img_test"}}
	admit(testBotName, testChatID, older)
	successor := message("alias-successor", "/steer 必须等待前一条")
	successor.ThreadID = fmt.Sprintf("omt_thread%d", queued)
	admit(testBotName, testChatID, successor)
	unbound := message("unbound-command", "/steer 未绑定")
	admit(testBotName, testChatID, unbound)

	expectPost := func(issue int) {
		t.Helper()
		select {
		case got := <-posted:
			if got != issue {
				t.Fatalf("steer task = %d, want %d", got, issue)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("steer task %d did not dispatch with all general task reads blocked", issue)
		}
	}
	explicit := message("fast", "/steer 缩短标题")
	explicit.RootID = fmt.Sprintf("om_root%d", fast)
	admit(testBotName, testChatID, explicit)
	expectPost(fast)
	botCommand := message("bot-command", "/steer 另一个机器人")
	botCommand.ThreadID = fmt.Sprintf("omt_thread%d", firstSlow)
	admit(otherBot, testChatID, botCommand)
	expectPost(scopedBot)
	chatCommand := message("chat-command", "/steer 另一个群")
	chatCommand.ThreadID = botCommand.ThreadID
	admit(testBotName, otherChat, chatCommand)
	expectPost(scopedChat)

	extra := message("overflow", "/steer 等待预留名额")
	extra.RootID = fmt.Sprintf("om_root%d", overflow)
	admit(testBotName, testChatID, extra)
	select {
	case issue := <-posted:
		t.Fatalf("task %d wrote while every slot was occupied", issue)
	case issue := <-extraReads:
		t.Fatalf("task %d read while every slot was occupied", issue)
	case <-time.After(2 * inboxPollInterval):
	}
	pending := h.pendingInbound(t, ctx)
	for _, msg := range []feishu.Message{older, successor, unbound, chatCommand, extra} {
		if !pending[msg.MessageID] {
			t.Fatalf("%s unexpectedly acknowledged during saturation", msg.MessageID)
		}
	}

	stop()
	close(releaseReads)
	waitFor(t, "general slots to finish during drain", func() bool {
		pending := h.pendingInbound(t, ctx)
		for _, id := range slowIDs {
			if pending[id] {
				return false
			}
		}
		return true
	})
	select {
	case <-done:
		t.Fatal("inbox exited with an admitted reserved command still running")
	default:
	}
	close(releaseSlash)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("inbox did not drain the reserved command")
	}
	pending = h.pendingInbound(t, ctx)
	for _, msg := range []feishu.Message{older, successor, unbound, extra} {
		if !pending[msg.MessageID] {
			t.Fatalf("%s should remain unadmitted after drain, pending=%v", msg.MessageID, pending)
		}
	}
	for _, msg := range []feishu.Message{explicit, botCommand, chatCommand} {
		if pending[msg.MessageID] {
			t.Fatalf("%s did not finish its ack, pending=%v", msg.MessageID, pending)
		}
	}
}

func TestInboxAliasBridgePreservesFailureAndAckOrder(t *testing.T) {
	h := newInboxHarness(t, nil)
	failures := &inboxFailureLog{}
	h.app.Logger = slog.New(slog.NewTextHandler(failures, nil))
	ctx := t.Context()
	const intakeID = "in_inbox_order"
	if _, err := h.db.CreateIntake(ctx, store.Intake{
		ID: intakeID, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: "om_order", RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.TransitionIntake(ctx, intakeID, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatal(err)
	}

	first := baseMessage("order-first", "om_order_first", testRequester, time.Now())
	first.RootID, first.Text = "om_order", "第一条"
	second := baseMessage("order-second", "om_order_second", testRequester, time.Now())
	second.ThreadID, second.Text = "omt_order", "第二条"
	third := baseMessage("order-third", "om_order_third", testRequester, time.Now())
	third.RootID, third.ThreadID, third.Text = "om_order", "omt_order", "第三条"
	for _, msg := range []feishu.Message{first, second, third} {
		h.admit(t, ctx, msg)
	}
	// Use the same aliases in other scopes. Insert directly to exercise a
	// shared store with another bot/chat, without adding external listeners.
	for _, msg := range []feishu.Message{
		{EventID: "other-bot", MessageID: "om_other_bot", ChatID: testChatID, RootID: first.RootID, ThreadID: second.ThreadID},
		{EventID: "other-chat", MessageID: "om_other_chat", ChatID: "oc_other", RootID: first.RootID, ThreadID: second.ThreadID},
	} {
		bot := testBotName
		if msg.EventID == "other-bot" {
			bot = "other-bot"
		}
		if ok, err := h.db.AdmitInbound(ctx, store.Inbound{
			Bot: bot, EventID: msg.EventID, MessageID: msg.MessageID, Payload: mustJSONMsg(t, msg),
		}); err != nil || !ok {
			t.Fatalf("admit %s: %v (inserted=%v)", msg.EventID, err, ok)
		}
	}
	execSQL := func(query string) {
		t.Helper()
		if err := h.db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(query)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`CREATE TRIGGER reject_first_ack BEFORE UPDATE ON inbound_events
		WHEN OLD.event_id = 'order-first' BEGIN SELECT RAISE(ABORT, 'test ack failure'); END`)
	execSQL(`CREATE TABLE inbox_ack_order (event_id TEXT)`)
	execSQL(`CREATE TRIGGER record_inbox_ack AFTER UPDATE ON inbound_events
		BEGIN INSERT INTO inbox_ack_order VALUES (OLD.event_id); END`)

	runTestInbox(t, h.app)
	waitFor(t, "independent bot and chat acks", func() bool {
		pending := h.pendingInbound(t, ctx)
		return !pending["om_other_bot"] && !pending["om_other_chat"]
	})
	assertPending := func() {
		t.Helper()
		pending := h.pendingInbound(t, ctx)
		for _, msg := range []feishu.Message{first, second, third} {
			if !pending[msg.MessageID] {
				t.Fatalf("same-topic row %s overtook the failed head: %v", msg.MessageID, pending)
			}
		}
	}
	waitFor(t, "head handling failure", failures.handling.Load)
	assertPending()

	if err := h.db.TransitionIntake(ctx, intakeID, store.IntakePromoting, store.IntakeCollecting); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "head durable ack failure", failures.ack.Load)
	assertPending()
	// Make handling fail again. Before advancing to its successor, the
	// scheduler must retry the successful head's ack without redispatch.
	if err := h.db.TransitionIntake(ctx, intakeID, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatal(err)
	}
	execSQL("DROP TRIGGER reject_first_ack")
	waitFor(t, "ack-only retry", func() bool { return !h.pendingInbound(t, ctx)[first.MessageID] })
	if err := h.db.TransitionIntake(ctx, intakeID, store.IntakePromoting, store.IntakeCollecting); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ordered topic acks", func() bool { return len(h.pendingInbound(t, ctx)) == 0 })
	var order string
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow(`SELECT group_concat(event_id) FROM (
			SELECT event_id FROM inbox_ack_order WHERE event_id LIKE 'order-%' ORDER BY rowid)`).Scan(&order)
	}); err != nil {
		t.Fatal(err)
	}
	if order != "order-first,order-second,order-third" {
		t.Fatalf("durable ack order = %q", order)
	}
	turns, err := h.db.Messages(ctx, intakeID)
	if err != nil || len(turns) != 2 {
		t.Fatalf("expected one recorded turn per routed message despite ack retry, got %d: %v", len(turns), err)
	}
}

// TestInboxAdmissionRecordsDurableTimelineEvidence is the issue #417 inbox
// contract: an admitted bound-topic reply records its topic-timeline row at
// admission — outside inbound_events, so the evidence survives inbox
// completion (which erases the payload) and retries — while duplicates,
// other chats and alias-free messages never invent rows.
func TestInboxAdmissionRecordsDurableTimelineEvidence(t *testing.T) {
	ctx := t.Context()
	h := newInboxHarness(t, inboxDaemonTransport(nil))

	msg := baseMessage("reply-event", "om_reply", testRequester, time.Now())
	msg.RootID, msg.ThreadID, msg.Text = "om_card_topic", "om_card_thread", "用方案A"
	h.admit(t, ctx, msg)

	rows := func() int {
		var n int
		if err := h.db.Change(ctx, func(tx *store.Tx) error {
			return tx.QueryRow("SELECT count(*) FROM topic_messages WHERE bot=? AND message_id=?", testBotName, msg.MessageID).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := rows(); n != 1 {
		t.Fatalf("admission recorded %d timeline rows", n)
	}
	var rootID, threadID string
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT root_id, thread_id FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, msg.MessageID).Scan(&rootID, &threadID)
	}); err != nil {
		t.Fatal(err)
	}
	if rootID != "om_card_topic" || threadID != "om_card_thread" {
		t.Fatalf("aliases lost: %q %q", rootID, threadID)
	}
	// The normalized Feishu CreateTime rides along as the comparable server
	// creation fact (issue #417 review), beside the local admission instant.
	var localAt, remoteAt int64
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT created_at, remote_created_at FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, msg.MessageID).Scan(&localAt, &remoteAt)
	}); err != nil {
		t.Fatal(err)
	}
	if remoteAt != msg.CreatedAt.UnixMilli() {
		t.Fatalf("inbound server creation fact = %d, want the normalized CreateTime %d", remoteAt, msg.CreatedAt.UnixMilli())
	}
	if remoteAt == 0 || localAt == 0 {
		t.Fatalf("timeline timestamps missing: local=%d remote=%d", localAt, remoteAt)
	}

	// The evidence outlives inbox completion, which erases inbound payloads.
	h.pollInbound(t, ctx)
	var payload []byte
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT payload FROM inbound_events WHERE bot=? AND event_id=?",
			testBotName, "reply-event").Scan(&payload)
	}); err != nil {
		t.Fatal(err)
	}
	if len(payload) != 0 {
		t.Fatalf("completed inbound payload not erased: %d bytes", len(payload))
	}
	if n := rows(); n != 1 {
		t.Fatalf("completion lost the timeline row: %d", n)
	}

	// Redelivery and duplicates stay one row.
	msg2 := msg
	msg2.EventID = "reply-event-replay"
	h.admit(t, ctx, msg2)
	if n := rows(); n != 1 {
		t.Fatalf("duplicate message invented evidence: %d", n)
	}

	// A repeated event ID carrying a different message is a dedup no-op on
	// both tables: the anomalous message invents no observation.
	swapped := baseMessage("reply-event", "om_swapped", testRequester, time.Now())
	swapped.RootID, swapped.ThreadID, swapped.Text = "om_card_topic", "om_card_thread", "冒名消息"
	h.admit(t, ctx, swapped)
	if n := rows(); n != 1 {
		t.Fatalf("reused event ID invented evidence for another message: %d", n)
	}
	if pending := h.pendingInbound(t, ctx); pending["om_swapped"] {
		t.Fatal("reused event ID durably admitted a different message")
	}

	// Alias-free and foreign-chat messages never match a topic.
	plain := baseMessage("plain-event", "om_plain", testRequester, time.Now())
	plain.Text = "闲聊"
	h.admit(t, ctx, plain)
	foreign := baseMessage("foreign-event", "om_foreign", testRequester, time.Now())
	foreign.ChatID = "oc_other"
	foreign.RootID = "om_card_topic"
	foreign.Text = "别的群"
	h.admit(t, ctx, foreign)
	var total int
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT count(*) FROM topic_messages WHERE bot=?", testBotName).Scan(&total)
	}); err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("alias-free or foreign-chat evidence recorded: %d rows", total)
	}
}

// TestInboxAdmissionRedeliveryRepairsLegacyEvidenceWithoutReenqueue covers
// the legacy repair policy (issue #417 review): a row the prior two-step
// implementation admitted WITHOUT evidence is healed by the matching
// redelivery — same bot, event ID and message ID — keeping the original
// local admission instant, never rewriting an existing observation, never
// re-enqueuing a completed event, and never matching a different message.
func TestInboxAdmissionRedeliveryRepairsLegacyEvidenceWithoutReenqueue(t *testing.T) {
	ctx := t.Context()
	h := newInboxHarness(t, inboxDaemonTransport(nil))
	admittedAt := time.Now().Add(-time.Minute)

	legacy := baseMessage("legacy-event", "om_legacy", testRequester, admittedAt)
	legacy.RootID, legacy.ThreadID, legacy.Text = "om_legacy_topic", "om_legacy_thread", "修复前入场"
	// The prior implementation: inbox admission only, no evidence row.
	if _, err := h.db.AdmitInbound(ctx, store.Inbound{
		Bot: testBotName, EventID: legacy.EventID, MessageID: legacy.MessageID,
		Payload: mustJSONMsg(t, legacy),
	}); err != nil {
		t.Fatal(err)
	}

	// The redelivery through the real callback repairs the evidence once,
	// keeping the stored admission instant and the redelivery's server fact.
	callback := h.app.onMessage(testBotName, h.app.Config.Bots[testBotName])
	if err := callback(ctx, legacy); err != nil {
		t.Fatalf("legacy redelivery failed: %v", err)
	}
	var legacyCount int64
	var rootID, threadID string
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.QueryRow("SELECT count(*) FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, legacy.MessageID).Scan(&legacyCount); err != nil {
			return err
		}
		return tx.QueryRow("SELECT root_id, thread_id FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, legacy.MessageID).Scan(&rootID, &threadID)
	}); err != nil {
		t.Fatal(err)
	}
	if legacyCount != 1 {
		t.Fatalf("legacy repair recorded %d evidence rows, want 1", legacyCount)
	}
	var evidenceAt, createdAt, remoteAt int64
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.QueryRow("SELECT created_at FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, legacy.MessageID).Scan(&evidenceAt); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT created_at FROM inbound_events WHERE bot=? AND event_id=?",
			testBotName, legacy.EventID).Scan(&createdAt); err != nil {
			return err
		}
		return tx.QueryRow("SELECT remote_created_at FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, legacy.MessageID).Scan(&remoteAt)
	}); err != nil {
		t.Fatal(err)
	}
	if evidenceAt != createdAt {
		t.Fatalf("repair lost the original admission instant: evidence=%d stored=%d", evidenceAt, createdAt)
	}
	if remoteAt != legacy.CreatedAt.UnixMilli() {
		t.Fatalf("repair stored inbox server fact = %d, want %d", remoteAt, legacy.CreatedAt.UnixMilli())
	}
	if rootID != "om_legacy_topic" || threadID != "om_legacy_thread" {
		t.Fatalf("repair lost the aliases: %q %q", rootID, threadID)
	}

	// A completed legacy event gains nothing new once evidence exists: the
	// redelivery with moved aliases must not re-enqueue the completed row,
	// must not rewrite the existing observation (first-write-wins) and must
	// not create a second evidence row.
	if err := h.db.CompleteInbound(ctx, testBotName, legacy.EventID); err != nil {
		t.Fatal(err)
	}
	completed := legacy
	completed.RootID = "om_moved_topic"
	if err := callback(ctx, completed); err != nil {
		t.Fatalf("completed redelivery failed: %v", err)
	}
	if pending := h.pendingInbound(t, ctx); pending[legacy.MessageID] {
		t.Fatal("repair re-enqueued a completed event")
	}
	var total int
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT count(*) FROM topic_messages WHERE bot=?", testBotName).Scan(&total)
	}); err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("completed redelivery grew the evidence to %d rows", total)
	}
	// The repaired observation keeps its original aliases and instant.
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT root_id, created_at FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, legacy.MessageID).Scan(&rootID, &evidenceAt)
	}); err != nil {
		t.Fatal(err)
	}
	if rootID != "om_legacy_topic" || evidenceAt != createdAt {
		t.Fatalf("first-write-wins observation rewritten: %q at %d, want om_legacy_topic at %d", rootID, evidenceAt, createdAt)
	}
}

// Legacy local input remains available exclusively to replay historical
// fixtures. Production has one transport for all new topics.
type legacyTopics struct{ *intake.Service }

func (f legacyTopics) submit(ctx context.Context, a *App, route config.Route, msg feishu.Message, root, thread string) (bool, error) {
	bot := route.Bot
	// Active intake threads receive messages without @Bot.
	intake, err := a.Store.IntakeByThread(ctx, bot, msg.ChatID, root, thread)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		// New topics require an explicit @Bot and an intake-enabled route.
		if !msg.MentionedBot || !route.AllowIntake {
			return true, nil
		}
	default:
		return false, fmt.Errorf("intake lookup: %w", err)
	}
	if (intake == nil || intake.State == store.IntakeCollecting) && msg.SenderType != "app" && msg.SenderOpenID != "" {
		if err := a.Store.EnqueueMessageReceipt(ctx, bot, msg.ChatID, msg.MessageID); err != nil {
			return false, fmt.Errorf("intake receipt: %w", err)
		}
	}

	if err := f.Submit(ctx, route, msg); err != nil {
		return false, fmt.Errorf("intake submit: %w", err)
	}
	return true, nil
}
