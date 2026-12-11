package app

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestAttentionOutboxHTTP(t *testing.T) {
	const (
		refusal   = 400
		ambiguous = 502
		timeout   = -1
		malformed = -2
		tornBody  = -3
		success   = 200
	)
	for _, tc := range []struct {
		name               string
		card, text         int
		cardCode, textCode int
		reset              string
		wantDelay          time.Duration
		wantPending        store.AttentionDelivery
		failPersist        string
		wantCheckpoint     store.AttentionDelivery
		initial            store.AttentionDelivery
		invalid, legacy    bool
		failFirstAuth      bool
		wantWrites         []string
		wantStatus         string
		wantLog            string
	}{
		{name: "card receipt", card: success, wantWrites: []string{"interactive"}, wantStatus: store.OutboxSent},
		{name: "HTTP refusal then text", card: refusal, text: success, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxSent, wantLog: "status=400"},
		{name: "local validation then text", invalid: true, text: success, wantWrites: []string{"text"}, wantStatus: store.OutboxSent, wantLog: "unsupported phase"},
		{name: "ambiguous card acknowledgement", card: ambiguous, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantLog: "status=502"},
		{name: "malformed card acknowledgement", card: malformed, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantLog: "missing card message id"},
		{name: "ambiguous card timeout", card: timeout, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantLog: "timeout"},
		{name: "ambiguous fallback acknowledgement", card: refusal, text: ambiguous, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantLog: "status=502"},
		{name: "ambiguous fallback timeout", card: refusal, text: timeout, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantLog: "timeout"},
		{name: "card still being sent", card: 400, cardCode: 230049, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionCardDispatching, wantLog: "status=400 code=230049"},
		{name: "fallback still being sent", card: refusal, text: 400, textCode: 230049, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionTextDispatching, wantLog: "status=400 code=230049"},
		{name: "card reply throttle", card: 400, cardCode: 230020, wantDelay: 2 * time.Second, wantPending: store.AttentionCardPending, wantWrites: []string{"interactive", "interactive"}, wantStatus: store.OutboxSent, wantLog: "status=400 code=230020"},
		{name: "fallback reply throttle", card: refusal, text: 400, textCode: 230020, wantDelay: 2 * time.Second, wantPending: store.AttentionTextPending, wantWrites: []string{"interactive", "text", "text"}, wantStatus: store.OutboxSent, wantLog: "status=400 code=230020"},
		{name: "card gateway throttle", card: 429, cardCode: 99991400, reset: "3", wantDelay: 3 * time.Second, wantPending: store.AttentionCardPending, wantWrites: []string{"interactive", "interactive"}, wantStatus: store.OutboxSent, wantLog: "status=429 code=99991400"},
		{name: "fallback gateway throttle", card: refusal, text: 429, textCode: 99991400, reset: "3", wantDelay: 3 * time.Second, wantPending: store.AttentionTextPending, wantWrites: []string{"interactive", "text", "text"}, wantStatus: store.OutboxSent, wantLog: "status=429 code=99991400"},
		{name: "server error carrying throttle code", card: 502, cardCode: 230020, reset: "3", wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionCardDispatching, wantLog: "status=502 code=230020"},
		{name: "torn body carrying throttle code", card: tornBody, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionCardDispatching, wantLog: "read failed"},
		{name: "throttle refusal persistence fails", card: 400, cardCode: 230020, failPersist: "throttle", wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionCardDispatching, wantLog: "persist attention throttle failed"},
		{name: "text throttle refusal persistence fails", card: refusal, text: 429, textCode: 99991400, failPersist: "throttle", wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionTextDispatching, wantLog: "persist attention throttle failed"},
		{name: "card receipt persistence fails", card: success, failPersist: "receipt", wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionCardDispatching, wantLog: "complete attention delivery failed"},
		{name: "text receipt persistence fails", card: refusal, text: success, failPersist: "receipt", wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantCheckpoint: store.AttentionTextDispatching, wantLog: "complete attention delivery failed"},
		{name: "restart after card dispatch", initial: store.AttentionCardDispatching, wantStatus: store.OutboxParked, wantLog: "dispatch checkpoint"},
		{name: "restart after text dispatch", initial: store.AttentionTextDispatching, wantStatus: store.OutboxParked, wantLog: "dispatch checkpoint"},
		{name: "predispatch card auth failure", failFirstAuth: true, card: success, wantWrites: []string{"interactive"}, wantStatus: store.OutboxSent, wantLog: "status=503"},
		{name: "predispatch fallback auth failure", initial: store.AttentionTextPending, failFirstAuth: true, text: success, wantWrites: []string{"text"}, wantStatus: store.OutboxSent, wantLog: "status=503"},
		{name: "legacy text kept retryable", legacy: true, text: ambiguous, wantWrites: []string{"text", "text"}, wantStatus: store.OutboxPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				key   = "notice:test:attention"
				root  = "om_attention_topic"
				token = "private-test-tenant-token"
				raw   = "https://private.example/response?secret=private-body"
				id    = "ou_0123456789abcdef0123456789abcdef"
			)
			const issue = testRepo + "#239"
			var db *store.Store
			var mu sync.Mutex
			var writes, uuid []string
			var auth atomic.Int32
			var liveDB atomic.Pointer[store.Store]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/open-apis/auth/v3/tenant_access_token/internal":
					if auth.Add(1) == 1 && tc.failFirstAuth {
						w.WriteHeader(503)
						fmt.Fprintf(w, `{"msg":%q}`, raw)
						return
					}
					fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
				case "/open-apis/im/v1/messages/" + root + "/reply":
					var reply struct {
						Type    string `json:"msg_type"`
						Content string `json:"content"`
						Thread  bool   `json:"reply_in_thread"`
						UUID    string `json:"uuid"`
					}
					if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
						t.Error(err)
						w.WriteHeader(500)
						return
					}
					if r.Method != http.MethodPost || !reply.Thread || reply.UUID == "" || r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("invalid thread reply envelope")
					}
					item, err := liveDB.Load().OutboxItem(r.Context(), key)
					var payload store.OutboundPayload
					if err != nil || json.Unmarshal(item.Payload, &payload) != nil {
						t.Errorf("read checkpoint before Feishu response: %v", err)
					}
					mu.Lock()
					priorWrites := 0
					for _, previous := range writes {
						if previous == reply.Type {
							priorWrites++
						}
					}
					writes = append(writes, reply.Type)
					uuid = append(uuid, reply.UUID)
					mu.Unlock()

					status, code := tc.card, tc.cardCode
					switch reply.Type {
					case "interactive":
						if payload.AttentionDelivery != store.AttentionCardDispatching ||
							!strings.Contains(reply.Content, `"schema":"2.0"`) {
							t.Error("missing card checkpoint or wire content")
						}
					case "text":
						status, code = tc.text, tc.textCode
						var content map[string]string
						if json.Unmarshal([]byte(reply.Content), &content) != nil ||
							!strings.Contains(content["text"], "/approve\nhttps://github.com/owner/repo/pull/42\n<at user_id=\""+id+"\"></at>") {
							t.Error("text fallback lost its footer or trusted mention")
						}
						want := store.AttentionTextDispatching
						if tc.legacy {
							want = store.AttentionCardPending
						}
						if payload.AttentionDelivery != want {
							t.Errorf("text checkpoint: got %q, want %q", payload.AttentionDelivery, want)
						}
					default:
						t.Errorf("unexpected message type %q", reply.Type)
					}
					if tc.wantDelay > 0 && code != 0 && priorWrites > 0 {
						status = success
					}
					if status == timeout {
						<-r.Context().Done()
						return
					}
					if status == malformed {
						fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, raw)
						return
					}
					if status == tornBody {
						w.Header().Set("Content-Length", "200")
						w.WriteHeader(http.StatusTooManyRequests)
						fmt.Fprint(w, `{"code":99991400}`)
						return
					}
					if status != success {
						if status == 0 {
							status = 500
						}
						if tc.reset != "" {
							w.Header().Set("x-ogw-ratelimit-reset", tc.reset)
						}
						if code == 0 {
							code = 230001
						}
						w.WriteHeader(status)
						fmt.Fprintf(w, `{"code":%d,"msg":%q}`, code, raw)
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_attention_reply","root_id":"om_attention_topic","thread_id":"omt_receipt"}}`)
				default:
					t.Errorf("unexpected Feishu endpoint %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			cfg := testConfig(t, server.URL, "http://127.0.0.1:1")
			var err error
			db, err = store.Open(cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			liveDB.Store(db)
			defer func() { _ = db.Close() }()
			logs := &bytes.Buffer{}
			a := &App{Store: db, Config: &cfg, Logger: slog.New(slog.NewTextHandler(logs, nil))}
			setClient := func() {
				httpClient := server.Client()
				if tc.card == timeout || tc.text == timeout {
					httpClient = &http.Client{Timeout: 250 * time.Millisecond}
				}
				a.Bots = map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
					AppID: "cli_test", AppSecret: "private-app-secret", Domain: server.URL, HTTPClient: httpClient,
				})}
			}
			setClient()
			ctx := t.Context()
			if _, err := db.ReserveExternalBinding(ctx, store.Binding{
				IssueKey: issue, Bot: testBotName, ChatID: testChatID,
			}, store.Outbox{Key: "root:239", Payload: []byte(`{"text":"Topic"}`)}); err != nil {
				t.Fatal(err)
			}
			if err := db.CompleteOutbox(ctx, "root:239", root, "omt_original"); err != nil {
				t.Fatal(err)
			}
			p := store.OutboundPayload{
				Text: "核心🙂\n/approve\nhttps://github.com/owner/repo/pull/42", MentionOpenIDs: []string{id},
				AttentionDelivery: tc.initial,
			}
			if !tc.legacy {
				p.AttentionCard = &store.AttentionCard{Phase: "ready_to_merge", Core: "**核心**", Instructions: "/approve", Link: "https://github.com/owner/repo/pull/42"}
				if tc.invalid {
					p.AttentionCard.Phase = "invalid"
				}
			}
			payload, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if queued, err := db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
				IssueKey: issue, Payload: payload}); err != nil || !queued {
				t.Fatalf("enqueue: queued=%v err=%v", queued, err)
			}
			const privateTriggerCause = "private-attention-persistence-cause"
			if tc.failPersist != "" {
				rawDB, err := sql.Open("sqlite", cfg.Database)
				if err != nil {
					t.Fatal(err)
				}
				defer rawDB.Close()
				when := "NEW.status = 'sent'"
				if tc.failPersist == "throttle" {
					when = "json_extract(CAST(NEW.payload AS TEXT), '$.attention_not_before_ms') > 0"
				}
				if _, err := rawDB.ExecContext(ctx, "CREATE TRIGGER attention_persist_failure BEFORE UPDATE ON outbox WHEN "+when+
					" BEGIN SELECT RAISE(ABORT, '"+privateTriggerCause+"'); END"); err != nil {
					t.Fatal(err)
				}
			}
			readState := func(status string) (store.Outbox, store.OutboundPayload) {
				t.Helper()
				item, err := db.OutboxItem(ctx, key)
				var persisted store.OutboundPayload
				if err != nil || item.Status != status || json.Unmarshal(item.Payload, &persisted) != nil {
					t.Fatalf("outbox status=%q want=%q err=%v", item.Status, status, err)
				}
				return item, persisted
			}
			start := time.Now()
			if err := a.pollOutbox(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.failFirstAuth {
				item, err := db.OutboxItem(ctx, key)
				var persisted store.OutboundPayload
				if err != nil || item.Status != store.OutboxPending || json.Unmarshal(item.Payload, &persisted) != nil ||
					persisted.AttentionDelivery != tc.initial {
					t.Fatalf("predispatch auth failure changed mode or status: %s, %v", item.Status, err)
				}
			}
			var retryAt time.Time
			if tc.wantDelay > 0 {
				item, deferred := readState(store.OutboxPending)
				retryAt = time.UnixMilli(deferred.AttentionNotBeforeMS)
				if deferred.AttentionDelivery != tc.wantPending || item.MessageID != "" ||
					retryAt.Before(start.Add(tc.wantDelay)) || retryAt.After(time.Now().Add(tc.wantDelay+time.Millisecond)) {
					t.Fatalf("invalid throttle reconciliation: status=%s mode=%q receipt=%q retryAt=%s", item.Status, deferred.AttentionDelivery, item.MessageID, retryAt)
				}
				mu.Lock()
				firstWrites := append([]string(nil), writes...)
				mu.Unlock()
				if want := tc.wantWrites[:len(tc.wantWrites)-1]; !reflect.DeepEqual(firstWrites, want) {
					t.Fatalf("first poll writes=%v want=%v", firstWrites, want)
				}
			}
			if tc.failPersist != "" {
				item, checked := readState(store.OutboxPending)
				if checked.AttentionDelivery != tc.wantCheckpoint || checked.AttentionNotBeforeMS != 0 || item.MessageID != "" {
					t.Fatalf("failed persistence lost checkpoint or stored a receipt: %+v, %+v", item, checked)
				}
			}
			// Restart the sender and reopen the durable database before polling
			// again. Ambiguous rows must survive without another HTTP write.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = store.Open(cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			a.Store = db
			liveDB.Store(db)
			setClient()
			if err := a.pollOutbox(ctx); err != nil {
				t.Fatal(err)
			}
			if !retryAt.IsZero() {
				_, deferred := readState(store.OutboxPending)
				if deferred.AttentionNotBeforeMS != retryAt.UnixMilli() || deferred.AttentionDelivery != tc.wantPending {
					t.Fatalf("early poll changed deferred delivery: %+v", deferred)
				}
				// The integration store uses wall time. Store tests cover the
				// exact boundary with an injected clock.
				<-time.After(time.Until(retryAt))
				if err := a.pollOutbox(ctx); err != nil {
					t.Fatal(err)
				}
			}
			item, final := readState(tc.wantStatus)
			if tc.wantCheckpoint.Dispatching() && final.AttentionDelivery != tc.wantCheckpoint {
				t.Fatalf("checkpoint changed: got %q, want %q", final.AttentionDelivery, tc.wantCheckpoint)
			}
			if (item.MessageID == "om_attention_reply") != (tc.wantStatus == store.OutboxSent) {
				t.Fatalf("unexpected receipt %q in status %s", item.MessageID, item.Status)
			}
			binding, err := db.BindingByIssue(ctx, issue)
			if err != nil || binding.RootMessageID != root || binding.ThreadID != "omt_original" {
				t.Fatalf("topic binding changed: %+v err=%v", binding, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(writes, tc.wantWrites) {
				t.Fatalf("writes=%v want=%v", writes, tc.wantWrites)
			}
			for i := range uuid {
				for j := range i {
					if (uuid[i] == uuid[j]) != (writes[i] == writes[j]) {
						t.Fatal("incorrect UUID scope for repeated delivery or distinct card fallback")
					}
				}
			}
			output := logs.String()
			if !strings.Contains(output, tc.wantLog) || strings.Contains(output, token) ||
				strings.Contains(output, raw) || strings.Contains(output, privateTriggerCause) || strings.Contains(output, server.URL) || strings.Contains(output, "private-app-secret") {
				t.Fatalf("delivery log is missing its redacted cause or leaked private data: %s", output)
			}
		})
	}
}

// TestRootAttentionOutboxHTTP exercises unbound-issue root attention
// delivery over real SQLite and a loopback Feishu: the root row creates the
// issue topic itself through the chat locator (receive_id_type=chat_id,
// never reply_in_thread), the acknowledged receipt is atomically bound by
// CompleteOutbox with the missing-thread-id fallback, a refused card falls
// back to text under a separate UUID, confirmed throttles schedule exactly
// one same-UUID retry across a sender restart (the cooled-down root row is
// filtered before LIMIT), and ambiguous, being-sent, malformed and durable
// write-error outcomes park the row across restarts without another write.
// The bound-topic reply paths, timeouts, torn bodies and legacy text
// re-plays stay covered by TestAttentionOutboxHTTP.
func TestRootAttentionOutboxHTTP(t *testing.T) {
	const (
		refusal   = 400
		ambiguous = 502
		malformed = -2
		success   = 200
		mention   = "ou_0123456789abcdef0123456789abcdef"
	)
	for _, tc := range []struct {
		name               string
		phase              string
		legacy             bool
		card, text         int
		cardCode, textCode int
		reset              string
		noThread           bool
		wantDelay          time.Duration
		wantPending        store.AttentionDelivery
		failPersist        string
		wantCheckpoint     store.AttentionDelivery
		initial            store.AttentionDelivery
		wantStatus         string
		wantWrites         []string
		wantLog            string
		wantReceipt        string
		wantBindRoot       string
		wantBindThread     string
	}{
		{name: "needs_input card creates the topic", phase: "needs_input", card: success,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive"}, wantReceipt: "om_attention_root",
			wantBindRoot: "om_attention_root", wantBindThread: "omt_attention_root"},
		{name: "ready_to_merge card creates the topic", phase: "ready_to_merge", card: success,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive"}, wantReceipt: "om_attention_root",
			wantBindRoot: "om_attention_root", wantBindThread: "omt_attention_root"},
		{name: "reconcile_required card creates the topic", phase: "reconcile_required", card: success,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive"}, wantReceipt: "om_attention_root",
			wantBindRoot: "om_attention_root", wantBindThread: "omt_attention_root"},
		{name: "missing topic id falls back to the message id", phase: "needs_input", card: success, noThread: true,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive"}, wantReceipt: "om_attention_root",
			wantBindRoot: "om_attention_root", wantBindThread: "om_attention_root"},
		{name: "legacy text creates the topic", legacy: true,
			wantStatus: store.OutboxSent, wantWrites: []string{"text"}, wantReceipt: "om_attention_text",
			wantBindRoot: "om_attention_text", wantBindThread: "omt_attention_text"},
		{name: "direct text fallback creates the topic", phase: "needs_input", initial: store.AttentionTextPending, text: success,
			wantStatus: store.OutboxSent, wantWrites: []string{"text"}, wantReceipt: "om_attention_text",
			wantBindRoot: "om_attention_text", wantBindThread: "omt_attention_text"},
		{name: "refused card falls back to text with its own uuid", phase: "needs_input", card: refusal, text: success,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive", "text"}, wantReceipt: "om_attention_text",
			wantBindRoot: "om_attention_text", wantBindThread: "omt_attention_text", wantLog: "status=400"},
		{name: "card operation throttle retries with the same uuid", phase: "needs_input", card: refusal, cardCode: 230020,
			wantDelay: 2 * time.Second, wantPending: store.AttentionCardPending,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive", "interactive"}, wantReceipt: "om_attention_root",
			wantBindRoot: "om_attention_root", wantBindThread: "omt_attention_root", wantLog: "status=400 code=230020"},
		{name: "text gateway throttle retries with the same uuid", phase: "needs_input", card: refusal, text: 429, textCode: 99991400, reset: "3",
			wantDelay: 3 * time.Second, wantPending: store.AttentionTextPending,
			wantStatus: store.OutboxSent, wantWrites: []string{"interactive", "text", "text"}, wantReceipt: "om_attention_text",
			wantBindRoot: "om_attention_text", wantBindThread: "omt_attention_text", wantLog: "status=429 code=99991400"},
		{name: "ambiguous card parks across restart", phase: "needs_input", card: ambiguous,
			wantStatus: store.OutboxParked, wantWrites: []string{"interactive"},
			wantCheckpoint: store.AttentionCardDispatching, wantLog: "status=502"},
		{name: "card still being sent parks", phase: "needs_input", card: refusal, cardCode: 230049,
			wantStatus: store.OutboxParked, wantWrites: []string{"interactive"},
			wantCheckpoint: store.AttentionCardDispatching, wantLog: "status=400 code=230049"},
		{name: "malformed card acknowledgement parks", phase: "needs_input", card: malformed,
			wantStatus: store.OutboxParked, wantWrites: []string{"interactive"},
			wantCheckpoint: store.AttentionCardDispatching, wantLog: "missing card message id"},
		{name: "ambiguous text parks across restart", phase: "needs_input", card: refusal, text: ambiguous,
			wantStatus: store.OutboxParked, wantWrites: []string{"interactive", "text"},
			wantCheckpoint: store.AttentionTextDispatching, wantLog: "status=502"},
		{name: "throttle write failure parks across restart", phase: "needs_input", card: refusal, cardCode: 230020, failPersist: "throttle",
			wantStatus: store.OutboxParked, wantWrites: []string{"interactive"},
			wantCheckpoint: store.AttentionCardDispatching, wantLog: "persist attention throttle failed"},
		{name: "binding write failure parks across restart", phase: "needs_input", card: success, failPersist: "receipt",
			wantStatus: store.OutboxParked, wantWrites: []string{"interactive"},
			wantCheckpoint: store.AttentionCardDispatching, wantLog: "complete attention delivery failed",
			wantBindRoot: "", wantBindThread: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				token = "private-root-tenant-token"
				raw   = "https://private.example/response?secret=private-root-body"
			)
			const issue = testRepo + "#239"
			phase := tc.phase
			if tc.legacy {
				phase = "legacy_text"
			}
			key := "notify:" + issue + ":" + phase + ":31"
			var mu sync.Mutex
			var writes, uuids []string
			var liveDB atomic.Pointer[store.Store]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/open-apis/auth/v3/tenant_access_token/internal":
					fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
				case "/open-apis/im/v1/messages":
					if r.Method != http.MethodPost || r.URL.Query().Get("receive_id_type") != "chat_id" ||
						r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("invalid root create request line or credential")
					}
					body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					if err != nil {
						t.Error(err)
						w.WriteHeader(500)
						return
					}
					var create struct {
						ReceiveID string `json:"receive_id"`
						MsgType   string `json:"msg_type"`
						Content   string `json:"content"`
						UUID      string `json:"uuid"`
					}
					if json.Unmarshal(body, &create) != nil || create.ReceiveID != testChatID || create.UUID == "" {
						t.Errorf("invalid root create body: %s", body)
					}
					if strings.Contains(string(body), "reply_in_thread") {
						t.Error("root create must never carry reply_in_thread")
					}
					item, err := liveDB.Load().OutboxItem(r.Context(), key)
					var payload store.OutboundPayload
					if err != nil || json.Unmarshal(item.Payload, &payload) != nil {
						t.Errorf("read checkpoint before Feishu response: %v", err)
					}
					mu.Lock()
					priorWrites := 0
					for _, previous := range writes {
						if previous == create.MsgType {
							priorWrites++
						}
					}
					writes = append(writes, create.MsgType)
					uuids = append(uuids, create.UUID)
					mu.Unlock()
					status, code := tc.card, tc.cardCode
					if status == 0 {
						status = success
					}
					switch create.MsgType {
					case "interactive":
						if payload.AttentionDelivery != store.AttentionCardDispatching ||
							!strings.Contains(create.Content, `"schema":"2.0"`) {
							t.Error("missing card checkpoint or wire content")
						}
					case "text":
						status, code = tc.text, tc.textCode
						if status == 0 {
							status = success
						}
						var content map[string]string
						if json.Unmarshal([]byte(create.Content), &content) != nil ||
							!strings.Contains(content["text"], "人工处理摘要") ||
							!strings.Contains(content["text"], `<at user_id="`+mention+`"></at>`) {
							t.Error("root text lost its summary or trusted mention")
						}
						if !tc.legacy && payload.AttentionDelivery != store.AttentionTextDispatching {
							t.Errorf("text checkpoint: got %q, want %q", payload.AttentionDelivery, store.AttentionTextDispatching)
						}
					default:
						t.Errorf("unexpected message type %q", create.MsgType)
					}
					if tc.wantDelay > 0 && code != 0 && priorWrites > 0 {
						status = success
					}
					if status == malformed {
						fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, raw)
						return
					}
					if status != success {
						if tc.reset != "" {
							w.Header().Set("x-ogw-ratelimit-reset", tc.reset)
						}
						if code == 0 {
							code = 230001
						}
						w.WriteHeader(status)
						fmt.Fprintf(w, `{"code":%d,"msg":%q}`, code, raw)
						return
					}
					if create.MsgType == "interactive" {
						if tc.noThread {
							// thread_id is optional on the official create receipt;
							// CompleteOutbox falls back to the message id.
							fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_attention_root"}}`)
							return
						}
						fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_attention_root","thread_id":"omt_attention_root"}}`)
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_attention_text","thread_id":"omt_attention_text"}}`)
				default:
					t.Errorf("unexpected Feishu endpoint %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			cfg := testConfig(t, server.URL, "http://127.0.0.1:1")
			db, err := store.Open(cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			liveDB.Store(db)
			defer func() { _ = db.Close() }()
			logs := &bytes.Buffer{}
			a := &App{Store: db, Config: &cfg, Logger: slog.New(slog.NewTextHandler(logs, nil))}
			a.Bots = map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
				AppID: "cli_test", AppSecret: "private-app-secret", Domain: server.URL, HTTPClient: server.Client(),
			})}
			ctx := t.Context()
			p := store.OutboundPayload{Text: "人工处理摘要", MentionOpenIDs: []string{mention}, AttentionDelivery: tc.initial}
			if !tc.legacy {
				p.AttentionCard = &store.AttentionCard{Phase: phase, Core: "处理摘要", Instructions: "/approve",
					Link: "https://github.com/owner/repo/pull/42"}
			}
			payload, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ReserveExternalBinding(ctx, store.Binding{IssueKey: issue, Bot: testBotName, ChatID: testChatID},
				store.Outbox{Key: key, Payload: payload}); err != nil {
				t.Fatal(err)
			}
			const privateTriggerCause = "private-root-persistence-cause"
			if tc.failPersist != "" {
				rawDB, err := sql.Open("sqlite", cfg.Database)
				if err != nil {
					t.Fatal(err)
				}
				defer rawDB.Close()
				stmt := "CREATE TRIGGER root_attention_persist_failure BEFORE UPDATE ON outbox" +
					" WHEN json_extract(CAST(NEW.payload AS TEXT), '$.attention_not_before_ms') > 0" +
					" BEGIN SELECT RAISE(ABORT, '" + privateTriggerCause + "'); END"
				if tc.failPersist == "receipt" {
					// Fail the atomic binding fill inside the same CompleteOutbox
					// transaction: the outbox sent receipt must roll back with it.
					stmt = "CREATE TRIGGER root_attention_persist_failure BEFORE UPDATE OF root_message_id ON thread_bindings" +
						" WHEN OLD.root_message_id = ''" +
						" BEGIN SELECT RAISE(ABORT, '" + privateTriggerCause + "'); END"
				}
				if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
			readState := func(status string) (store.Outbox, store.OutboundPayload) {
				t.Helper()
				item, err := db.OutboxItem(ctx, key)
				var persisted store.OutboundPayload
				if err != nil || item.Status != status || json.Unmarshal(item.Payload, &persisted) != nil {
					t.Fatalf("outbox status=%q want=%q err=%v", item.Status, status, err)
				}
				return item, persisted
			}
			start := time.Now()
			if err := a.pollOutbox(ctx); err != nil {
				t.Fatal(err)
			}
			var retryAt time.Time
			if tc.wantDelay > 0 {
				item, deferred := readState(store.OutboxPending)
				retryAt = time.UnixMilli(deferred.AttentionNotBeforeMS)
				if deferred.AttentionDelivery != tc.wantPending || item.MessageID != "" ||
					retryAt.Before(start.Add(tc.wantDelay)) || retryAt.After(time.Now().Add(tc.wantDelay+time.Millisecond)) {
					t.Fatalf("invalid root throttle reconciliation: status=%s mode=%q receipt=%q retryAt=%s",
						item.Status, deferred.AttentionDelivery, item.MessageID, retryAt)
				}
				mu.Lock()
				firstWrites := append([]string(nil), writes...)
				mu.Unlock()
				if want := tc.wantWrites[:len(tc.wantWrites)-1]; !reflect.DeepEqual(firstWrites, want) {
					t.Fatalf("first poll writes=%v want=%v", firstWrites, want)
				}
			}
			if tc.failPersist != "" {
				item, checked := readState(store.OutboxPending)
				if checked.AttentionDelivery != tc.wantCheckpoint || checked.AttentionNotBeforeMS != 0 || item.MessageID != "" {
					t.Fatalf("failed persistence lost checkpoint or stored a receipt: %+v, %+v", item, checked)
				}
				if binding, err := db.BindingByIssue(ctx, issue); err != nil || binding.RootMessageID != "" {
					t.Fatalf("failed persistence leaked a binding locator: %+v err=%v", binding, err)
				}
			}
			// Restart the sender and reopen the durable database before polling
			// again. Parked or throttled root rows must write nothing here.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = store.Open(cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			a.Store = db
			liveDB.Store(db)
			a.Bots = map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
				AppID: "cli_test", AppSecret: "private-app-secret", Domain: server.URL, HTTPClient: server.Client(),
			})}
			if err := a.pollOutbox(ctx); err != nil {
				t.Fatal(err)
			}
			if !retryAt.IsZero() {
				_, deferred := readState(store.OutboxPending)
				if deferred.AttentionNotBeforeMS != retryAt.UnixMilli() || deferred.AttentionDelivery != tc.wantPending {
					t.Fatalf("early poll changed the deferred root delivery: %+v", deferred)
				}
				// The integration store uses wall time. Store tests cover the
				// exact boundary with an injected clock.
				<-time.After(time.Until(retryAt))
				if err := a.pollOutbox(ctx); err != nil {
					t.Fatal(err)
				}
			}
			item, final := readState(tc.wantStatus)
			if tc.wantCheckpoint.Dispatching() && final.AttentionDelivery != tc.wantCheckpoint {
				t.Fatalf("checkpoint changed: got %q, want %q", final.AttentionDelivery, tc.wantCheckpoint)
			}
			if (item.MessageID != "") != (tc.wantStatus == store.OutboxSent) ||
				(tc.wantStatus == store.OutboxSent && item.MessageID != tc.wantReceipt) {
				t.Fatalf("unexpected receipt %q in status %s", item.MessageID, item.Status)
			}
			binding, err := db.BindingByIssue(ctx, issue)
			if err != nil || binding.RootMessageID != tc.wantBindRoot || binding.ThreadID != tc.wantBindThread {
				t.Fatalf("root binding: %+v want=(%q,%q) err=%v", binding, tc.wantBindRoot, tc.wantBindThread, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(writes, tc.wantWrites) {
				t.Fatalf("writes=%v want=%v", writes, tc.wantWrites)
			}
			for i := range uuids {
				for j := range i {
					if (uuids[i] == uuids[j]) != (writes[i] == writes[j]) {
						t.Fatal("incorrect UUID scope for repeated delivery or distinct card fallback")
					}
				}
			}
			output := logs.String()
			if !strings.Contains(output, tc.wantLog) || strings.Contains(output, token) ||
				strings.Contains(output, raw) || strings.Contains(output, privateTriggerCause) ||
				strings.Contains(output, server.URL) || strings.Contains(output, "private-app-secret") {
				t.Fatalf("delivery log is missing its redacted cause or leaked private data: %s", output)
			}
		})
	}
}

// TestRootAttentionReplyEligibility pins the binding handoff end to end:
// the acknowledged root create atomically fills the placeholder binding,
// and a follow-up attention row enqueued before that receipt (both rows
// carrying stale raw recipients) stays ineligible until the receipt, then
// becomes the sole eligible item scoped to the configured binding
// recipient and replies in-thread on the newly bound root without
// creating a second topic.
func TestRootAttentionReplyEligibility(t *testing.T) {
	const (
		token   = "private-root-tenant-token"
		mention = "ou_0123456789abcdef0123456789abcdef"
	)
	const issue = testRepo + "#239"
	key := "notify:" + issue + ":needs_input:31"
	var mu sync.Mutex
	var writes []string
	var liveDB atomic.Pointer[store.Store]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
		case "/open-apis/im/v1/messages":
			var create struct {
				ReceiveID string `json:"receive_id"`
				MsgType   string `json:"msg_type"`
				Content   string `json:"content"`
				UUID      string `json:"uuid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&create); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			if r.Method != http.MethodPost || r.URL.Query().Get("receive_id_type") != "chat_id" ||
				create.ReceiveID != testChatID || create.UUID == "" || create.MsgType != "interactive" {
				t.Error("invalid root create envelope")
			}
			item, err := liveDB.Load().OutboxItem(r.Context(), key)
			var payload store.OutboundPayload
			if err != nil || json.Unmarshal(item.Payload, &payload) != nil || payload.AttentionDelivery != store.AttentionCardDispatching {
				t.Errorf("missing card checkpoint before create receipt: %v", err)
			}
			mu.Lock()
			writes = append(writes, "create:"+create.MsgType)
			mu.Unlock()
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_attention_root","thread_id":"omt_attention_root"}}`)
		case "/open-apis/im/v1/messages/om_attention_root/reply":
			var reply struct {
				MsgType string `json:"msg_type"`
				Thread  bool   `json:"reply_in_thread"`
				UUID    string `json:"uuid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			if r.Method != http.MethodPost || !reply.Thread || reply.UUID == "" || reply.MsgType != "interactive" {
				t.Error("follow-up must reply in-thread on the bound root")
			}
			item, err := liveDB.Load().OutboxItem(r.Context(), key+":32")
			var payload store.OutboundPayload
			if err != nil || json.Unmarshal(item.Payload, &payload) != nil || payload.AttentionDelivery != store.AttentionCardDispatching {
				t.Errorf("missing follow-up checkpoint before reply receipt: %v", err)
			}
			mu.Lock()
			writes = append(writes, "reply:"+reply.MsgType)
			mu.Unlock()
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_attention_reply","root_id":"om_attention_root","thread_id":"omt_attention_root"}}`)
		default:
			t.Errorf("unexpected Feishu endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	cfg := testConfig(t, server.URL, "http://127.0.0.1:1")
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	liveDB.Store(db)
	defer func() { _ = db.Close() }()
	logs := &bytes.Buffer{}
	a := &App{Store: db, Config: &cfg, Logger: slog.New(slog.NewTextHandler(logs, nil))}
	a.Bots = map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
		AppID: "cli_test", AppSecret: "s", Domain: server.URL, HTTPClient: server.Client(),
	})}
	ctx := t.Context()
	card := store.AttentionCard{Phase: "needs_input", Core: "处理摘要"}
	payload, err := json.Marshal(store.OutboundPayload{Text: "人工处理摘要", MentionOpenIDs: []string{mention},
		AttentionCard: &card})
	if err != nil {
		t.Fatal(err)
	}
	// Both rows carry stale raw recipients: PendingOutbox must scope them
	// to the configured binding recipient before the route guard.
	if _, err := db.ReserveExternalBinding(ctx, store.Binding{IssueKey: issue, Bot: testBotName, ChatID: testChatID},
		store.Outbox{Key: key, Bot: "stale-bot", ChatID: "oc_stale", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	followUp, err := json.Marshal(store.OutboundPayload{Text: "再次提醒", AttentionCard: &card})
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := db.EnqueueOutbox(ctx, store.Outbox{Key: key + ":32", Bot: "stale-bot", ChatID: "oc_stale",
		IssueKey: issue, Payload: followUp}); err != nil || !queued {
		t.Fatalf("enqueue follow-up: queued=%v err=%v", queued, err)
	}
	// Before the receipt the child has no effective reply root: only the
	// root row is eligible, already scoped to the binding recipient.
	pending, err := db.PendingOutbox(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Key != key ||
		pending[0].Bot != testBotName || pending[0].ChatID != testChatID || pending[0].RootMessageID != "" {
		t.Fatalf("pre-receipt pending=%+v err=%v", pending, err)
	}
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	root, err := db.OutboxItem(ctx, key)
	if err != nil || root.Status != store.OutboxSent || root.MessageID != "om_attention_root" {
		t.Fatalf("root create: %+v err=%v", root, err)
	}
	if child, err := db.OutboxItem(ctx, key+":32"); err != nil || child.Status != store.OutboxPending {
		t.Fatalf("follow-up must stay pending before the receipt: %+v err=%v", child, err)
	}
	binding, err := db.BindingByIssue(ctx, issue)
	if err != nil || binding.RootMessageID != "om_attention_root" || binding.ThreadID != "omt_attention_root" {
		t.Fatalf("root binding: %+v err=%v", binding, err)
	}
	// The receipt makes the child the sole eligible item, now threaded on
	// the newly bound root and scoped to the binding recipient.
	pending, err = db.PendingOutbox(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Key != key+":32" ||
		pending[0].Bot != testBotName || pending[0].ChatID != testChatID ||
		pending[0].RootMessageID != "om_attention_root" {
		t.Fatalf("post-receipt pending=%+v err=%v", pending, err)
	}
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	sent, err := db.OutboxItem(ctx, key+":32")
	if err != nil || sent.Status != store.OutboxSent || sent.MessageID != "om_attention_reply" {
		t.Fatalf("follow-up reply: %+v err=%v", sent, err)
	}
	if binding, err := db.BindingByIssue(ctx, issue); err != nil ||
		binding.RootMessageID != "om_attention_root" || binding.ThreadID != "omt_attention_root" {
		t.Fatalf("follow-up reply must keep the root binding: %+v err=%v", binding, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(writes, []string{"create:interactive", "reply:interactive"}) {
		t.Fatalf("writes=%v", writes)
	}
}

// TestAttentionNoticeFreshnessGate covers the pre-dispatch freshness gate
// for attention replies in already bound topics (issue #440): a notice that
// a live detail read proves stale is cancelled locally — pending→sent under
// its semantic key with a blank receipt, never a deletion and never an
// uncertain remote effect — and the cancelled key keeps deduping a replayed
// re-enqueue. An indeterminate detail read never posts: the row stays
// pending with a bounded redacted cause, and the gate re-verifies on every
// later pass, including the restart after a crash between BeginOutbox
// (which stamps the attempt clock ahead of HTTP) and the dispatch
// checkpoint — eligibility keys on the non-dispatching checkpoint, not on
// the attempt clock. A fresh notice delivers exactly once, and root rows
// keep the external reservation flow untouched (never left unresolvable by
// an unanswerable check).
func TestAttentionNoticeFreshnessGate(t *testing.T) {
	const (
		token    = "private-gate-tenant-token"
		rawCause = "private-gate-daemon-explosion?token=secret"
	)
	const issue = testRepo + "#239"
	const noticeKey = "notify:" + issue + ":needs_input:41"
	var (
		mu     sync.Mutex
		writes []string
	)
	var liveDB atomic.Pointer[store.Store]
	var (
		runningDetail = `{"id":"t1","issue_key":"` + issue + `","repo":"` + testRepo + `","state":"running","revision":9,"issue_number":239}`
		freshDetail   = `{"id":"t1","issue_key":"` + issue + `","repo":"` + testRepo + `","state":"needs_input","revision":9,"issue_number":239,` +
			`"attention":{"id":41,"task_id":"t1","kind":"needs_input","revision":3,"status":"open"}}`
		supersededDetail = `{"id":"t1","issue_key":"` + issue + `","repo":"` + testRepo + `","state":"needs_input","revision":10,"issue_number":239,` +
			`"attention":{"id":42,"task_id":"t1","kind":"needs_input","revision":4,"status":"open"}}`
	)
	var detailBody atomic.Pointer[string]
	var detailDown atomic.Bool
	var taskReads atomic.Int32
	detailBody.Store(&runningDetail)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/tasks/t1" || r.Method != http.MethodGet {
			w.WriteHeader(404)
			return
		}
		taskReads.Add(1)
		if detailDown.Load() {
			w.WriteHeader(503)
			fmt.Fprintf(w, `{"error":{"message":%q}}`, rawCause)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, *detailBody.Load())
	}))
	defer daemon.Close()
	var feishuWrites atomic.Int32
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
		case "/open-apis/im/v1/messages":
			var create struct {
				ReceiveID string `json:"receive_id"`
				MsgType   string `json:"msg_type"`
				UUID      string `json:"uuid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&create); err != nil || create.UUID == "" ||
				create.MsgType != "text" || create.ReceiveID != testChatID ||
				r.URL.Query().Get("receive_id_type") != "chat_id" {
				t.Error("invalid gate root create envelope")
			}
			feishuWrites.Add(1)
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_gate_root","thread_id":"omt_gate"}}`)
		case "/open-apis/im/v1/messages/" + "om_gate_topic" + "/reply":
			var reply struct {
				MsgType string `json:"msg_type"`
				UUID    string `json:"uuid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&reply); err != nil || reply.UUID == "" || reply.MsgType != "text" {
				t.Error("invalid gate text reply envelope")
			}
			// The dispatch checkpoint must be journaled before the POST.
			if item, err := liveDB.Load().OutboxItem(r.Context(), noticeKey); err != nil {
				t.Errorf("gate row unreadable: %v", err)
			} else if item.Status != store.OutboxPending {
				t.Errorf("gate row left pending during dispatch: %s", item.Status)
			}
			feishuWrites.Add(1)
			mu.Lock()
			writes = append(writes, "text")
			mu.Unlock()
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_gate_reply","root_id":"om_gate_topic","thread_id":"omt_gate"}}`)
		default:
			t.Errorf("unexpected Feishu endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer feishuSrv.Close()
	resetWrites := func() { t.Helper(); feishuWrites.Store(0); taskReads.Store(0) }
	ctx := t.Context()

	newApp := func(t *testing.T, cfg config.Config, db *store.Store, logs *bytes.Buffer) *App {
		t.Helper()
		return &App{
			Store: db, Config: &cfg, Logger: slog.New(slog.NewTextHandler(logs, nil)),
			Bridge: &bridge.Service{
				Config: &cfg, Store: db, Logger: slog.New(slog.NewTextHandler(logs, nil)),
				Owners: map[string]*daemonclient.Client{testRepo: daemonclient.New(testNodeID, daemon.URL, "t", nil)},
			},
			Bots: map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
				AppID: "cli_test", AppSecret: "private-app-secret", Domain: feishuSrv.URL,
			})},
		}
	}
	enqueue := func(t *testing.T, db *store.Store, key string, root bool, delivery store.AttentionDelivery) {
		t.Helper()
		payload, err := json.Marshal(store.OutboundPayload{
			Text: "待办文本", MentionOpenIDs: []string{"ou_0123456789abcdef0123456789abcdef"},
			AttentionCard:     &store.AttentionCard{Phase: "needs_input", Core: "问题", Instructions: "请在此话题回复。"},
			AttentionDelivery: delivery,
		})
		if err != nil {
			t.Fatal(err)
		}
		if queued, err := db.EnqueueOutbox(ctx, store.Outbox{
			Key: key, Bot: testBotName, ChatID: testChatID, IssueKey: issue,
			RootMessageID: map[bool]string{true: "", false: "om_gate_topic"}[root],
			Root:          root, Payload: payload,
		}); err != nil || !queued {
			t.Fatalf("enqueue %s: queued=%v err=%v", key, queued, err)
		}
	}
	seedTopic := func(t *testing.T, db *store.Store) {
		t.Helper()
		if _, err := db.ReserveExternalBinding(t.Context(), store.Binding{
			IssueKey: issue, Bot: testBotName, ChatID: testChatID,
		}, store.Outbox{Key: "root:gate", Payload: []byte(`{"text":"Topic"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteOutbox(t.Context(), "root:gate", "om_gate_topic", "omt_gate"); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateBindingTask(t.Context(), issue, testNodeID, "t1"); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("stale notice cancels locally and keeps deduping", func(t *testing.T) {
		resetWrites()
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		liveDB.Store(db)
		seedTopic(t, db)
		enqueue(t, db, noticeKey, false, store.AttentionTextPending)
		logs := &bytes.Buffer{}
		a := newApp(t, cfg, db, logs)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("stale notice posted %d writes", got)
		}
		item, err := db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxSent || item.MessageID != "" {
			t.Fatalf("stale notice must cancel to sent with a blank receipt: %+v, %v", item, err)
		}
		if out := logs.String(); !strings.Contains(out, "cancelled before dispatch") ||
			strings.Contains(out, token) || strings.Contains(out, rawCause) || strings.Contains(out, "private-app-secret") {
			t.Fatalf("cancellation log lost its bounded cause or leaked private data: %s", out)
		}
		// The semantic key survives: a replayed re-enqueue stays deduped.
		payload, err := db.OutboxItem(ctx, noticeKey)
		if err != nil {
			t.Fatal(err)
		}
		payload.Payload = nil
		if queued, err := db.EnqueueOutbox(ctx, payload); err != nil || queued {
			t.Fatalf("cancelled key must keep deduping: queued=%v err=%v", queued, err)
		}
		// A second pass is inert: no writes, no re-evaluation.
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("cancelled notice re-posted: %d writes", got)
		}
	})

	t.Run("superseded attention cancels", func(t *testing.T) {
		resetWrites()
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		liveDB.Store(db)
		seedTopic(t, db)
		enqueue(t, db, noticeKey, false, store.AttentionTextPending)
		fresh := freshDetail
		detailBody.Store(&supersededDetail)
		defer detailBody.Store(&fresh)
		logs := &bytes.Buffer{}
		a := newApp(t, cfg, db, logs)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("superseded notice posted %d writes", got)
		}
		item, err := db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxSent || item.MessageID != "" {
			t.Fatalf("superseded notice must cancel: %+v, %v", item, err)
		}
	})

	t.Run("indeterminate read keeps pending until the answer, across a restart", func(t *testing.T) {
		resetWrites()
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		liveDB.Store(db)
		seedTopic(t, db)
		enqueue(t, db, noticeKey, false, store.AttentionTextPending)
		detailDown.Store(true)
		logs := &bytes.Buffer{}
		a := newApp(t, cfg, db, logs)
		// First pass: BeginOutbox stamps the attempt clock, then the gate
		// hits an indeterminate read and must NOT post.
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("indeterminate check posted %d writes", got)
		}
		item, err := db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxPending || item.FirstAttemptAt.IsZero() {
			t.Fatalf("row must stay pending with its attempt clock stamped: %+v, %v", item, err)
		}
		if out := logs.String(); !strings.Contains(out, "freshness check failed; kept pending") ||
			strings.Contains(out, rawCause) || strings.Contains(out, token) {
			t.Fatalf("undecided log lost its bounded redacted cause: %s", out)
		}
		// Simulate the restart after a crash between BeginOutbox and the
		// dispatch checkpoint: close and reopen the durable database. The
		// attempt clock is set, the checkpoint is still non-dispatching, so
		// the gate must re-verify instead of posting blindly.
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		liveDB.Store(db)
		feishuWrites.Store(0)
		// Still down: the restarted sender must still not post.
		a = newApp(t, cfg, db, logs)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("restarted indeterminate check posted %d writes", got)
		}
		// Recovery: the same live attention makes the notice deliverable.
		detailDown.Store(false)
		detailBody.Store(&freshDetail)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 1 {
			t.Fatalf("recovered notice wrote %d times, want exactly one", got)
		}
		item, err = db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxSent || item.MessageID != "om_gate_reply" {
			t.Fatalf("recovered notice must complete with its receipt: %+v, %v", item, err)
		}
	})

	t.Run("fresh notice delivers once", func(t *testing.T) {
		resetWrites()
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		liveDB.Store(db)
		seedTopic(t, db)
		enqueue(t, db, noticeKey, false, store.AttentionTextPending)
		detailBody.Store(&freshDetail)
		logs := &bytes.Buffer{}
		a := newApp(t, cfg, db, logs)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 1 {
			item, _ := db.OutboxItem(ctx, noticeKey)
			t.Fatalf("fresh notice wrote %d times, want exactly one (item=%+v logs=%s)", got, item, logs.String())
		}
	})

	t.Run("root rows keep the reservation flow without the gate", func(t *testing.T) {
		resetWrites()
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		liveDB.Store(db)
		const rootKey = "notify:" + issue + ":needs_input:77"
		// The real reservation flow enqueues the actual notice as the
		// topic-creating root row (stream.go externalRootOutbox).
		rootPayload, err := json.Marshal(store.OutboundPayload{
			Text: "待办文本", MentionOpenIDs: []string{"ou_0123456789abcdef0123456789abcdef"},
			AttentionCard:     &store.AttentionCard{Phase: "needs_input", Core: "问题"},
			AttentionDelivery: store.AttentionTextPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ReserveExternalBinding(ctx, store.Binding{
			IssueKey: issue, Bot: testBotName, ChatID: testChatID,
		}, store.Outbox{Key: rootKey, Bot: testBotName, ChatID: testChatID, IssueKey: issue, Payload: rootPayload}); err != nil {
			t.Fatal(err)
		}
		detailDown.Store(true) // an unanswerable check must never block a root row
		logs := &bytes.Buffer{}
		a := newApp(t, cfg, db, logs)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		item, err := db.OutboxItem(ctx, rootKey)
		if err != nil || item.Status != store.OutboxSent || item.MessageID == "" {
			t.Fatalf("root notice must deliver without the gate: %+v, %v logs=%s", item, err, logs.String())
		}
		binding, err := db.BindingByIssue(ctx, issue)
		if err != nil || binding.RootMessageID == "" {
			t.Fatalf("reserved root must stay resolvable: %+v, %v", binding, err)
		}
	})
}

// TestAttentionNoticeFreshnessGateTransientWaits proves the two lifecycle
// corrections to the gate (issue #440 follow-up): a non-waiting state with
// the exact notice attention still open (Lead reply → queued, SaveLeadWait
// restoring the same id) DEFERS the row instead of cancelling it, and the
// restored same-id wait is able to deliver exactly once; a terminal state
// with a stale open projection still cancels, because terminal tasks accept
// no further in-thread replies.
func TestAttentionNoticeFreshnessGateTransientWaits(t *testing.T) {
	const issue = testRepo + "#239"
	const noticeKey = "notify:" + issue + ":needs_input:41"
	var (
		mu     sync.Mutex
		writes []string
	)
	var liveDB atomic.Pointer[store.Store]
	var (
		freshDetail = `{"id":"t1","issue_key":"` + issue + `","repo":"` + testRepo + `","state":"needs_input","revision":9,"issue_number":239,` +
			`"attention":{"id":41,"task_id":"t1","kind":"needs_input","revision":3,"status":"open"}}`
		queuedSameAttention = `{"id":"t1","issue_key":"` + issue + `","repo":"` + testRepo + `","state":"queued","revision":10,"issue_number":239,` +
			`"attention":{"id":41,"task_id":"t1","kind":"needs_input","revision":3,"status":"open"}}`
		mergedOpenAttention = `{"id":"t1","issue_key":"` + issue + `","repo":"` + testRepo + `","state":"merged","revision":11,"issue_number":239,` +
			`"attention":{"id":41,"task_id":"t1","kind":"needs_input","revision":3,"status":"open"}}`
	)
	var detailBody atomic.Pointer[string]
	detailBody.Store(&queuedSameAttention)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/tasks/t1" || r.Method != http.MethodGet {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, *detailBody.Load())
	}))
	defer daemon.Close()
	var feishuWrites atomic.Int32
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":"private-wait-tenant-token","expire":7200}`)
		case "/open-apis/im/v1/messages/om_gate_topic/reply":
			feishuWrites.Add(1)
			mu.Lock()
			writes = append(writes, "text")
			mu.Unlock()
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_gate_reply","root_id":"om_gate_topic","thread_id":"omt_gate"}}`)
		default:
			t.Errorf("unexpected Feishu endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer feishuSrv.Close()
	ctx := t.Context()

	t.Run("deferred transient wait delivers once after the same-id restore", func(t *testing.T) {
		feishuWrites.Store(0)
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		liveDB.Store(db)
		if _, err := db.ReserveExternalBinding(ctx, store.Binding{
			IssueKey: issue, Bot: testBotName, ChatID: testChatID,
		}, store.Outbox{Key: "root:wait", Payload: []byte(`{"text":"Topic"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteOutbox(ctx, "root:wait", "om_gate_topic", "omt_gate"); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateBindingTask(ctx, issue, testNodeID, "t1"); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(store.OutboundPayload{
			Text: "待办文本", MentionOpenIDs: []string{"ou_0123456789abcdef0123456789abcdef"},
			AttentionCard:     &store.AttentionCard{Phase: "needs_input", Core: "问题", Instructions: "请在此话题回复。"},
			AttentionDelivery: store.AttentionTextPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		if queued, err := db.EnqueueOutbox(ctx, store.Outbox{
			Key: noticeKey, Bot: testBotName, ChatID: testChatID, IssueKey: issue,
			RootMessageID: "om_gate_topic", Payload: payload,
		}); err != nil || !queued {
			t.Fatalf("enqueue: queued=%v err=%v", queued, err)
		}
		logs := &bytes.Buffer{}
		a := &App{
			Store: db, Config: &cfg, Logger: slog.New(slog.NewTextHandler(logs, nil)),
			Bridge: &bridge.Service{
				Config: &cfg, Store: db, Logger: slog.New(slog.NewTextHandler(logs, nil)),
				Owners: map[string]*daemonclient.Client{testRepo: daemonclient.New(testNodeID, daemon.URL, "t", nil)},
			},
			Bots: map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
				AppID: "cli_test", AppSecret: "private-app-secret", Domain: feishuSrv.URL,
			})},
		}
		// Pass 1: the transient queued projection with the SAME attention id
		// must not cancel the row and must not post into the dialogue.
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("transient window posted %d writes", got)
		}
		item, err := db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxPending || item.MessageID != "" {
			t.Fatalf("deferred row must stay pending with a blank receipt: %+v, %v", item, err)
		}
		if out := logs.String(); !strings.Contains(out, "deferred while the task is not waiting") ||
			!strings.Contains(out, "state queued") {
			t.Fatalf("deferral log lost its cause: %s", out)
		}
		// The wait restores with the SAME attention id: the real notice
		// delivers exactly once.
		detailBody.Store(&freshDetail)
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 1 {
			t.Fatalf("restored wait wrote %d times, want exactly one", got)
		}
		item, err = db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxSent || item.MessageID != "om_gate_reply" {
			t.Fatalf("restored wait must complete with its receipt: %+v, %v", item, err)
		}
	})

	t.Run("terminal state with a projected open attention cancels", func(t *testing.T) {
		feishuWrites.Store(0)
		cfg := testConfig(t, feishuSrv.URL, daemon.URL)
		db, err := store.Open(cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		liveDB.Store(db)
		if _, err := db.ReserveExternalBinding(ctx, store.Binding{
			IssueKey: issue, Bot: testBotName, ChatID: testChatID,
		}, store.Outbox{Key: "root:term", Payload: []byte(`{"text":"Topic"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteOutbox(ctx, "root:term", "om_gate_topic", "omt_gate"); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateBindingTask(ctx, issue, testNodeID, "t1"); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(store.OutboundPayload{
			Text:              "待办文本",
			AttentionCard:     &store.AttentionCard{Phase: "needs_input", Core: "问题"},
			AttentionDelivery: store.AttentionTextPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		if queued, err := db.EnqueueOutbox(ctx, store.Outbox{
			Key: noticeKey, Bot: testBotName, ChatID: testChatID, IssueKey: issue,
			RootMessageID: "om_gate_topic", Payload: payload,
		}); err != nil || !queued {
			t.Fatalf("enqueue: queued=%v err=%v", queued, err)
		}
		detailBody.Store(&mergedOpenAttention)
		logs := &bytes.Buffer{}
		a := &App{
			Store: db, Config: &cfg, Logger: slog.New(slog.NewTextHandler(logs, nil)),
			Bridge: &bridge.Service{
				Config: &cfg, Store: db, Logger: slog.New(slog.NewTextHandler(logs, nil)),
				Owners: map[string]*daemonclient.Client{testRepo: daemonclient.New(testNodeID, daemon.URL, "t", nil)},
			},
			Bots: map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{
				AppID: "cli_test", AppSecret: "private-app-secret", Domain: feishuSrv.URL,
			})},
		}
		if err := a.pollOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		if got := feishuWrites.Load(); got != 0 {
			t.Fatalf("terminal projection posted %d writes", got)
		}
		item, err := db.OutboxItem(ctx, noticeKey)
		if err != nil || item.Status != store.OutboxSent || item.MessageID != "" {
			t.Fatalf("terminal projection must cancel with a blank receipt: %+v, %v", item, err)
		}
		if out := logs.String(); !strings.Contains(out, "terminal state") {
			t.Fatalf("cancellation log lost its cause: %s", out)
		}
	})
}
