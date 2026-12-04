package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/responder"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type inboxResponderFunc func(context.Context, responder.Request) (responder.Result, error)

func (f inboxResponderFunc) Respond(ctx context.Context, req responder.Request) (responder.Result, error) {
	return f(ctx, req)
}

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
	a := &App{Config: &cfg, Store: db, Bridge: svc, Intake: intake.New(intake.Options{Store: db, Routes: cfg.Routes}), Logger: testLogger()}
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

func TestInboxLaterPollSlashWhileClassifierBlockedAndDrain(t *testing.T) {
	var steerWrites, otherWrites atomic.Int32
	h := newInboxHarness(t, inboxDaemonTransport(func(r *http.Request) (*http.Response, error) {
		body := "{}"
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/tasks/t1":
			body = `{"id":"t1","issue_key":"octo/demo#7","repo":"octo/demo","issue_number":7,"state":"running","revision":1}`
		case "GET /api/v1/tasks/t2":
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
	var calls atomic.Int32
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	h.app.Bridge.Responder = inboxResponderFunc(func(op context.Context, req responder.Request) (responder.Result, error) {
		if calls.Add(1) == 1 {
			started <- op
		}
		select {
		case <-release:
			return responder.Result{Intent: responder.IntentChat, Reply: "你好"}, nil
		case <-op.Done():
			return responder.Result{}, op.Err()
		}
	})
	slow := baseMessage("slow", "om_slow_reply", testRequester, time.Now())
	slow.RootID, slow.Text = "om_slow", "现在进展如何？"
	h.admit(t, ctx, slow)
	stop, done := runTestInbox(t, h.app)
	var running context.Context
	select {
	case running = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow classifier did not start")
	}

	// Arrive after the first poll has already started the classifier. The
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
	if calls.Load() != 1 || !pending[slow.MessageID] || !pending[sameTopic.MessageID] {
		t.Fatalf("classifier calls=%d, pending=%v", calls.Load(), pending)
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
	if pending[slow.MessageID] || !pending[sameTopic.MessageID] || calls.Load() != 1 {
		t.Fatalf("drain must ack the admitted row and leave its successor pending, calls=%d pending=%v", calls.Load(), pending)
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
