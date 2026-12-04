package app

// Production app tests for the ordinary Intake progress-card delivery
// (issue #237, PR #244 review findings F7–F9): one shared tenant credential
// and one write each across text -> card create -> gated phase PATCH (F7),
// a safe create-phase diagnostic with zero card writes while a pre-dispatch
// auth failure keeps the anchor pending, followed by a full recovery (F8),
// and the strict gated PATCH semantics for ordinary rows — an ordinary
// finished card whose acknowledged PATCH loses its response parks exactly
// once with no receipt and no readback (F9), and a definitively refused
// finished card converts to durable fallback text whose send may fail once
// and then succeed with the same stable idempotency UUID and recipient
// without any second card PATCH.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	intakeCardMessage = "om_intake_card"
	intakeCardAnchor  = "notice:intake:in_244:card:om_user"
	intakeCardToken   = "intake-local-token"
)

// intakeCardFixture models one ordinary Intake card message plus the topic
// root and plain-text endpoints: the tenant-token endpoint can fail once
// (pre-dispatch recovery), the card PATCH can drop its response after a
// committed write (ack loss) or refuse definitively, and the text reply
// endpoint can fail the first N sends (fallback retry). There is no readback
// GET endpoint; the counters prove the write boundaries. It also captures
// the app log for safe-cause assertions and every text reply's idempotency
// UUID and recipient for the stable-UUID assertions.
type intakeCardFixture struct {
	logs           bytes.Buffer
	auths          atomic.Int32
	textReplies    atomic.Int32 // plain text replies (notice + fallback sends)
	cardCreates    atomic.Int32 // interactive card creates
	patches        atomic.Int32
	reads          atomic.Int32 // any GET on the card path: must stay zero
	failFirstAuth  bool
	dropFirstPatch bool   // apply the card PATCH, then tear the connection
	patchStatus    int    // nonzero: respond with this refusal status
	patchBody      string // body for patchStatus
	failNextText   int    // first N text replies answer 500

	mu         sync.Mutex
	replyUUIDs []string // idempotency uuid per text reply attempt
	replyTo    []string // recipient message id per text reply attempt
}

func (fx *intakeCardFixture) captureReply(uuid, target string) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.replyUUIDs = append(fx.replyUUIDs, uuid)
	fx.replyTo = append(fx.replyTo, target)
}

func (fx *intakeCardFixture) textFailDue() bool {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	if fx.failNextText > 0 {
		fx.failNextText--
		return true
	}
	return false
}

func newIntakeCardHarness(t *testing.T, fx *intakeCardFixture) *harness {
	t.Helper()
	h := newHarness(t)
	h.app.Logger = slog.New(slog.NewTextHandler(&fx.logs, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		auths := fx.auths.Add(1)
		if fx.failFirstAuth && auths == 1 {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"`+intakeCardToken+`","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			MsgType string `json:"msg_type"`
			UUID    string `json:"uuid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if body.MsgType == "interactive" {
			fx.cardCreates.Add(1)
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"`+intakeCardMessage+`"}}`)
			return
		}
		fx.textReplies.Add(1)
		fx.captureReply(body.UUID, "om_root1")
		if fx.textFailDue() {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_fallback_reply","root_id":"om_root"}}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/"+intakeCardMessage, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPatch:
			fx.patches.Add(1)
			if fx.dropFirstPatch && fx.patches.Load() == 1 {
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
	h.app.Bots[testBotName] = feishu.New(feishu.Options{AppID: "cli_intake_card", AppSecret: "local-test-secret", Domain: srv.URL})
	return h
}

// queueIntakeCardRow enqueues one outbox row carrying the given text and card.
func queueIntakeCardRow(t *testing.T, ctx context.Context, h *harness, key, text string, card *store.IntakeCard) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: text, IntakeCard: card})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// completeIntakeCardAnchor enqueues the anchor creation row and marks it
// delivered with the message receipt, mirroring a created progress card.
func completeIntakeCardAnchor(t *testing.T, ctx context.Context, h *harness) {
	t.Helper()
	queueIntakeCardRow(t, ctx, h, intakeCardAnchor, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, CardOnly: true, Phase: "running"})
	if err := h.db.CompleteOutbox(ctx, intakeCardAnchor, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
}

func intakeCardRowState(t *testing.T, ctx context.Context, h *harness, key string) (status, messageID, marker string) {
	t.Helper()
	item, err := h.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var p store.OutboundPayload
	if len(item.Payload) > 0 && json.Unmarshal(item.Payload, &p) == nil && p.IntakeCard != nil {
		marker = p.ExecutionCardPatchMessageID
	}
	return item.Status, item.MessageID, marker
}

// requireIntakeCardLog asserts the app log carries every wanted fragment and
// never leaks the Feishu URL path, the fixture token or any extra forbidden
// fragment (private remote bodies, raw driver text).
func requireIntakeCardLog(t *testing.T, fx *intakeCardFixture, want, forbidden []string) {
	t.Helper()
	logText := fx.logs.String()
	for _, fragment := range want {
		if !strings.Contains(logText, fragment) {
			t.Fatalf("safe log missing %q in %q", fragment, logText)
		}
	}
	for _, leak := range append(forbidden, "open-apis", intakeCardToken) {
		if strings.Contains(logText, leak) {
			t.Fatalf("safe log leaked %q: %q", leak, logText)
		}
	}
}

// TestIntakeCardSharesOneCredentialAcrossTextCreatePatch pins review finding
// F7 on the production app loop: one bot delivers a plain-text notice,
// creates the first Intake card and PATCHes its phase — all on the same
// valid credential (exactly one auth POST in total) with exactly one write
// of each kind and a receipt per write.
func TestIntakeCardSharesOneCredentialAcrossTextCreatePatch(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()

	queueIntakeCardRow(t, ctx, h, "notify:intake:244:start", "开始处理", nil)
	h.pollOutbox(t, ctx)
	before := fx.auths.Load()

	queueIntakeCardRow(t, ctx, h, intakeCardAnchor, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, CardOnly: true, Phase: "running"})
	h.pollOutbox(t, ctx)

	queueIntakeCardRow(t, ctx, h, intakeCardAnchor+"/update/2", "",
		&store.IntakeCard{Anchor: intakeCardAnchor, CardOnly: true, Phase: "reviewing"})
	h.pollOutbox(t, ctx)

	status, messageID, _ := intakeCardRowState(t, ctx, h, intakeCardAnchor+"/update/2")
	if before != 1 || fx.auths.Load() != before {
		t.Fatalf("auth POSTs before=%d after=%d, want exactly 1 across text, create and patch", before, fx.auths.Load())
	}
	if fx.textReplies.Load() != 1 || fx.cardCreates.Load() != 1 || fx.patches.Load() != 1 {
		t.Fatalf("writes text=%d create=%d patch=%d, want exactly one of each", fx.textReplies.Load(), fx.cardCreates.Load(), fx.patches.Load())
	}
	if status != store.OutboxSent || messageID != intakeCardMessage {
		t.Fatalf("phase update status=%q receipt=%q, want sent as %q", status, messageID, intakeCardMessage)
	}
	if fx.reads.Load() != 0 {
		t.Fatalf("GETs=%d, want 0", fx.reads.Load())
	}
}

// TestIntakeCardCreateAuthFailureRecoversWithDiagnostics pins review finding
// F8: a 503 from the tenant-token endpoint fails the card create before any
// dispatch — the anchor stays pending with zero card writes and the app log
// shows the key, the create phase and the redacted cause (never the private
// remote body). On recovery the same rows deliver: the anchor is created
// once and the phase update PATCHes once, both with receipts.
func TestIntakeCardCreateAuthFailureRecoversWithDiagnostics(t *testing.T) {
	fx := &intakeCardFixture{failFirstAuth: true}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	queueIntakeCardRow(t, ctx, h, intakeCardAnchor, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, CardOnly: true, Phase: "running"})
	queueIntakeCardRow(t, ctx, h, intakeCardAnchor+"/update/2", "",
		&store.IntakeCard{Anchor: intakeCardAnchor, CardOnly: true, Phase: "reviewing"})

	h.pollOutbox(t, ctx)

	status, messageID, _ := intakeCardRowState(t, ctx, h, intakeCardAnchor)
	if status != store.OutboxPending || messageID != "" {
		t.Fatalf("after auth failure: status=%q receipt=%q, want pending without receipt", status, messageID)
	}
	if fx.auths.Load() != 1 || fx.cardCreates.Load() != 0 || fx.patches.Load() != 0 {
		t.Fatalf("pending writes auth=%d create=%d patch=%d, want one failed auth and zero card writes",
			fx.auths.Load(), fx.cardCreates.Load(), fx.patches.Load())
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="intake card create failed; kept pending"`,
			intakeCardAnchor,
			"phase=running",
			"status=503",
		},
		[]string{"temporarily unavailable"})

	h.pollOutbox(t, ctx)

	status, messageID, _ = intakeCardRowState(t, ctx, h, intakeCardAnchor)
	if status != store.OutboxSent || messageID != intakeCardMessage {
		t.Fatalf("after recovery the anchor: status=%q receipt=%q, want sent as %q", status, messageID, intakeCardMessage)
	}
	status, messageID, _ = intakeCardRowState(t, ctx, h, intakeCardAnchor+"/update/2")
	if status != store.OutboxSent || messageID != intakeCardMessage {
		t.Fatalf("after recovery the phase update: status=%q receipt=%q, want sent as %q", status, messageID, intakeCardMessage)
	}
	if fx.cardCreates.Load() != 1 || fx.patches.Load() != 1 {
		t.Fatalf("recovered writes create=%d patch=%d, want exactly one each", fx.cardCreates.Load(), fx.patches.Load())
	}
	if fx.reads.Load() != 0 {
		t.Fatalf("GETs=%d, want 0", fx.reads.Load())
	}
}

// TestIntakeCardFinishedPatchAckLossParksOnce pins review finding F9 for
// ordinary Intake rows: the finished card's first PATCH is applied by the
// server, then the response is lost. The row must park for human
// verification with the journaled target and no receipt behind one bounded
// transport cause, and later polls must leave it parked — exactly one PATCH
// and zero GETs across all polls.
func TestIntakeCardFinishedPatchAckLossParksOnce(t *testing.T) {
	fx := &intakeCardFixture{dropFirstPatch: true}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	completeIntakeCardAnchor(t, ctx, h)
	updateKey := intakeCardAnchor + "/done"
	queueIntakeCardRow(t, ctx, h, updateKey, "分析完成",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "reviewing", Finished: true})

	h.pollOutbox(t, ctx)

	status, messageID, marker := intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxParked || messageID != "" {
		t.Fatalf("after ack loss: status=%q receipt=%q, want parked without receipt", status, messageID)
	}
	if marker != intakeCardMessage {
		t.Fatalf("dispatch checkpoint %q, want %q", marker, intakeCardMessage)
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="intake card parked for human verification"`,
			updateKey,
			"phase=reviewing",
			`cause="feishu patch execution card: connection closed"`,
		}, nil)

	for i := 0; i < 2; i++ {
		h.pollOutbox(t, ctx)
		status, messageID, _ = intakeCardRowState(t, ctx, h, updateKey)
		if status != store.OutboxParked || messageID != "" {
			t.Fatalf("poll %d disturbed the parked row: status=%q receipt=%q", i+2, status, messageID)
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

// TestIntakeCardPatchRejectionFallbackRetriesTextStably pins the durable
// fallback contract for an ordinary finished card Feishu definitively
// refused: the row converts to plain text before any send, so the first text
// attempt may fail and stay pending, and the retry succeeds with the SAME
// stable idempotency UUID and the SAME recipient — with exactly one card
// PATCH across both polls and no parked detour.
func TestIntakeCardPatchRejectionFallbackRetriesTextStably(t *testing.T) {
	fx := &intakeCardFixture{
		patchStatus:  http.StatusForbidden,
		patchBody:    `{"code":99991672,"msg":"permission denied"}`,
		failNextText: 1,
	}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	completeIntakeCardAnchor(t, ctx, h)
	updateKey := intakeCardAnchor + "/done"
	queueIntakeCardRow(t, ctx, h, updateKey, "分析完成",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "reviewing", Finished: true})

	h.pollOutbox(t, ctx)

	status, messageID, _ := intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxPending || messageID != "" {
		t.Fatalf("after refused patch and failed text: status=%q receipt=%q, want pending text row", status, messageID)
	}
	var p store.OutboundPayload
	item, err := h.db.OutboxItem(ctx, updateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.Text != "分析完成" || p.ReplyTo != "om_root1" {
		t.Fatalf("converted payload lost the durable text or kept card data: %+v", p)
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="intake card patch rejected"`,
			updateKey,
			"phase=reviewing",
			"status=403",
			"code=99991672",
			`msg="feishu send failed; kept pending"`,
			"cause=",
		}, nil)
	if fx.patches.Load() != 1 || fx.textReplies.Load() != 1 {
		t.Fatalf("first poll writes patch=%d text=%d, want 1/1", fx.patches.Load(), fx.textReplies.Load())
	}

	h.pollOutbox(t, ctx)

	status, messageID, _ = intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxSent || messageID != "om_fallback_reply" {
		t.Fatalf("after text retry: status=%q receipt=%q, want sent as om_fallback_reply", status, messageID)
	}
	if fx.patches.Load() != 1 {
		t.Fatalf("text retry issued another card PATCH: PATCHes=%d, want 1", fx.patches.Load())
	}
	if fx.textReplies.Load() != 2 {
		t.Fatalf("text attempts=%d, want exactly 2", fx.textReplies.Load())
	}
	fx.mu.Lock()
	defer fx.mu.Unlock()
	if len(fx.replyUUIDs) != 2 || fx.replyUUIDs[0] == "" || fx.replyUUIDs[0] != fx.replyUUIDs[1] {
		t.Fatalf("text retries used unstable idempotency UUIDs: %v", fx.replyUUIDs)
	}
	if len(fx.replyTo) != 2 || fx.replyTo[0] != fx.replyTo[1] || fx.replyTo[0] != "om_root1" {
		t.Fatalf("text retries changed the recipient: %v", fx.replyTo)
	}
}

// TestIntakeCardPatchRejectionFallbackPrepFailsStaysClaimed pins the failed
// conversion leg of the durable fallback contract: when the text conversion
// cannot persist, its bounded store cause is logged beside the remote
// refusal, NO text is sent and the journaled marker stays — so the next
// poll parks the row locally before any Feishu call, and the single card
// PATCH is never replayed nor replaced by text.
func TestIntakeCardPatchRejectionFallbackPrepFailsStaysClaimed(t *testing.T) {
	fx := &intakeCardFixture{
		patchStatus: http.StatusForbidden,
		patchBody:   `{"code":99991672,"msg":"permission denied"}`,
	}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	completeIntakeCardAnchor(t, ctx, h)
	updateKey := intakeCardAnchor + "/done"
	queueIntakeCardRow(t, ctx, h, updateKey, "分析完成",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "reviewing", Finished: true})
	// The fault fires exactly on the conversion (the payload UPDATE that
	// removes the journaled marker), never on the claim, park or receipt;
	// payload is a BLOB column, hence the TEXT casts.
	dropFault := execCardStoreFault(t, h,
		"CAST(NEW.payload AS TEXT) <> CAST(OLD.payload AS TEXT) AND CAST(OLD.payload AS TEXT) LIKE '%execution_card_patch_message_id%'")

	h.pollOutbox(t, ctx)

	status, messageID, marker := intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxPending || messageID != "" || marker != intakeCardMessage {
		t.Fatalf("after failed conversion: status=%q receipt=%q marker=%q, want pending with intact marker",
			status, messageID, marker)
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="card patch text fallback not prepared; claimed row stays pending"`,
			updateKey,
			"phase=reviewing",
			"status=403",
			`persist_cause="constraint violation"`,
		},
		[]string{execCardFaultMarker})
	if fx.patches.Load() != 1 || fx.textReplies.Load() != 0 {
		t.Fatalf("first poll writes patch=%d text=%d, want one refused PATCH and no text",
			fx.patches.Load(), fx.textReplies.Load())
	}

	// The intact marker parks the row locally before any external call:
	// every Feishu counter must stay exactly where poll 1 left it.
	auths, patches, reads := fx.auths.Load(), fx.patches.Load(), fx.reads.Load()
	h.pollOutbox(t, ctx)

	status, messageID, marker = intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxParked || messageID != "" || marker != intakeCardMessage {
		t.Fatalf("after local park: status=%q receipt=%q marker=%q, want parked with journaled target",
			status, messageID, marker)
	}
	if fx.auths.Load() != auths || fx.patches.Load() != patches || fx.reads.Load() != reads {
		t.Fatalf("local park touched feishu: auth=%d PATCH=%d GET=%d, want unchanged %d/%d/%d",
			fx.auths.Load(), fx.patches.Load(), fx.reads.Load(), auths, patches, reads)
	}

	dropFault()
	h.pollOutbox(t, ctx)

	status, messageID, marker = intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxParked || messageID != "" {
		t.Fatalf("after fault cleared: status=%q receipt=%q, want still parked for human verification", status, messageID)
	}
	if fx.patches.Load() != 1 || fx.textReplies.Load() != 0 {
		t.Fatalf("total writes patch=%d text=%d, want exactly one refused PATCH and no text",
			fx.patches.Load(), fx.textReplies.Load())
	}
}
