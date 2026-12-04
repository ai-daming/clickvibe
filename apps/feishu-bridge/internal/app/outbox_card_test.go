package app

// Regression tests for the app execution-card PATCH wiring (issue #237, PR
// #244 review F1). The store owns the durable claim journal and the Feishu
// client owns the single-write PATCH / read-only GET contract; these tests
// pin the app loop: one claimed PATCH per update row, completion only on
// acknowledgement or positive readback, bounded safe failure logs even when
// a torn connection obscures the receipt, and reconciliation that never
// replays a PATCH, never falls back to text, and never GETs on the plain
// success path.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	execCardMessage   = "om_phase"
	execCardAnchor    = "execution-card:" + testRepo + "#17"
	execCardUpdateKey = execCardAnchor + "/update/state/reviewing/2"
	reviewingHeader   = "点点正在审查代码"
	execCardToken     = "local-test-token"
	execCardPatchPath = "/open-apis/im/v1/messages/" + execCardMessage
)

// execCardFixture models the one Feishu card message an execution-card update
// row patches: the PATCH handler applies the reviewing card, then either
// acknowledges, drops the response (torn connection, ack loss) or refuses it;
// the readback GET serves the stored raw card unless overridden. It also
// captures the app log for safe-cause assertions.
type execCardFixture struct {
	logs        bytes.Buffer
	patches     atomic.Int32
	reads       atomic.Int32
	stored      atomic.Value // string: raw card JSON applied by the last PATCH
	lastQuery   atomic.Value // string: RawQuery of the last readback GET
	dropFirst   bool         // apply the card, then tear the connection
	patchStatus int          // nonzero: respond with this refusal status instead
	getStatus   int          // nonzero: fail the readback with this status
	alterCard   func(string) string
}

func newExecCardHarness(t *testing.T, fx *execCardFixture) *harness {
	t.Helper()
	h := newHarness(t)
	h.app.Logger = slog.New(slog.NewTextHandler(&fx.logs, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"`+execCardToken+`","expire":7200}`)
	})
	mux.HandleFunc(execCardPatchPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPatch:
			var body struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !strings.Contains(body.Content, reviewingHeader) {
				http.Error(w, "missing reviewing header", http.StatusBadRequest)
				return
			}
			// Model a committed PATCH whose response is then shaped per case.
			fx.stored.Store(body.Content)
			if fx.patchStatus != 0 {
				fx.patches.Add(1)
				http.Error(w, "nope", fx.patchStatus)
				return
			}
			if fx.dropFirst && fx.patches.Add(1) == 1 {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			fx.patches.Add(1)
			fmt.Fprint(w, `{"code":0,"msg":"ok"}`)
		case http.MethodGet:
			fx.reads.Add(1)
			fx.lastQuery.Store(r.URL.RawQuery)
			if fx.getStatus != 0 {
				http.Error(w, "readback failed", fx.getStatus)
				return
			}
			stored, _ := fx.stored.Load().(string)
			if stored == "" {
				http.Error(w, "no stored card", http.StatusInternalServerError)
				return
			}
			if fx.alterCard != nil {
				stored = fx.alterCard(stored)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"items": []any{map[string]any{
					"message_id": execCardMessage, "msg_type": "interactive",
					"body": map[string]any{"content": stored},
				}}},
			})
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		// Ordinary text sends (the finished rejection fallback path replies
		// on the topic root through the SDK Reply endpoint).
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"message_id":"om_sent_new","root_id":"om_root","thread_id":"om_thread"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h.app.Bots[testBotName] = feishu.New(feishu.Options{AppID: "cli_exec_card", AppSecret: "local-test-secret", Domain: srv.URL})
	return h
}

// queueExecCardRow enqueues the anchor card row (completed with receipt
// om_phase) plus one pending reviewing update row, mirroring the reviewer
// repro of a phase PATCH whose acknowledgement may be lost.
func queueExecCardRow(t *testing.T, ctx context.Context, h *harness, updateKey, text string, cardOnly bool) {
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
	payload, err = json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: text,
		IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, CardOnly: cardOnly, Phase: "reviewing", Finished: text != ""}})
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

// TestReview244ExecutionCardAckLoss adapts the PR #244 reviewer repro: the
// server applies the reviewing card, then tears the connection before the
// acknowledgement. The first poll must leave the row pending with the durable
// claim marker and one bounded, safe app log (key, phase, classified cause —
// never the URL, card body or token); a later poll must reconcile through the
// raw-card readback GET only, complete with the anchor receipt, and never
// PATCH again — before or after completion.
func TestReview244ExecutionCardAckLoss(t *testing.T) {
	fx := &execCardFixture{dropFirst: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)

	h.pollOutbox(t, ctx)

	status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxPending || messageID != "" {
		t.Fatalf("after ack loss: status=%q messageID=%q, want pending without receipt", status, messageID)
	}
	if marker != execCardMessage {
		t.Fatalf("dispatch marker %q, want %q", marker, execCardMessage)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("first poll PATCHes=%d, want 1", got)
	}
	if got := fx.reads.Load(); got != 0 {
		t.Fatalf("first poll must not read back, GETs=%d", got)
	}
	logText := fx.logs.String()
	for _, want := range []string{
		`msg="execution card update failed; kept pending"`,
		execCardUpdateKey,
		"phase=reviewing",
		`error="feishu patch execution card: connection`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("safe log missing %q in %q", want, logText)
		}
	}
	if got := strings.Count(logText, "execution card update failed"); got != 1 {
		t.Fatalf("safe log lines=%d, want exactly 1: %q", got, logText)
	}
	for _, forbidden := range []string{"open-apis", reviewingHeader, execCardToken} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("safe log leaked %q: %q", forbidden, logText)
		}
	}

	h.pollOutbox(t, ctx)

	status, messageID, _ = execCardRowState(t, ctx, h, execCardUpdateKey)
	if status != store.OutboxSent || messageID != execCardMessage {
		t.Fatalf("after readback: status=%q messageID=%q, want sent as %q", status, messageID, execCardMessage)
	}
	if query, _ := fx.lastQuery.Load().(string); !strings.Contains(query, "card_msg_content_type=user_card_content") {
		t.Fatalf("readback GET query %q lacks the raw-card parameter", query)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("readback re-PATCHed: PATCHes=%d, want 1", got)
	}

	h.pollOutbox(t, ctx)

	if status, messageID, _ = execCardRowState(t, ctx, h, execCardUpdateKey); status != store.OutboxSent || messageID != execCardMessage {
		t.Fatalf("completed row disturbed: status=%q messageID=%q", status, messageID)
	}
	if got := fx.patches.Load(); got != 1 {
		t.Fatalf("post-completion re-PATCH: PATCHes=%d, want 1", got)
	}
	if got := fx.reads.Load(); got != 1 {
		t.Fatalf("post-completion re-read: GETs=%d, want 1", got)
	}
}

// TestExecutionCardPatchOutboxOutcomes extends the repro as a small table:
// the plain success path completes on the acknowledgement with zero GETs,
// mismatching and failing readbacks stay pending across polls as read-only
// checks (no re-PATCH, no completion), and a definite Feishu refusal keeps
// the prior ErrIntakeCardRejected behavior — complete without receipt for
// execution CardOnly rows, ordinary text fallback for finished replies.
func TestExecutionCardPatchOutboxOutcomes(t *testing.T) {
	other := func(content string) string {
		return strings.Replace(content, reviewingHeader, "别的标题", 1)
	}
	cases := []struct {
		name        string
		dropFirst   bool
		patchStatus int
		getStatus   int
		alterCard   func(string) string
		text        string
		cardOnly    bool
		wantStatus  string
		wantMessage string // final receipt; "" for the receipt-less completion
		wantPatches int32
		wantReads   int32 // after the first poll plus two reconciliation polls
	}{
		{"ack completes without readback", false, 0, 0, nil, "", true, store.OutboxSent, execCardMessage, 1, 0},
		{"mismatch keeps pending read-only", true, 0, 0, other, "", true, store.OutboxPending, "", 1, 2},
		{"failed read keeps pending read-only", true, 0, http.StatusInternalServerError, nil, "", true, store.OutboxPending, "", 1, 2},
		{"rejection completes cardonly without receipt", false, http.StatusBadRequest, 0, nil, "", true, store.OutboxSent, "", 1, 0},
		{"rejection falls back to finished text", false, http.StatusBadRequest, 0, nil, "评审完成，可合并。", false, store.OutboxSent, "om_sent_new", 1, 0},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{dropFirst: tc.dropFirst, patchStatus: tc.patchStatus, getStatus: tc.getStatus, alterCard: tc.alterCard}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			queueExecCardRow(t, ctx, h, execCardUpdateKey, tc.text, tc.cardOnly)

			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)

			status, messageID, marker := execCardRowState(t, ctx, h, execCardUpdateKey)
			if status != tc.wantStatus || messageID != tc.wantMessage {
				t.Fatalf("status=%q messageID=%q, want %q/%q", status, messageID, tc.wantStatus, tc.wantMessage)
			}
			if marker != execCardMessage {
				t.Fatalf("dispatch marker %q, want %q", marker, execCardMessage)
			}
			if got := fx.patches.Load(); got != tc.wantPatches {
				t.Fatalf("PATCHes=%d, want %d", got, tc.wantPatches)
			}
			if got := fx.reads.Load(); got != tc.wantReads {
				t.Fatalf("GETs=%d, want %d", got, tc.wantReads)
			}
		})
	}
}
