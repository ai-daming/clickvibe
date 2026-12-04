package app

// Hot-restart drain tests exercise the REAL App.run worker pipeline (durable
// inbox, outbox, intake promotion, bridge node) with one in-flight external
// write blocked at each external boundary: the GitHub issue create and the
// Feishu interactive card reply. They pin the shutdown contract: the app
// waits for in-flight operations to settle, a canceled promotion lands in a
// durable ambiguous marker exactly once and is never retried, and rows
// queued behind a blocked delivery stay pending.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// fakeGH with a single test override: CreateIssue signals entry, then blocks
// on the release gate or the operation context, and tracks dispatch count.
// ---------------------------------------------------------------------------

type blockingGH struct {
	fakeGH
	mu          sync.Mutex
	calls       int
	opCanceled  time.Time // when the operation context was first observed canceled
	entered     chan struct{}
	enteredOnce sync.Once
	gate        chan struct{}
	gateOnce    sync.Once
}

func newBlockingGH() *blockingGH {
	return &blockingGH{entered: make(chan struct{}), gate: make(chan struct{})}
}

func (g *blockingGH) release() {
	g.gateOnce.Do(func() { close(g.gate) })
}

func (g *blockingGH) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func (g *blockingGH) opCanceledAt() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.opCanceled
}

func (g *blockingGH) CreateIssue(ctx context.Context, ghConfigDir, repo string, in intake.CreateIssueRequest) (intake.IssueRef, error) {
	g.mu.Lock()
	g.calls++
	g.mu.Unlock()
	g.enteredOnce.Do(func() { close(g.entered) })
	select {
	case <-g.gate:
		return intake.IssueRef{Number: 7, Title: in.Title, URL: "https://github.com/" + repo + "/issues/7"}, nil
	case <-ctx.Done():
		g.mu.Lock()
		if g.opCanceled.IsZero() {
			g.opCanceled = time.Now()
		}
		g.mu.Unlock()
		return intake.IssueRef{}, ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// Feishu transport fake whose FIRST legitimate interactive card reply blocks
// inside the HTTP handler until released. Text replies and creates are
// accepted and counted so later promotion receipts drain normally.
// ---------------------------------------------------------------------------

type cardGateFake struct {
	mu                 sync.Mutex
	interactiveReplies int
	textReplies        int
	creates            int
	gate               chan struct{}
	gateOnce           sync.Once
	entered            chan struct{}
	enteredOnce        sync.Once
	srv                *httptest.Server
}

func newCardGateFake(t *testing.T) *cardGateFake {
	t.Helper()
	f := &cardGateFake{gate: make(chan struct{}), entered: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"msg":"ok","tenant_access_token":"test-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.creates++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"message_id":"om_new_1","root_id":"","thread_id":""}}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
		switch {
		case strings.HasSuffix(rest, "/reactions"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"reaction_id":"re_1"}}`)
			return
		case strings.HasSuffix(rest, "/reply"):
			var body struct {
				MsgType string `json:"msg_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			interactive := body.MsgType == "interactive"
			f.mu.Lock()
			if interactive {
				f.interactiveReplies++
			} else {
				f.textReplies++
			}
			f.mu.Unlock()
			if interactive {
				f.enteredOnce.Do(func() { close(f.entered) })
				// Blocked first legitimate interactive card request: the
				// outbox delivery goroutine stays in-flight here until the
				// test releases the gate (cleanup closes it on failure).
				<-f.gate
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"message_id":"om_card_1","root_id":"om_root","thread_id":"om_thread"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	// LIFO cleanups: release the gate BEFORE the server closes so a blocked
	// handler can always return.
	t.Cleanup(f.release)
	return f
}

func (f *cardGateFake) release() {
	f.gateOnce.Do(func() { close(f.gate) })
}

func (f *cardGateFake) counts() (interactive, text, creates int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.interactiveReplies, f.textReplies, f.creates
}

// ---------------------------------------------------------------------------
// Harness helpers.
// ---------------------------------------------------------------------------

// drainHarness assembles the real App exactly like newHarness but with the
// caller's GitHub fake and Feishu transport, and suppresses the WebSocket
// listeners by clearing Config.Bots AFTER construction: App.Bots (the real
// Feishu outbox transport) and Config.Routes stay intact.
func drainHarness(t *testing.T, gh *blockingGH, fe *cardGateFake) *harness {
	t.Helper()
	da := newDaemonFake(t)
	cfg := testConfig(t, fe.srv.URL, da.srv.URL)
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	agent := &scriptAgent{}
	svc := intake.New(intake.Options{
		Store:         db,
		Routes:        cfg.Routes,
		AttachmentDir: t.TempDir(),
		Debounce:      20 * time.Millisecond,
		Agent:         agent,
		GitHub:        gh,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, errors.New("no downloads expected in hot-restart drain tests")
		},
	})
	daemonClient := daemonclient.New(testNodeID, da.srv.URL, "t", nil)
	routing := map[string]*daemonclient.Client{testRepo: daemonClient}
	bridgeSvc := &bridge.Service{Config: &cfg, Store: db, Owners: routing, Logger: testLogger()}
	a := &App{
		Config:  &cfg,
		Store:   db,
		Bridge:  bridgeSvc,
		Intake:  svc,
		Bots:    map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{AppID: "cli_test", AppSecret: "s", Domain: fe.srv.URL, OpenID: "ou_bot"})},
		Nodes:   map[string]*daemonclient.Client{testNodeID: daemonClient},
		Routing: routing,
		Logger:  testLogger(),
	}
	// Suppress the WebSocket listeners only; Routes and App.Bots above keep
	// admission and the real Feishu outbox transport working.
	a.Config.Bots = nil
	return &harness{app: a, db: db, feishu: nil, daemon: da, intake: svc, agent: agent}
}

// swapIntakeGH returns a copy of the harness intake pipeline whose GitHub is
// the blocking fake; the App gets the replacement before run starts.
func swapIntakeGH(t *testing.T, h *harness, gh *blockingGH) {
	t.Helper()
	svc := intake.New(intake.Options{
		Store:         h.db,
		Routes:        h.app.Config.Routes,
		AttachmentDir: t.TempDir(),
		Debounce:      20 * time.Millisecond,
		Agent:         h.agent,
		GitHub:        gh,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, errors.New("no downloads expected in hot-restart drain tests")
		},
	})
	h.intake = svc
	h.app.Intake = svc
}

// runAppWithGrace starts the real App.run pipeline and returns the done
// channel. runJoin waits bounded for shutdown, mirroring App.run's
// shutdown-join; if production ever extracts this as a runWithGrace helper,
// switch this call to it directly.
func runAppWithGrace(t *testing.T, a *App, ctx context.Context) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- a.run(ctx) }()
	return done
}

func runJoined(t *testing.T, done <-chan error, grace time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("App.run returned unexpected error: %v", err)
		}
	case <-time.After(grace):
		t.Fatalf("App.run did not return within %s grace", grace)
	}
}

// admitConfirmedTopic runs the real admission callback + inbox path for one
// @Bot topic opener and the explicit requester confirmation in that thread.
func admitConfirmedTopic(t *testing.T, h *harness, ctx context.Context, suffix string) {
	t.Helper()
	now := time.Now()
	opener := baseMessage("ev-opener-"+suffix, "om_opener_"+suffix, testRequester, now)
	opener.MentionedBot = true
	opener.Text = "帮我提个需求：加一个导出按钮"
	confirm := baseMessage("ev-confirm-"+suffix, "om_confirm_"+suffix, testRequester, now)
	confirm.RootID = opener.MessageID
	confirm.Text = "可以了"
	h.admit(t, ctx, opener)
	h.admit(t, ctx, confirm)
	h.pollInbound(t, ctx)
}

// ---------------------------------------------------------------------------
// Success: issue create AND card delivery both in-flight while the app shuts
// down; both settle durably, and the row queued behind the blocked card
// stays pending.
// ---------------------------------------------------------------------------

func TestHotRestartDrainSettlesInFlightIssueAndCardDuringShutdown(t *testing.T) {
	gh := newBlockingGH()
	fe := newCardGateFake(t)
	h := drainHarness(t, gh, fe)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pre-seed the durable outbox: the anchor intake card (its Feishu reply
	// will block in the transport) plus timeline metadata for a distinct
	// next update row queued BEHIND the blocked delivery.
	const anchor = "notice:intake:hot-restart:card:om_seed"
	anchorPayload, err := json.Marshal(store.OutboundPayload{
		ReplyTo: "om_seed", IntakeCard: &store.IntakeCard{Anchor: anchor, Timeline: []string{"正在分析"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: anchor, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_seed", Payload: anchorPayload,
	}); err != nil {
		t.Fatal(err)
	}
	// Queue the distinct next update row BEFORE the run starts so it ships
	// in the SAME initial outbox batch as the anchor: the outbox delivers in
	// insertion order, so while the anchor reply blocks in the transport the
	// update row can never be attempted — not before shutdown, not after.
	updatePayload, err := json.Marshal(store.OutboundPayload{
		ReplyTo: "om_seed", IntakeCard: &store.IntakeCard{Anchor: anchor, Timeline: []string{"正在分析", "已读取 web/src/App.tsx"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const updateKey = anchor + "/update/1"
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: updateKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_seed", Payload: updatePayload,
	}); err != nil {
		t.Fatal(err)
	}

	done := runAppWithGrace(t, h.app, ctx)

	// Real intake through admission + explicit confirmation + the genuine
	// intake worker inside App.run.
	admitConfirmedTopic(t, h, ctx, "a")
	waitEntry := func(what string, ch chan struct{}) {
		t.Helper()
		waitFor(t, what, func() bool {
			select {
			case <-ch:
				return true
			default:
				return false
			}
		})
	}
	waitEntry("blocked issue create entry", gh.entered)
	waitEntry("blocked interactive card entry", fe.entered)

	// Cancel admission while BOTH external writes are still blocked: the
	// drain contract requires the app to keep waiting for the in-flight
	// operations rather than abandoning them.
	cancel()
	select {
	case err := <-done:
		t.Fatalf("App.run returned while writes were in-flight after admission cancel: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	// Release the issue create first: promotion commits durably while the
	// card delivery is still blocked in the transport handler.
	gh.release()
	var binding *store.Binding
	verify := context.Background()
	waitFor(t, "promotion binding after release", func() bool {
		b, err := h.db.BindingByIssue(verify, testRepo+"#7")
		if err == nil && b != nil && b.RootMessageID == "om_opener_a" {
			binding = b
			return true
		}
		return false
	})
	if binding == nil || binding.Bot != testBotName || binding.ChatID != testChatID || binding.RootMessageID != "om_opener_a" {
		t.Fatalf("binding scope mismatch: %+v", binding)
	}

	// Release the card: the first (blocked) interactive reply completes
	// exactly once and its message id is durably recorded on the outbox row.
	fe.release()
	waitFor(t, "anchor card delivery state recorded", func() bool {
		item, err := h.db.OutboxItem(verify, anchor)
		return err == nil && item.Status == store.OutboxSent && item.MessageID == "om_card_1"
	})

	// With both in-flight writes settled, the app joins its workers.
	runJoined(t, done, 10*time.Second)

	// Exactly one dispatch on each external boundary; the next outbox row
	// never left the durable queue.
	if calls := gh.callCount(); calls != 1 {
		t.Fatalf("CreateIssue dispatched %d times, want exactly 1", calls)
	}
	interactive, _, _ := fe.counts()
	if interactive != 1 {
		t.Fatalf("interactive card replies = %d, want exactly 1", interactive)
	}
	left := h.pendingOutboxKeys(t, verify)
	if !left[updateKey] {
		t.Fatalf("next outbox row %q did not stay pending after cancellation: %v", updateKey, left)
	}
	if _, err := h.db.OutboxItem(verify, updateKey); err != nil {
		t.Fatalf("update row lookup: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Failure deadline: the issue create is still blocked when the grace deadline
// cancellation fires; the promotion lands in the durable ambiguous marker
// exactly once and is never retried, including via recovery and fresh intake
// workers.
// ---------------------------------------------------------------------------

func TestHotRestartDeadlineMarksAmbiguousOnceAndNeverRetries(t *testing.T) {
	gh := newBlockingGH()
	h := newHarness(t)
	swapIntakeGH(t, h, gh)
	h.app.Config.Bots = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Tiny grace through the unexported injection point: the operation
	// context must cancel right after admission drains, while the create
	// is still blocked.
	h.app.grace = 200 * time.Millisecond
	done := runAppWithGrace(t, h.app, ctx)

	admitConfirmedTopic(t, h, ctx, "b")
	waitFor(t, "blocked issue create entry", func() bool { return gh.callCount() == 1 })

	// The operation context cancels while the create is still in flight:
	// the fake returns on ctx.Done and the app drains within the grace.
	// The operation context must stay alive for the full grace: the fake's
	// create only observes cancellation after the drain deadline, not on
	// admission cancellation.
	shutAt := time.Now()
	cancel()
	runJoined(t, done, 10*time.Second)
	if canceledAt := gh.opCanceledAt(); canceledAt.IsZero() || canceledAt.Before(shutAt.Add(h.app.grace-time.Millisecond)) {
		t.Fatalf("operation context canceled before the grace deadline: canceled at %v, shutdown at %v, grace %s", canceledAt, shutAt, h.app.grace)
	}

	if calls := gh.callCount(); calls != 1 {
		t.Fatalf("CreateIssue dispatched %d times, want exactly 1", calls)
	}

	// Durable ambiguous marker: the intake is promotion_unknown with the
	// dispatch journal phase set (the create MAY have happened), plus the
	// once-per-transition admin notice row.
	in, err := h.db.IntakeByThread(context.Background(), testBotName, testChatID, "om_opener_b", "")
	if err != nil || in == nil {
		t.Fatalf("intake by thread: %v", err)
	}
	if in.State != store.IntakePromotionUnknown || in.PromotionPhase != store.PromotionIssueCreate {
		t.Fatalf("intake state=%s phase=%s, want promotion_unknown/issue_create", in.State, in.PromotionPhase)
	}
	var adminNotice bool
	items, err := h.db.PendingOutbox(context.Background(), 100)
	if err != nil {
		t.Fatalf("pending outbox: %v", err)
	}
	for _, item := range items {
		if strings.HasPrefix(item.Key, "intake:promotion-unknown:"+in.ID) {
			adminNotice = true
		}
	}
	if !adminNotice {
		t.Fatal("durable admin notice for the unknown promotion is missing")
	}
	if _, err := h.db.BindingByIssue(context.Background(), testRepo+"#7"); err == nil {
		t.Fatal("binding committed for an ambiguous create")
	}

	// Restart recovery is a no-op for an already-unknown intake: nothing
	// promoting is left behind, so nothing changes and nothing re-dispatches.
	changed, err := h.db.RecoverPromotions(context.Background())
	if err != nil {
		t.Fatalf("recover promotions: %v", err)
	}
	if changed != 0 {
		t.Fatalf("RecoverPromotions changed %d rows, want 0", changed)
	}

	// A fresh intake worker after restart must NOT retry the unknown
	// promotion, and same-topic feedback stays durably pending.
	retryCtx, stopRetry := context.WithCancel(context.Background())
	defer stopRetry()
	retryDone := make(chan error, 1)
	go func() { retryDone <- h.intake.Run(retryCtx) }()
	follow := baseMessage("ev-follow", "om_follow", testRequester, time.Now())
	follow.RootID = "om_opener_b"
	follow.Text = "再补充一点细节"
	h.admit(t, retryCtx, follow)
	h.pollInbound(t, retryCtx)
	if calls := gh.callCount(); calls != 1 {
		t.Fatalf("promotion retried after restart (%d dispatches)", calls)
	}
	if !h.pendingInbound(t, retryCtx)["om_follow"] {
		t.Fatal("same-topic feedback on an unknown promotion must stay pending")
	}
	stopRetry()
	select {
	case <-retryDone:
	case <-time.After(10 * time.Second):
		t.Fatal("retry intake worker did not stop")
	}

	// A late admission callback AFTER cancellation is rejected by the store
	// and admits no durable row.
	late := baseMessage("ev-late", "om_late", testRequester, time.Now())
	late.MentionedBot = true
	late.Text = "迟到的消息"
	bot := h.app.Config.Bots[testBotName]
	if err := h.app.onMessage(testBotName, bot)(ctx, late); err == nil {
		t.Fatal("late admission on a canceled context must be rejected")
	}
	if h.pendingInbound(t, context.Background())["om_late"] {
		t.Fatal("late admission durably admitted a row after cancellation")
	}
}
