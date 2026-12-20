package connector

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func testConfig(t *testing.T, model string) Config {
	var cfg Config

	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	// An empty model really means Model is nil, so the fixture exercises the
	// model-disabled path instead of a shell that echoes nothing.
	if model != "" {
		cfg.setModel(t, draftScript(model))
	}
	return cfg
}

// newTestServer starts a real HTTP server over the intake handler.
func newTestServer(t *testing.T, mutate func(*mockDesk), model string) *httptest.Server {
	t.Helper()
	desk := newMockDesk()
	if mutate != nil {
		mutate(desk)
	}
	if model == "" {
		model = `目标分支？`
	}
	h, err := New(desk, testConfig(t, model))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// client is a cookie-preserving test client for one browser user.
type client struct {
	t    *testing.T
	url  string
	http *http.Client
}

func newClient(t *testing.T, srv *httptest.Server) *client {
	return &client{t: t, url: srv.URL, http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *client) do(method, path, contentType, body string, basicUser string) (*http.Response, []byte) {
	c.t.Helper()
	var rd *strings.Reader
	if body == "" {
		rd = strings.NewReader("")
	} else {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, c.url+path, rd)
	if err != nil {
		c.t.Fatalf("request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if basicUser != "" {
		req.SetBasicAuth(basicUser, "pw")
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(res.Body)
	return res, buf.Bytes()
}

func TestConversationIdentityIsolation(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	res, _ := c.do("GET", "/api/projects", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("basic status %d", res.StatusCode)
	}
	// Anonymous browser gets an HttpOnly sid cookie.
	res, _ = c.do("GET", "/api/projects", "", "", "")
	var sid *http.Cookie
	for _, ck := range res.Cookies() {
		if ck.Name == sidCookie {
			sid = ck
		}
	}
	if sid == nil || !sid.HttpOnly {
		t.Fatalf("expected HttpOnly sid cookie, got %v", res.Cookies())
	}
	if sid.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie must be SameSite=Strict, got %v", sid.SameSite)
	}
	// The test model answers with a question, so alice ends up with a
	// conversation; the anonymous sid user must not see it.
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "需求"})
	resTalk, rawTalk := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if resTalk.StatusCode != 200 {
		t.Fatalf("alice talk failed: %d %s", resTalk.StatusCode, rawTalk)
	}
	var turn Turn
	if err := json.Unmarshal(rawTalk, &turn); err != nil || turn.ConversationID == "" || turn.Question == "" || turn.Draft != nil {
		t.Fatalf("question turn: %s %v", rawTalk, err)
	}
	id := turn.ConversationID
	for _, user := range []string{"alice", ""} {
		res, raw := c.do("GET", "/api/conversations", "", "", user)
		var list struct{ Conversations []ConvView }
		if res.StatusCode != 200 || json.Unmarshal(raw, &list) != nil {
			t.Fatalf("list for %q: %s", user, raw)
		}
		if (user == "" && len(list.Conversations) != 0) || (user == "alice" && (len(list.Conversations) != 1 || list.Conversations[0].ID != id)) {
			t.Fatalf("wrong conversations for %q: %+v", user, list)
		}
	}
	for _, user := range []string{"bob", "", "alice"} {
		want := 403
		if user == "alice" {
			want = 200
		}
		if res, _ := c.do("GET", "/api/conversations/"+id, "", "", user); res.StatusCode != want {
			t.Fatalf("read for %q: %d", user, res.StatusCode)
		}
	}
	req, _ := http.NewRequest("GET", c.url+"/api/conversations/"+id, nil)
	req.Header.Set("Authorization", "Bearer alice")
	bearer, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bearer.Body.Close()
	if bearer.StatusCode != 403 {
		t.Fatalf("bearer and basic identities collided: %d", bearer.StatusCode)
	}
	cbody, _ := json.Marshal(map[string]any{"conversation_id": id, "version": 1})
	res3, _ := c.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "bob")
	if res3.StatusCode != 403 {
		t.Fatalf("bob confirm must 403, got %d", res3.StatusCode)
	}

	// The default test model returns a question, so no draft exists yet —
	// confirm must report 409 missing version, not a crash.
	res4, _ := c.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res4.StatusCode != 409 {
		t.Fatalf("alice confirm without draft must 409, got %d", res4.StatusCode)
	}
}

func TestTalkAndConfirmViaHTTP(t *testing.T) {
	var createCalls int
	srv := newTestServer(t, func(d *mockDesk) {
		d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "登录超时修复记录"}})
		d.createHook = func() { createCalls++ }
	}, duplicateDraftJSON("d1"))
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "登录超时需要修复"})
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk status %d body %s", res.StatusCode, raw)
	}
	var turn Turn
	if err := json.Unmarshal(raw, &turn); err != nil {
		t.Fatalf("decode turn: %v", err)
	}
	if turn.Draft == nil || turn.Draft.Version != 1 || len(turn.Draft.Duplicates) != 1 || turn.Draft.Duplicates[0].ID != "d1" {
		t.Fatalf("unexpected turn %+v", turn)
	}

	// Confirm without ack → 409.
	cbody, _ := json.Marshal(map[string]any{"conversation_id": turn.ConversationID, "version": 1})
	res, raw = c.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res.StatusCode != 409 || !strings.Contains(string(raw), "相似") || createCalls != 0 {
		t.Fatalf("unacked confirm must 409, got %d", res.StatusCode)
	}

	// Acknowledged confirm → issue.
	cbody, _ = json.Marshal(map[string]any{"conversation_id": turn.ConversationID, "version": 1, "ack": []string{"d1"}})
	res, raw = c.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("confirm status %d body %s", res.StatusCode, raw)
	}
	var out struct{ Issue protocol.Issue }
	if err := json.Unmarshal(raw, &out); err != nil || out.Issue.ID == "" || createCalls != 1 {
		t.Fatalf("initial confirmation: %s %v", raw, err)
	}
	first := out.Issue.ID
	// Double click: same request again → same issue, still one create.
	res, raw = c.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("repeat confirm status %d", res.StatusCode)
	}
	if createCalls != 1 {
		t.Fatalf("expected one desk create, got %d", createCalls)
	}
	out.Issue = protocol.Issue{}
	if err := json.Unmarshal(raw, &out); err != nil || out.Issue.ID != first {
		t.Fatalf("confirmation changed issue: %s %v", raw, err)
	}
}

func TestHTTPGuards(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	body := `{"project":"demo","title":"t","body":"b"}`
	for _, pair := range [][2]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}} {
		req, _ := http.NewRequest("POST", c.url+"/api/issues", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(pair[0], pair[1])
		req.SetBasicAuth("alice", "pw")
		res, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%v: status %d", pair, res.StatusCode)
		}
	}
	huge := `{"project":"demo","title":"t","body":"` + strings.Repeat("长", 1<<21) + `"}`
	res4, raw := c.do("POST", "/api/issues", "application/json", huge, "alice")
	if res4.StatusCode == 200 {
		t.Fatalf("oversized body must fail, got %s", raw)
	}
}

func TestDirectCreateAndGuards(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	body := `{"project":"demo","title":"标题","body":"正文"}`
	for _, test := range []struct {
		media, content string
		status         int
	}{
		{"text/plain", body, 415}, {"application/jsonp", body, 415},
		{"application/json", `{"project":"demo"}`, 400},
		{"application/json", body + ` {"x":1}`, 400},
		{"application/json", body + "]", 400}, {"application/json", body + "}", 400},
	} {
		if res, raw := c.do("POST", "/api/issues", test.media, test.content, "alice"); res.StatusCode != test.status {
			t.Fatalf("%+v: %d %s", test, res.StatusCode, raw)
		}
	}
	res, raw := c.do("POST", "/api/issues", "application/json", body, "alice")
	if res.StatusCode != 200 {
		t.Fatalf("create status %d body %s", res.StatusCode, raw)
	}
	res2, raw2 := c.do("POST", "/api/issues", "application/json", body, "alice")
	if res2.StatusCode != 200 || !bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(raw2)) {
		t.Fatalf("repeat create must be idempotent:\n%s\n%s", raw, raw2)
	}
	// Missing fields → 400.
	for _, in := range []struct{ media, text string }{{"application/json; charset=utf-8", body}, {"application/json", body + "\n\t "}} {
		res, repeat := c.do("POST", "/api/issues", in.media, in.text, "alice")
		if res.StatusCode != 200 || !bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(repeat)) {
			t.Fatalf("equivalent request: %d %s", res.StatusCode, repeat)
		}
	}
}

func TestActionsApproveUsesActualHead(t *testing.T) {
	desk := newMockDesk()
	head := "abc123def456"
	desk.addItem("demo", protocol.Item{
		Status: "approval",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
		PR:     protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	// Approve passes the head the console showed; server verifies it against
	// the desk's actual candidate head.
	for name, sent := range map[string]string{"missing": "", "stale": "old000aaa111", "padded": head + "x"} {
		body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "approve", "head": sent})
		res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice")
		if res.StatusCode != http.StatusConflict {
			t.Fatalf("%s head: must 409, got %d body %s", name, res.StatusCode, raw)
		}
		if len(desk.acts) != 0 {
			t.Fatalf("%s head: desk.Act must not run, got %+v", name, desk.acts)
		}
	}

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "approve", "head": head})
	res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("approve status %d body %s", res.StatusCode, raw)
	}
	if len(desk.acts) != 1 || desk.acts[0].Head != head {
		t.Fatalf("approve must pass actual head, got %+v", desk.acts)
	}
	// Reply without text → 400.
	body2, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "reply"})
	res2, _ := c.do("POST", "/api/actions", "application/json", string(body2), "alice")
	if res2.StatusCode != 400 {
		t.Fatalf("reply without text must 400, got %d", res2.StatusCode)
	}
	// Unknown action → 400.
	body3, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "merge"})
	res3, _ := c.do("POST", "/api/actions", "application/json", string(body3), "alice")
	if res3.StatusCode != 400 {
		t.Fatalf("unknown action must 400, got %d", res3.StatusCode)
	}
}

func TestTalkAttachmentLimits(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	mk := func(n int, name, ref string) string {
		atts := make([]map[string]string, n)
		for i := range atts {
			atts[i] = map[string]string{"name": name, "ref": ref}
		}
		b, _ := json.Marshal(map[string]any{"project": "demo", "text": "需求", "attachments": atts})
		return string(b)
	}
	res, _ := c.do("POST", "/api/conversations/talk", "application/json", mk(11, "a", "https://e/x"), "alice")
	if res.StatusCode != 400 {
		t.Fatalf("over-count attachments must 400, got %d", res.StatusCode)
	}
	res, _ = c.do("POST", "/api/conversations/talk", "application/json", mk(1, strings.Repeat("名", 201), "https://e/x"), "alice")
	if res.StatusCode != 400 {
		t.Fatalf("over-long attachment name must 400, got %d", res.StatusCode)
	}
	res, _ = c.do("POST", "/api/conversations/talk", "application/json", mk(1, "a", "https://e/"+strings.Repeat("r", 2000)), "alice")
	if res.StatusCode != 400 {
		t.Fatalf("over-long attachment ref must 400, got %d", res.StatusCode)
	}
	res, _ = c.do("POST", "/api/conversations/talk", "application/json", mk(2, "a", "https://e/x"), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("valid attachments must pass, got %d", res.StatusCode)
	}
}

func TestConfirmReuseDuplicate(t *testing.T) {
	var createCalls int
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "登录超时修复记录"}})
	srv := newTestServer(t, func(d *mockDesk) {
		d.items = desk.items
		d.projects = desk.projects
		d.createHook = func() { createCalls++ }
	}, `{"title":"修复登录超时","body":"## Goal","duplicates":["d1"]}`)
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "登录超时需要修复"})
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk: %s", raw)
	}
	var turn Turn
	json.Unmarshal(raw, &turn)
	if turn.Draft == nil || len(turn.Draft.Duplicates) != 1 {
		t.Fatalf("expected one duplicate, got %+v", turn.Draft)
	}
	// Reuse adopts the existing issue without a desk create.
	cbody, _ := json.Marshal(map[string]any{
		"conversation_id": turn.ConversationID, "version": turn.Draft.Version, "reuse": "d1",
	})
	res, raw = c.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("reuse confirm status %d body %s", res.StatusCode, raw)
	}
	var out struct {
		Issue protocol.Issue `json:"issue"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Issue.ID != "d1" {
		t.Fatalf("reuse must return the adopted issue, got %+v", out.Issue)
	}
	if createCalls != 0 {
		t.Fatalf("reuse must not create, got %d creates", createCalls)
	}
}

func TestProjectsModelEnabled(t *testing.T) {
	mk := func(model string) *httptest.Server {
		h, err := New(newMockDesk(), testConfig(t, model))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv
	}
	var out struct {
		ModelEnabled bool `json:"model_enabled"`
	}
	res, raw := newClient(t, mk(`{"title":"t","body":"b"}`)).do("GET", "/api/projects", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	json.Unmarshal(raw, &out)
	if !out.ModelEnabled {
		t.Fatal("model configured must report model_enabled=true")
	}
	res, raw = newClient(t, mk("")).do("GET", "/api/projects", "", "", "alice")
	json.Unmarshal(raw, &out)
	if out.ModelEnabled {
		t.Fatal("model unset must report model_enabled=false")
	}
}

func TestLogsExportAndPosts(t *testing.T) {
	desk := newMockDesk()
	desk.events = []protocol.Event{{Project: "demo", ID: "e1", Time: time.Now().Format(time.RFC3339Nano), Agent: "lead", Role: "lead", Kind: "progress", Text: "开始实现"}}
	desk.posts = []protocol.Post{{BoardRequest: protocol.BoardRequest{ID: "p1", Agent: "worker-1", Role: "worker", Text: "进度同步"}, Time: time.Now().Format(time.RFC3339Nano), Project: "demo"}}
	srv := newTestServer(t, func(d *mockDesk) {
		d.events = desk.events
		d.posts = desk.posts
	}, "")
	c := newClient(t, srv)
	res, raw := c.do("GET", "/api/logs?project=demo&issue=", "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), "开始实现") {
		t.Fatalf("logs status %d body %s", res.StatusCode, raw)
	}
	res, raw = c.do("GET", "/api/logs/export?project=demo&issue=", "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), "开始实现") {
		t.Fatalf("export status %d", res.StatusCode)
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("export must be an attachment, got %q", cd)
	}
	res, raw = c.do("GET", "/api/posts?q=", "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), "进度同步") {
		t.Fatalf("posts status %d body %s", res.StatusCode, raw)
	}
}

func TestPersistenceAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	desk := newMockDesk()
	cfg := testConfig(t, `{"title":"T1","body":"B1"}`)
	cfg.DataDir = dir
	h1, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv1 := httptest.NewServer(h1)
	t.Cleanup(srv1.Close)
	c1 := newClient(t, srv1)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "需求"})
	res, raw := c1.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk: %s", raw)
	}
	var turn Turn
	json.Unmarshal(raw, &turn)
	cbody, _ := json.Marshal(map[string]any{"conversation_id": turn.ConversationID, "version": 1})
	res, raw = c1.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("confirm failed")
	}

	var receipt struct{ Issue protocol.Issue }
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Issue.ID == "" {
		t.Fatalf("confirmation: %s %v", raw, err)
	}
	first := receipt.Issue.ID
	srv1.Close()
	// Simulated restart: same desk & config, fresh handler.
	h2, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New2: %v", err)
	}
	srv2 := httptest.NewServer(h2)
	t.Cleanup(srv2.Close)
	c2 := newClient(t, srv2)
	res, raw = c2.do("GET", "/api/conversations/"+turn.ConversationID, "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), turn.ConversationID) {
		t.Fatalf("conversation lost after restart: %d %s", res.StatusCode, raw)
	}
	var conv ConvView
	if err := json.Unmarshal(raw, &conv); err != nil || conv.IssueID != first {
		t.Fatalf("lost binding: %s %v", raw, err)
	}
	res, raw = c2.do("POST", "/api/conversations/confirm", "application/json", string(cbody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("confirm after restart must stay idempotent, got %d", res.StatusCode)
	}
	receipt.Issue = protocol.Issue{}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Issue.ID != first {
		t.Fatalf("replay changed issue: %s %v", raw, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected one create total, got %d", len(desk.created))
	}
}
