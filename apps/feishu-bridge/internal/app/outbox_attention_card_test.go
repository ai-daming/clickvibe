package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestAttentionOutboxHTTP(t *testing.T) {
	const (
		refusal   = 400
		ambiguous = 502
		timeout   = -1
		malformed = -2
		success   = 200
	)
	for _, tc := range []struct {
		name            string
		card, text      int
		initial         store.AttentionDelivery
		invalid, legacy bool
		failFirstAuth   bool
		wantWrites      []string
		wantStatus      string
		wantLog         string
	}{
		{name: "card receipt", card: success, wantWrites: []string{"interactive"}, wantStatus: store.OutboxSent},
		{name: "HTTP refusal then text", card: refusal, text: success, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxSent, wantLog: "status=400"},
		{name: "local validation then text", invalid: true, text: success, wantWrites: []string{"text"}, wantStatus: store.OutboxSent, wantLog: "unsupported phase"},
		{name: "ambiguous card acknowledgement", card: ambiguous, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantLog: "status=502"},
		{name: "malformed card acknowledgement", card: malformed, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantLog: "missing card message id"},
		{name: "ambiguous card timeout", card: timeout, wantWrites: []string{"interactive"}, wantStatus: store.OutboxParked, wantLog: "timeout"},
		{name: "ambiguous fallback acknowledgement", card: refusal, text: ambiguous, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantLog: "status=502"},
		{name: "ambiguous fallback timeout", card: refusal, text: timeout, wantWrites: []string{"interactive", "text"}, wantStatus: store.OutboxParked, wantLog: "timeout"},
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
					writes = append(writes, reply.Type)
					uuid = append(uuid, reply.UUID)
					mu.Unlock()

					status := tc.card
					switch reply.Type {
					case "interactive":
						if payload.AttentionDelivery != store.AttentionCardDispatching ||
							!strings.Contains(reply.Content, `"schema":"2.0"`) {
							t.Error("missing card checkpoint or wire content")
						}
					case "text":
						status = tc.text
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
					if status == timeout {
						<-r.Context().Done()
						return
					}
					if status == malformed {
						fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, raw)
						return
					}
					if status != success {
						if status == 0 {
							status = 500
						}
						w.WriteHeader(status)
						fmt.Fprintf(w, `{"code":230001,"msg":%q}`, raw)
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
			item, err := db.OutboxItem(ctx, key)
			if err != nil || item.Status != tc.wantStatus {
				t.Fatalf("outbox status=%q want=%q err=%v", item.Status, tc.wantStatus, err)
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
			if len(uuid) == 2 && (uuid[0] == uuid[1]) != tc.legacy {
				t.Fatal("incorrect UUID scope for repeated text or distinct card fallback")
			}
			output := logs.String()
			if !strings.Contains(output, tc.wantLog) || strings.Contains(output, token) ||
				strings.Contains(output, raw) || strings.Contains(output, server.URL) || strings.Contains(output, "private-app-secret") {
				t.Fatalf("delivery log is missing its redacted cause or leaked private data: %s", output)
			}
		})
	}
}
