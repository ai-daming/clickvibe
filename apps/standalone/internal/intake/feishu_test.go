package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// ---- fake Feishu endpoints ----

type fsReplyReq struct {
	rootID string
	auth   string
	text   string
}

type fakeFeishu struct {
	mu        sync.Mutex
	replies   chan fsReplyReq
	failReply bool
	failToken bool
	secret    string
}

func newFakeFeishu(secret string) *fakeFeishu {
	return &fakeFeishu{replies: make(chan fsReplyReq, 32), secret: secret}
}

func (f *fakeFeishu) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		fail := f.failToken
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			fmt.Fprint(w, `{"code":99991663,"msg":"invalid app_secret, check app_secret field"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-fs-test","expire":3600}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		// The Feishu reply protocol double-encodes message.content: it is a
		// JSON string whose value is itself JSON ({"text":...}).
		var req struct {
			Content string `json:"content"`
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			t.Errorf("reply body: %v", err)
		}
		if uerr := json.Unmarshal(raw, &req); uerr != nil {
			t.Errorf("reply envelope: %v", uerr)
		}
		var obj struct {
			Text string `json:"text"`
		}
		if uerr := json.Unmarshal([]byte(req.Content), &obj); uerr != nil {
			t.Errorf("reply content: %v", uerr)
		}
		// The reply path is /open-apis/im/v1/messages/<root>/reply.
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		f.mu.Lock()
		fail := f.failReply
		f.mu.Unlock()
		if !fail {
			f.replies <- fsReplyReq{rootID: parts[4], auth: auth, text: obj.Text}
		}
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":99991672,"msg":"internal error from fake feishu"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_reply"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeFeishu) setFailReply(v bool) {
	f.mu.Lock()
	f.failReply = v
	f.mu.Unlock()
}

func (f *fakeFeishu) waitReply(t *testing.T) fsReplyReq {
	t.Helper()
	select {
	case req := <-f.replies:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Feishu reply")
		return fsReplyReq{}
	}
}

// ---- fixtures ----

type feishuTest struct {
	t      *testing.T
	desk   *mockDesk
	srv    *httptest.Server // intake handler under test
	feishu *fakeFeishu
	eng    *Engine
}

func newFeishuTest(t *testing.T, modelJSON string, mutate func(*mockDesk)) *feishuTest {
	t.Helper()
	ft := &feishuTest{t: t, desk: newMockDesk(), feishu: newFakeFeishu("fs-secret-xyz")}
	if mutate != nil {
		mutate(ft.desk)
	}
	cfg := Config{Model: draftScript(modelJSON), ModelTimeout: 10}
	cfg.Feishu = FeishuConfig{
		BaseURL:           ft.feishu.server(t).URL,
		AppID:             "cli_x",
		AppSecret:         ft.feishu.secret,
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a", "ou_b", "ou_app"},
		Approvers:         []string{"ou_app"},
	}
	// Build the engine and hub directly: the webhook under test must share
	// the exact engine instance the tests assert on, and hub.New returns a
	// middleware that must not be type-asserted.
	eng, err := newEngine(ft.desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ft.eng = eng
	hub := newFeishuHub(eng, cfg.Feishu)
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	ft.srv = httptest.NewServer(mux)
	t.Cleanup(ft.srv.Close)
	return ft
}

// postEvent sends one webhook body and returns the status code and payload.
func (ft *feishuTest) postEvent(body string) (int, []byte) {
	ft.t.Helper()
	res, err := http.Post(ft.srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
	if err != nil {
		ft.t.Fatalf("post webhook: %v", err)
	}
	defer res.Body.Close()
	buf := make([]byte, 8<<10)
	n, _ := res.Body.Read(buf)
	return res.StatusCode, buf[:n]
}

// fsMsgBody builds one im.message.receive_v1 webhook body. senderIDJSON is
// injected verbatim so tests can drop or malform the sender_id object.
func fsMsgBody(evtID, msgID, rootID, chatID, chatType, senderType, senderIDJSON, text string) string {
	content, _ := json.Marshal(map[string]string{"text": text})
	sender := fmt.Sprintf(`{"sender_id":%s,"sender_type":%q}`, senderIDJSON, senderType)
	// message.content is itself a JSON string (double-encoded), matching the
	// real Feishu protocol and the hub's Content string field.
	return fmt.Sprintf(`{"schema":"2.0","header":{"event_id":%q,"event_type":"im.message.receive_v1","token":"vtok-1","tenant_key":"tk"},
"event":{"sender":%s,"message":{"message_id":%q,"root_id":%q,"parent_id":"","chat_id":%q,"chat_type":%q,"message_type":"text","content":%q}}}`,
		evtID, sender, msgID, rootID, chatID, chatType, string(content))
}

const fsOIDA = `{"open_id":"ou_a"}`
const fsOIDB = `{"open_id":"ou_b"}`
const fsOIDApp = `{"open_id":"ou_app"}`

// ---- challenge and token rejection ----

func TestFeishuChallengeAndToken(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	// Correct token echoes the challenge.
	res, raw := ft.postEvent(`{"type":"url_verification","token":"vtok-1","challenge":"ch-9"}`)
	if res != 200 || !strings.Contains(string(raw), `"challenge":"ch-9"`) {
		t.Fatalf("challenge: %d %s", res, raw)
	}
	// Empty or wrong token is rejected.
	res, _ = ft.postEvent(`{"type":"url_verification","token":"","challenge":"ch"}`)
	if res != http.StatusForbidden {
		t.Fatalf("empty token must 403, got %d", res)
	}
	res, _ = ft.postEvent(`{"type":"url_verification","token":"nope","challenge":"ch"}`)
	if res != http.StatusForbidden {
		t.Fatalf("wrong token must 403, got %d", res)
	}
	// Event envelope with a wrong verification token is rejected.
	res, _ = ft.postEvent(strings.Replace(fsMsgBody("e1", "om1", "", "oc1", "p2p", "user", fsOIDA, "你好"), `"token":"vtok-1"`, `"token":"bad"`, 1))
	if res != http.StatusForbidden {
		t.Fatalf("event token must 403, got %d", res)
	}
}

// ---- malformed fields never panic and never act ----

func TestFeishuMalformedFields(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	cases := map[string]string{
		"missing message":  `{"schema":"2.0","header":{"event_id":"e","event_type":"im.message.receive_v1","token":"vtok-1"},"event":{"sender":{"sender_type":"user"}}}`,
		"missing sender":   `{"schema":"2.0","header":{"event_id":"e","event_type":"im.message.receive_v1","token":"vtok-1"},"event":{"message":{"message_id":"om","chat_id":"oc","chat_type":"p2p"}}}`,
		"nil sender_id":    fsMsgBody("e", "om", "", "oc", "p2p", "user", `null`, "hi"),
		"empty open_id":    fsMsgBody("e", "om", "", "oc", "p2p", "user", `{"open_id":""}`, "hi"),
		"non-user sender":  fsMsgBody("e", "om", "", "oc", "p2p", "app", fsOIDA, "hi"),
		"bad chat_type":    fsMsgBody("e", "om", "", "oc", "cron", "user", fsOIDA, "hi"),
		"empty message_id": fsMsgBody("e", "", "", "oc", "p2p", "user", fsOIDA, "hi"),
	}
	for name, body := range cases {
		res, raw := ft.postEvent(body)
		if res != 200 {
			t.Fatalf("%s: expected 200 ack, got %d %s", name, res, raw)
		}
	}
	// A user outside the whitelist is explicitly rejected.
	if res, _ := ft.postEvent(fsMsgBody("e", "om", "", "oc", "p2p", "user", `{"open_id":"ou_stranger"}`, "hi")); res != http.StatusForbidden {
		t.Fatalf("unauthorized user must 403, got %d", res)
	}
	ft.eng.mu.Lock()
	n := len(ft.eng.st.st.Convs)
	ft.eng.mu.Unlock()
	if n != 0 {
		t.Fatalf("malformed/unauthorized events must not create conversations, got %d", n)
	}
}

// ---- double dedup on event_id and message_id ----

func TestFeishuDedupEventAndMessage(t *testing.T) {
	ft := newFeishuTest(t, `目标分支？`, nil)
	body := fsMsgBody("evt-1", "om-1", "", "oc-d", "p2p", "user", fsOIDA, "需求A")
	if res, _ := ft.postEvent(body); res != 200 {
		t.Fatalf("first delivery: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "目标分支") {
		t.Fatalf("first reply: %q", req.text)
	}
	// Same event_id redelivered: deduped, no new processing.
	res, raw := ft.postEvent(body)
	if res != 200 || !strings.Contains(string(raw), `"dedup":true`) {
		t.Fatalf("event redelivery must dedup: %d %s", res, raw)
	}
	// Same message_id under a new event_id: deduped too.
	res, raw = ft.postEvent(strings.Replace(body, `"evt-1"`, `"evt-2"`, 1))
	if res != 200 || !strings.Contains(string(raw), `"dedup":true`) {
		t.Fatalf("message_id redelivery must dedup: %d %s", res, raw)
	}
	// A genuinely different message still goes through.
	if res, _ := ft.postEvent(fsMsgBody("evt-3", "om-2", "", "oc-d", "p2p", "user", fsOIDA, "需求B")); res != 200 {
		t.Fatalf("second message: %d", res)
	}
	ft.feishu.waitReply(t)
}

// ---- full queue: non-200 so the platform can retry, nothing silently lost ----

func TestFeishuQueueFullReturns503(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	// Build a hub with a one-slot queue that nobody drains.
	hub := &feishuHub{
		eng:     ft.eng,
		cfg:     ft.eng.cfg.Feishu,
		cli:     newFSClient(ft.eng.cfg.Feishu),
		queue:   make(chan fsJob, 1),
		secrets: []string{ft.eng.cfg.Feishu.AppSecret, ft.eng.cfg.Feishu.VerificationToken},
	}
	hub.queue <- fsJob{Chat: "oc-full", Root: "om-full", User: "ou_a", Who: fsIdentity("p2p", "oc-full", "om-full", "ou_a"), Kind: "p2p", MsgID: "om-full"}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	res, err := http.Post(srv.URL, "application/json", strings.NewReader(fsMsgBody("evt-q", "om-q", "", "oc-full", "p2p", "user", fsOIDA, "需求")))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("full queue must return 503 for retry, got %d", res.StatusCode)
	}
	// The 503 must not have consumed the event: nothing may be marked seen.
	ft.eng.mu.Lock()
	_, evtSeen := ft.eng.st.st.Events["evt-q"]
	_, midSeen := ft.eng.st.st.Events[fsDedupMid+"om-q"]
	ft.eng.mu.Unlock()
	if evtSeen || midSeen {
		t.Fatal("a 503 on a full queue must leave the event unmarked so the retry can enqueue")
	}
	// Free a slot, start the worker, and redeliver the same event: it must
	// now be accepted (200) and actually processed into a Feishu reply.
	<-hub.queue
	go hub.loop()
	res2, err := http.Post(srv.URL, "application/json", strings.NewReader(fsMsgBody("evt-q", "om-q", "", "oc-full", "p2p", "user", fsOIDA, "需求")))
	if err != nil {
		t.Fatalf("retry post: %v", err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != 200 {
		t.Fatalf("redelivery after freeing a slot must succeed, got %d", res2.StatusCode)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "？") {
		t.Fatalf("redelivered event must actually process and reply, got %q", req.text)
	}
}

// ---- real HTTP draft confirm round trip ----

func TestFeishuDraftConfirmHTTP(t *testing.T) {
	var createCalls int
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal\n- 修复"}`, func(d *mockDesk) {
		d.createHook = func() { createCalls++ }
	})
	if res, _ := ft.postEvent(fsMsgBody("evt-c1", "om-c1", "", "oc-c", "p2p", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if req.auth != "Bearer tok-fs-test" {
		t.Fatalf("reply auth %q", req.auth)
	}
	if req.rootID != "om-c1" {
		t.Fatalf("p2p reply must target the message itself, got %q", req.rootID)
	}
	if !strings.Contains(req.text, "修复登录超时") || !strings.Contains(req.text, "确认 v1") {
		t.Fatalf("draft reply missing draft or confirm hint: %q", req.text)
	}
	// Explicit-version confirm creates the issue via real desk.Create.
	if res, _ := ft.postEvent(fsMsgBody("evt-c2", "om-c2", "", "oc-c", "p2p", "user", fsOIDA, "确认 v1")); res != 200 {
		t.Fatalf("confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已建单") {
		t.Fatalf("confirm reply: %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.created) != 1 || ft.desk.created[0].Title != "修复登录超时" {
		t.Fatalf("create calls %d, created %+v", createCalls, ft.desk.created)
	}
	// Confirming the same version again never creates a second issue.
	if res, _ := ft.postEvent(fsMsgBody("evt-c3", "om-c3", "", "oc-c", "p2p", "user", fsOIDA, "确认 v1")); res != 200 {
		t.Fatalf("re-confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已建单") || createCalls != 1 {
		t.Fatalf("re-confirm must be idempotent: reply %q, creates %d", req.text, createCalls)
	}
	// Confirming without a version is refused and lists the versions.
	if res, _ := ft.postEvent(fsMsgBody("evt-c4", "om-c4", "", "oc-c", "p2p", "user", fsOIDA, "确认")); res != 200 {
		t.Fatalf("bare confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "v1") {
		t.Fatalf("bare confirm must name the available version: %q", req.text)
	}
}

// ---- long drafts are delivered completely in segments ----

func TestFeishuLongDraftSegments(t *testing.T) {
	long := strings.Repeat("正文字符", 1200) // 4800 runes, well beyond one segment
	ft := newFeishuTest(t, fmt.Sprintf(`{"title":"长草稿","body":%q}`, long), nil)
	if res, _ := ft.postEvent(fsMsgBody("evt-l1", "om-l1", "", "oc-l", "p2p", "user", fsOIDA, "写一个长需求")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	var joined strings.Builder
	segments := 0
	for {
		req := ft.feishu.waitReply(t)
		if len([]rune(req.text)) > fsMaxReply {
			t.Fatalf("segment exceeds reply budget: %d runes", len([]rune(req.text)))
		}
		// Strip the per-segment header (ends at 正文：\n) and, on the last
		// segment, the trailing confirm hint, so only draft body remains.
		_, body, ok := strings.Cut(req.text, "正文：\n")
		if !ok {
			t.Fatalf("segment missing draft header: %q", req.text)
		}
		if strings.Contains(req.text, "确认 v1") {
			var found bool
			body, found = strings.CutSuffix(body, "\n可以继续讨论，或直接说可以开工。要按预览原文建单，可回复「确认 v1」。")
			if !found {
				t.Fatal("final segment must offer natural discussion and exact-version confirmation")
			}
		}
		joined.WriteString(body)
		segments++
		if strings.Contains(req.text, "确认 v1") {
			break
		}
		if segments > 20 {
			t.Fatal("too many segments")
		}
	}
	if segments < 2 {
		t.Fatalf("long draft must split into >=2 segments, got %d", segments)
	}
	if joined.String() != long {
		t.Fatal("segments minus headers and hints must reassemble the exact full body")
	}
}

// ---- topic and user isolation ----

func TestFeishuTopicAndUserIsolation(t *testing.T) {
	ft := newFeishuTest(t, `{"title":"标题X","body":"正文X"}`, nil)
	// Group chat: same user, two different topics -> two conversations.
	ft.postEvent(fsMsgBody("evt-t1", "om-t1", "", "oc-g", "group", "user", fsOIDA, "@_user_1 话题一需求"))
	ft.feishu.waitReply(t)
	ft.postEvent(fsMsgBody("evt-t2", "om-t2", "om-t1", "oc-g", "group", "user", fsOIDA, "@_user_1: 话题一补充"))
	ft.feishu.waitReply(t)
	ft.postEvent(fsMsgBody("evt-t3", "om-t3", "", "oc-g", "group", "user", fsOIDA, "话题二需求"))
	ft.feishu.waitReply(t)
	// Same topic, different user -> isolated.
	ft.postEvent(fsMsgBody("evt-t4", "om-t4", "om-t1", "oc-g", "group", "user", fsOIDB, "他人发言"))
	ft.feishu.waitReply(t)
	ft.eng.mu.Lock()
	keys := make([]string, 0, len(ft.eng.st.st.Feishu))
	for k := range ft.eng.st.st.Feishu {
		keys = append(keys, k)
	}
	ft.eng.mu.Unlock()
	if len(keys) != 3 {
		t.Fatalf("expected 3 isolated conversations (2 topics x owner + other user), got %v", keys)
	}
	// p2p: messages without root_id continue one conversation; the reply
	// targets the triggering message so the thread stays intact.
	ft.postEvent(fsMsgBody("evt-p1", "om-p1", "", "oc-p", "p2p", "user", fsOIDA, "第一条"))
	ft.feishu.waitReply(t)
	ft.postEvent(fsMsgBody("evt-p2", "om-p2", "", "oc-p", "p2p", "user", fsOIDA, "第二条"))
	req := ft.feishu.waitReply(t)
	if req.rootID != "om-p2" {
		t.Fatalf("p2p reply root %q", req.rootID)
	}
	ft.eng.mu.Lock()
	p2p := len(ft.eng.st.st.Feishu) - 3
	ft.eng.mu.Unlock()
	if p2p != 1 {
		t.Fatalf("p2p must reuse one conversation per chat+user, got %d", p2p)
	}
}

// ---- approval: authority, exact head, status listing without binding ----

func TestFeishuApproveAuthAndExactHead(t *testing.T) {
	ft := newFeishuTest(t, `？`, func(d *mockDesk) {
		d.addItem("demo", protocol.Item{
			Issue:  protocol.Issue{ID: "demo-1", Title: "待批工单"},
			Status: "approval",
			PR:     protocol.PR{Branch: "cv/demo-1", Head: "abc123fullhead", Base: "base1"},
		})
	})
	// Status lists the pending candidate with its full head even when the
	// sender is a plain allowed user with no bound conversation.
	ft.postEvent(fsMsgBody("evt-a1", "om-a1", "", "oc-a", "p2p", "user", fsOIDA, "状态"))
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "demo-1") || !strings.Contains(req.text, "abc123fullhead") {
		t.Fatalf("status must list pending id and full head: %q", req.text)
	}
	// A non-approver can never approve.
	ft.postEvent(fsMsgBody("evt-a2", "om-a2", "", "oc-a", "p2p", "user", fsOIDA, "批准 demo-1 abc123fullhead"))
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "审批人名单") {
		t.Fatalf("non-approver must be rejected: %q", req.text)
	}
	// The approver with a stale/wrong head is rejected without acting.
	ft.postEvent(fsMsgBody("evt-a3", "om-a3", "", "oc-a", "p2p", "user", fsOIDApp, "批准 demo-1 stalehead"))
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "不一致") {
		t.Fatalf("wrong head must be rejected: %q", req.text)
	}
	if len(ft.desk.acts) != 0 {
		t.Fatalf("no approve action may run on a mismatched head, got %+v", ft.desk.acts)
	}
	// Exact issue id and exact full head approve.
	ft.postEvent(fsMsgBody("evt-a4", "om-a4", "", "oc-a", "p2p", "user", fsOIDApp, "批准 demo-1 abc123fullhead"))
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已批准") {
		t.Fatalf("exact approve must succeed: %q", req.text)
	}
	if len(ft.desk.acts) != 1 || ft.desk.acts[0].Action != "approve" || ft.desk.acts[0].Head != "abc123fullhead" {
		t.Fatalf("approve act: %+v", ft.desk.acts)
	}
}

// ---- reply failure is reported redacted ----

func TestFeishuReplyFailureRedacted(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	ft.feishu.setFailReply(true)
	cli := newFSClient(ft.eng.cfg.Feishu)
	err := cli.reply(context.Background(), "om-x", "key-x", "你好")
	if err == nil {
		t.Fatal("expected a reply failure")
	}
	msg := errMessage(err, []string{ft.feishu.secret})
	if strings.Contains(msg, ft.feishu.secret) || strings.Contains(msg, "tok-fs-test") {
		t.Fatalf("failure message leaks secrets: %q", msg)
	}
	if strings.Contains(msg, "\n") || len([]rune(msg)) > maxCauseRunes {
		t.Fatalf("failure message must stay single-line and bounded: %q", msg)
	}
	// Token-endpoint failure is equally redacted.
	ft.feishu.mu.Lock()
	ft.feishu.failToken = true
	ft.feishu.mu.Unlock()
	// A fresh client avoids the cached tenant_access_token: the token
	// endpoint must actually be hit for this failure path.
	cli = newFSClient(ft.eng.cfg.Feishu)
	err = cli.reply(context.Background(), "om-x", "key-y", "你好")
	if err == nil || strings.Contains(errMessage(err, []string{ft.feishu.secret}), ft.feishu.secret) {
		t.Fatalf("token failure must not leak the secret: %v", err)
	}
}

// ---- reuse blocks controlling someone else's issue ----

func TestFeishuReuseBlocksControl(t *testing.T) {
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal"}`, func(d *mockDesk) {
		d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "登录超时修复记录"}})
	})
	if res, _ := ft.postEvent(fsMsgBody("evt-r1", "om-r1", "", "oc-r", "p2p", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "d1") || !strings.Contains(req.text, "沿用 v1") {
		t.Fatalf("draft must flag the similar issue: %q", req.text)
	}
	// 沿用 with a version and the flagged issue id adopts it without creating.
	if res, _ := ft.postEvent(fsMsgBody("evt-r2", "om-r2", "", "oc-r", "p2p", "user", fsOIDA, "沿用 v1 d1")); res != 200 {
		t.Fatalf("reuse message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已沿用") {
		t.Fatalf("reuse reply: %q", req.text)
	}
	if len(ft.desk.created) != 0 {
		t.Fatalf("reuse must not create, got %+v", ft.desk.created)
	}
	who := fsIdentity("p2p", "oc-r", "om-r1", "ou_a")
	conv, ok := ft.eng.ConversationByFeishu("oc-r", who)
	if !ok || !conv.Reused || conv.IssueID != "d1" {
		t.Fatalf("reused conversation state: ok=%v reused=%v issue=%q", ok, conv.Reused, conv.IssueID)
	}
	// 沿用 another user's issue via this conversation: control is blocked.
	ft.postEvent(fsMsgBody("evt-r3", "om-r3", "", "oc-r", "p2p", "user", fsOIDA, "取消"))
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "不能控制") {
		t.Fatalf("control on a reused issue must be blocked: %q", req.text)
	}
	if len(ft.desk.acts) != 0 {
		t.Fatalf("no desk action may run on a reused issue: %+v", ft.desk.acts)
	}
}

// ---- a bound p2p chat starts a fresh conversation on the next need ----

func TestFeishuP2PNewConversationAfterBind(t *testing.T) {
	var createCalls int
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal\n- 修复"}`, func(d *mockDesk) {
		d.createHook = func() { createCalls++ }
	})
	// First draft in the p2p chat and its confirmation.
	if res, _ := ft.postEvent(fsMsgBody("evt-n1", "om-n1", "", "oc-n", "p2p", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "确认 v1") {
		t.Fatalf("first draft reply: %q", req.text)
	}
	if res, _ := ft.postEvent(fsMsgBody("evt-n2", "om-n2", "", "oc-n", "p2p", "user", fsOIDA, "确认 v1")); res != 200 {
		t.Fatalf("confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已建单") || createCalls != 1 {
		t.Fatalf("confirm reply: %q, creates %d", req.text, createCalls)
	}
	// Repeat confirm stays idempotent.
	if res, _ := ft.postEvent(fsMsgBody("evt-n3", "om-n3", "", "oc-n", "p2p", "user", fsOIDA, "确认 v1")); res != 200 {
		t.Fatalf("re-confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已建单") || createCalls != 1 {
		t.Fatalf("re-confirm must be idempotent: %q, creates %d", req.text, createCalls)
	}
	// A second natural-language need (no root_id) must start a NEW
	// conversation: the draft continues at v2, it must not restart at v1
	// (a stale confirm of v1 would silently create a duplicate issue).
	if res, _ := ft.postEvent(fsMsgBody("evt-n4", "om-n4", "", "oc-n", "p2p", "user", fsOIDA, "图标颜色也要修一下")); res != 200 {
		t.Fatalf("second need message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "确认 v2") || strings.Contains(req.text, "确认 v1」") {
		t.Fatalf("second need must draft v2, got %q", req.text)
	}
	// The chat index now points at the new conversation.
	who := fsIdentity("p2p", "oc-n", "om-n4", "ou_a")
	conv, ok := ft.eng.ConversationByFeishu("oc-n", who)
	if !ok || conv.IssueID != "" || len(conv.Drafts) != 1 || conv.Drafts[0].Version != 2 {
		t.Fatalf("chat must map to the fresh conversation, got ok=%v %+v", ok, conv)
	}
	// 确认 v1 must no longer create anything.
	if res, _ := ft.postEvent(fsMsgBody("evt-n5", "om-n5", "", "oc-n", "p2p", "user", fsOIDA, "确认 v1")); res != 200 {
		t.Fatalf("stale confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if createCalls != 1 {
		t.Fatalf("stale 确认 v1 must not create, reply %q, creates %d", req.text, createCalls)
	}
	// 确认 v2 creates the second issue.
	if res, _ := ft.postEvent(fsMsgBody("evt-n6", "om-n6", "", "oc-n", "p2p", "user", fsOIDA, "确认 v2")); res != 200 {
		t.Fatalf("v2 confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已建单") || createCalls != 2 || len(ft.desk.created) != 2 {
		t.Fatalf("v2 confirm must create the second issue: %q, creates %d", req.text, createCalls)
	}
}

// ---- unit: draft segmentation stays within the reply budget ----

func TestFsDraftSegmentsUnit(t *testing.T) {
	d := &DraftView{Version: 2, Title: "T", Body: strings.Repeat("字", fsMaxReply*2)}
	segs := fsDraftSegments(d, fsMaxReply-fsSegBudget)
	if len(segs) != 3 {
		t.Fatalf("expected 3 segments for %d runes, got %d", len([]rune(d.Body)), len(segs))
	}
	for i, s := range segs {
		if len([]rune(s)) > fsMaxReply {
			t.Fatalf("segment %d exceeds budget: %d", i, len([]rune(s)))
		}
		if !strings.Contains(s, "v2") {
			t.Fatalf("segment %d lost the version marker: %q", i, s)
		}
	}
	if !strings.Contains(segs[len(segs)-1], "确认 v2") {
		t.Fatalf("last segment must carry the confirm hint: %q", segs[len(segs)-1])
	}
}
