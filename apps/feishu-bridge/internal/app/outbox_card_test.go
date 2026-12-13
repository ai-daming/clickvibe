package app

// Regression tests for the app execution-card PATCH wiring (issue #237, PR
// #244 review rounds 1–2). The durable claim (BeginExecutionCardPatch) runs
// inside the client's beforeDispatch gate immediately before the single HTTP
// PATCH, and the store owns the park (ParkExecutionCardPatch) for ambiguous
// outcomes. These tests pin the app loop: exactly one PATCH per update row
// and zero readback GETs on every path, completion with the anchor receipt
// only on the acknowledgement, safe bounded logs (typed cause, key, phase,
// refusal status/code — never URLs, card bodies or tokens), parked human
// verification for uncertain or already-journaled rows, pre-dispatch
// failures left unclaimed and pending for a later first PATCH, and the
// unchanged definite-rejection behavior including the finished-text
// fallback.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	execCardMessage   = "om_phase"
	execCardAnchor    = "execution-card:" + testRepo + "#17"
	execCardUpdateKey = execCardAnchor + "/update/state/reviewing/2"
	reviewingHeader   = "点点正在审查代码"
	execCardToken     = "local-test-token"
)

// execCardFixture models the one Feishu card message an execution-card
// update row patches: the PATCH handler applies the reviewing card, then
// acknowledges, drops the response (torn connection, ack loss), refuses it,
// or answers ambiguously; the tenant-token endpoint can fail once to model
// a pre-dispatch recovery. There is no readback GET endpoint — every path
// must reach its outcome with PATCHes only, and the counter proves zero
// GETs. It also captures the app log for safe-cause assertions.
type execCardFixture struct {
	logs              bytes.Buffer
	auths             atomic.Int32
	patches           atomic.Int32
	reads             atomic.Int32
	textReplies       atomic.Int32 // ordinary text sends on the topic root
	createAttempts    atomic.Int32 // every interactive card create POST, refused or not
	dropFirst         bool         // apply the card, then tear the connection
	failFirstAuth     bool         // first tenant-token request answers 503
	patchStatus       int          // nonzero: respond with this refusal/5xx status
	patchBody         string       // body for patchStatus, or a malformed 200 body
	firstPatchStatus  int
	firstPatchBody    string
	firstPatchTimeout bool
	allowTerminal     bool
	cardReplies       atomic.Int32
	// failNextCardReply makes exactly one interactive reply POST answer 500
	// without recording content: a post-dispatch create failure whose
	// Feishu UUID dedupe keeps the retry idempotent.
	failNextCardReply atomic.Bool
	// failNextTextReply makes exactly one ordinary text reply POST answer 500
	// without recording content: a post-dispatch send whose outcome stays
	// ambiguous — the row may have landed remotely while the local receipt
	// is lost, so the retry keeps the same stable client UUID and payload.
	failNextTextReply atomic.Bool
	// rejectNextReviewCreate makes exactly one interactive reply POST answer
	// 400 — Feishu definitively processed and refused the card render —
	// without recording content, so the refused create is deterministic on
	// any re-observation.
	rejectNextReviewCreate bool
	// failAfterCreate records the interactive create in the UUID dedupe
	// registry and only then answers 500: an uncertain outcome whose card
	// may exist remotely. The retry's stable UUID must recover the same
	// message id with the ORIGINAL server create_time, never a fresh one.
	failAfterCreate atomic.Bool
	// createsByUUID reproduces Feishu's create-message dedupe semantics:
	// the client UUID of every recorded interactive create maps to the
	// message id and the server create_time (milliseconds) Feishu assigned.
	createsByUUID map[string]createdCardReceipt
	createCounter int
	// patchAccept is the card header the PATCH handler requires inside the
	// content (default: the reviewing header); merged compact rows set the
	// merged header instead. lastPatch captures the last applied content
	// for layout assertions.
	patchAccept string
	// onTextReply inspects the durable row before the HTTP success response.
	onTextReply func(ctx context.Context, db *store.Store, uuid, text string)
	patchMu     sync.Mutex
	lastPatch   string

	replyMu    sync.Mutex
	replyTexts []string // transmitted text content per text reply attempt
	createCard string   // transmitted interactive reply content
}

func (fx *execCardFixture) acceptHeader() string {
	fx.patchMu.Lock()
	defer fx.patchMu.Unlock()
	if fx.patchAccept != "" {
		return fx.patchAccept
	}
	return reviewingHeader
}

func (fx *execCardFixture) recordPatch(content string) {
	fx.patchMu.Lock()
	defer fx.patchMu.Unlock()
	fx.lastPatch = content
}

func (fx *execCardFixture) lastPatchContent() string {
	fx.patchMu.Lock()
	defer fx.patchMu.Unlock()
	return fx.lastPatch
}

func (fx *execCardFixture) texts() []string {
	fx.replyMu.Lock()
	defer fx.replyMu.Unlock()
	return append([]string(nil), fx.replyTexts...)
}

func (fx *execCardFixture) createdCard() string {
	fx.replyMu.Lock()
	defer fx.replyMu.Unlock()
	return fx.createCard
}

// createdCardReceipt is one recorded interactive create: the message id
// Feishu assigned and the server creation timestamp the response carried.
type createdCardReceipt struct {
	messageID    string
	createTimeMS int64
}

// replyReply models the Feishu reply endpoint: ordinary text replies are
// recorded and acknowledged with the fixed new-message receipt; interactive
// card creates carry Feishu's UUID dedupe semantics — a recorded UUID
// returns the original message id and its original server create_time (a
// retried create can never fork a second card), a definitively refused
// create answers 400 without registering, and both failure shapes answer
// 500 (failNextCardReply before any record, failAfterCreate after
// registering, so the retry recovers the same card through the stable
// UUID). Every successful create response carries the create_time the real
// API returns, and each create gets its own message id.
func (fx *execCardFixture) replyReply(t *testing.T, w http.ResponseWriter, r *http.Request, h *harness) {
	t.Helper()
	var body struct {
		MsgType string `json:"msg_type"`
		UUID    string `json:"uuid"`
		Content string `json:"content"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.MsgType != "interactive" {
		// Ordinary text sends (the finished rejection fallback path replies
		// on the topic root through the SDK Reply endpoint).
		if fx.failNextTextReply.CompareAndSwap(true, false) {
			http.Error(w, "text reply outage", http.StatusInternalServerError)
			return
		}
		var content struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(body.Content), &content)
		fx.textReplies.Add(1)
		fx.replyMu.Lock()
		fx.replyTexts = append(fx.replyTexts, content.Text)
		fx.replyMu.Unlock()
		if fx.onTextReply != nil {
			fx.onTextReply(r.Context(), h.db, body.UUID, content.Text)
		}
		fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"message_id":"om_sent_new","root_id":"om_root","thread_id":"om_thread"}}`)
		return
	}
	fx.createAttempts.Add(1)
	fx.replyMu.Lock()
	defer fx.replyMu.Unlock()
	if receipt, seen := fx.createsByUUID[body.UUID]; seen {
		// Feishu UUID dedupe: the first recorded create for this client UUID
		// is returned unchanged, including its original create_time.
		fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"message_id":%q,"root_id":"om_root1","create_time":"%d"}}`,
			receipt.messageID, receipt.createTimeMS)
		return
	}
	// The outage flag arms exactly one failing create POST; the refusal
	// variant turns that one failure into a definite 400 instead.
	if fx.failNextCardReply.CompareAndSwap(true, false) {
		if fx.rejectNextReviewCreate {
			fx.rejectNextReviewCreate = false
			http.Error(w, "card create refused", http.StatusBadRequest)
			return
		}
		http.Error(w, "card create outage", http.StatusInternalServerError)
		return
	}
	// The create lands (registered for UUID dedupe) from here on.
	receipt := fx.recordCreateLocked(body.UUID)
	if fx.failAfterCreate.CompareAndSwap(true, false) {
		http.Error(w, "card create response lost", http.StatusInternalServerError)
		return
	}
	fx.cardReplies.Add(1)
	fx.createCard = body.Content
	fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"message_id":%q,"root_id":"om_root1","create_time":"%d"}}`,
		receipt.messageID, receipt.createTimeMS)
}

// recordCreateLocked assigns the next message id and server create_time
// under the request's client UUID. The first create keeps the historical
// transport id the older assertions pin; every later create gets a
// distinct id.
func (fx *execCardFixture) recordCreateLocked(uuid string) createdCardReceipt {
	fx.createCounter++
	id := fmt.Sprintf("om_card_%d", fx.createCounter)
	if fx.createCounter == 1 {
		id = execCardMessage
	}
	receipt := createdCardReceipt{messageID: id, createTimeMS: time.Now().UnixMilli()}
	if fx.createsByUUID == nil {
		fx.createsByUUID = map[string]createdCardReceipt{}
	}
	fx.createsByUUID[uuid] = receipt
	return receipt
}

func newExecCardHarness(t *testing.T, fx *execCardFixture) *harness {
	t.Helper()
	h := newHarness(t)
	if fx.createsByUUID == nil {
		fx.createsByUUID = map[string]createdCardReceipt{}
	}
	h.app.Logger = slog.New(slog.NewTextHandler(&fx.logs, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if fx.failFirstAuth && fx.auths.Add(1) == 1 {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"`+execCardToken+`","expire":7200}`)
	})
	// One catch-all models the Feishu message endpoints for every delivered
	// message id: interactive creates and text sends via <id>/reply, card
	// PATCHes via <id>, and the readback probe (which must stay at zero).
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rest := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
		if strings.HasSuffix(rest, "/reply") {
			fx.replyReply(t, w, r, h)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			attempt := fx.patches.Add(1)
			var body struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				!strings.Contains(body.Content, fx.acceptHeader()) && !(fx.allowTerminal && strings.Contains(body.Content, "本轮处理结束")) {
				http.Error(w, "missing reviewing header", http.StatusBadRequest)
				return
			}
			// Model a committed PATCH whose response is then shaped per case.
			fx.recordPatch(body.Content)
			if attempt == 1 && fx.firstPatchTimeout {
				<-r.Context().Done()
				return
			}
			if attempt == 1 && fx.firstPatchStatus != 0 {
				w.WriteHeader(fx.firstPatchStatus)
				body := fx.firstPatchBody
				if body == "" {
					body = `{"code":19000,"msg":"token=secret-fixture\n` + strings.Repeat("private-body", 500) + `"}`
				}
				fmt.Fprint(w, body)
				return
			}
			if fx.dropFirst && attempt == 1 {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			if fx.patchStatus != 0 {
				w.WriteHeader(fx.patchStatus)
				fmt.Fprint(w, fx.patchBody)
				return
			}
			if fx.patchBody != "" {
				fmt.Fprint(w, fx.patchBody)
				return
			}
			fmt.Fprint(w, `{"code":0,"msg":"ok"}`)
		case http.MethodGet:
			fx.reads.Add(1)
			http.Error(w, "no readback expected", http.StatusNotImplemented)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	opts := feishu.Options{AppID: "cli_exec_card", AppSecret: "local-test-secret", Domain: srv.URL}
	if fx.firstPatchTimeout {
		opts.HTTPClient = srv.Client()
		opts.HTTPClient.Timeout = 300 * time.Millisecond
	}
	h.app.Bots[testBotName] = feishu.New(opts)
	return h
}

// queueExecCardRow enqueues the anchor card row (completed with receipt
// om_phase) plus one pending reviewing update row, mirroring the reviewer
// repro of a phase PATCH whose acknowledgement may be lost.
func queueExecCardRow(t *testing.T, ctx context.Context, h *harness, updateKey, text string, cardOnly bool, heartbeat ...bool) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: execCardAnchor, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, execCardAnchor, execCardMessage); err != nil {
		t.Fatal(err)
	}
	update := store.OutboundPayload{ReplyTo: "om_root1", Text: text,
		IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, CardOnly: cardOnly, Phase: "reviewing", Finished: text != ""}}
	if len(heartbeat) > 0 && heartbeat[0] {
		update.IntakeCard.Heartbeat = true
		update.ExecutionTaskID = "t1"
	}
	payload, err = json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: updateKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func execCardRowState(t *testing.T, ctx context.Context, h *harness, key string) (status, messageID, marker string) {
	t.Helper()
	item, err := h.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var p store.OutboundPayload
	if len(item.Payload) > 0 && json.Unmarshal(item.Payload, &p) == nil {
		marker = p.ExecutionCardPatchMessageID
	}
	return item.Status, item.MessageID, marker
}

func TestExecutionCardCoalescingKeepsRecipientScope(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	sameChat := execCardAnchor + "/update/3"
	foreignChat := execCardAnchor + "/update/4"
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)
	queueExecCardRow(t, ctx, h, sameChat, "", true)
	snapshot, err := h.db.OutboxItem(ctx, sameChat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: foreignChat, Bot: testBotName, ChatID: "oc_other", RootMessageID: "om_root1", Payload: snapshot.Payload,
	}); err != nil {
		t.Fatal(err)
	}

	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, execCardUpdateKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("coalesced row: status=%s receipt=%q marker=%q", status, receipt, marker)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, sameChat); status != store.OutboxSent || receipt != execCardMessage {
		t.Fatalf("newest scoped row: status=%s receipt=%q", status, receipt)
	}
	if fx.patches.Load() != 1 || fx.reads.Load() != 0 {
		t.Fatalf("PATCH=%d GET=%d, want 1/0", fx.patches.Load(), fx.reads.Load())
	}
}

// TestExecutionCardCoalescingKeepsTopicScope pins the root-scope rule
// adjacent to the recipient-scope test above: a strictly newer update row of
// the same anchor in the same bot/chat but a DIFFERENT topic (payload reply)
// must not coalesce the older same-topic row — the wrong-topic row can never
// patch (its own anchor eligibility fails), so coalescing on it would lose
// the update entirely.
func TestExecutionCardCoalescingKeepsTopicScope(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	sameTopic := execCardAnchor + "/update/3"
	foreignTopic := execCardAnchor + "/update/4"
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)
	queueExecCardRow(t, ctx, h, sameTopic, "", true)
	snapshot, err := h.db.OutboxItem(ctx, sameTopic)
	if err != nil {
		t.Fatal(err)
	}
	var sp store.OutboundPayload
	if err := json.Unmarshal(snapshot.Payload, &sp); err != nil {
		t.Fatal(err)
	}
	sp.ReplyTo = "om_other_topic"
	wrongTopic, err := json.Marshal(sp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: foreignTopic, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_other_topic", Payload: wrongTopic,
	}); err != nil {
		t.Fatal(err)
	}

	h.pollOutbox(t, ctx)
	// The oldest same-topic row coalesces into its newer same-topic
	// sibling; the wrong-topic row coalesces nothing and cannot patch.
	if status, receipt, marker := execCardRowState(t, ctx, h, execCardUpdateKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("oldest same-topic row coalesced: status=%s receipt=%q marker=%q", status, receipt, marker)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, sameTopic); status != store.OutboxSent || receipt != execCardMessage {
		t.Fatalf("same-topic newest row: status=%s receipt=%q", status, receipt)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, foreignTopic); status != store.OutboxSent || receipt != "" {
		t.Fatalf("wrong-topic row: status=%s receipt=%q, want completed without receipt", status, receipt)
	}
	if fx.patches.Load() != 1 || fx.reads.Load() != 0 {
		t.Fatalf("PATCH=%d GET=%d, want exactly the same-topic PATCH", fx.patches.Load(), fx.reads.Load())
	}
}

// execCardFaultMarker is the RAISE(ABORT) message of the injected trigger.
// It models exactly the private driver/trigger content a raw SQLite error
// can carry: no log line may ever echo it.
const execCardFaultMarker = "exec-card-trigger-private-marker"

// execCardStoreFault installs a real SQLite failure: a BEFORE UPDATE
// trigger on the outbox table that aborts any UPDATE matching when with
// RAISE(ABORT, execCardFaultMarker) inside the store transaction. The
// returned func drops the trigger so a later poll can recover; the raw
// connection is closed by t.Cleanup.
func execCardStoreFault(t *testing.T, h *harness, when string) func() {
	t.Helper()
	db, err := sql.Open("sqlite", h.app.Config.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	stmt := "CREATE TRIGGER exec_card_store_fault BEFORE UPDATE ON outbox WHEN " + when +
		" BEGIN SELECT RAISE(ABORT, '" + execCardFaultMarker + "'); END;"
	if _, err := db.ExecContext(t.Context(), stmt); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := db.ExecContext(t.Context(), "DROP TRIGGER exec_card_store_fault"); err != nil {
			t.Fatal(err)
		}
	}
}

// execCardDecisions are the mutually exclusive log decisions of the
// execution-card PATCH path.
var execCardDecisions = []string{
	"parked for human verification",
	"execution card patch rejected",
	"blocked before dispatch",
	"execution card park failed",
	"complete intake card outbox failed",
}

// requireSafeExecCardLog asserts the app log carries the wanted fragments,
// logs each listed decision exactly once and no other decision at all, and
// never leaks the token, the Feishu URL path or the card body.
func requireSafeExecCardLog(t *testing.T, fx *execCardFixture, want []string, decisions ...string) {
	t.Helper()
	logText := fx.logs.String()
	for _, want := range want {
		if !strings.Contains(logText, want) {
			t.Fatalf("safe log missing %q in %q", want, logText)
		}
	}
	allowed := map[string]bool{}
	for _, d := range decisions {
		allowed[d] = true
	}
	for _, decision := range execCardDecisions {
		got := strings.Count(logText, decision)
		if allowed[decision] && got != 1 {
			t.Fatalf("decision %q logged %d times, want exactly 1: %q", decision, got, logText)
		}
		if !allowed[decision] && got != 0 {
			t.Fatalf("unexpected decision %q logged %d times: %q", decision, got, logText)
		}
	}
	for _, forbidden := range []string{"open-apis", reviewingHeader, execCardToken} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("safe log leaked %q: %q", forbidden, logText)
		}
	}
}

// TestReview244ExecutionCardAckLoss adapts the PR #244 reviewer repro: the
// server applies the reviewing card, then tears the connection before the
// acknowledgement. The first poll must park the row for human verification
// with the preserved dispatch checkpoint and no receipt, behind one bounded,
// safe app log; later polls must leave it parked with the same checkpoint —
// exactly one PATCH and zero GETs across all polls.
func TestReview244ExecutionCardAckLoss(t *testing.T) {
	fx := &execCardFixture{dropFirst: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)

	h.pollOutbox(t, ctx)

	status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxParked || messageID != "" {
		t.Fatalf("after ack loss: status=%q messageID=%q, want parked without receipt", status, messageID)
	}
	if marker != execCardMessage {
		t.Fatalf("dispatch checkpoint %q, want %q", marker, execCardMessage)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("first poll PATCHes=%d, want 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("first poll GETs=%d, want 0", got)
	}
	requireSafeExecCardLog(t, fx,
		[]string{
			`msg="execution card parked for human verification"`,
			execCardUpdateKey,
			"phase=reviewing",
			`cause="feishu patch execution card: connection`,
		},
		"parked for human verification")

	for i := 0; i < 2; i++ {
		h.pollOutbox(t, ctx)
		status, messageID, _ = execCardRowState(t, ctx, h, execCardUpdateKey)
		if status != store.OutboxParked || messageID != "" {
			t.Fatalf("poll %d disturbed the parked row: status=%q messageID=%q", i+2, status, messageID)
		}
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("parked row re-PATCHed: PATCHes=%d, want 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("parked row read back: GETs=%d, want 0", got)
	}
	if got := strings.Count(fx.logs.String(), "parked for human verification"); got != 1 {
		t.Fatalf("park decision logged %d times, want 1", got)
	}
}

// TestExecutionCardPatchPreDispatchRecovers models a transient auth failure:
// the first poll fails before dispatch, so the row stays pending with an
// empty checkpoint and zero PATCHes; the next poll attempts its first PATCH
// and completes with the anchor receipt — one PATCH, zero GETs in total.
func TestExecutionCardPatchPreDispatchRecovers(t *testing.T) {
	fx := &execCardFixture{failFirstAuth: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)

	h.pollOutbox(t, ctx)

	status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxPending || messageID != "" || marker != "" {
		t.Fatalf("after auth failure: status=%q messageID=%q marker=%q, want pending, empty receipt and checkpoint", status, messageID, marker)
	}
	if got := fx.auths.Load(); got != 1 {
		t.Fatalf("first poll auths=%d, want 1", got)
	}
	if got := fx.patches.Load(); got != 0 {
		t.Fatalf("first poll PATCHes=%d, want 0", got)
	}
	requireSafeExecCardLog(t, fx,
		[]string{
			`msg="execution card patch blocked before dispatch; kept pending"`,
			execCardUpdateKey,
			"phase=reviewing",
			"status=503",
		},
		"blocked before dispatch")

	h.pollOutbox(t, ctx)

	status, messageID, marker = execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxSent || messageID != execCardMessage {
		t.Fatalf("after recovery: status=%q messageID=%q, want sent as %q", status, messageID, execCardMessage)
	}
	if marker != execCardMessage {
		t.Fatalf("dispatch checkpoint %q, want %q", marker, execCardMessage)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("total PATCHes=%d, want exactly 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("total GETs=%d, want 0", got)
	}
}

// TestExecutionCardClaimedSnapshotParksWithoutFeishu simulates a prior
// process interrupted right after its durable claim: the update row already
// carries the journaled checkpoint. The next poll must park it locally
// without auth, PATCH or GET — no Feishu call of any kind — and keep the
// checkpoint visible for the human follow-up.
func TestExecutionCardClaimedSnapshotParksWithoutFeishu(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)
	if claimed, err := h.db.BeginExecutionCardPatch(ctx, execCardUpdateKey, execCardMessage); err != nil || !claimed {
		t.Fatalf("prior-process claim: claimed=%v err=%v", claimed, err)
	}

	h.pollOutbox(t, ctx)

	status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxParked || messageID != "" {
		t.Fatalf("claimed snapshot: status=%q messageID=%q, want parked without receipt", status, messageID)
	}
	if marker != execCardMessage {
		t.Fatalf("dispatch checkpoint %q, want %q", marker, execCardMessage)
	}
	if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load(); got != 0 {
		t.Fatalf("claimed snapshot touched feishu: auth+PATCH+GET=%d, want 0", got)
	}
	requireSafeExecCardLog(t, fx,
		[]string{
			`msg="execution card parked for human verification"`,
			execCardUpdateKey,
			"phase=reviewing",
			"dispatch checkpoint journaled by a prior process",
		},
		"parked for human verification")
}

// TestExecutionCardPatchOutboxOutcomes covers the remaining exits: the plain
// success path completes on the acknowledgement with zero GETs; a definite
// Feishu refusal keeps the prior behavior (receipt-less completion for
// execution CardOnly rows, ordinary finished-text fallback otherwise) with
// the bounded status and Feishu code logged safely; 5xx and unparseable
// responses stay uncertain and park the row for human verification.
func TestExecutionCardPatchOutboxOutcomes(t *testing.T) {
	rejection := http.StatusForbidden
	rejectionBody := `{"code":99991672,"msg":"permission denied"}`
	cases := []struct {
		name        string
		patchStatus int
		patchBody   string
		text        string
		cardOnly    bool
		wantStatus  string
		wantMessage string // final receipt; "" for the receipt-less completion
		wantMarker  string // journaled checkpoint after the outcome
		wantLog     []string
		decision    string
	}{
		{
			name: "ack completes with receipt and zero reads", cardOnly: true,
			wantStatus: store.OutboxSent, wantMessage: execCardMessage, wantMarker: execCardMessage,
			decision: "",
		},
		{
			name: "rejection completes cardonly without receipt", cardOnly: true,
			patchStatus: rejection, patchBody: rejectionBody,
			wantStatus: store.OutboxSent, wantMessage: "", wantMarker: execCardMessage,
			wantLog:  []string{"status=403", "code=99991672"},
			decision: "execution card patch rejected",
		},
		{
			// The durable text conversion removes the card payload and the
			// journaled marker from the delivered text row, so no second card
			// PATCH can ever be attempted for the final response.
			name: "rejection falls back to finished text", cardOnly: false,
			patchStatus: rejection, patchBody: rejectionBody, text: "评审完成，可合并。",
			wantStatus: store.OutboxSent, wantMessage: "om_sent_new", wantMarker: "",
			wantLog:  []string{"status=403", "code=99991672"},
			decision: "execution card patch rejected",
		},
		{
			name: "5xx stays uncertain and parks", cardOnly: true,
			patchStatus: http.StatusInternalServerError, patchBody: `{"code":0}`,
			wantStatus: store.OutboxParked, wantMessage: "", wantMarker: execCardMessage,
			wantLog:  []string{"patch not confirmed status=500"},
			decision: "parked for human verification",
		},
		{
			name: "malformed response stays uncertain and parks", cardOnly: true,
			patchBody:  `not json at all`,
			wantStatus: store.OutboxParked, wantMessage: "", wantMarker: execCardMessage,
			wantLog:  []string{"patch not confirmed status=200"},
			decision: "parked for human verification",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{patchStatus: tc.patchStatus, patchBody: tc.patchBody}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			queueExecCardRow(t, ctx, h, execCardUpdateKey, tc.text, tc.cardOnly)

			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx) // parked or completed rows are never revisited

			status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
			if status != tc.wantStatus || messageID != tc.wantMessage {
				t.Fatalf("status=%q messageID=%q, want %q/%q", status, messageID, tc.wantStatus, tc.wantMessage)
			}
			if marker != tc.wantMarker {
				t.Fatalf("dispatch checkpoint %q, want %q", marker, tc.wantMarker)
			}
			if got := fx.patches.Load(); got != 1 {
				t.Fatalf("PATCHes=%d, want exactly 1", got)
			}
			if got := fx.reads.Load(); got != 0 {
				t.Fatalf("GETs=%d, want 0", got)
			}
			if tc.decision != "" {
				requireSafeExecCardLog(t, fx, []string{execCardUpdateKey, "phase=reviewing"}, tc.decision)
				for _, fragment := range tc.wantLog {
					if !strings.Contains(fx.logs.String(), fragment) {
						t.Fatalf("safe log missing %q in %q", fragment, fx.logs.String())
					}
				}
			} else if fx.logs.Len() != 0 {
				t.Fatalf("success path logged %q, want silence", fx.logs.String())
			}
		})
	}
}

// TestReview244ExecutionCardPersistenceFailures drives three real SQLite
// failures through the execution-card PATCH persistence exits via a
// RAISE(ABORT) trigger on the outbox table: the durable target claim
// (BeginExecutionCardPatch), the park (ParkExecutionCardPatch) and the
// receipt write (CompleteOutbox after the acknowledged PATCH). Every log
// line must carry only the shared typed bounded persistence category —
// never the trigger's private text — and the park failure must keep the
// remote cause beside the store cause. After the fault clears, the durable
// state and the single-PATCH/zero-GET boundary must survive: the claim
// failure retries its first PATCH to a clean send, while the park and
// receipt failures resume from the journaled checkpoint with a local park
// (the ambiguous row is never re-PATCHed).
func TestReview244ExecutionCardPersistenceFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		when    string // trigger WHEN clause on the outbox UPDATE
		ackLoss bool   // apply the PATCH, then tear the connection (park case)
	}{
		{"claim", "NEW.payload <> OLD.payload", false},
		{"park", "NEW.status = 'parked'", true},
		{"ack_completion", "NEW.status = 'sent'", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{dropFirst: tc.ackLoss}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)
			dropFault := execCardStoreFault(t, h, tc.when)

			h.pollOutbox(t, ctx)

			status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
			wantPatch := int32(1)
			wantMarker := execCardMessage
			decision := "execution card park failed"
			want := []string{
				"constraint violation",
				`persist_cause="constraint violation"`,
			}
			switch tc.name {
			case "claim":
				wantPatch, wantMarker = 0, ""
				decision = "blocked before dispatch"
				want = []string{
					"constraint violation",
					"execution card patch claim failed: constraint violation",
				}
			case "ack_completion":
				// The receipt write has no remote cause to keep: the PATCH
				// was already acknowledged, so only the store category logs.
				decision = "complete intake card outbox failed"
				want = []string{"constraint violation"}
			}
			if status != store.OutboxPending || messageID != "" || marker != wantMarker {
				t.Fatalf("after fault: status=%q messageID=%q marker=%q, want pending without receipt, marker %q",
					status, messageID, marker, wantMarker)
			}
			if got := fx.patches.Load(); got != wantPatch {
				t.Fatalf("PATCHes=%d, want %d", got, wantPatch)
			}
			if got := fx.reads.Load(); got != 0 {
				t.Fatalf("GETs=%d, want 0", got)
			}
			requireSafeExecCardLog(t, fx, append(want, execCardUpdateKey, "phase=reviewing"), decision)
			if strings.Contains(fx.logs.String(), execCardFaultMarker) {
				t.Error("log exposed raw SQLite trigger text")
			}
			if tc.name == "park" && !strings.Contains(fx.logs.String(),
				`cause="feishu patch execution card: connection`) {
				t.Error("park failure lost the remote cause next to the store cause")
			}

			dropFault()
			h.pollOutbox(t, ctx)

			wantStatus, wantMessage := store.OutboxParked, ""
			recovered := []string{"parked for human verification", decision}
			if tc.name == "claim" {
				wantStatus, wantMessage = store.OutboxSent, execCardMessage
				recovered = []string{decision}
			}
			status, messageID, marker = execCardRowState(t, ctx, h, execCardUpdateKey)
			if status != wantStatus || messageID != wantMessage || marker != execCardMessage {
				t.Fatalf("after recovery: status=%q messageID=%q marker=%q, want %q/%q with checkpoint %q",
					status, messageID, marker, wantStatus, wantMessage, execCardMessage)
			}
			if got := fx.patches.Load(); got != 1 {
				t.Fatalf("total PATCHes=%d after recovery, want exactly 1", got)
			}
			if got := fx.reads.Load(); got != 0 {
				t.Fatalf("total GETs=%d after recovery, want 0", got)
			}
			requireSafeExecCardLog(t, fx, nil, recovered...)
		})
	}
}

// TestExecutionCardJournaledParksAcrossReopen pins the journal rule for
// execution-card updates: an older row whose dispatch checkpoint a prior
// process journaled parks for human verification — even when a strictly
// newer snapshot of the same anchored card already confirmed the same
// target — across an actual SQLite reopen, with the checkpoint retained and
// zero Feishu calls of any kind.
func TestExecutionCardJournaledParksAcrossReopen(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)
	// Prior process journaled its dispatch checkpoint before dying.
	if claimed, err := h.db.BeginExecutionCardPatch(ctx, execCardUpdateKey, execCardMessage); err != nil || !claimed {
		t.Fatalf("prior-process claim: claimed=%v err=%v", claimed, err)
	}
	// A newer update row of the same anchored card already confirmed the
	// same target.
	newerKey := execCardAnchor + "/update/state/reviewing/3"
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "reviewing"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: newerKey, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, newerKey, execCardMessage); err != nil {
		t.Fatal(err)
	}

	path := h.app.Config.Database
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	h.db = db
	h.app.Store = db

	h.pollOutbox(t, ctx)

	status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxParked || messageID != "" || marker != execCardMessage {
		t.Fatalf("journaled row: status=%q receipt=%q marker=%q, want parked with checkpoint", status, messageID, marker)
	}
	if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load(); got != 0 {
		t.Fatalf("park touched feishu: auth+PATCH+GET=%d, want 0", got)
	}
	requireSafeExecCardLog(t, fx,
		[]string{
			`msg="execution card parked for human verification"`,
			execCardUpdateKey,
			"phase=reviewing",
			"message=" + execCardMessage,
			"dispatch checkpoint journaled by a prior process",
		},
		"parked for human verification")
}

// --- Issue #240: the merged compact card keeps the same sender wiring —
// exactly one gated PATCH per update row and the unchanged rejection
// fallback — while rendering the compact layout from the payload metadata
// and the row's issue key. ---

const (
	mergedCardHeader   = "已完成并合并"
	mergedUpdateKey    = execCardAnchor + "/update/state/merged/9"
	mergedIssueKey     = testRepo + "#17"
	mergedIssueURL     = "https://github.com/" + testRepo + "/issues/17"
	mergedFinalText    = "已合并交付"
	mergedRejectionLog = "execution card patch rejected"
)

// mergedCardPatchJSON mirrors the card envelope the sender PATCHes.
type mergedCardPatchJSON struct {
	Header struct {
		Title struct {
			Content string `json:"content"`
		} `json:"title"`
		Template string `json:"template"`
	} `json:"header"`
	Body struct {
		Elements []json.RawMessage `json:"elements"`
	} `json:"body"`
}

// queueMergedCardRow mirrors queueExecCardRow for the merged terminal
// snapshot: the bound thread for the row's issue (progress rows carrying an
// issue key deliver only through a binding, like production), the completed
// anchor row at the card's anchor (receipt om_phase — resumed anchors
// included), and one pending merged update row under that anchor carrying
// the given card and row issue key. It returns the update row's key.
func queueMergedCardRow(t *testing.T, ctx context.Context, h *harness, card store.IntakeCard, issueKey string) string {
	t.Helper()
	updateKey := card.Anchor + "/update/state/merged/9"
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: mergedIssueKey, Bot: testBotName, ChatID: testChatID,
	}, store.Outbox{Key: "root:" + mergedIssueKey, Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: card.Anchor, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: card.Anchor, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, card.Anchor, execCardMessage); err != nil {
		t.Fatal(err)
	}
	payload, err = json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: mergedFinalText, IntakeCard: &card})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: updateKey, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", IssueKey: issueKey, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	return updateKey
}

// mergedSummaryRow mirrors the native wire shape of the merged summary
// row: a bare single-line plain_text div, or the same div nested in a
// zero-padding interactive_container whose open_url behavior makes the
// whole row clickable.
type mergedSummaryRow struct {
	Tag  string `json:"tag"`
	Text struct {
		Tag     string `json:"tag"`
		Content string `json:"content"`
		Lines   int    `json:"lines"`
	} `json:"text"`
	Padding   string            `json:"padding"`
	Elements  []json.RawMessage `json:"elements"`
	Behaviors []struct {
		Type       string `json:"type"`
		DefaultURL string `json:"default_url"`
	} `json:"behaviors"`
}

// mergedRowText asserts one decoded row carries a single-line plain_text
// and returns its content.
func mergedRowText(t *testing.T, row mergedSummaryRow, what string) string {
	t.Helper()
	if row.Text.Tag != "plain_text" || row.Text.Lines != 1 {
		t.Fatalf("%s text = (%q, lines:%d), want a single-line plain_text", what, row.Text.Tag, row.Text.Lines)
	}
	return row.Text.Content
}

// assertMergedSummaryRow pins the native summary-row contract: an empty
// wantLink demands the bare div without any behavior, a nonempty wantLink
// the compact clickable container with exactly one open_url behavior over
// the behavior-free div; both must carry a single-line plain_text. It
// returns the visible row text.
func assertMergedSummaryRow(t *testing.T, raw json.RawMessage, wantLink string) string {
	t.Helper()
	var row mergedSummaryRow
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatalf("merged summary row invalid: %v", err)
	}
	if wantLink == "" {
		if row.Tag != "div" || len(row.Behaviors) != 0 || len(row.Elements) != 0 {
			t.Fatalf("merged summary row = (tag %q, behaviors:%d, elements:%d), want a bare single-line div",
				row.Tag, len(row.Behaviors), len(row.Elements))
		}
		return mergedRowText(t, row, "bare summary row")
	}
	if row.Tag != "interactive_container" || row.Padding != "0px" || len(row.Elements) != 1 {
		t.Fatalf("merged summary row = (tag %q, padding %q, elements:%d), want the compact clickable container",
			row.Tag, row.Padding, len(row.Elements))
	}
	if len(row.Behaviors) != 1 || row.Behaviors[0].Type != "open_url" || row.Behaviors[0].DefaultURL != wantLink {
		t.Fatalf("merged summary behaviors = %+v, want exactly open_url → %q", row.Behaviors, wantLink)
	}
	var div mergedSummaryRow
	if err := json.Unmarshal(row.Elements[0], &div); err != nil {
		t.Fatalf("nested summary div invalid: %v", err)
	}
	if div.Tag != "div" || len(div.Behaviors) != 0 || len(div.Elements) != 0 {
		t.Fatalf("nested summary div = (tag %q, behaviors:%d, elements:%d), want a behavior-free single-line div",
			div.Tag, len(div.Behaviors), len(div.Elements))
	}
	return mergedRowText(t, div, "nested summary div")
}

// mergedPatchShape decodes the captured PATCH content and asserts the green
// merged header plus the expected summary row / detail-panel shape: the
// native single-line summary div, clickable through wantLink (a compact
// open_url interactive_container) when set, a bare div otherwise.
func mergedPatchShape(t *testing.T, fx *execCardFixture, wantSummary, wantLink string, wantPanel bool) {
	t.Helper()
	var patch mergedCardPatchJSON
	if err := json.Unmarshal([]byte(fx.lastPatchContent()), &patch); err != nil {
		t.Fatalf("merged patch content invalid: %v", err)
	}
	if patch.Header.Title.Content != mergedCardHeader || patch.Header.Template != "green" {
		t.Fatalf("merged header = (%q, %q), want (已完成并合并, green)", patch.Header.Title.Content, patch.Header.Template)
	}
	if len(patch.Body.Elements) == 0 {
		t.Fatal("merged patch rendered an empty body")
	}
	if text := assertMergedSummaryRow(t, patch.Body.Elements[0], wantLink); text != wantSummary {
		t.Fatalf("merged summary text = %q, want %q", text, wantSummary)
	}
	if !wantPanel {
		if len(patch.Body.Elements) != 1 {
			t.Fatalf("merged body elements = %d, want only the summary row", len(patch.Body.Elements))
		}
		return
	}
	if len(patch.Body.Elements) != 2 {
		t.Fatalf("merged body elements = %d, want summary row + detail panel", len(patch.Body.Elements))
	}
	var panel struct {
		Tag      string `json:"tag"`
		Expanded bool   `json:"expanded"`
	}
	if err := json.Unmarshal(patch.Body.Elements[1], &panel); err != nil {
		t.Fatalf("merged panel invalid: %v", err)
	}
	if panel.Tag != "collapsible_panel" || panel.Expanded {
		t.Fatalf("merged panel = (%q, expanded:%v), want a default-collapsed collapsible_panel", panel.Tag, panel.Expanded)
	}
}

// requireMergedRowState asserts the row reached sent with the anchor
// receipt, its journaled checkpoint retained, after exactly one PATCH and
// zero GETs across two polls.
func requireMergedRowState(t *testing.T, ctx context.Context, h *harness, fx *execCardFixture, updateKey string) {
	t.Helper()
	h.pollOutbox(t, ctx) // a completed row is never revisited
	if status, receipt, marker := execCardRowState(t, ctx, h, updateKey); status != store.OutboxSent ||
		receipt != execCardMessage || marker != execCardMessage {
		t.Fatalf("merged row: status=%s receipt=%q marker=%q", status, receipt, marker)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("PATCHes=%d, want exactly 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("GETs=%d, want 0", got)
	}
}

// TestMergedCardPatchCompactWiring: the merged update row PATCHes exactly
// once with the compact layout — the green header, one native single-line
// summary row built from the row's issue label and the payload's PR link
// and literal title, whole-row clickable through an open_url behavior — with the detail default-collapsed when a timeline exists
// and omitted otherwise; blank titles degrade to the issue label alone and
// legacy payloads without the new fields derive their Issue info from the
// row metadata.
func TestMergedCardPatchCompactWiring(t *testing.T) {
	const pr = "https://github.com/octo/demo/pull/9"
	cases := []struct {
		name        string
		card        store.IntakeCard
		issueKey    string
		wantSummary string
		wantLink    string
		wantPanel   bool
	}{
		{
			name: "PR link with the literal title and collapsed timeline",
			card: store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "merged", Finished: true,
				PRURL: pr, MergedTitle: "修复 *卡片* 布局", Timeline: []string{"🧑‍✈️ Lead 已开始"}},
			issueKey:    mergedIssueKey,
			wantSummary: `✅ #17：修复 *卡片* 布局`,
			wantLink:    pr,
			wantPanel:   true,
		},
		{
			name:        "legacy merged payload derives the issue fallback from the row",
			card:        store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "merged", Finished: true},
			issueKey:    mergedIssueKey,
			wantSummary: `✅ #17`,
			wantLink:    mergedIssueURL,
			wantPanel:   false,
		},
		{
			name:        "blank issue key falls back to the execution anchor for URL and number",
			card:        store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "merged", Finished: true},
			issueKey:    "",
			wantSummary: `✅ #17`,
			wantLink:    mergedIssueURL,
			wantPanel:   false,
		},
		{
			name: "blank title keeps the label on the PR link",
			card: store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "merged", Finished: true,
				PRURL: pr},
			issueKey:    mergedIssueKey,
			wantSummary: `✅ #17`,
			wantLink:    pr,
			wantPanel:   false,
		},
		{
			name:        "resumed legacy anchor keeps the numeric label and URL without the resume suffix",
			card:        store.IntakeCard{Anchor: execCardAnchor + "/resume/4", CardOnly: true, Phase: "merged", Finished: true},
			issueKey:    "",
			wantSummary: `✅ #17`,
			wantLink:    mergedIssueURL,
			wantPanel:   false,
		},
		{
			name: "legacy merged snapshot without a finish flag still collapses",
			card: store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "merged",
				Timeline: []string{"🧑‍✈️ Lead 已开始"}},
			issueKey:    mergedIssueKey,
			wantSummary: `✅ #17`,
			wantLink:    mergedIssueURL,
			wantPanel:   true,
		},
		{
			name:        "malformed anchor with numeric number stays a bare readable div",
			card:        store.IntakeCard{Anchor: "execution-card:bad_repo#17/resume/4", CardOnly: true, Phase: "merged", Finished: true},
			issueKey:    "",
			wantSummary: "✅ 本次需求已完成合并。",
			wantLink:    "",
			wantPanel:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{patchAccept: mergedCardHeader}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			updateKey := queueMergedCardRow(t, ctx, h, tc.card, tc.issueKey)

			h.pollOutbox(t, ctx)
			requireMergedRowState(t, ctx, h, fx, updateKey)
			mergedPatchShape(t, fx, tc.wantSummary, tc.wantLink, tc.wantPanel)
		})
	}
}

// TestMergedCardPatchPartialDeliveryHeader pins the partial-delivery merged
// card through the delivery wiring (issue #478): a payload snapshot marked
// PartialDelivery renders the 已合并（部分交付） green header — the PR
// merged but the source Issue stays open — while an unmarked payload keeps
// the completed-delivery header. The compact summary row is unchanged; one
// PATCH, zero GETs.
func TestMergedCardPatchPartialDeliveryHeader(t *testing.T) {
	const pr = "https://github.com/octo/demo/pull/9"
	for _, tc := range []struct {
		name       string
		partial    bool
		wantHeader string
	}{
		{name: "ordinary merged keeps the completed header", wantHeader: mergedCardHeader},
		{name: "partial delivery names the partial state", partial: true, wantHeader: "已合并（部分交付）"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{patchAccept: tc.wantHeader}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			updateKey := queueMergedCardRow(t, ctx, h, store.IntakeCard{Anchor: execCardAnchor,
				CardOnly: true, Phase: "merged", Finished: true, PRURL: pr, MergedTitle: "修复布局",
				PartialDelivery: tc.partial}, mergedIssueKey)

			h.pollOutbox(t, ctx)
			requireMergedRowState(t, ctx, h, fx, updateKey)
			var patch mergedCardPatchJSON
			if err := json.Unmarshal([]byte(fx.lastPatchContent()), &patch); err != nil {
				t.Fatalf("merged patch content invalid: %v", err)
			}
			if patch.Header.Title.Content != tc.wantHeader || patch.Header.Template != "green" {
				t.Fatalf("merged header = (%q, %q), want (%q, green)", patch.Header.Title.Content, patch.Header.Template, tc.wantHeader)
			}
			if text := assertMergedSummaryRow(t, patch.Body.Elements[0], pr); text != "✅ #17：修复布局" {
				t.Fatalf("merged summary text = %q", text)
			}
		})
	}
}

// TestMergedCardPatchKeepsLiteralTitleEndToEnd pins the issue #240 F1
// review finding end to end: the full stored title reaches the visible
// native summary row verbatim — Feishu's single-line row bounds the display
// natively, so no width estimation trims it — while the persisted outbox
// row keeps the full stored title for later folds and replays; one PATCH,
// zero GETs.
func TestMergedCardPatchKeepsLiteralTitleEndToEnd(t *testing.T) {
	const pr = "https://github.com/ai-daming/clickvibe/pull/291"
	const reproTitle = "优化飞书桥接任务合并完成后的进度卡片显示与历史消息兼容并保留执行详情和回退链接"
	fx := &execCardFixture{patchAccept: mergedCardHeader}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	updateKey := queueMergedCardRow(t, ctx, h, store.IntakeCard{Anchor: execCardAnchor,
		CardOnly: true, Phase: "merged", Finished: true, PRURL: pr, MergedTitle: reproTitle},
		mergedIssueKey)

	h.pollOutbox(t, ctx)
	requireMergedRowState(t, ctx, h, fx, updateKey)
	mergedPatchShape(t, fx, "✅ #17："+reproTitle, pr, false)

	item, err := h.db.OutboxItem(ctx, updateKey)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.IntakeCard == nil || payload.IntakeCard.MergedTitle != reproTitle {
		t.Fatalf("persisted row title = %+v, want the full stored title", payload.IntakeCard)
	}
}

// TestMergedCardPatchRejectionKeepsBehavior pins the unchanged definite-
// rejection behavior on a merged row: the bounded refusal (HTTP status and
// Feishu code) logs safely, the CardOnly row completes without a receipt,
// the journaled checkpoint stays visible, and across both polls exactly one
// PATCH and zero GETs happen.
func TestMergedCardPatchRejectionKeepsBehavior(t *testing.T) {
	fx := &execCardFixture{patchAccept: mergedCardHeader,
		patchStatus: http.StatusForbidden, patchBody: `{"code":99991672,"msg":"permission denied"}`}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueMergedCardRow(t, ctx, h, store.IntakeCard{Anchor: execCardAnchor, CardOnly: true,
		Phase: "merged", Finished: true, PRURL: "https://github.com/octo/demo/pull/9",
		MergedTitle: "修复布局"}, mergedIssueKey)

	h.pollOutbox(t, ctx)

	if status, receipt, marker := execCardRowState(t, ctx, h, mergedUpdateKey); status != store.OutboxSent ||
		receipt != "" || marker != execCardMessage {
		t.Fatalf("rejected merged row: status=%s receipt=%q marker=%q", status, receipt, marker)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("PATCHes=%d, want exactly 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("GETs=%d, want 0", got)
	}
	requireSafeExecCardLog(t, fx,
		[]string{mergedUpdateKey, "phase=merged", "status=403", "code=99991672"},
		mergedRejectionLog)
}

// --- Issue #288: grouped payloads render on the real PATCH wire, the whole
// card stays under the twice-encoded 30 KB ceiling by dropping whole
// groups, ack loss parks without any send, and final cards hydrate missing
// Groups/Workers/history without overwriting what is present. ---

// queueExecGroupedRow enqueues a completed anchor plus one pending
// reviewing update row carrying grouped sections, legacy steps, workers and
// an unsanitized legacy secret, mirroring a persisted pre-#288 payload.
func queueExecGroupedRow(t *testing.T, ctx context.Context, h *harness, key string, card *store.IntakeCard, text string) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: text, IntakeCard: &store.IntakeCard{
		Anchor: execCardAnchor, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: execCardAnchor, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, execCardAnchor, execCardMessage); err != nil {
		t.Fatal(err)
	}
	payload, err = json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: text, IntakeCard: card})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func groupedTestCard() *store.IntakeCard {
	secret := "ghp_" + strings.Repeat("a", 30)
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	return &store.IntakeCard{
		Anchor: execCardAnchor, Phase: "reviewing",
		Workers: []store.ExecutionWorker{
			{RunID: 9, ActorID: "w-1", Turn: 2, Title: "🛠️ 组件接入（第 2 轮）", Status: "running", Activity: "正在思考", UpdatedAt: at},
		},
		Groups: []store.ExecutionGroup{
			{Role: "worker", ActorID: "w-1", RunID: 9, Title: "🛠️ 组件接入（第 2 轮）", Events: []store.ExecutionStep{
				{Text: "已派发", At: at},
				{Text: "运行测试 · go test ./internal/runner", At: at.Add(time.Second)},
				{Text: "未完成 · token " + secret + " rejected", At: at.Add(2 * time.Second)},
			}},
			{Role: "lead", Title: "Lead", Events: []store.ExecutionStep{
				{Text: "已开始", At: at},
			}},
		},
		ExecutionSteps: []store.ExecutionStep{
			{Text: "🛠️ 组件接入 · 连接重试中（2/5） Bearer " + secret, Since: at, At: at.Add(time.Second), Count: 2},
		},
	}
}

func TestExecutionCardPatchRendersUnifiedTimeline(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecGroupedRow(t, ctx, h, execCardUpdateKey, groupedTestCard(), "")
	h.pollOutbox(t, ctx)

	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("PATCHes=%d, want exactly 1", got)
	}
	if got := fx.textReplies.Load(); got != 0 {
		t.Fatalf("text sends=%d, want 0 for a card-only progress row", got)
	}
	patch := fx.lastPatchContent()
	// Issue #440: one chronological 处理过程 line per event — Beijing time,
	// source role, action — with adjacent same-executor repeats folded, and
	// the Worker row carrying its observed start, status and usage fields.
	for _, want := range []string{
		"23:46:13 · 🛠️ 组件接入（第 2 轮） · 已派发",
		"23:46:13 · 🧑‍✈️ Lead · 已开始",
		"23:46:13–23:46:14 · 🛠️ 组件接入 · 连接重试中（2/5） Bearer [REDACTED] ×2",
		"23:46:14 · 🛠️ 组件接入（第 2 轮） · 运行测试 · go test ./internal/runner",
		"23:46:15 · 🛠️ 组件接入（第 2 轮） · 未完成 · token [REDACTED] rejected",
		"本轮已派发 1 个 Worker · 执行中 1 · 已完成 0 · 未完成 0",
		"🛠️ 组件接入（第 2 轮） · — · 正在思考 · —",
	} {
		if !strings.Contains(patch, want) {
			t.Fatalf("unified PATCH missing %q in %s", want, patch)
		}
	}
	secret := "ghp_" + strings.Repeat("a", 30)
	if strings.Contains(patch, secret) {
		t.Fatal("unified PATCH leaked the legacy persisted secret")
	}
	if size := feishu.CardWireBytes(patch); size >= feishu.MaxCardWireBytes {
		t.Fatalf("twice-encoded PATCH card size = %d exceeds the ceiling", size)
	}
	if status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey); status != store.OutboxSent ||
		messageID != execCardMessage || marker != execCardMessage {
		t.Fatalf("acknowledged unified row: status=%s messageID=%q marker=%q", status, messageID, marker)
	}
}

// TestExecutionUnifiedTimelineOrderFoldLimitAndLegacy is the issue #440
// proof: 18 interleaved Lead, Worker, Reviewer and shared phase events —
// several arriving out of order — render on one chronological timeline with
// Beijing times, source roles and actions; only adjacent same-executor
// repeats fold into a range-and-count line, cross-role events between them
// keep the interleaved order, the latest ExecutionHistoryLimit entries
// survive oldest-first, and a legacy persisted snapshot (bare Timeline
// lines, no events) keeps rendering unchanged.
func TestExecutionUnifiedTimelineOrderFoldLimitAndLegacy(t *testing.T) {
	at := func(sec int) time.Time { return time.Date(2026, 12, 2, 15, 46, sec, 0, time.UTC) }
	card := &store.IntakeCard{Anchor: execCardAnchor, Phase: "running",
		ExecutionSteps: []store.ExecutionStep{
			// The resume and the transport notices arrive out of order and
			// with a cross-role event between the first two repeats, so the
			// notice repeats must stay unfolded on their own lines.
			{Text: "已收到回复，继续执行", At: at(8)},
			{Text: "🛠️ 组件接入 · 连接重试中（1/5）", At: at(16), Notice: store.ExecutionNotice{TaskID: "t1", ActorID: "w-1", Role: "worker", RunID: 9}},
			{Text: "🛠️ 组件接入 · 连接重试中（1/5）", At: at(11), Notice: store.ExecutionNotice{TaskID: "t1", ActorID: "w-1", Role: "worker", RunID: 9}},
			{Text: "🛠️ 组件接入 · 连接重试中（1/5）", At: at(10), Notice: store.ExecutionNotice{TaskID: "t1", ActorID: "w-1", Role: "worker", RunID: 9}},
		},
		Groups: []store.ExecutionGroup{
			{Role: "lead", Title: "Lead", Events: []store.ExecutionStep{
				{Text: "派出执行器", At: at(11)},
				{Text: "等待人工输入", At: at(18)},
				{Text: "已开始", At: at(10)},
				{Text: "汇总进度", At: at(17)},
			}},
			{Role: "reviewer", Title: "Review", Events: []store.ExecutionStep{
				{Text: "复核注释", At: at(19)},
				{Text: "审查变更", At: at(14)},
			}},
			{Role: "worker", ActorID: "w-1", RunID: 9, Title: "🛠️ 组件接入", Events: []store.ExecutionStep{
				{Text: "运行测试 · go test ./...", At: at(15)},
				{Text: "已派发", At: at(9)},
				{Text: "正在思考 · 分析", At: at(13)},
				{Text: "部署验证", At: at(20)},
				{Text: "正在思考 · 分析", At: at(12)},
			}},
			{Role: "worker", ActorID: "w-2", RunID: 11, Title: "🛠️ 场景补充", Events: []store.ExecutionStep{
				{Text: "正在补充场景", At: at(22)},
				{Text: "已派发", At: at(9)},
				{Text: "正在拉取场景", At: at(21)},
			}},
		},
	}
	lines := cardTimeline(card)
	want := []string{
		"另有 1 条较早记录",
		"23:46:09 · 🛠️ 组件接入 · 已派发",
		"23:46:09 · 🛠️ 场景补充 · 已派发",
		"23:46:10 · 🛠️ 组件接入 · 连接重试中（1/5）",
		"23:46:10 · 🧑‍✈️ Lead · 已开始",
		"23:46:11 · 🛠️ 组件接入 · 连接重试中（1/5）",
		"23:46:11 · 🧑‍✈️ Lead · 派出执行器",
		"23:46:12–23:46:13 · 🛠️ 组件接入 · 正在思考 · 分析 ×2",
		"23:46:14 · 🔍 Review · 审查变更",
		"23:46:15 · 🛠️ 组件接入 · 运行测试 · go test ./...",
		"23:46:16 · 🛠️ 组件接入 · 连接重试中（1/5）",
		"23:46:17 · 🧑‍✈️ Lead · 汇总进度",
		"23:46:18 · 🧑‍✈️ Lead · 等待人工输入",
		"23:46:19 · 🔍 Review · 复核注释",
		"23:46:20 · 🛠️ 组件接入 · 部署验证",
		"23:46:21 · 🛠️ 场景补充 · 正在拉取场景",
		"23:46:22 · 🛠️ 场景补充 · 正在补充场景",
	}
	if len(lines) != len(want) {
		t.Fatalf("unified timeline lines = %d, want %d:\n%v", len(lines), len(want), lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("unified timeline line %d = %q, want %q", i, lines[i], want[i])
		}
	}
	// Legacy persisted snapshots render without any event times.
	legacy := &store.IntakeCard{Anchor: execCardAnchor, Phase: "running",
		Timeline: []string{"Lead 已开始", "Worker #8（组件接入） 未完成 · agent output error"}}
	legacyLines := cardTimeline(legacy)
	wantLegacy := []string{"🧑‍✈️ Lead 已开始", "🛠️ 组件接入 未完成 · agent output error"}
	if len(legacyLines) != len(wantLegacy) {
		t.Fatalf("legacy timeline = %q, want %q", legacyLines, wantLegacy)
	}
	for i := range wantLegacy {
		if legacyLines[i] != wantLegacy[i] {
			t.Fatalf("legacy timeline line %d = %q, want %q", i, legacyLines[i], wantLegacy[i])
		}
	}
}

func TestExecutionCardBusyWorkersKeepQuietRoleWindows(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	const issue = testRepo + "#288"
	now := time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)
	var advance atomic.Int64
	h.app.Bridge.Now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
	task := daemonclient.Task{ID: "t1", Repo: testRepo, IssueKey: issue, IssueNumber: 288,
		State: "running", Revision: 1, Title: "Grouped progress", UpdatedAt: now}
	h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(task)
	})
	done := make(chan error, 1)
	go func() { done <- h.app.Bridge.RunNode(ctx, h.app.Nodes[testNodeID]) }()
	defer func() {
		cancel()
		<-done
	}()
	h.daemon.sendTaskUpdated(t, "1", task)
	seq := 1
	sendFrame := func(kind string, payload any) {
		t.Helper()
		seq++
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		h.daemon.sse <- fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", seq, kind, data)
	}
	runs := make(map[string]daemonclient.RunLifecycle)
	start := func(role, actor, label string) {
		run := daemonclient.RunLifecycle{TaskID: "t1", Role: role, RunID: int64(seq + 1),
			ActorID: actor, Attempt: 1, Label: label, StartedAt: now}
		sendFrame("run.started", run)
		runs[actor] = run
	}
	sendThinking := func(actor, summary string) {
		run := runs[actor]
		sendFrame("run.progress", daemonclient.Progress{TaskID: run.TaskID, Role: run.Role,
			RunID: run.RunID, ActorID: actor, Attempt: run.Attempt, Label: run.Label,
			Type: "thinking", AnalysisSummary: summary, TS: now.Add(time.Duration(seq+1) * time.Second)})
	}
	sendCommand := func(actor, fields string) {
		run := runs[actor]
		seq++
		h.daemon.sse <- fmt.Sprintf("id: %d\nevent: run.progress\ndata: "+
			`{"task_id":"t1","run_id":%d,"role":%q,"actor_id":%q,"attempt":1,"ts":%q,%s}`+"\n\n",
			seq, run.RunID, run.Role, actor, now.Add(time.Duration(seq)*time.Second).Format(time.RFC3339), fields)
	}
	start("lead", "lead", "")
	start("reviewer", "review", "")
	const workers = 16
	for i := range workers {
		start("worker", fmt.Sprintf("w-%d", i), fmt.Sprintf("Worker task %02d", i))
	}
	anchor := "execution-card:" + issue
	lastStart := seq
	// The activity was passed as public commentary by an older producer.
	// Each secret part has a distinct marker to catch partial masking.
	const liveSummary = `Quiet lead activity · API_KEY = "liveHead288 \"quoted\"` + "\n" + `liveTail288" retained`
	// The worker burst arrives first so the unified latest-16 timeline
	// still keeps the later quiet lead/review activity and their projected
	// commands (issue #440): a busy card shows the newest events, and the
	// Worker summary rows carry every worker regardless of the window.
	for i := range workers {
		sendThinking(fmt.Sprintf("w-%d", i), fmt.Sprintf("Worker detail %02d", i))
	}
	sendThinking("lead", liveSummary)
	sendThinking("review", "Quiet reviewer activity")
	// Use the producer's raw JSON fields, including the omitted kind on
	// the safe action, to exercise SSE decoding and outgoing PATCH text.
	sendCommand("lead", `"type":"bash","action":"bash","command_kind":"test"`)
	sendCommand("review", `"type":"bash","action":"bash","command_kind":"test"`)
	sendCommand("lead", `"type":"bash","action":"bash","command_kind":"build"`)
	sendCommand("review", `"type":"bash","action":"bash go install example.invalid/tool@latest"`)
	waitFor(t, "busy execution SSE cursor", func() bool {
		cursor, err := h.db.Cursor(ctx, testNodeID)
		return err == nil && cursor == strconv.Itoa(seq)
	})
	before, err := h.db.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || !strings.HasSuffix(before.Key, "/update/"+strconv.Itoa(lastStart)) {
		t.Fatalf("burst wrote before cadence: %s, %v", before.Key, err)
	}
	advance.Store(int64(45 * time.Second))
	var item store.Outbox
	until := time.NewTimer(8 * time.Second)
	defer until.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for item.ID == 0 {
		select {
		case <-until.C:
			t.Fatal("coordinator did not flush the final burst")
		case <-tick.C:
			row, err := h.db.LatestExecutionCardProgress(ctx, anchor)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(row.Key, "/update/"+strconv.Itoa(seq)) {
				item = row
			}
		}
	}
	for _, forbidden := range []string{"liveHead288", "liveTail288", "quoted"} {
		if strings.Contains(string(item.Payload), forbidden) {
			t.Fatalf("live aggregation persisted %q", forbidden)
		}
	}
	// The first poll delivers the anchor before the queued updates can PATCH it.
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	patch := ""
	patches := 0
	for _, card := range h.feishu.cards {
		if card.method == http.MethodPatch {
			patches++
			patch = card.content
		}
	}
	wire, err := json.Marshal(map[string]string{"content": patch})
	if err != nil {
		t.Fatal(err)
	}
	if patches != 1 || patch == "" || len(wire) != feishu.CardWireBytes(patch) || len(wire) > feishu.MaxCardWireBytes-feishu.CardWireHeadroom {
		t.Fatalf("unexpected PATCH wire size: %d bytes", len(wire))
	}
	for _, forbidden := range []string{"liveHead288", "liveTail288", "quoted", "运行测试 ·", "运行构建 ·", "go test", "pnpm"} {
		if strings.Contains(patch, forbidden) {
			t.Fatalf("live PATCH includes forbidden detail %q", forbidden)
		}
	}
	if got := strings.Count(patch, "运行测试"); got != 2 {
		t.Fatalf("live PATCH has %d generic testing activities, want 2", got)
	}
	for _, want := range []string{"Quiet lead activity", "[REDACTED]", "retained", "Quiet reviewer activity",
		"运行构建", "安装依赖 · go install example.invalid/tool@latest",
		"本轮已派发 16 个 Worker · 执行中 16 · 已完成 0 · 未完成 0",
		"另外 4 个 Worker 已在本轮派发"} {
		if !strings.Contains(patch, want) {
			t.Errorf("rendered card lost %q", want)
		}
	}
	// Every displayed Worker row keeps its name, observed start, latest
	// action and the unknown-usage dash; the first four workers are summed
	// up by the bounded counts line.
	for i := 4; i < workers; i++ {
		want := fmt.Sprintf("🛠️ Worker task %02d · 09:02:03 开始 · 正在思考 · Worker detail %02d · —", i, i)
		if !strings.Contains(patch, want) {
			t.Errorf("rendered card lost worker row %q", want)
		}
	}
}

func TestExecutionCardPatchCapsUnifiedTimelineUnder30KBDoublyEncoded(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	// Sixty oversized events across twenty worker windows overflow any
	// unbounded history: the unified timeline keeps the latest sixteen with
	// its omission prefix, every displayed Worker row keeps its capped
	// model ranking with separate counters, and the twice-encoded card
	// stays inside the enforced budget.
	var groups []store.ExecutionGroup
	usage := make(map[int64]store.RunUsage)
	var workers []store.ExecutionWorker
	for i := range 13 {
		actor := "w-" + strconv.Itoa(i)
		workers = append(workers, store.ExecutionWorker{RunID: int64(i + 50), ActorID: actor,
			Title: "🛠️ 大组" + strconv.Itoa(i), Status: "running", Activity: "正在思考"})
		for j := range 4 {
			usage[int64(i*4+j+1)] = store.RunUsage{Role: "worker", ActorID: actor,
				Model: fmt.Sprintf("m%d_%s", j, strings.Repeat("字", 120)), TokensOut: new(int64(1234))}
		}
	}
	for i := range 20 {
		events := make([]store.ExecutionStep, 0, 3)
		for j := range 3 {
			events = append(events, store.ExecutionStep{Text: fmt.Sprintf("活动-%02d-%d ", i, j) + strings.Repeat("字", 300),
				At: at.Add(time.Duration(j) * time.Second)})
		}
		groups = append(groups, store.ExecutionGroup{
			Role: "worker", ActorID: "w-" + strconv.Itoa(i%13), RunID: int64(i*4 + 4),
			Title: "🛠️ 大组" + strconv.Itoa(i), Events: events,
		})
	}
	card := groupedTestCard()
	card.Workers, card.Groups, card.RunUsage = workers, groups, usage
	queueExecGroupedRow(t, ctx, h, execCardUpdateKey, card, "")
	h.pollOutbox(t, ctx)

	patch := fx.lastPatchContent()
	if !strings.Contains(patch, "…，出 1.2K；+1）") {
		t.Fatalf("usage model cap missing from rendered worker rows")
	}
	size := feishu.CardWireBytes(patch)
	if size >= feishu.MaxCardWireBytes {
		t.Fatalf("twice-encoded card size = %d reached the %d ceiling", size, feishu.MaxCardWireBytes)
	}
	if size > feishu.MaxCardWireBytes-feishu.CardWireHeadroom {
		t.Fatalf("twice-encoded card size = %d exceeds the enforced budget %d",
			size, feishu.MaxCardWireBytes-feishu.CardWireHeadroom)
	}
	// The latest chronological window holds every group's last event in
	// order; the older rounds roll off behind the omission prefix.
	for i := 4; i < 20; i++ {
		if want := fmt.Sprintf("活动-%02d-2", i); !strings.Contains(patch, want) {
			t.Errorf("missing latest unified timeline activity %q", want)
		}
	}
	for _, dropped := range []string{"活动-03-2", "活动-00-0"} {
		if strings.Contains(patch, dropped) {
			t.Errorf("rolled-off activity %q still rendered", dropped)
		}
	}
	if strings.Contains(patch, strings.Repeat("字", 250)) {
		t.Fatal("unified timeline activity escaped the per-line clip")
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("GETs=%d, want 0", got)
	}
}

func TestExecutionCardAckLossGroupedParksWithoutSend(t *testing.T) {
	fx := &execCardFixture{dropFirst: true, patchAccept: "等待合并审批"}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	card := executionUsageTestCard()
	card.Phase, card.Finished = "ready_to_merge", true
	queueExecGroupedRow(t, ctx, h, execCardUpdateKey, card, "验证结束 · 等待合并审批")
	h.pollOutbox(t, ctx)

	// The uncertain outcome parks the grouped row exactly once with its
	// journaled target: no text send, no readback, no replay.
	if status, receipt, marker := execCardRowState(t, ctx, h, execCardUpdateKey); status != store.OutboxParked ||
		receipt != "" || marker != execCardMessage {
		t.Fatalf("ack-lost grouped row: status=%s receipt=%q marker=%q", status, receipt, marker)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("PATCHes=%d, want exactly 1", got)
	}
	if got := fx.textReplies.Load(); got != 0 {
		t.Fatalf("text sends=%d, want 0: an uncertain outcome never becomes text", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("GETs=%d, want 0", got)
	}

	item, err := h.db.OutboxItem(ctx, execCardUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil || payload.IntakeCard == nil ||
		len(payload.IntakeCard.RunUsage) != 3 || payload.ArchivedExecutionCard != nil {
		t.Fatalf("parked snapshot lost usage or converted: %s error=%v", item.Payload, err)
	}

	h.pollOutbox(t, ctx)

	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("parked row re-PATCHed: PATCHes=%d, want exactly 1", got)
	}
	if got := fx.textReplies.Load(); got != 0 {
		t.Fatalf("parked row sent text on retry: %d", got)
	}
}

// TestExecutionFinalCardHydratesMissingGroupsWorkersAndHistory pins the
// final-card hydration: Groups, Workers and legacy history missing from a
// finished snapshot refill from the latest progress row and render on the
// real PATCH, while history already present on the final snapshot is never
// overwritten.
func TestExecutionFinalCardHydratesMissingGroupsWorkersAndHistory(t *testing.T) {
	fx := &execCardFixture{patchAccept: "等待合并审批"}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	progressKey := execCardAnchor + "/update/state/reviewing/1"
	progressPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", IntakeCard: groupedTestCard()})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: "",
		IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: execCardAnchor, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, execCardAnchor, execCardMessage); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: progressKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: progressPayload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, progressKey, execCardMessage); err != nil {
		t.Fatal(err)
	}

	t.Run("fills missing groups workers and history", func(t *testing.T) {
		fresh := &execCardFixture{patchAccept: "等待合并审批"}
		h2 := newExecCardHarness(t, fresh)
		finalKey := execCardAnchor + "/update/state/ready_to_merge/2"
		finalPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: "验证结束 · 等待合并审批",
			IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, Phase: "ready_to_merge", Finished: true}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h2.db.EnqueueOutbox(ctx, store.Outbox{Key: execCardAnchor, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
			t.Fatal(err)
		}
		if err := h2.db.CompleteOutbox(ctx, execCardAnchor, execCardMessage); err != nil {
			t.Fatal(err)
		}
		if _, err := h2.db.EnqueueOutbox(ctx, store.Outbox{Key: progressKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: progressPayload}); err != nil {
			t.Fatal(err)
		}
		if err := h2.db.CompleteOutbox(ctx, progressKey, execCardMessage); err != nil {
			t.Fatal(err)
		}
		if _, err := h2.db.EnqueueOutbox(ctx, store.Outbox{Key: finalKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: finalPayload}); err != nil {
			t.Fatal(err)
		}
		h2.pollOutbox(t, ctx)

		patch := fresh.lastPatchContent()
		for _, want := range []string{
			"本轮已派发 1 个 Worker · 执行中 1 · 已完成 0 · 未完成 0",
			"23:46:13 · 🛠️ 组件接入（第 2 轮） · 已派发",
			"23:46:13–23:46:14 · 🛠️ 组件接入 · 连接重试中（2/5） Bearer [REDACTED] ×2",
		} {
			if !strings.Contains(patch, want) {
				t.Fatalf("hydrated PATCH missing %q in %s", want, patch)
			}
		}
		if got := fresh.patches.Load(); got != 1 {
			t.Fatalf("PATCHes=%d, want exactly 1", got)
		}
	})

	t.Run("never overwrites history already present", func(t *testing.T) {
		finalKey := execCardAnchor + "/update/state/ready_to_merge/2"
		finalPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: "验证结束 · 等待合并审批",
			IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, Phase: "ready_to_merge", Finished: true,
				ExecutionSteps: []store.ExecutionStep{{Text: "Review · 运行测试", At: at.Add(3 * time.Second)}},
				Workers:        []store.ExecutionWorker{{RunID: 3, Title: "🔍 Review", Status: "completed"}},
				Groups:         []store.ExecutionGroup{{Role: "reviewer", Title: "Review", Events: []store.ExecutionStep{{Text: "已开始", At: at}}}},
			}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: finalKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: finalPayload}); err != nil {
			t.Fatal(err)
		}
		h.pollOutbox(t, ctx)

		patch := fx.lastPatchContent()
		if !strings.Contains(patch, "23:46:16 · 🔍 Review · 运行测试") {
			t.Fatalf("final's own history was overwritten: %s", patch)
		}
		if strings.Contains(patch, "组件接入（第 2 轮）") || strings.Contains(patch, "连接重试中") {
			t.Fatalf("hydration overwrote present history: %s", patch)
		}
		if !strings.Contains(patch, "23:46:13 · 🔍 Review · 已开始") {
			t.Fatalf("final's own groups missing: %s", patch)
		}
	})
}

func executionUsageTestCard() *store.IntakeCard {
	card := groupedTestCard()
	// Legacy transport details can know the actor before the Worker row
	// does. The exact run must display the same usage in both places.
	card.Workers[0].ActorID = ""
	card.RunUsage = map[int64]store.RunUsage{
		8:  {Role: "worker", ActorID: "w-1", Model: "alpha", TokensIn: new(int64(1200)), TokensOut: new(int64(0))},
		9:  {Role: "worker", ActorID: "w-1", Model: "beta_*<at>", TokensOut: new(int64(1_500_000))},
		10: {Role: "lead", Model: "lead-model"},
	}
	return card
}

func TestExecutionUsageCardCreateUpdateAndMerged(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	card := executionUsageTestCard()
	card.CardOnly = true
	at := card.Workers[0].UpdatedAt
	card.Workers = append(card.Workers, store.ExecutionWorker{
		RunID: 11, ActorID: "w-2", Title: "🛠️ 仅模型", Status: "running", Activity: "正在思考", UpdatedAt: at,
	})
	card.Groups = append(card.Groups, store.ExecutionGroup{
		RunID: 11, ActorID: "w-2", Role: "worker", Title: "🛠️ 仅模型",
		Events: []store.ExecutionStep{{Text: "已派发", At: at}},
	})
	card.RunUsage[11] = store.RunUsage{
		Role: "worker", ActorID: "w-2", Model: "silent", TokensIn: new(int64(0)), TokensOut: new(int64(0)),
	}
	enqueue := func(key, result string) {
		t.Helper()
		payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: result, IntakeCard: card})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName,
			ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
			t.Fatal(err)
		}
		h.pollOutbox(t, ctx)
	}
	// Issue #440: usage renders as its own Worker row segment — model and
	// separate counters after the observed start and status.
	assertUsage := func(content, suffix, status string) {
		t.Helper()
		for _, want := range []string{
			"🛠️ 组件接入（第 2 轮） · — · " + status + " · " + suffix,
			"23:46:13 · 🛠️ 组件接入（第 2 轮） · 已派发",
			"🛠️ 仅模型 · — · 正在思考 · （silent）",
			"23:46:13 · 🛠️ 仅模型 · 已派发",
			"23:46:13 · 🧑‍✈️ Lead · 已开始",
		} {
			encoded, err := json.Marshal(want)
			if err != nil || !strings.Contains(content, string(encoded[1:len(encoded)-1])) {
				t.Fatalf("Feishu card missing %q in %s", want, content)
			}
		}
	}
	const firstSuffix = "（alpha，入 1.2K / 出 0；beta_*＜at>，出 1.5M）"
	enqueue(execCardAnchor, "")
	assertUsage(fx.createdCard(), firstSuffix, "正在思考")

	usage := card.RunUsage[9]
	usage.TokensOut = new(int64(1_600_000))
	card.RunUsage[9] = usage
	const secondSuffix = "（alpha，入 1.2K / 出 0；beta_*＜at>，出 1.6M）"
	enqueue(execCardUpdateKey, "")
	assertUsage(fx.lastPatchContent(), secondSuffix, "正在思考")

	card.Phase, card.Finished = "merged", true
	card.MergedTokens = "🪙 Token：🛠️ Worker(alpha) 入 1.2K · 🛠️ Worker(beta) 出 1.6M"
	fx.patchMu.Lock()
	fx.patchAccept = mergedCardHeader
	fx.patchMu.Unlock()
	enqueue(execCardAnchor+"/update/state/merged/3", "已合并交付")
	merged := fx.lastPatchContent()
	assertUsage(merged, secondSuffix, "正在思考")
	if !strings.Contains(merged, card.MergedTokens) || fx.patches.Load() != 2 || fx.textReplies.Load() != 0 {
		t.Fatalf("merged overview or patch counts missing: patches=%d text=%d %s", fx.patches.Load(), fx.textReplies.Load(), merged)
	}
}

func TestExecutionUsageFinalRejectionSendsHydratedText(t *testing.T) {
	fx := &execCardFixture{patchAccept: "等待合并审批", patchStatus: http.StatusBadRequest, patchBody: `{"code":230099,"msg":"rejected"}`}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	progress := executionUsageTestCard()
	previous := progress.RunUsage[9]
	previous.TokensIn = new(int64(400))
	progress.RunUsage[9] = previous
	queueExecGroupedRow(t, ctx, h, execCardUpdateKey, progress, "")
	if err := h.db.CompleteOutbox(ctx, execCardUpdateKey, execCardMessage); err != nil {
		t.Fatal(err)
	}
	finalKey := execCardAnchor + "/update/state/ready_to_merge/3"
	final := &store.IntakeCard{Anchor: execCardAnchor, Phase: "ready_to_merge", Finished: true,
		RunUsage: map[int64]store.RunUsage{9: {Role: "worker", ActorID: "w-1",
			TokensIn: new(int64(0)), TokensOut: new(int64(2_000_000)), TerminalIn: true, TerminalOut: true}},
	}
	result := "验证结束 · 等待合并审批"
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: result, IntakeCard: final})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: finalKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)

	suffix := "（alpha，入 1.2K / 出 0；beta_*＜at>，入 400 / 出 2M）"
	texts := fx.texts()
	if fx.patches.Load() != 1 || fx.reads.Load() != 0 || len(texts) != 1 {
		t.Fatalf("rejected PATCH disposition: PATCH=%d GET=%d texts=%q", fx.patches.Load(), fx.reads.Load(), texts)
	}
	for _, want := range []string{
		result,
		"🛠️ 组件接入（第 2 轮） · — · 正在思考 · " + suffix,
		"23:46:13 · 🛠️ 组件接入（第 2 轮） · 已派发",
		"23:46:13 · 🧑‍✈️ Lead · 已开始",
		"23:46:13–23:46:14 · 🛠️ 组件接入 · 连接重试中（2/5） Bearer [REDACTED] ×2",
	} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("fallback missing %q in %q", want, texts[0])
		}
	}
	item, err := h.db.OutboxItem(ctx, finalKey)
	if err != nil {
		t.Fatal(err)
	}
	var persisted store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &persisted); err != nil {
		t.Fatal(err)
	}
	if item.Status != store.OutboxSent || persisted.Text != texts[0] || persisted.IntakeCard != nil ||
		persisted.ExecutionCardPatchMessageID != "" || persisted.ArchivedExecutionCard == nil ||
		len(persisted.ArchivedExecutionCard.RunUsage) != 3 || len(persisted.ArchivedExecutionCard.Groups) != 2 {
		t.Fatalf("durable fallback payload or history: status=%s payload=%s", item.Status, item.Payload)
	}
}
