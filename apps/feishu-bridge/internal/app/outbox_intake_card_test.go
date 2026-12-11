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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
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
	logs             bytes.Buffer
	auths            atomic.Int32
	textReplies      atomic.Int32 // plain text replies (notice + fallback sends)
	cardCreates      atomic.Int32 // interactive card creates
	patches          atomic.Int32
	reads            atomic.Int32 // any GET on the card path: must stay zero
	failFirstAuth    bool
	dropFirstPatch   bool   // apply the card PATCH, then tear the connection
	rejectFirstPatch bool   // reject exactly the first card PATCH
	patchStatus      int    // nonzero: respond with this refusal status
	patchBody        string // body for patchStatus
	failNextText     int    // first N text replies answer 500
	dropFirstText    bool   // accept the first text reply and disconnect before acknowledgement
	textReceipts     map[string]bool

	mu          sync.Mutex
	patchBodies []string // raw JSON per PATCH attempt
	patchPaths  []string // Feishu target per PATCH attempt
	appliedBody string   // last accepted body, including a lost acknowledgement
	replyUUIDs  []string // idempotency uuid per text reply attempt
	replyTo     []string // recipient message id per text reply attempt
	replyTexts  []string // transmitted text content per text reply attempt
	replyBodies []string // raw JSON per text reply attempt
	replyThread []bool   // reply_in_thread flag per text reply attempt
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
			MsgType       string `json:"msg_type"`
			UUID          string `json:"uuid"`
			Content       string `json:"content"`
			ReplyInThread bool   `json:"reply_in_thread"`
		}
		wire, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(wire, &body) != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if body.MsgType == "interactive" {
			fx.cardCreates.Add(1)
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"`+intakeCardMessage+`"}}`)
			return
		}
		fx.textReplies.Add(1)
		var content struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(body.Content), &content)
		fx.mu.Lock()
		fx.replyUUIDs = append(fx.replyUUIDs, body.UUID)
		fx.replyTo = append(fx.replyTo, "om_root1")
		fx.replyTexts = append(fx.replyTexts, content.Text)
		fx.replyBodies = append(fx.replyBodies, string(wire))
		fx.replyThread = append(fx.replyThread, body.ReplyInThread)
		fx.mu.Unlock()
		if fx.textFailDue() {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		if fx.dropFirstText {
			fx.mu.Lock()
			if fx.textReceipts == nil {
				fx.textReceipts = make(map[string]bool)
			}
			first := len(fx.textReceipts) == 0
			fx.textReceipts[body.UUID] = true
			fx.mu.Unlock()
			if first {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
		}
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_fallback_reply","root_id":"om_root"}}`)
	})
	patch := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPatch:
			attempt := fx.patches.Add(1)
			wire, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			fx.mu.Lock()
			fx.patchBodies = append(fx.patchBodies, string(wire))
			fx.patchPaths = append(fx.patchPaths, r.URL.Path)
			if (fx.dropFirstPatch && attempt == 1) || (fx.patchStatus == 0 && !(fx.rejectFirstPatch && attempt == 1)) {
				fx.appliedBody = string(wire)
			}
			fx.mu.Unlock()
			if fx.dropFirstPatch && attempt == 1 {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			status := fx.patchStatus
			if fx.rejectFirstPatch && attempt == 1 {
				status = http.StatusBadRequest
			}
			if status != 0 {
				w.WriteHeader(status)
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
	}
	mux.HandleFunc("/open-apis/im/v1/messages/"+intakeCardMessage, patch)
	mux.HandleFunc("/open-apis/im/v1/messages/om_new_card", patch)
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

// --- Issue #237 review round: supersession — recovered older snapshots can
// never overwrite a newer delivered or possibly dispatched snapshot of the
// same anchored card, recipient and durable target. The authoritative check
// lives in the common PATCH checkpoint transaction; journaled rows resolve
// locally before the attempt deadline and before any Feishu call.

// seedDeliveredIntakeAnchor enqueues the anchor creation row and marks it
// delivered with the card receipt, so update rows resolve through the gated
// PATCH path (completeIntakeCardAnchor uses the running phase; these
// supersession tests use the F10-style intake anchor).
func seedDeliveredIntakeAnchor(t *testing.T, ctx context.Context, h *harness) {
	t.Helper()
	queueIntakeCardRow(t, ctx, h, intakeCardAnchor, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, CardOnly: true, Phase: "intake"})
	if err := h.db.CompleteOutbox(ctx, intakeCardAnchor, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
}

// TestIntakeCardStaleProgressResolvedLocally mirrors the F10 repro in one
// deterministic poll: a pending progress row arrives after the terminal
// snapshot of the same card was already delivered for the same target (its
// receipt sits in the store). The checkpoint must refuse the claim and the
// stale progress must be marked done locally WITHOUT a fabricated receipt —
// zero card writes, zero reads — and the bounded log must name the evidence
// kind and the surviving target.
func TestIntakeCardStaleProgressResolvedLocally(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	updateKey := intakeCardAnchor + "/update/1"
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, updateKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake", Timeline: []string{"分析进行中"}})
	holdKey := intakeCardAnchor + "/hold"
	queueIntakeCardRow(t, ctx, h, holdKey, "已暂停这轮讨论。",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})
	// A prior process already delivered the terminal snapshot.
	if err := h.db.CompleteOutbox(ctx, holdKey, intakeCardMessage); err != nil {
		t.Fatal(err)
	}

	h.pollOutbox(t, ctx)

	status, messageID, marker := intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxSent || messageID != "" || marker != "" {
		t.Fatalf("stale progress: status=%q receipt=%q marker=%q, want sent without a fabricated receipt",
			status, messageID, marker)
	}
	if fx.patches.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("stale progress wrote: PATCH=%d GET=%d, want 0/0", fx.patches.Load(), fx.reads.Load())
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="stale card patch superseded; resolved locally without a receipt"`,
			updateKey,
			"phase=intake",
			"newer confirmed receipt",
			intakeCardMessage,
		}, nil)
}

// TestIntakeCardStaleProgressCrossPollAuthFail pins the cross-poll timing of
// the invariant: the first poll's auth 503 leaves the older progress row
// unclaimed while the terminal row still delivers (no eager Intake
// filtering — queued rows are not evidence); on the second poll the older
// row resolves locally against the newer confirmed receipt and never
// re-PATCHes the finished card.
func TestIntakeCardStaleProgressCrossPollAuthFail(t *testing.T) {
	fx := &intakeCardFixture{failFirstAuth: true}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	updateKey := intakeCardAnchor + "/update/1"
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, updateKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake", Timeline: []string{"分析进行中"}})
	holdKey := intakeCardAnchor + "/hold"
	queueIntakeCardRow(t, ctx, h, holdKey, "已暂停这轮讨论。",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})

	// Poll 1: the auth 503 fails the progress row pre-dispatch (unclaimed),
	// while the terminal row delivers — newer evidence is created.
	h.pollOutbox(t, ctx)
	status, messageID, _ := intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxPending || messageID != "" {
		t.Fatalf("after auth fail: status=%q receipt=%q, want pending without receipt", status, messageID)
	}
	status, messageID, _ = intakeCardRowState(t, ctx, h, holdKey)
	if status != store.OutboxSent || messageID != intakeCardMessage {
		t.Fatalf("terminal row: status=%q receipt=%q, want sent as %q", status, messageID, intakeCardMessage)
	}
	if fx.auths.Load() != 2 || fx.patches.Load() != 1 {
		t.Fatalf("poll 1: auth=%d PATCH=%d, want 2/1", fx.auths.Load(), fx.patches.Load())
	}

	// Polls 2–3: the stale progress row resolves locally, once, with no
	// further Feishu traffic of any kind.
	for i := 0; i < 2; i++ {
		h.pollOutbox(t, ctx)
		status, messageID, marker := intakeCardRowState(t, ctx, h, updateKey)
		if status != store.OutboxSent || messageID != "" || marker != "" {
			t.Fatalf("poll %d: status=%q receipt=%q marker=%q, want sent without receipt or marker", i+2, status, messageID, marker)
		}
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("stale progress re-PATCHed the finished card: PATCH=%d, want 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("GETs=%d, want 0", got)
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="stale card patch superseded; resolved locally without a receipt"`,
			"newer confirmed receipt",
		}, nil)
}

// TestIntakeCardStaleFinalKeepsTextFallback pins the durable text fallback
// for an ordinary stale final: when a newer snapshot already reached the
// same target (delivered by a prior process — its receipt sits in the
// store), the checkpoint transaction converts the finished text-bearing row
// to ordinary text before refusing the claim, so the older final never
// PATCHes and the ordinary text send proceeds on the row's stable
// idempotency key.
func TestIntakeCardStaleFinalKeepsTextFallback(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	finalKey := intakeCardAnchor + "/done"
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, finalKey, "最终答复：已修复",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "reviewing", Finished: true})
	newerKey := intakeCardAnchor + "/hold"
	queueIntakeCardRow(t, ctx, h, newerKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})
	if err := h.db.CompleteOutbox(ctx, newerKey, intakeCardMessage); err != nil {
		t.Fatal(err)
	}

	h.pollOutbox(t, ctx)

	status, messageID, _ := intakeCardRowState(t, ctx, h, finalKey)
	if status != store.OutboxSent || messageID != "om_fallback_reply" {
		t.Fatalf("stale final: status=%q receipt=%q, want sent as om_fallback_reply", status, messageID)
	}
	var p store.OutboundPayload
	item, err := h.db.OutboxItem(ctx, finalKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.Text != "最终答复：已修复" {
		t.Fatalf("the checkpoint must convert the stale final to durable text: %+v", p)
	}
	if fx.textReplies.Load() != 1 || fx.patches.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("writes text=%d PATCH=%d GET=%d, want one text and zero card writes",
			fx.textReplies.Load(), fx.patches.Load(), fx.reads.Load())
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="stale card patch superseded; keeping durable text fallback"`,
			finalKey,
			"newer confirmed receipt",
		}, nil)
}

// reopenStoreForTest closes and reopens the harness store on the same
// database file, mirroring a process restart.
func reopenStoreForTest(t *testing.T, h *harness) {
	t.Helper()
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
}

// backdateOutboxRow sets a row's first attempt two hours in the past, past
// the outbox retry deadline.
func backdateOutboxRow(t *testing.T, h *harness, key string) {
	t.Helper()
	if err := h.db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=?",
			time.Now().Add(-2*time.Hour).UnixMilli(), key)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestIntakeCardJournaledRowsParkAcrossReopen pins the journal rule: an
// already journaled row is ambiguous (its PATCH may have landed) and parks
// for human verification EVEN when a newer snapshot of the same anchored
// card has a confirmed receipt for the same target — for progress rows and
// for text-bearing finals alike — across an actual SQLite reopen, with the
// checkpoint retained and zero auth/PATCH/GET/text traffic.
func TestIntakeCardJournaledRowsParkAcrossReopen(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		card store.IntakeCard
	}{
		{"progress", "", store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"}},
		{"text final", "potentially already visible", store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, Phase: "needs_input"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &intakeCardFixture{}
			h := newIntakeCardHarness(t, fx)
			ctx := t.Context()
			oldKey := intakeCardAnchor + "/update/1"
			seedDeliveredIntakeAnchor(t, ctx, h)
			queueIntakeCardRow(t, ctx, h, oldKey, tc.text, &tc.card)
			// Prior process journaled its dispatch checkpoint before dying.
			if claimed, err := h.db.BeginExecutionCardPatch(ctx, oldKey, intakeCardMessage); err != nil || !claimed {
				t.Fatalf("prior-process claim: claimed=%v err=%v", claimed, err)
			}
			holdKey := intakeCardAnchor + "/hold"
			queueIntakeCardRow(t, ctx, h, holdKey, "",
				&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})
			if err := h.db.CompleteOutbox(ctx, holdKey, intakeCardMessage); err != nil {
				t.Fatal(err)
			}

			reopenStoreForTest(t, h)
			for range 2 {
				h.pollOutbox(t, ctx)
			}

			status, receipt, marker := intakeCardRowState(t, ctx, h, oldKey)
			if status != store.OutboxParked || receipt != "" || marker != intakeCardMessage {
				t.Fatalf("journaled row: status=%s receipt=%q marker=%q, want parked with checkpoint", status, receipt, marker)
			}
			if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load() + fx.textReplies.Load(); got != 0 {
				t.Fatalf("parked journal touched feishu: auth+PATCH+GET+text=%d, want 0", got)
			}
			forbidden := []string{"open-apis", intakeCardToken}
			if tc.text != "" {
				forbidden = append(forbidden, tc.text)
			}
			requireIntakeCardLog(t, fx,
				[]string{"parked for human verification", oldKey, tc.card.Phase, intakeCardMessage, "dispatch checkpoint journaled by a prior process"},
				forbidden)
		})
	}
}

// TestIntakeCardJournaledOverdueStillParks pins that the journaled park
// happens before the attempt deadline and before any Feishu call: even an
// overdue journaled row with a newer confirmed receipt parks with its
// checkpoint, instead of being deadline-parked ambiguously, resolved, or
// expired, with zero Feishu traffic.
func TestIntakeCardJournaledOverdueStillParks(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	oldKey := intakeCardAnchor + "/update/1"
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, oldKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
	if claimed, err := h.db.BeginExecutionCardPatch(ctx, oldKey, intakeCardMessage); err != nil || !claimed {
		t.Fatalf("prior-process claim: claimed=%v err=%v", claimed, err)
	}
	holdKey := intakeCardAnchor + "/hold"
	queueIntakeCardRow(t, ctx, h, holdKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})
	if err := h.db.CompleteOutbox(ctx, holdKey, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
	backdateOutboxRow(t, h, oldKey)

	h.pollOutbox(t, ctx)

	status, receipt, marker := intakeCardRowState(t, ctx, h, oldKey)
	if status != store.OutboxParked || receipt != "" || marker != intakeCardMessage {
		t.Fatalf("overdue journaled row: status=%s receipt=%q marker=%q, want parked with checkpoint", status, receipt, marker)
	}
	if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load() + fx.textReplies.Load(); got != 0 {
		t.Fatalf("park touched feishu: %d, want 0", got)
	}
}

// TestIntakeCardSupersededFinalConversionFault pins the failed conversion
// leg of the checkpoint's stale-unclaimed-final conversion: while the
// conversion cannot persist, the claim fails as a distinct bounded storage
// failure, NO text is sent, NO PATCH is attempted and the row stays pending
// unclaimed; the moment the fault clears, the conversion commits inside the
// refusing transaction and the ordinary text send delivers the durable text.
func TestIntakeCardSupersededFinalConversionFault(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	finalKey := intakeCardAnchor + "/done"
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, finalKey, "最终答复：已修复",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "reviewing", Finished: true})
	holdKey := intakeCardAnchor + "/hold"
	queueIntakeCardRow(t, ctx, h, holdKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})
	if err := h.db.CompleteOutbox(ctx, holdKey, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
	// The fault fires exactly on the conversion (the payload UPDATE that
	// removes the card from the stale row).
	dropFault := execCardStoreFault(t, h,
		"CAST(NEW.payload AS TEXT) <> CAST(OLD.payload AS TEXT) AND CAST(OLD.payload AS TEXT) LIKE '%intake_card%'")

	h.pollOutbox(t, ctx)

	status, receipt, marker := intakeCardRowState(t, ctx, h, finalKey)
	if status != store.OutboxPending || receipt != "" || marker != "" {
		t.Fatalf("after failed conversion: status=%s receipt=%q marker=%q, want pending unclaimed", status, receipt, marker)
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="intake card patch blocked before dispatch; kept pending"`,
			finalKey,
			"intake card patch claim failed: constraint violation",
		},
		[]string{execCardFaultMarker, "最终答复：已修复"})
	if fx.patches.Load() != 0 || fx.textReplies.Load() != 0 {
		t.Fatalf("failed conversion wrote: PATCH=%d text=%d, want 0/0", fx.patches.Load(), fx.textReplies.Load())
	}

	dropFault()
	h.pollOutbox(t, ctx)

	// The conversion commits inside the refusing transaction and the
	// ordinary text send proceeds on the same stable idempotency key.
	status, receipt, marker = intakeCardRowState(t, ctx, h, finalKey)
	if status != store.OutboxSent || receipt != "om_fallback_reply" || marker != "" {
		t.Fatalf("after recovery: status=%s receipt=%q marker=%q, want sent fallback text", status, receipt, marker)
	}
	var p store.OutboundPayload
	item, err := h.db.OutboxItem(ctx, finalKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.Text != "最终答复：已修复" {
		t.Fatalf("converted payload lost the durable text or kept card data: %+v", p)
	}
	if fx.patches.Load() != 0 || fx.textReplies.Load() != 1 {
		t.Fatalf("totals: PATCH=%d text=%d, want zero PATCH and one text", fx.patches.Load(), fx.textReplies.Load())
	}
}

// TestIntakeCardSupersededCompletionStoreFault drives a real SQLite failure
// into the superseded-row completion via a RAISE(ABORT) trigger: the bounded
// store category is logged (never the trigger's private text), the row stays
// pending with its durable evidence and NO Feishu call happens, and after
// the fault clears the next poll resolves the row without any PATCH.
func TestIntakeCardSupersededCompletionStoreFault(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	updateKey := intakeCardAnchor + "/update/1"
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, updateKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
	newerKey := intakeCardAnchor + "/hold"
	queueIntakeCardRow(t, ctx, h, newerKey, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, CardOnly: true})
	if err := h.db.CompleteOutbox(ctx, newerKey, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
	dropFault := execCardStoreFault(t, h, "NEW.status = 'sent' AND NEW.key = '"+updateKey+"'")

	h.pollOutbox(t, ctx)

	status, messageID, _ := intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxPending || messageID != "" {
		t.Fatalf("after failed resolution: status=%q receipt=%q, want pending", status, messageID)
	}
	if fx.patches.Load()+fx.reads.Load() != 0 {
		t.Fatalf("failed resolution wrote to feishu: PATCH=%d GET=%d, want 0/0",
			fx.patches.Load(), fx.reads.Load())
	}
	requireIntakeCardLog(t, fx,
		[]string{
			`msg="complete superseded card patch failed; row stays pending"`,
			`persist_cause="constraint violation"`,
			"newer confirmed receipt",
		},
		[]string{execCardFaultMarker})

	dropFault()
	h.pollOutbox(t, ctx)

	status, messageID, _ = intakeCardRowState(t, ctx, h, updateKey)
	if status != store.OutboxSent || messageID != "" {
		t.Fatalf("after recovery: status=%q receipt=%q, want resolved sent without receipt", status, messageID)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("recovery PATCHed: %d, want 0", fx.patches.Load())
	}
}

// TestIntakeCardPatchRejectionFallbackCarriesSanitizedSections pins the
// issue #288 fallback contract on the production loop: the text-bearing
// fallback for a definitively refused finished card is built from the same
// sanitized sections the card carries (worker summary, grouped per-actor
// detail, legacy timeline — here from an UNSANITIZED legacy persisted
// payload including groups), redacted before clipping, persisted EXACTLY in
// the conversion transaction, and delivered as that identical text now and
// on the retry with no second card PATCH.
func TestIntakeCardPatchRejectionFallbackCarriesSanitizedSections(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a", 30)
	fx := &intakeCardFixture{
		patchStatus:  http.StatusForbidden,
		patchBody:    `{"code":99991672,"msg":"permission denied"}`,
		failNextText: 1,
	}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	const anchor = "execution-card:octo/demo#288"
	queueIntakeCardRow(t, ctx, h, anchor, "", &store.IntakeCard{Anchor: anchor, CardOnly: true, Phase: "running"})
	if err := h.db.CompleteOutbox(ctx, anchor, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	progressPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", IntakeCard: &store.IntakeCard{
		Anchor: anchor, Phase: "reviewing",
		Workers: []store.ExecutionWorker{{RunID: 9, ActorID: "w-1", Turn: 2,
			Title: "🛠️ 组件接入（第 2 轮）", Status: "running", Activity: "正在思考", UpdatedAt: at}},
		Groups: []store.ExecutionGroup{
			{Role: "worker", ActorID: "w-1", RunID: 9, Title: "🛠️ 组件接入（第 2 轮）", Events: []store.ExecutionStep{
				{Text: `已派发 "service_API_KEY" : 'groupHead288\' groupTail288' then continued`, At: at},
				{Text: "运行测试 · go test ./internal/runner", At: at.Add(time.Second)},
				{Text: "未完成 · token " + secret + " rejected", At: at.Add(2 * time.Second)},
			}},
			{Role: "lead", Title: "Lead", Events: []store.ExecutionStep{
				{Text: strings.Repeat("x", 185) + ` API_KEY = "clipHead288 clipTail288"`, At: at},
				{Text: "Activity retained after clip", At: at.Add(time.Second)},
			}},
		},
		Timeline: []string{`Lead · legacy "api-key" = "timelineHead288\"` + "\n  " + `timelineTail288" retained`},
		ExecutionSteps: []store.ExecutionStep{
			{Text: "🛠️ 组件接入 · 连接重试中（2/5） Bearer " + secret, Since: at, At: at.Add(time.Second), Count: 2},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	progressKey := anchor + "/update/state/reviewing/1"
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: progressKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: progressPayload}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, progressKey, "om_progress"); err != nil {
		t.Fatal(err)
	}
	finalKey := anchor + "/update/4"
	queueIntakeCardRow(t, ctx, h, finalKey,
		"评审完成 · 凭据 "+secret+` 已轮换。 apikey = "finalHead288 finalTail288" safely`,
		&store.IntakeCard{Anchor: anchor, Phase: "reviewing", Finished: true})

	h.pollOutbox(t, ctx)

	// Exactly one refused PATCH, then the fallback text (its send failed
	// once and stays pending): the persisted payload text is the exact
	// rendered fallback and carries no cleartext secret.
	if fx.patches.Load() != 1 {
		t.Fatalf("PATCHes=%d, want exactly 1", fx.patches.Load())
	}
	if got := len(fx.replyTexts); got != 1 {
		t.Fatalf("text attempts=%d, want the failed first fallback send only", got)
	}
	item, err := h.db.OutboxItem(ctx, finalKey)
	if err != nil {
		t.Fatal(err)
	}
	var p store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" {
		t.Fatalf("converted payload kept card data: %+v", p)
	}
	fallback := p.Text
	for _, want := range []string{
		"评审完成 · 凭据 [REDACTED] 已轮换。",
		"Activity retained after clip",
		`apikey = "[REDACTED]" safely`,
		`"service_API_KEY" : '[REDACTED]' then continued`,
		`"api-key" = "[REDACTED]" retained`,
		"本轮已派发 1 个 Worker · 执行中 1 · 已完成 0 · 未完成 0",
		"🛠️ 组件接入（第 2 轮）",
		"23:46:14 · 🛠️ 组件接入（第 2 轮） · 运行测试 · go test ./internal/runner",
		"23:46:15 · 🛠️ 组件接入（第 2 轮） · 未完成 · token [REDACTED] rejected",
		"23:46:13–23:46:14 · 🛠️ 组件接入 · 连接重试中（2/5） Bearer [REDACTED] ×2",
	} {
		if !strings.Contains(fallback, want) {
			t.Fatalf("durable fallback missing %q in %q", want, fallback)
		}
	}
	if len(fx.patchBodies) != 1 {
		t.Fatalf("captured PATCHes=%d, want 1", len(fx.patchBodies))
	}
	for _, surfaces := range [][]string{fx.patchBodies, fx.replyBodies, {fallback}} {
		for _, output := range surfaces {
			for _, forbidden := range []string{secret, "groupHead288", "groupTail288",
				"timelineHead288", "timelineTail288", "finalHead288", "finalTail288", "clipHead288", "clipTail288"} {
				if strings.Contains(output, forbidden) {
					t.Fatalf("delivery output leaked legacy credential fragment %q", forbidden)
				}
			}
		}
	}
	for _, want := range []string{"then continued", "retained", "safely"} {
		if !strings.Contains(fx.patchBodies[0], want) {
			t.Fatalf("PATCH lost surrounding text %q", want)
		}
	}
	// Every sanitized section fits inside the ordinary outgoing budget, so
	// the send below never re-clips.
	if utf8.RuneCountInString(fallback) > feishu.PlainOutgoingBudget(0) {
		t.Fatalf("fallback exceeded the text budget: %d runes", utf8.RuneCountInString(fallback))
	}
	if status, messageID, _ := intakeCardRowState(t, ctx, h, finalKey); status != store.OutboxPending || messageID != "" {
		t.Fatalf("after refused patch and failed text: status=%q receipt=%q", status, messageID)
	}

	h.pollOutbox(t, ctx)

	// The retry sends the exact same persisted text; the PATCH is never
	// replayed and the row completes with the stable idempotency UUID.
	if fx.patches.Load() != 1 {
		t.Fatalf("retry re-PATCHed: PATCHes=%d", fx.patches.Load())
	}
	texts := fx.replyTexts
	if len(texts) != 2 || texts[0] != texts[1] || texts[1] != fallback {
		t.Fatalf("retry texts=%q, want the exact persisted fallback twice", texts)
	}
	if len(fx.replyBodies) != 2 || fx.replyBodies[0] != fx.replyBodies[1] || fx.reads.Load() != 0 {
		t.Fatalf("fallback request bodies differ across attempts or made %d GETs", fx.reads.Load())
	}
	status, messageID, _ := intakeCardRowState(t, ctx, h, finalKey)
	if status != store.OutboxSent || messageID != "om_fallback_reply" {
		t.Fatalf("after text retry: status=%q receipt=%q", status, messageID)
	}
}

func TestExecutionCardMissingAnchorSendsSanitizedFallback(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	const anchor = "execution-card:octo/demo#288"
	const rawSecret = "private-worker-instructions"
	const shellSecret = "private-shell-payload"
	queueIntakeCardRow(t, ctx, h, anchor+"/update/288", "评审完成 · Bearer shortSecret",
		&store.IntakeCard{Anchor: anchor, Finished: true,
			Workers: []store.ExecutionWorker{{RunID: 1, Title: "Worker #1（Bearer labelSecret）", Status: "done"}},
			ExecutionSteps: []store.ExecutionStep{
				{Text: "Lead · bash echo " + shellSecret},
			},
			Groups: []store.ExecutionGroup{{Role: "lead", Title: "Lead", Events: []store.ExecutionStep{
				{Text: "运行测试 · go test ./internal/runner"},
				{Text: "cv-worker send worker-1\n" + rawSecret},
			}}},
		})
	h.pollOutbox(t, ctx)
	if fx.patches.Load() != 0 || fx.reads.Load() != 0 || len(fx.replyTexts) != 1 {
		t.Fatalf("writes with missing anchor: PATCH=%d GET=%d text=%d", fx.patches.Load(), fx.reads.Load(), len(fx.replyTexts))
	}
	got := fx.replyTexts[0]
	for _, forbidden := range []string{rawSecret, shellSecret, "shortSecret", "labelSecret"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("fallback leaked %q: %q", forbidden, got)
		}
	}
	for _, want := range []string{"评审完成 · Bearer [REDACTED]", "运行测试 · go test ./internal/runner", "🧑‍✈️ Lead"} {
		if !strings.Contains(got, want) {
			t.Fatalf("fallback missing %q: %q", want, got)
		}
	}
}

func TestIntakeCardFinishHistoryReadFailureRecoversWithSafeCause(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	completeIntakeCardAnchor(t, ctx, h)
	progressKey := intakeCardAnchor + "/update/running/1"
	queueIntakeCardRow(t, ctx, h, progressKey, "", &store.IntakeCard{
		Anchor: intakeCardAnchor, Phase: "running", Timeline: []string{"Hydrated history"},
	})
	if err := h.db.CompleteOutbox(ctx, progressKey, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
	finalKey := intakeCardAnchor + "/done"
	queueIntakeCardRow(t, ctx, h, finalKey, "工作完成", &store.IntakeCard{
		Anchor: intakeCardAnchor, Phase: "reviewing", Finished: true,
	})
	// SQLite permits text in this integer column. Poison only the already
	// sent progress row so pending-list and anchor reads still succeed.
	const private = "private-sqlite-scan-value-288"
	changeProgressTimestamp := func(value any) {
		t.Helper()
		if err := h.db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE outbox SET created_at=? WHERE key=?", value, progressKey)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	changeProgressTimestamp(private)
	final, err := h.db.OutboxItem(ctx, finalKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.LatestIntakeCardProgress(ctx, intakeCardAnchor, final.ID); err == nil ||
		!strings.Contains(err.Error(), private) {
		t.Fatal("fixture did not inject a private history-read failure")
	}

	h.pollOutbox(t, ctx)

	requireIntakeCardLog(t, fx,
		[]string{"hydrate", finalKey, "phase=reviewing", `cause="unknown persistence failure"`},
		[]string{private, "converting driver.Value"})
	if fx.auths.Load() != 0 || fx.patches.Load() != 0 || fx.textReplies.Load() != 0 || fx.cardCreates.Load() != 0 {
		t.Fatal("delivery wrote to Feishu after the history-read failure")
	}
	if status, receipt, marker := intakeCardRowState(t, ctx, h, finalKey); status != store.OutboxPending ||
		receipt != "" || marker != "" {
		t.Fatalf("failed hydration: status=%q receipt=%q marker=%q", status, receipt, marker)
	}

	changeProgressTimestamp(time.Now().UnixMilli())
	h.pollOutbox(t, ctx)

	if status, receipt, _ := intakeCardRowState(t, ctx, h, finalKey); status != store.OutboxSent || receipt != intakeCardMessage {
		t.Fatalf("recovered hydration: status=%q receipt=%q", status, receipt)
	}
	if len(fx.patchBodies) != 1 || !strings.Contains(fx.patchBodies[0], "Hydrated history") ||
		fx.reads.Load() != 0 || fx.textReplies.Load() != 0 {
		t.Fatal("recovered delivery did not PATCH the hydrated final card exactly once")
	}
}

func TestMergedCardPatchCarriesSanitizedStatsLines(t *testing.T) {
	const pr = "https://github.com/octo/demo/pull/9"
	const storedTokens = "🪙 Token：🧑‍✈️ Lead(gpt) 入 3.2M/出 8.1K · 🛠️ Worker(claude-sonnet-4-5) 入 1.1M/出 22K"
	storedTiming := "总耗时 2分13秒\nworker 输出附带 ghp_ABCDEFGHIJKLMNOPQRSTUV 泄漏\n"
	fx := &execCardFixture{patchAccept: mergedCardHeader}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	card := store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "merged", Finished: true,
		PRURL: pr, MergedTitle: "合并统计", Timeline: []string{"🧑‍✈️ Lead 已开始"},
		MergedTiming: storedTiming, MergedTokens: storedTokens}
	updateKey := queueMergedCardRow(t, ctx, h, card, mergedIssueKey)

	h.pollOutbox(t, ctx)
	requireMergedRowState(t, ctx, h, fx, updateKey)

	var patch mergedCardPatchJSON
	if err := json.Unmarshal([]byte(fx.lastPatchContent()), &patch); err != nil {
		t.Fatalf("merged patch content invalid: %v", err)
	}
	if text := assertMergedSummaryRow(t, patch.Body.Elements[0], pr); text != "✅ #17：合并统计" {
		t.Fatalf("merged summary = %q, want the compact clickable row", text)
	}
	wantDivs := []string{
		"总耗时 2分13秒 worker 输出附带 [REDACTED] 泄漏",
		"🪙 Token：🧑‍✈️ Lead(gpt) 入 3.2M/出 8.1K · 🛠️ Worker(claude-sonnet-4-5) 入 1.1M/出 22K",
	}
	if len(patch.Body.Elements) != len(wantDivs)+2 {
		t.Fatalf("merged body elements = %d, want summary row + %d stats lines + panel",
			len(patch.Body.Elements), len(wantDivs))
	}
	for i, want := range wantDivs {
		var div struct {
			Tag  string `json:"tag"`
			Text struct {
				Tag     string `json:"tag"`
				Content string `json:"content"`
			} `json:"text"`
		}
		if err := json.Unmarshal(patch.Body.Elements[i+1], &div); err != nil {
			t.Fatalf("stats div %d invalid: %v", i, err)
		}
		if div.Tag != "div" || div.Text.Tag != "plain_text" || div.Text.Content != want {
			t.Fatalf("stats div %d = (%q, %q, %q), want a plain_text div %q",
				i, div.Tag, div.Text.Tag, div.Text.Content, want)
		}
		if strings.ContainsAny(div.Text.Content, "\n\t\r\x00") {
			t.Fatalf("stats div %d carries hostile characters: %q", i, div.Text.Content)
		}
	}
	var panel struct {
		Tag      string `json:"tag"`
		Expanded bool   `json:"expanded"`
	}
	if err := json.Unmarshal(patch.Body.Elements[len(patch.Body.Elements)-1], &panel); err != nil {
		t.Fatalf("merged panel invalid: %v", err)
	}
	if panel.Tag != "collapsible_panel" || panel.Expanded {
		t.Fatalf("merged panel = (%q, expanded:%v), want a default-collapsed collapsible_panel last",
			panel.Tag, panel.Expanded)
	}

}

type oversizedReceiptAgent struct{ scriptAgent }

func (a *oversizedReceiptAgent) Intake(ctx context.Context, req intake.Request) (intake.Result, error) {
	res, err := a.scriptAgent.Intake(ctx, req)
	if res.Draft != nil {
		res.Draft.Title = "导出标题 " + strings.Repeat("测🙂", 20)
		res.Draft.Goal = "提供\u2028导出入口。\n" + strings.Repeat("目🙂", 200) + "。这是第三句。"
	}
	return res, err
}

type receiptCreateRecorder struct {
	fakeGH
	creates atomic.Int32
}

func (g *receiptCreateRecorder) CreateIssue(ctx context.Context, config, repo string, req intake.CreateIssueRequest) (intake.IssueRef, error) {
	g.creates.Add(1)
	return g.fakeGH.CreateIssue(ctx, config, repo, req)
}

func TestHistoricalIntakeClosureAndCreateReceipt(t *testing.T) {
	for _, mode := range []string{"confirmed", "missing delivery ID", "rejected", "ambiguous", "rejected superseded"} {
		t.Run(mode, func(t *testing.T) {
			fx := &intakeCardFixture{dropFirstPatch: mode == "ambiguous"}
			if mode == "rejected" || mode == "rejected superseded" {
				fx.patchStatus = http.StatusBadRequest
				fx.patchBody = `{"code":230099,"msg":"private body"}`
			}
			h := newIntakeCardHarness(t, fx)
			ctx := t.Context()
			in := store.Intake{ID: "in_339", Bot: testBotName, ChatID: testChatID,
				Repo: testRepo, RootMessageID: "om_root1", RequesterOpenID: testRequester, State: intake.StateCollecting}
			if _, err := h.db.CreateIntake(ctx, in); err != nil {
				t.Fatal(err)
			}
			const old = "notice:intake:in_339:card:msg_1"
			const next = "notice:intake:in_339:card:msg_2"
			const receipt = "notify:octo/demo#7:promoted"
			queueIntakeCardRow(t, ctx, h, old, "", &store.IntakeCard{Anchor: old, Phase: "intake", Timeline: []string{"旧分析"}})
			oldID := intakeCardMessage
			if mode == "missing delivery ID" {
				oldID = ""
			}
			if err := h.db.CompleteOutbox(ctx, old, oldID); err != nil {
				t.Fatal(err)
			}
			if mode == "rejected superseded" {
				const business = old + "/superseded"
				queueIntakeCardRow(t, ctx, h, business, "本轮提交已暂停，点点会按最新消息继续处理。",
					&store.IntakeCard{Anchor: old, Finished: true, CardOnly: true})
				h.pollOutbox(t, ctx)
				if status, receipt, target := intakeCardRowState(t, ctx, h, business); status != store.OutboxSent ||
					receipt != "" || target != oldID || fx.patches.Load() != 1 {
					t.Fatalf("rejected business final: %s %q %q, PATCH=%d", status, receipt, target, fx.patches.Load())
				}
				reopenStoreForTest(t, h)
				t.Cleanup(func() { h.db.Close() })
			}
			if mode == "confirmed" {
				queueIntakeCardRow(t, ctx, h, next, "", &store.IntakeCard{Anchor: next, Phase: "intake"})
				if err := h.db.CompleteOutbox(ctx, next, "om_new_card"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.db.AddMessage(ctx, store.Message{IntakeID: in.ID, MessageID: "msg_2",
				Text: "请新建 Issue：修复导出入口", SenderOpenID: testRequester, Role: intake.RoleUser}); err != nil {
				t.Fatal(err)
			}
			gh := &receiptCreateRecorder{}
			svc := intake.New(intake.Options{Store: h.db, Routes: h.app.Config.Routes,
				Agent: &oversizedReceiptAgent{}, GitHub: gh, DefaultBranch: fixtureDefaultBranch, AttachmentDir: t.TempDir(),
				Download: func(context.Context, string, string, feishu.Resource, string, int64) (feishu.Attachment, error) {
					return feishu.Attachment{}, fmt.Errorf("unexpected download")
				}})
			drain, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- svc.RunDrain(drain, ctx) }()
			defer func() { stop(); <-done }()
			waitFor(t, "durable successful create", func() bool {
				_, err := h.db.OutboxItem(ctx, receipt)
				return err == nil
			})
			for range 3 {
				h.pollOutbox(t, ctx)
			}
			status, remoteID, marker := intakeCardRowState(t, ctx, h, old+"/recovery-close")
			switch mode {
			case "ambiguous":
				if status != store.OutboxParked || marker != oldID || remoteID != "" {
					t.Fatalf("unknown PATCH outcome: %s %s %s", status, remoteID, marker)
				}
				requireIntakeCardLog(t, fx, []string{"parked for human verification", "phase=intake:close"}, nil)
			case "confirmed":
				if status != store.OutboxSent || remoteID != oldID {
					t.Fatalf("confirmed closure: %s %s", status, remoteID)
				}
			default:
				if status != store.OutboxSent || remoteID != "" {
					t.Fatalf("unconfirmed closure: %s %s", status, remoteID)
				}
				requireIntakeCardLog(t, fx, []string{"remote Intake card closure unconfirmed", "phase=intake:close"}, []string{"private body"})
			}
			wantPatches := map[string]int32{"confirmed": 2, "rejected": 1, "ambiguous": 1, "rejected superseded": 2}[mode]
			if fx.patches.Load() != wantPatches || fx.reads.Load() != 0 || gh.creates.Load() != 1 {
				t.Fatalf("PATCH=%d GET=%d creates=%d", fx.patches.Load(), fx.reads.Load(), gh.creates.Load())
			}
			if mode == "rejected superseded" {
				current, err := h.db.IntakeByID(ctx, in.ID)
				if err != nil || current.State != intake.StatePromoted {
					t.Fatalf("promotion did not settle independently of closure: %+v, %v", current, err)
				}
				if marker != oldID || len(fx.patchPaths) != 2 ||
					fx.patchPaths[0] != "/open-apis/im/v1/messages/"+oldID || fx.patchPaths[1] != fx.patchPaths[0] {
					t.Fatalf("closure changed its saved target: %q, paths=%v", marker, fx.patchPaths)
				}
				if !strings.Contains(fx.patchBodies[1], "本轮处理结束") {
					t.Fatalf("next batch did not send the completed card: %s", fx.patchBodies[1])
				}
			}
			row, err := h.db.OutboxItem(ctx, receipt)
			var p store.OutboundPayload
			if err != nil || row.Status != store.OutboxSent || json.Unmarshal(row.Payload, &p) != nil {
				t.Fatalf("durable delivered receipt: %+v %v", row, err)
			}
			lines := strings.Split(p.Text, "\n")
			if len(lines) != 3 || lines[0] != "需求已建 Issue：https://github.com/octo/demo/issues/7" ||
				!strings.HasPrefix(lines[1], "标题：导出标题 ") || utf8.RuneCountInString(lines[1]) != 48 ||
				!strings.HasPrefix(lines[2], "目标：提供 导出入口。 ") || utf8.RuneCountInString(lines[2]) != 243 ||
				!feishu.FitsPlainOutgoingBudget(p.Text) || !utf8.ValidString(p.Text) {
				t.Fatalf("receipt was not bounded and single-line per field: %q", p.Text)
			}
			if mode == "confirmed" {
				var content struct{ Content string }
				if json.Unmarshal([]byte(fx.patchBodies[1]), &content) != nil ||
					!strings.Contains(content.Content, "本轮处理结束") ||
					!strings.Contains(content.Content, lines[1]) || !strings.Contains(content.Content, lines[2]) ||
					!strings.Contains(content.Content, "https://github.com/octo/demo/issues/7") ||
					!strings.Contains(fx.patchBodies[0], "本轮处理结束") ||
					strings.Contains(fx.patchBodies[0], "点点正在分析需求") {
					t.Fatalf("unexpected rendered card payloads: %v", fx.patchBodies)
				}
			} else if len(fx.replyTexts) != 1 || fx.replyTexts[0] != p.Text {
				t.Fatalf("unexpected receipt fallback: %v", fx.replyTexts)
			}
			if binding, err := h.db.BindingByIssue(ctx, "octo/demo#7"); err != nil || binding == nil || binding.RootMessageID != in.RootMessageID {
				t.Fatalf("binding = %+v, %v", binding, err)
			}
			if _, err := h.db.OutboxItem(ctx, "scan:octo/demo#7"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHistoricalIntakeClosureOrdersDeferredNewCard(t *testing.T) {
	fx := &intakeCardFixture{failFirstAuth: true}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	const old = "notice:intake:in_339:card:msg_1"
	const next = "notice:intake:in_339:card:msg_2"
	queueIntakeCardRow(t, ctx, h, old, "", &store.IntakeCard{Anchor: old, Phase: "intake"})
	if err := h.db.CompleteOutbox(ctx, old, intakeCardMessage); err != nil {
		t.Fatal(err)
	}
	// A legacy outbox can already contain the later anchor when recovery
	// appends the closure. The row's insertion order alone is insufficient.
	queueIntakeCardRow(t, ctx, h, next, "", &store.IntakeCard{Anchor: next, Phase: "intake"})
	if err := h.db.CloseIntakeCards(ctx, "in_339", "msg_2", "本轮分析已结束。"); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 3; pass++ {
		h.pollOutbox(t, ctx)
		switch pass {
		case 1:
			if fx.cardCreates.Load() != 0 || fx.patches.Load() != 0 {
				t.Fatalf("new card appeared while closure was deferred: %+v", fx.cardCreates.Load())
			}
		case 2:
			if fx.cardCreates.Load() != 0 || fx.patches.Load() != 1 {
				t.Fatal("second poll must close A before opening B")
			}
		case 3:
			if fx.cardCreates.Load() != 1 || fx.patches.Load() != 1 {
				t.Fatal("third poll must open B without replaying A's closure")
			}
		}
	}
}

func TestHistoricalIntakeStartupAndPendingAnchor(t *testing.T) {
	for _, state := range []string{"sent", "unattempted", "attempted", "substantive final"} {
		t.Run(state, func(t *testing.T) {
			fx := &intakeCardFixture{}
			h := newIntakeCardHarness(t, fx)
			ctx := t.Context()
			const anchor = "notice:intake:in_339_idle:card:msg_1"
			const reply = "notice:intake:in_339_idle:reply:msg_1"
			const lateProgress = anchor + "/update/4"
			if _, err := h.db.CreateIntake(ctx, store.Intake{ID: "in_339_idle", Bot: testBotName,
				ChatID: testChatID, Repo: testRepo, RootMessageID: "om_root1",
				RequesterOpenID: testRequester, State: intake.StateCollecting}); err != nil {
				t.Fatal(err)
			}
			queueIntakeCardRow(t, ctx, h, anchor, "", &store.IntakeCard{Anchor: anchor, Phase: "intake"})
			switch state {
			case "sent", "substantive final":
				if err := h.db.CompleteOutbox(ctx, anchor, intakeCardMessage); err != nil {
					t.Fatal(err)
				}
			case "attempted":
				if ok, err := h.db.BeginOutbox(ctx, anchor); err != nil || !ok {
					t.Fatalf("anchor attempt = %v %v", ok, err)
				}
			}
			if state == "substantive final" {
				queueIntakeCardRow(t, ctx, h, reply, "保留真实结果",
					&store.IntakeCard{Anchor: anchor, Finished: true})
			}
			reopenStoreForTest(t, h)
			t.Cleanup(func() { h.db.Close() })
			for range 2 {
				if err := h.db.CloseIntakeCards(ctx, "", "", "本轮分析已中断。"); err != nil {
					t.Fatal(err)
				}
			}
			queueIntakeCardRow(t, ctx, h, lateProgress, "",
				&store.IntakeCard{Anchor: anchor, Phase: "intake", Timeline: []string{"过期分析"}})
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)
			wantPatches := int32(0)
			if state == "sent" || state == "substantive final" {
				wantPatches = 1
			}
			if fx.cardCreates.Load() != 0 || fx.patches.Load() != wantPatches || fx.textReplies.Load() != 0 {
				t.Fatalf("POST card=%d PATCH=%d POST text=%d", fx.cardCreates.Load(), fx.patches.Load(), fx.textReplies.Load())
			}
			if status, message, marker := intakeCardRowState(t, ctx, h, lateProgress); status != store.OutboxSent || message != "" || marker != "" {
				t.Fatalf("late progress acquired delivery evidence: %s %s %s", status, message, marker)
			}
			if state == "substantive final" {
				if _, err := h.db.OutboxItem(ctx, anchor+"/recovery-close"); err != store.ErrNotFound {
					t.Fatalf("startup replaced substantive final: %v", err)
				}
				if !strings.Contains(fx.patchBodies[0], "保留真实结果") {
					t.Fatalf("substantive final missing from PATCH: %v", fx.patchBodies)
				}
			}
			if state == "attempted" {
				if status, _, _ := intakeCardRowState(t, ctx, h, anchor); status != store.OutboxParked {
					t.Fatalf("possibly dispatched anchor = %s", status)
				}
			}
		})
	}
}

func TestIntakeStartupClosureDeliveryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		patches int32
		texts   int32
		closure bool
	}{
		{name: "rejected hold", patches: 2, closure: true},
		{name: "rejected text final", patches: 2, texts: 1, closure: true},
		{name: "rejected recovery", patches: 2, closure: true},
		{name: "confirmed final", patches: 1},
		{name: "parked ambiguous final", patches: 1},
		{name: "pending ambiguous final"},
		{name: "pending ambiguous progress", closure: true},
		{name: "queued final", patches: 1},
		{name: "queued recovery", patches: 1, closure: true},
		{name: "queued recovery with later rejected final", patches: 2, closure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &intakeCardFixture{
				dropFirstPatch:   tc.name == "parked ambiguous final",
				rejectFirstPatch: strings.HasPrefix(tc.name, "rejected ") || tc.name == "queued recovery with later rejected final",
				patchBody:        `{"code":230099,"msg":"private rejection detail"}`,
			}
			if tc.name == "rejected recovery" {
				fx.patchStatus = http.StatusBadRequest
			}
			h := newIntakeCardHarness(t, fx)
			t.Cleanup(func() { h.db.Close() })
			ctx := t.Context()
			const anchor = "notice:intake:in_339_recovery:card:msg_1"
			const final = anchor + "/hold"
			const closure = anchor + "/recovery-close"
			const closureText = "本轮分析已中断。"
			sweep := func() {
				t.Helper()
				if err := h.db.CloseIntakeCards(ctx, "", "", closureText); err != nil {
					t.Fatal(err)
				}
			}
			queueIntakeCardRow(t, ctx, h, anchor, "", &store.IntakeCard{Anchor: anchor, Phase: "intake"})
			h.pollOutbox(t, ctx)
			if strings.HasPrefix(tc.name, "queued recovery") {
				sweep()
			}
			if tc.name != "queued recovery" {
				progress := tc.name == "pending ambiguous progress"
				queueIntakeCardRow(t, ctx, h, final, "本轮先保留需求。",
					&store.IntakeCard{Anchor: anchor, Finished: !progress, CardOnly: tc.name != "rejected text final"})
				switch tc.name {
				case "pending ambiguous final", "pending ambiguous progress":
					if first, err := h.db.BeginExecutionCardPatch(ctx, final, intakeCardMessage); !first || err != nil {
						t.Fatalf("journal claim = %v, %v", first, err)
					}
				case "queued final", "queued recovery with later rejected final":
				default:
					h.pollOutbox(t, ctx)
				}
			}
			if tc.name == "rejected hold" {
				state, receipt, marker := intakeCardRowState(t, ctx, h, final)
				if state != store.OutboxSent || receipt != "" || marker != intakeCardMessage || fx.patches.Load() != 1 {
					t.Fatalf("legacy rejected hold = %s, %q, %q; PATCH=%d", state, receipt, marker, fx.patches.Load())
				}
			}
			for range 3 {
				reopenStoreForTest(t, h)
				sweep()
				sweep()
				h.pollOutbox(t, ctx)
				h.pollOutbox(t, ctx)
			}
			if tc.name == "pending ambiguous progress" {
				const late = anchor + "/update/2"
				queueIntakeCardRow(t, ctx, h, late, "", &store.IntakeCard{Anchor: anchor, Phase: "intake"})
				h.pollOutbox(t, ctx)
				state, receipt, marker := intakeCardRowState(t, ctx, h, late)
				if state != store.OutboxSent || receipt != "" || marker != "" {
					t.Fatalf("late progress acquired delivery evidence: %s, %q, %q", state, receipt, marker)
				}
			}
			if !tc.closure {
				if _, err := h.db.OutboxItem(ctx, closure); err != store.ErrNotFound {
					t.Fatalf("unexpected recovery row: %v", err)
				}
			} else {
				wantReceipt, wantMarker := intakeCardMessage, intakeCardMessage
				if tc.name == "rejected recovery" {
					wantReceipt = ""
					requireIntakeCardLog(t, fx, []string{"remote Intake card closure unconfirmed after PATCH rejection", "phase=intake:close"},
						[]string{"private rejection detail"})
				}
				if tc.name == "pending ambiguous progress" {
					wantReceipt, wantMarker = "", ""
				}
				state, receipt, marker := intakeCardRowState(t, ctx, h, closure)
				if state != store.OutboxSent || receipt != wantReceipt || marker != wantMarker {
					t.Fatalf("recovery row = %s, %q, %q", state, receipt, marker)
				}
			}
			if tc.name == "parked ambiguous final" || tc.name == "pending ambiguous final" {
				state, receipt, marker := intakeCardRowState(t, ctx, h, final)
				if state != store.OutboxParked || receipt != "" || marker != intakeCardMessage {
					t.Fatalf("ambiguous final = %s, %q, %q", state, receipt, marker)
				}
			}
			if fx.cardCreates.Load() != 1 || fx.patches.Load() != tc.patches ||
				fx.textReplies.Load() != tc.texts || fx.reads.Load() != 0 {
				t.Fatalf("card POST=%d PATCH=%d text POST=%d GET=%d",
					fx.cardCreates.Load(), fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())
			}
			for _, path := range fx.patchPaths {
				if path != "/open-apis/im/v1/messages/"+intakeCardMessage {
					t.Fatalf("PATCH path = %q", path)
				}
			}
			if tc.name == "rejected hold" {
				state, receipt, marker := intakeCardRowState(t, ctx, h, final)
				if state != store.OutboxSent || receipt != "" || marker != intakeCardMessage {
					t.Fatalf("original hold changed: %s, %q, %q", state, receipt, marker)
				}
				var envelope struct{ Content string }
				if err := json.Unmarshal([]byte(fx.patchBodies[1]), &envelope); err != nil {
					t.Fatal(err)
				}
				var card struct {
					Header struct {
						Template string
						Title    struct{ Content string }
					}
					Body struct{ Elements []json.RawMessage }
				}
				if err := json.Unmarshal([]byte(envelope.Content), &card); err != nil {
					t.Fatal(err)
				}
				if card.Header.Title.Content != "本轮处理结束" || card.Header.Template != "grey" ||
					len(card.Body.Elements) == 0 || !strings.Contains(envelope.Content, closureText) ||
					strings.Contains(envelope.Content, "本轮先保留需求。") {
					t.Fatalf("unexpected completed card: %s", envelope.Content)
				}
				t.Logf("completed_card_json=%s", envelope.Content)
				t.Logf("card_posts=%d patches=%d text_posts=%d gets=%d patch_paths=%v",
					fx.cardCreates.Load(), fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load(), fx.patchPaths)
			}
		})
	}
}

func TestIntakeClosureRecoverySharedBusinessKey(t *testing.T) {
	for _, tc := range []struct {
		name            string
		patches         int32
		businessStatus  string
		businessReceipt string
		businessTarget  string
		recovery        bool
		recoveryReceipt string
	}{
		{"queued", 1, store.OutboxSent, intakeCardMessage, intakeCardMessage, false, ""},
		{"rejected", 2, store.OutboxSent, "", intakeCardMessage, true, intakeCardMessage},
		{"confirmed", 1, store.OutboxSent, intakeCardMessage, intakeCardMessage, false, ""},
		{"journaled", 0, store.OutboxParked, "", intakeCardMessage, false, ""},
		{"parked unknown", 1, store.OutboxParked, "", intakeCardMessage, false, ""},
		{"missing anchor receipt", 0, store.OutboxSent, "", "", true, ""},
		{"legacy recovery rejected", 1, store.OutboxSent, "", intakeCardMessage, false, ""},
		{"confirmed after staging", 1, store.OutboxSent, intakeCardMessage, intakeCardMessage, true, ""},
		{"journaled after staging", 0, store.OutboxParked, "", intakeCardMessage, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &intakeCardFixture{
				rejectFirstPatch: tc.name == "rejected" || tc.name == "legacy recovery rejected",
				dropFirstPatch:   tc.name == "parked unknown",
				patchBody:        `{"code":230099,"msg":"private rejection detail"}`,
			}
			h := newIntakeCardHarness(t, fx)
			t.Cleanup(func() { h.db.Close() })
			ctx := t.Context()
			const anchor = "notice:intake:in_shared:card:msg_1"
			const business = anchor + "/superseded"
			const recovery = anchor + "/recovery-close"
			const businessText = "本轮提交已暂停，点点会按最新消息继续处理。"
			const closureText = "本轮分析已中断。"

			sweep := func() {
				t.Helper()
				if err := h.db.CloseIntakeCards(ctx, "", "", closureText); err != nil {
					t.Fatal(err)
				}
			}
			queueIntakeCardRow(t, ctx, h, anchor, "", &store.IntakeCard{Anchor: anchor, Phase: "intake"})
			wantCreates := int32(1)
			if tc.name == "missing anchor receipt" {
				if err := h.db.CompleteOutbox(ctx, anchor, ""); err != nil {
					t.Fatal(err)
				}
				wantCreates = 0
			} else {
				h.pollOutbox(t, ctx)
			}
			if strings.HasSuffix(tc.name, "after staging") {
				sweep()
			}

			text := businessText
			card := &store.IntakeCard{Anchor: anchor, Finished: true, CardOnly: true}
			if tc.name == "legacy recovery rejected" {
				card.Phase = "intake:close"
				text = closureText
			}
			queueIntakeCardRow(t, ctx, h, business, text, card)
			switch tc.name {
			case "queued":
				// The startup sweep must leave this business write eligible.
			case "journaled", "journaled after staging":
				if first, err := h.db.BeginExecutionCardPatch(ctx, business, intakeCardMessage); !first || err != nil {
					t.Fatalf("journal claim = %v, %v", first, err)
				}
			case "confirmed after staging":
				row, err := h.db.OutboxItem(ctx, business)
				if err != nil {
					t.Fatal(err)
				}
				h.app.deliver(ctx, row)
			default:
				h.pollOutbox(t, ctx)
			}

			for range 3 {
				reopenStoreForTest(t, h)
				sweep()
				sweep()
				h.pollOutbox(t, ctx)
			}
			if status, receipt, target := intakeCardRowState(t, ctx, h, business); status != tc.businessStatus ||
				receipt != tc.businessReceipt || target != tc.businessTarget {
				t.Fatalf("legacy row = %s %q %q", status, receipt, target)
			}
			if tc.recovery {
				status, receipt, target := intakeCardRowState(t, ctx, h, recovery)
				if status != store.OutboxSent || receipt != tc.recoveryReceipt || target != tc.recoveryReceipt {
					t.Fatalf("recovery row = %s %q %q", status, receipt, target)
				}
			} else if _, err := h.db.OutboxItem(ctx, recovery); err != store.ErrNotFound {
				t.Fatalf("unexpected recovery row: %v", err)
			}
			if fx.cardCreates.Load() != wantCreates || fx.patches.Load() != tc.patches ||
				fx.textReplies.Load() != 0 || fx.reads.Load() != 0 {
				t.Fatalf("card POST=%d PATCH=%d text POST=%d GET=%d",
					fx.cardCreates.Load(), fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())
			}
			for _, path := range fx.patchPaths {
				if path != "/open-apis/im/v1/messages/"+intakeCardMessage {
					t.Fatalf("PATCH target = %s", path)
				}
			}
			if tc.name == "rejected" {
				var envelope struct{ Content string }
				if err := json.Unmarshal([]byte(fx.patchBodies[1]), &envelope); err != nil ||
					!json.Valid([]byte(envelope.Content)) ||
					!strings.Contains(envelope.Content, "本轮处理结束") ||
					!strings.Contains(envelope.Content, closureText) ||
					!strings.Contains(fx.patchBodies[0], businessText) {
					t.Fatalf("business and recovery payloads = %v, %v", fx.patchBodies, err)
				}
				t.Logf("completed_card_json=%s", envelope.Content)
				t.Logf("card_posts=%d patches=%d text_posts=%d gets=%d patch_paths=%v",
					fx.cardCreates.Load(), fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load(), fx.patchPaths)
			}
		})
	}
}

func TestIntakeClosureRecoveryIgnoresLegacyRowOutsideAnchorScope(t *testing.T) {
	for _, field := range []string{"bot", "chat", "root", "anchor", "unfinished"} {
		t.Run(field, func(t *testing.T) {
			fx := &intakeCardFixture{}
			h := newIntakeCardHarness(t, fx)
			t.Cleanup(func() { h.db.Close() })
			ctx := t.Context()
			const anchor = "notice:intake:in_scope:card:msg_1"
			const oldRecovery = anchor + "/superseded"
			queueIntakeCardRow(t, ctx, h, anchor, "", &store.IntakeCard{Anchor: anchor, Phase: "intake"})
			h.pollOutbox(t, ctx)

			row := store.Outbox{Key: oldRecovery, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1"}
			card := &store.IntakeCard{Anchor: anchor, Phase: "intake:close", Finished: true, CardOnly: true}
			switch field {
			case "bot":
				row.Bot = "other-bot"
			case "chat":
				row.ChatID = "other-chat"
			case "root":
				row.RootMessageID = "om_other_root"
			case "anchor":
				card.Anchor = "notice:intake:in_scope:card:msg_other"
			case "unfinished":
				card.Finished = false
			}
			var err error
			row.Payload, err = json.Marshal(store.OutboundPayload{ReplyTo: row.RootMessageID, IntakeCard: card})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.EnqueueOutbox(ctx, row); err != nil {
				t.Fatal(err)
			}
			if err := h.db.CompleteOutbox(ctx, oldRecovery, ""); err != nil {
				t.Fatal(err)
			}
			reopenStoreForTest(t, h)
			if err := h.db.CloseIntakeCards(ctx, "", "", "本轮分析已中断。"); err != nil {
				t.Fatal(err)
			}
			h.pollOutbox(t, ctx)
			if status, receipt, target := intakeCardRowState(t, ctx, h, anchor+"/recovery-close"); status != store.OutboxSent ||
				receipt != intakeCardMessage || target != intakeCardMessage || fx.patches.Load() != 1 ||
				fx.textReplies.Load() != 0 || fx.reads.Load() != 0 {
				t.Fatalf("recovery = %s %q %q PATCH=%d text POST=%d GET=%d",
					status, receipt, target, fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())
			}
		})
	}
}

const (
	intakeFirstFailure = "notice:intake:in_244:analysis-retry:om_user"
	intakeRetryBeat    = intakeCardAnchor + "/update/attempt/2/0"
	intakeRetryFinal   = intakeFirstFailure + "/attempt/2"
)

func TestIntakeSameCardRetryDelivery(t *testing.T) {
	checkIntakeRetryTerminalDelivery(t, intakeRetryFinal, "需求澄清：第二轮分析未完成。请补充信息或重新发送需求。", "已用时 20 秒")
}

func TestIntakeRecoveredReplyDelivery(t *testing.T) {
	// Match noticeAndAdvance and TestIntakeRetryBatchExitSQLite: the
	// terminal uses the reply key, with the original anchor and no phase.
	const replyKey = "notice:intake:in_244:reply:om_user"
	t.Run("supplement", func(t *testing.T) {
		checkIntakeRetryTerminalDelivery(t, replyKey, "还需要确认登录按钮的位置。", "已用时 21 秒")
	})
	t.Run("branch_failure", func(t *testing.T) {
		checkIntakeRetryTerminalDelivery(t, replyKey,
			"建单目标分支校验失败（pi: target branch preparation failed: reference could not be checked (explicit branch \"release\")）。"+
				"请需求提出人发送 /base-branch <分支名> 修正目标，或发送 /base-branch --default 使用仓库默认分支。",
			"已用时 21 秒")
	})
}

func checkIntakeRetryTerminalDelivery(t *testing.T, terminalKey, retryResult, terminalElapsed string) {
	t.Helper()
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	queueIntakeCardRow(t, ctx, h, intakeCardAnchor, "", &store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
	h.pollOutbox(t, ctx)
	queueIntakeCardRow(t, ctx, h, intakeFirstFailure, "第一轮分析未完成。",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
	h.pollOutbox(t, ctx)
	reopenStoreForTest(t, h)

	lines := []string{"正在准备需求上下文", "正在分析这条需求", "第 2 轮分析", "已用时 20 秒"}
	queueIntakeCardRow(t, ctx, h, intakeRetryBeat, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake", Timeline: lines})
	h.pollOutbox(t, ctx)
	lines[3] = terminalElapsed
	queueIntakeCardRow(t, ctx, h, terminalKey, retryResult,
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true, Timeline: lines})
	h.pollOutbox(t, ctx)
	reopenStoreForTest(t, h)
	if err := h.db.CloseIntakeCards(ctx, "", "", "本轮分析已中断。"); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)

	for _, key := range []string{intakeCardAnchor, intakeFirstFailure, intakeRetryBeat, terminalKey} {
		status, receipt, target := intakeCardRowState(t, ctx, h, key)
		wantTarget := intakeCardMessage
		if key == intakeCardAnchor {
			wantTarget = ""
		}
		if status != store.OutboxSent || receipt != intakeCardMessage || target != wantTarget {
			t.Errorf("%s: %s receipt=%q target=%q, want sent to %s", key, status, receipt, target, intakeCardMessage)
		}
	}
	if fx.cardCreates.Load() != 1 || fx.patches.Load() != 3 || fx.textReplies.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("card POST=%d PATCH=%d text POST=%d GET=%d", fx.cardCreates.Load(), fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())
	}
	if _, err := h.db.OutboxItem(ctx, intakeCardAnchor+"/recovery-close"); err != store.ErrNotFound {
		t.Fatalf("acknowledged latest final got a redundant closure: %v", err)
	}
	for _, path := range fx.patchPaths {
		if path != "/open-apis/im/v1/messages/"+intakeCardMessage {
			t.Fatalf("PATCH target = %q", path)
		}
	}
	if fx.appliedBody != fx.patchBodies[2] {
		t.Fatal("loopback message did not retain the second terminal body")
	}
	for i, want := range [][]string{
		{"本轮处理结束", "第一轮分析未完成。"},
		{"点点正在分析需求", "第 2 轮分析", "已用时 20 秒"},
		{"本轮处理结束", retryResult, "第 2 轮分析", terminalElapsed},
	} {
		var envelope struct{ Content string }
		wire := fx.patchBodies[i]
		if err := json.Unmarshal([]byte(wire), &envelope); err != nil || !json.Valid([]byte(envelope.Content)) {
			t.Fatalf("PATCH %d malformed: %s (%v)", i, wire, err)
		}
		for _, part := range want {
			encoded, err := json.Marshal(part)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(envelope.Content, string(encoded[1:len(encoded)-1])) {
				t.Errorf("PATCH %d missing %q: %s", i, part, envelope.Content)
			}
		}
		t.Logf("patch_%d=%s", i+1, wire)
	}
}

func TestIntakeRetryBlocksOlderAmbiguousHeartbeatOrFinal(t *testing.T) {
	for _, heartbeat := range []bool{false, true} {
		for _, responseLost := range []bool{false, true} {
			t.Run(fmt.Sprintf("heartbeat=%t/response_lost=%t", heartbeat, responseLost), func(t *testing.T) {
				fx := &intakeCardFixture{dropFirstPatch: responseLost}
				h := newIntakeCardHarness(t, fx)
				ctx := t.Context()
				seedDeliveredIntakeAnchor(t, ctx, h)
				older := intakeFirstFailure
				card := &store.IntakeCard{Anchor: intakeCardAnchor, Finished: true}
				if heartbeat {
					older = intakeCardAnchor + "/update/1"
					card.Finished, card.Phase = false, "intake"
				}
				queueIntakeCardRow(t, ctx, h, older, "", card)
				if responseLost {
					h.pollOutbox(t, ctx)
				} else if claimed, err := h.db.BeginExecutionCardPatch(ctx, older, intakeCardMessage); !claimed || err != nil {
					t.Fatalf("old claim: %v %v", claimed, err)
				}
				queueIntakeCardRow(t, ctx, h, intakeRetryBeat, "",
					&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
				queueIntakeCardRow(t, ctx, h, intakeRetryFinal, "保留独立的分析反馈。",
					&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
				reopenStoreForTest(t, h)
				for range 2 {
					h.pollOutbox(t, ctx)
				}
				if status, receipt, target := intakeCardRowState(t, ctx, h, older); status != store.OutboxParked ||
					receipt != "" || target != intakeCardMessage {
					t.Fatalf("ambiguous checkpoint: %s %q %q", status, receipt, target)
				}
				if status, receipt, target := intakeCardRowState(t, ctx, h, intakeRetryBeat); status != store.OutboxSent ||
					receipt != "" || target != "" {
					t.Fatalf("blocked heartbeat: %s %q %q", status, receipt, target)
				}
				if status, receipt, target := intakeCardRowState(t, ctx, h, intakeRetryFinal); status != store.OutboxSent ||
					receipt != "om_fallback_reply" || target != "" {
					t.Fatalf("retry final text receipt: %s %q %q", status, receipt, target)
				}
				var wantPatches int32
				if responseLost {
					wantPatches = 1
				}
				if fx.patches.Load() != wantPatches || fx.textReplies.Load() != 1 || fx.reads.Load() != 0 {
					t.Fatalf("PATCH=%d text POST=%d GET=%d", fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())
				}
			})
		}
	}
}

func TestIntakeReopenedRetryClosureAndDelayedUpdates(t *testing.T) {
	for _, outcome := range []string{"abandoned", "completed", "definitive refusal", "local enqueue failure"} {
		t.Run(outcome, func(t *testing.T) {
			fx := &intakeCardFixture{}
			h := newIntakeCardHarness(t, fx)
			ctx := t.Context()
			seedDeliveredIntakeAnchor(t, ctx, h)
			queueIntakeCardRow(t, ctx, h, intakeFirstFailure, "第一轮分析未完成。",
				&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
			h.pollOutbox(t, ctx)
			queueIntakeCardRow(t, ctx, h, intakeRetryBeat, "", &store.IntakeCard{
				Anchor: intakeCardAnchor, Phase: "intake", Timeline: []string{"第 2 轮分析"},
			})
			h.pollOutbox(t, ctx)
			finalKey := intakeCardAnchor + "/hold"
			late := intakeCardAnchor + "/update/attempt/2/1"
			switch outcome {
			case "definitive refusal":
				// Keep the attempt's PATCH checkpoint on a definite
				// refusal, as older card-only rows can do.
				finalKey = intakeRetryFinal
				queueIntakeCardRow(t, ctx, h, finalKey, "", &store.IntakeCard{
					Anchor: intakeCardAnchor, Finished: true,
				})
				if claimed, err := h.db.BeginExecutionCardPatch(ctx, finalKey, intakeCardMessage); !claimed || err != nil {
					t.Fatalf("final claim: %v %v", claimed, err)
				}
				if err := h.db.CompleteOutbox(ctx, finalKey, ""); err != nil {
					t.Fatal(err)
				}
			case "completed":
				queueIntakeCardRow(t, ctx, h, finalKey, "已完成。", &store.IntakeCard{
					Anchor: intakeCardAnchor, Finished: true, CardOnly: true,
				})
				h.pollOutbox(t, ctx)
			case "local enqueue failure":
				if err := h.db.Change(ctx, func(tx *store.Tx) error {
					_, err := tx.Exec("CREATE TRIGGER fail_retry_final BEFORE INSERT ON outbox WHEN NEW.key='" +
						intakeRetryFinal + "' BEGIN SELECT RAISE(ABORT, 'local queue failure'); END")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: intakeRetryFinal}); err == nil ||
					!strings.Contains(err.Error(), "local queue failure") {
					t.Fatalf("fixture did not fail the retry final enqueue: %v", err)
				}
			}
			reopenStoreForTest(t, h)
			if err := h.db.CloseIntakeCards(ctx, "", "", "本轮分析已中断。"); err != nil {
				t.Fatal(err)
			}
			if outcome != "completed" {
				finalKey = intakeCardAnchor + "/recovery-close"
			}
			queueIntakeCardRow(t, ctx, h, late, "", &store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
			h.pollOutbox(t, ctx)
			if status, receipt, _ := intakeCardRowState(t, ctx, h, finalKey); status != store.OutboxSent || receipt != intakeCardMessage {
				t.Fatalf("latest final: %s %q", status, receipt)
			}
			if status, receipt, target := intakeCardRowState(t, ctx, h, late); status != store.OutboxSent || receipt != "" || target != "" {
				t.Fatalf("delayed beat: %s %q %q", status, receipt, target)
			}
			if fx.patches.Load() != 3 || fx.textReplies.Load() != 0 || fx.reads.Load() != 0 {
				t.Fatalf("PATCH=%d text POST=%d GET=%d", fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())
			}
		})
	}
}

func TestIntakeRetryDelayedHeartbeatCannotOverwriteTerminal(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, intakeFirstFailure, "第一轮分析未完成。",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
	h.pollOutbox(t, ctx)
	queueIntakeCardRow(t, ctx, h, intakeRetryBeat, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
	queueIntakeCardRow(t, ctx, h, intakeRetryFinal, "第二轮分析未完成。",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
	drop := execCardStoreFault(t, h, "NEW.key = '"+intakeRetryBeat+"' AND CAST(NEW.payload AS TEXT) LIKE '%execution_card_patch_message_id%'")
	h.pollOutbox(t, ctx)
	requireIntakeCardLog(t, fx, []string{"intake card patch claim failed: constraint violation", "phase=intake"},
		[]string{execCardFaultMarker})
	if status, receipt, marker := intakeCardRowState(t, ctx, h, intakeRetryBeat); status != store.OutboxPending ||
		receipt != "" || marker != "" || fx.patches.Load() != 2 {
		t.Fatalf("delayed heartbeat: %s %q %q PATCH=%d", status, receipt, marker, fx.patches.Load())
	}
	drop()
	reopenStoreForTest(t, h)
	h.pollOutbox(t, ctx)
	if status, receipt, marker := intakeCardRowState(t, ctx, h, intakeRetryBeat); status != store.OutboxSent ||
		receipt != "" || marker != "" || fx.patches.Load() != 2 {
		t.Fatalf("stale heartbeat: %s %q %q PATCH=%d", status, receipt, marker, fx.patches.Load())
	}
	if status, receipt, marker := intakeCardRowState(t, ctx, h, intakeRetryFinal); status != store.OutboxSent ||
		receipt != intakeCardMessage || marker != intakeCardMessage {
		t.Fatalf("retry final: %s %q %q", status, receipt, marker)
	}
}

func TestIntakeRetryBeginOutboxDiagnostic(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, intakeRetryFinal, "分析未完成。",
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
	drop := execCardStoreFault(t, h, "NEW.key = '"+intakeRetryFinal+"' AND NEW.first_attempt_at != OLD.first_attempt_at")
	h.pollOutbox(t, ctx)
	requireIntakeCardLog(t, fx, []string{"begin Intake card outbox failed", "phase=intake:finalize", "constraint violation"},
		[]string{execCardFaultMarker})
	if status, receipt, target := intakeCardRowState(t, ctx, h, intakeRetryFinal); status != store.OutboxPending ||
		receipt != "" || target != "" || fx.patches.Load() != 0 {
		t.Fatalf("failed begin: %s %q %q PATCH=%d", status, receipt, target, fx.patches.Load())
	}
	drop()
	h.pollOutbox(t, ctx)
	if status, receipt, target := intakeCardRowState(t, ctx, h, intakeRetryFinal); status != store.OutboxSent ||
		receipt != intakeCardMessage || target != intakeCardMessage || fx.patches.Load() != 1 {
		t.Fatalf("recovered begin: %s %q %q PATCH=%d", status, receipt, target, fx.patches.Load())
	}
}

func TestIntakeRetryAnchorReadDiagnostic(t *testing.T) {
	fx := &intakeCardFixture{}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	seedDeliveredIntakeAnchor(t, ctx, h)
	queueIntakeCardRow(t, ctx, h, intakeRetryBeat, "",
		&store.IntakeCard{Anchor: intakeCardAnchor, Phase: "intake"})
	const private = "private-anchor-scan-value"
	setTimestamp := func(value any) {
		t.Helper()
		if err := h.db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE outbox SET created_at=? WHERE key=?", value, intakeCardAnchor)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	setTimestamp(private)
	h.pollOutbox(t, ctx)
	requireIntakeCardLog(t, fx,
		[]string{"read Intake card anchor failed; kept pending", "phase=intake", "unknown persistence failure"},
		[]string{private, "converting driver.Value"})
	if status, receipt, target := intakeCardRowState(t, ctx, h, intakeRetryBeat); status != store.OutboxPending ||
		receipt != "" || target != "" || fx.auths.Load() != 0 || fx.patches.Load() != 0 {
		t.Fatalf("failed anchor read: %s %q %q auth=%d PATCH=%d", status, receipt, target, fx.auths.Load(), fx.patches.Load())
	}
	setTimestamp(time.Now().UnixMilli())
	h.pollOutbox(t, ctx)
	if status, receipt, target := intakeCardRowState(t, ctx, h, intakeRetryBeat); status != store.OutboxSent ||
		receipt != intakeCardMessage || target != intakeCardMessage || fx.patches.Load() != 1 {
		t.Fatalf("recovered anchor read: %s %q %q PATCH=%d", status, receipt, target, fx.patches.Load())
	}
}
