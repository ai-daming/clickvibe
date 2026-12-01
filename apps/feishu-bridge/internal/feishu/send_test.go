package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// newMockFeishu spins a mock Feishu HTTP server serving the tenant token
// endpoint and the im/v1 message endpoints, recording every request.
type mockFeishu struct {
	srv          *httptest.Server
	createBodies atomic.Value // []byte
	replyBodies  atomic.Value // []byte

	createCount atomic.Int64
	replyCount  atomic.Int64
	failCode    atomic.Int64
}

func newMockFeishu(t *testing.T) *mockFeishu {
	t.Helper()
	m := &mockFeishu{}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-mock-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		m.createCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		m.createBodies.Store(body)
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			t.Errorf("create: missing receive_id_type=chat_id")
		}
		if r.Header.Get("Authorization") != "Bearer t-mock-token" {
			t.Errorf("create: bad auth header %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		if code := m.failCode.Load(); code != 0 {
			_, _ = io.WriteString(w, `{"code":`+jsonNumber(code)+`,"msg":"too many requests"}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"msg":"success","data":{"message_id":"om_new","root_id":"om_root","thread_id":"om_thr"}}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_root1/reply", func(w http.ResponseWriter, r *http.Request) {
		m.replyCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		m.replyBodies.Store(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"success","data":{"message_id":"om_reply","root_id":"om_root1","thread_id":"om_thr1"}}`)
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func newTestClient(base string, hc *http.Client) *Client {
	return New(Options{AppID: "cli_x", AppSecret: "sec", Domain: base, OpenID: "ou_bot", HTTPClient: hc})
}

func TestSendTextNewGroupMessage(t *testing.T) {
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	sent, err := c.SendText(context.Background(), "oc_g1", "", "你好，需求已建单", "notify:1:created")
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if sent.MessageID != "om_new" || sent.RootID != "om_root" || sent.ThreadID != "om_thr" {
		t.Fatalf("unexpected sent: %+v", sent)
	}
	var body map[string]any
	if err := json.Unmarshal(m.createBodies.Load().([]byte), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body["receive_id"] != "oc_g1" || body["msg_type"] != "text" {
		t.Fatalf("create body wrong: %v", body)
	}
	var content map[string]string
	_ = json.Unmarshal([]byte(body["content"].(string)), &content)
	if content["text"] != "你好，需求已建单" {
		t.Fatalf("content text wrong: %v", content)
	}
	if body["uuid"] != idempotencyUUID("notify:1:created") {
		t.Fatalf("uuid not derived from key: %v", body["uuid"])
	}
}

func TestSendTextReplyInThread(t *testing.T) {
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	sent, err := c.SendText(context.Background(), "oc_g1", "om_root1", "已记下", "reply:1")
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if sent.MessageID != "om_reply" || sent.RootID != "om_root1" {
		t.Fatalf("unexpected sent: %+v", sent)
	}
	var body map[string]any
	if err := json.Unmarshal(m.replyBodies.Load().([]byte), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body["reply_in_thread"] != true {
		t.Fatalf("reply_in_thread must be true: %v", body)
	}
	if body["uuid"] != idempotencyUUID("reply:1") {
		t.Fatalf("reply uuid wrong: %v", body["uuid"])
	}
}

func TestSendTextIdempotencyKeyStableAcrossReplay(t *testing.T) {
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	for i := 0; i < 2; i++ {
		if _, err := c.SendText(context.Background(), "oc_g1", "om_root1", "same", "notify:issue:state"); err != nil {
			t.Fatalf("SendText #%d: %v", i, err)
		}
	}
	var b1, b2 map[string]any
	if err := json.Unmarshal(m.replyBodies.Load().([]byte), &b2); err != nil {
		t.Fatalf("reply body: %v", err)
	}
	_ = b1
	// Same key on every replay: uuid identical (verified via builder; real
	// dedup happens server-side within 1 hour).
	uuid := idempotencyUUID("notify:issue:state")
	if b2["uuid"] != uuid || len(uuid) != 50 {
		t.Fatalf("uuid not stable: %v vs %q", b2["uuid"], uuid)
	}
}

func TestSendTextRequiresKeyAndChat(t *testing.T) {
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())
	if _, err := c.SendText(context.Background(), "oc", "", "x", ""); err == nil {
		t.Fatal("empty key must error")
	}
	if _, err := c.SendText(context.Background(), "", "", "x", "k"); err == nil {
		t.Fatal("empty chat must error")
	}
	if m.createCount.Load() != 0 {
		t.Fatal("no requests should have been made")
	}
}

func TestSendTextSemanticErrorNeverClaimsSuccess(t *testing.T) {
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())
	m.failCode.Store(99991668)

	if _, err := c.SendText(context.Background(), "oc_g1", "", "hi", "k1"); err == nil {
		t.Fatal("code!=0 must be an error")
	}
	if m.createCount.Load() != 1 {
		t.Fatal("request should have hit the mock server")
	}
}

func TestReact(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody []byte
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("/open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"success","data":{}}`)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())
	if err := c.React(context.Background(), "om_1", "THUMBSUP"); err != nil {
		t.Fatalf("React: %v", err)
	}
	if gotPath == "" || gotAuth != "Bearer t-mock-token" {
		t.Fatalf("reaction request not issued: path=%q auth=%q", gotPath, gotAuth)
	}
	var body map[string]any
	_ = json.Unmarshal(gotBody, &body)
	rt, _ := body["reaction_type"].(map[string]any)
	if rt == nil || rt["emoji_type"] != "THUMBSUP" {
		t.Fatalf("emoji body wrong: %v", body)
	}
	if err := c.React(context.Background(), "", "OK"); err == nil {
		t.Fatal("empty message id must error")
	}
	if err := c.React(context.Background(), "om_1", ""); err == nil {
		t.Fatal("empty emoji must error")
	}
}

func TestSendTextWithMentionsEscapesForgeryAndKeepsTrustedTarget(t *testing.T) {
	trustedID := "ou_" + strings.Repeat("a", 32)
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	// Untrusted text carries forged at-markup; only the explicitly trusted
	// open_id may become a real mention.
	text := `请 <at user_id="ou_evil_xxxxxxxxxxxxxxxxxxxxxxxx">.review</at>`
	_, err := c.SendTextWithMentions(context.Background(), "oc_g1", "", text, "k-mentions",
		[]string{trustedID, "not-an-open-id", trustedID})
	if err != nil {
		t.Fatalf("SendTextWithMentions: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(m.createBodies.Load().([]byte), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	var content map[string]string
	_ = json.Unmarshal([]byte(body["content"].(string)), &content)
	full := content["text"]
	if strings.Contains(full, "<at user_id=\"ou_evil") {
		t.Fatalf("forged at markup not escaped: %q", full)
	}
	if !strings.Contains(full, "＜at user_id=") {
		t.Fatalf("forged markup should be visibly escaped: %q", full)
	}
	if !strings.Contains(full, fmt.Sprintf(`
<at user_id=%q></at>`, trustedID)) {
		t.Fatalf("trusted mention target missing: %q", full)
	}
	if strings.Count(full, trustedID) != 1 {
		t.Fatalf("duplicate trusted mention not deduped: %q", full)
	}
}

func TestSendTextClipsOnRuneBoundaryPreservingTailAndMentions(t *testing.T) {
	trustedID := "ou_" + strings.Repeat("b", 32)
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	long := strings.Repeat("状", maxOutgoingRunes) + "\n详情见 https://github.com/acme/app/issues/123"
	sent, err := c.SendTextWithMentions(context.Background(), "oc_g1", "", long, "k-clip",
		[]string{trustedID})
	if err != nil {
		t.Fatalf("SendTextWithMentions: %v", err)
	}
	if sent.MessageID == "" {
		t.Fatal("no message id")
	}
	var body map[string]any
	_ = json.Unmarshal(m.createBodies.Load().([]byte), &body)
	var content map[string]string
	_ = json.Unmarshal([]byte(body["content"].(string)), &content)
	full := content["text"]
	if n := len([]rune(full)); n > maxOutgoingRunes {
		t.Fatalf("clipped text exceeds limit: %d runes", n)
	}
	if !strings.Contains(full, "https://github.com/acme/app/issues/123") {
		t.Fatalf("issue URL tail must be preserved on clip: %q", full[len(full)-200:])
	}
	if !strings.Contains(full, fmt.Sprintf(`<at user_id=%q></at>`, trustedID)) {
		t.Fatal("trusted mention must survive clipping")
	}
	// Short multi-byte text: clipping must never split a rune.
	short2 := strings.Repeat("汉", maxOutgoingRunes)
	if _, err := c.SendTextWithMentions(context.Background(), "oc_g1", "", short2, "k-clip2", nil); err != nil {
		t.Fatalf("SendTextWithMentions clip2: %v", err)
	}
	_ = json.Unmarshal(m.createBodies.Load().([]byte), &body)
	_ = json.Unmarshal([]byte(body["content"].(string)), &content)
	if r := []rune(content["text"]); len(r) > maxOutgoingRunes {
		t.Fatalf("clip exceeds limit: %d", len(r))
	} else if len(r) == maxOutgoingRunes && content["text"] != short2[:len(content["text"])] {
		// rune boundary sanity: reconstructed prefix must be valid
		t.Fatal("rune boundary broken")
	}
}

func TestClipOutgoingUnit(t *testing.T) {
	// Fits: unchanged.
	if got := clipOutgoing("hello", 0); got != "hello" {
		t.Fatalf("short text changed: %q", got)
	}
	// Overflow without URL: head kept, ellipsis appended.
	long := strings.Repeat("字", maxOutgoingRunes+50)
	got := clipOutgoing(long, 0)
	if len([]rune(got)) > maxOutgoingRunes || !strings.HasSuffix(got, "…") {
		t.Fatalf("clip wrong: %d runes suffix ok=%v", len([]rune(got)), strings.HasSuffix(got, "…"))
	}
	// Overflow with trailing URL: URL preserved as tail.
	withURL := strings.Repeat("字", maxOutgoingRunes+50) + " https://github.com/o/r/pull/9"
	got = clipOutgoing(withURL, 0)
	if !strings.HasSuffix(got, "https://github.com/o/r/pull/9") {
		t.Fatalf("URL tail lost: %q", got[len(got)-100:])
	}
	if len([]rune(got)) > maxOutgoingRunes {
		t.Fatalf("clip exceeds budget: %d", len([]rune(got)))
	}
}
