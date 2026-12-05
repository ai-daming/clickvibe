package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSendAttentionCreateExchange pins the unbound-issue create path: one
// strict gated POST on the root create endpoint (receive_id_type=chat_id)
// carrying receive_id, msg_type, content and the stable idempotency UUID,
// never reply_in_thread — the official create receipt's message_id is the
// new root itself and thread_id the optional topic id. The reply-path
// acknowledgement classification (throttles, card refusals, ambiguous
// results) is shared unchanged, so the same boundaries apply: a confirmed
// throttle schedules exactly one later attempt with the same UUID, while
// ambiguous results never write twice.
func TestSendAttentionCreateExchange(t *testing.T) {
	const (
		chatID = "oc_root_chat"
		token  = "t-attention-create"
		key    = "notify:octo/demo#239:needs_input:31"
	)
	type createRecord struct{ uuid, msgType string }
	for _, tc := range []struct {
		name          string
		card, invalid bool
		gateErr       bool
		ack           func(call int) (int, string)
		wantPosts     int
		wantMsgType   string
		wantReceipt   SentMessage
		wantRefused   bool
		wantThrottle  time.Duration
		wantErr       string
	}{
		{name: "text create", wantPosts: 1, wantMsgType: "text",
			ack: func(int) (int, string) {
				return http.StatusOK, `{"code":0,"data":{"message_id":"om_root_new","thread_id":"omt_new"}}`
			},
			wantReceipt: SentMessage{MessageID: "om_root_new", ThreadID: "omt_new"}},
		{name: "card create", card: true, wantPosts: 1, wantMsgType: "interactive",
			ack: func(int) (int, string) {
				return http.StatusOK, `{"code":0,"data":{"message_id":"om_root_new","thread_id":"omt_new"}}`
			},
			wantReceipt: SentMessage{MessageID: "om_root_new", ThreadID: "omt_new"}},
		{name: "create receipt without topic id", card: true, wantPosts: 1, wantMsgType: "interactive",
			ack:         func(int) (int, string) { return http.StatusOK, `{"code":0,"data":{"message_id":"om_root_new"}}` },
			wantReceipt: SentMessage{MessageID: "om_root_new"}},
		{name: "explicit card refusal stays single write", card: true, wantPosts: 1, wantMsgType: "interactive", wantRefused: true,
			ack: func(int) (int, string) { return http.StatusBadRequest, `{"code":230001,"msg":"private"}` }},
		{name: "throttle retries once with the same uuid", card: true, wantPosts: 2, wantMsgType: "interactive", wantThrottle: 7 * time.Second,
			ack: func(call int) (int, string) {
				if call == 0 {
					return http.StatusTooManyRequests, `{"code":99991400,"msg":"private"}`
				}
				return http.StatusOK, `{"code":0,"data":{"message_id":"om_root_new","thread_id":"omt_new"}}`
			},
			wantReceipt: SentMessage{MessageID: "om_root_new", ThreadID: "omt_new"}},
		{name: "ambiguous result never writes twice", wantPosts: 1, wantMsgType: "text", wantErr: "not confirmed status=502",
			ack: func(int) (int, string) { return http.StatusBadGateway, `{"code":99991679,"msg":"private"}` }},
		{name: "invalid card sends nothing", card: true, invalid: true, wantPosts: 0},
		{name: "gate failure sends nothing", card: true, gateErr: true, wantPosts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posts []createRecord
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case tokenPath:
					fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
				case "/open-apis/im/v1/messages":
					if r.Method != http.MethodPost || r.URL.Query().Get("receive_id_type") != "chat_id" ||
						r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("invalid create request line or credential")
					}
					raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					if err != nil {
						t.Error(err)
						return
					}
					var body struct {
						ReceiveID string `json:"receive_id"`
						MsgType   string `json:"msg_type"`
						Content   string `json:"content"`
						UUID      string `json:"uuid"`
					}
					if json.Unmarshal(raw, &body) != nil || body.ReceiveID != chatID || body.UUID == "" {
						t.Errorf("invalid create body: %s", raw)
					}
					if strings.Contains(string(raw), "reply_in_thread") {
						t.Error("create must never carry reply_in_thread")
					}
					mu.Lock()
					call := calls
					calls++
					posts = append(posts, createRecord{body.UUID, body.MsgType})
					mu.Unlock()
					status, payload := tc.ack(call)
					if status == http.StatusTooManyRequests {
						w.Header().Set("x-ogw-ratelimit-reset", "7")
					}
					respondJSON(w, status, payload)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			client := New(Options{AppID: "cli_test", AppSecret: "s", Domain: srv.URL, HTTPClient: srv.Client()})
			gates := 0
			gate := func(context.Context) error {
				gates++
				if tc.gateErr {
					return errors.New("blocked before dispatch")
				}
				return nil
			}
			send := func() (SentMessage, error) {
				if tc.card {
					phase := "needs_input"
					if tc.invalid {
						phase = "invalid"
					}
					return client.SendAttentionCard(context.Background(), chatID, key,
						AttentionCardContent{Phase: phase, Core: "核心摘要"}, nil, gate)
				}
				return client.SendAttentionText(context.Background(), chatID, key, "人工处理摘要", nil, gate)
			}
			sent, err := send()
			var throttled *AttentionReplyThrottled
			switch {
			case tc.invalid:
				if !errors.Is(err, ErrAttentionCardInvalid) {
					t.Fatalf("invalid phase: err=%v", err)
				}
			case tc.gateErr:
				if err == nil || gates != 1 {
					t.Fatalf("gate failure: err=%v gates=%d", err, gates)
				}
			case tc.wantThrottle > 0:
				if !errors.As(err, &throttled) || throttled.Delay != tc.wantThrottle || sent != (SentMessage{}) {
					t.Fatalf("throttle: sent=%+v err=%v", sent, err)
				}
				// The deferred later attempt reuses the same UUID so Feishu's
				// deduplication reconciles the throttled first write.
				sent, err = send()
				if err != nil {
					t.Fatalf("retry after throttle: %v", err)
				}
			case tc.wantRefused:
				if !errors.Is(err, ErrAttentionCardRefused) || sent != (SentMessage{}) {
					t.Fatalf("refusal: sent=%+v err=%v", sent, err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || sent != (SentMessage{}) {
					t.Fatalf("ambiguous: sent=%+v err=%v", sent, err)
				}
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), srv.URL) {
					t.Fatalf("unredacted error: %q", err)
				}
			default:
				if err != nil {
					t.Fatalf("create: %v", err)
				}
			}
			if err == nil && sent != tc.wantReceipt {
				t.Fatalf("receipt=%+v want=%+v", sent, tc.wantReceipt)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(posts) != tc.wantPosts {
				t.Fatalf("posts=%d want=%d", len(posts), tc.wantPosts)
			}
			for _, post := range posts {
				if post.msgType != tc.wantMsgType {
					t.Fatalf("msg_type=%q want=%q", post.msgType, tc.wantMsgType)
				}
				if post.uuid != idempotencyUUID(key) {
					t.Fatalf("uuid %q is not the stable key hash", post.uuid)
				}
			}
			switch {
			case tc.invalid:
				if gates != 0 {
					t.Fatalf("invalid card ran the gate %d times", gates)
				}
			case tc.gateErr:
				if gates != 1 {
					t.Fatalf("gate failure: gates=%d", gates)
				}
			default:
				if gates != len(posts) {
					t.Fatalf("gates=%d posts=%d: the gate must run exactly once per write", gates, len(posts))
				}
			}
		})
	}
}

func TestAttentionReplyClassification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, reset string
		truncated   bool
		delay       time.Duration
		cardRefused bool
	}{
		{name: "operation throttle", status: 400, body: `{"code":230020}`, delay: 2 * time.Second},
		{name: "gateway throttle", status: 429, body: `{"code":99991400,"msg":"private"}`, reset: "52", delay: 52 * time.Second},
		{name: "legacy gateway throttle", status: 400, body: `{"code":99991400}`, reset: "3", delay: 3 * time.Second},
		{name: "zero reset", status: 429, body: `{"code":99991400}`, reset: "0", delay: 2 * time.Second},
		{name: "invalid reset", status: 429, body: `{"code":99991400}`, reset: "private", delay: 2 * time.Second},
		{name: "huge reset", status: 429, body: `{"code":99991400}`, reset: "18446744073709551616", delay: time.Duration(1<<63 - 1)},
		{name: "being sent", status: 400, body: `{"code":230049}`},
		{name: "bare 429", status: 429, body: `{"msg":"private"}`, reset: "52"},
		{name: "wrong throttle status", status: 429, body: `{"code":230020}`},
		{name: "status 200 with throttle code", status: 200, body: `{"code":99991400}`},
		{name: "server error with throttle code", status: 502, body: `{"code":99991400}`, reset: "52"},
		{name: "timeout status with throttle code", status: 408, body: `{"code":230020}`, reset: "52"},
		{name: "server error with card code", status: 503, body: `{"code":230099}`},
		{name: "malformed", status: 400, body: `{"code":230020,"msg":"private"`},
		{name: "truncated", status: 429, body: `{"code":99991400}`, truncated: true},
		{name: "conflicting code", status: 400, body: `{"code":230049,"code":230020}`},
		{name: "wrong case code", status: 400, body: `{"Code":230020}`},
		{name: "string code", status: 400, body: `{"code":"230099"}`},
		{name: "unknown bad request", status: 400, body: `{"code":123,"msg":"private"}`},
		{name: "scope denied", status: 403, body: `{"code":99991672}`},
		{name: "unexpected refusal status", status: 404, body: `{"code":230099}`},
		{name: "invalid request", status: 400, body: `{"code":230001}`, cardRefused: true},
		{name: "content length", status: 400, body: `{"code":230025}`, cardRefused: true},
		{name: "card content", status: 400, body: `{"code":230099,"msg":"private"}`, cardRefused: true},
		{name: "semantic card refusal", status: 200, body: `{"code":230099}`, cardRefused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, card := range []bool{true, false} {
				client := new(Client)
				receipt, err := client.attentionReplyAck("attention test", exchangeResult{
					status: tc.status, body: []byte(tc.body), truncated: tc.truncated, rateLimitReset: tc.reset,
				}, card)
				var throttled *AttentionReplyThrottled
				if err == nil || receipt != (SentMessage{}) || errors.As(err, &throttled) != (tc.delay > 0) ||
					(throttled != nil && throttled.Delay != tc.delay) ||
					errors.Is(err, ErrAttentionCardRefused) != (card && tc.cardRefused) {
					t.Fatalf("card=%t receipt=%+v err=%v throttle=%+v", card, receipt, err, throttled)
				}
				if strings.Contains(err.Error(), "private") || strings.ContainsAny(err.Error(), "\r\n") {
					t.Fatalf("unredacted error: %q", err)
				}
			}
		})
	}
}
