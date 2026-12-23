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

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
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

// items reads the desk's current items through the API.
func (c *client) items() []protocol.Item {
	c.t.Helper()
	res, raw := c.do("GET", "/api/items", "", "", "")
	if res.StatusCode != 200 {
		c.t.Fatalf("items status %d body %s", res.StatusCode, raw)
	}
	var out struct {
		Items []protocol.Item `json:"items"`
	}
	json.Unmarshal(raw, &out)
	return out.Items
}

func TestConsoleServed(t *testing.T) {
	srv := newTestServer(t, nil, "")
	res, body := newClient(t, srv).do("GET", "/", "", "", "")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if !strings.Contains(string(body), "ClickVibe") || !strings.Contains(string(body), `id="root"`) {
		t.Fatal("web console app shell missing")
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content type %q", ct)
	}
	// Parent keeps /api/v1/exec/: intake must not route it.
	res, _ = newClient(t, srv).do("GET", "/api/v1/exec/tasks", "", "", "")
	if res.StatusCode != 404 {
		t.Fatalf("exec path must 404, got %d", res.StatusCode)
	}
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
	body := `{"project":"demo","text":"需求"}`
	// Wrong content type → 415.
	res, _ := c.do("POST", "/api/conversations/talk", "text/plain", body, "alice")
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("content-type must 415, got %d", res.StatusCode)
	}
	// Cross-site Origin → 403.
	req, _ := http.NewRequest("POST", c.url+"/api/conversations/talk", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	req.SetBasicAuth("alice", "pw")
	res2, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site origin must 403, got %d", res2.StatusCode)
	}
	// Sec-Fetch-Site cross-site → 403.
	req, _ = http.NewRequest("POST", c.url+"/api/conversations/talk", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.SetBasicAuth("alice", "pw")
	res3, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res3.Body.Close()
	if res3.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site fetch must 403, got %d", res3.StatusCode)
	}
	// Body over the cap → 413 from MaxBytesReader.
	huge := `{"project":"demo","title":"t","body":"` + strings.Repeat("长", 1<<21) + `"}`
	res4, raw := c.do("POST", "/api/conversations/talk", "application/json", huge, "alice")
	if res4.StatusCode == 200 {
		t.Fatalf("oversized body must fail, got %s", raw)
	}
}

func TestDirectCreateRouteRetired(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	// The direct-create endpoint is gone: a formerly valid POST must 404 and
	// never reach the desk.
	body := `{"project":"demo","title":"标题","body":"正文"}`
	// A formerly valid request, whatever its shape, must now 404 without
	// reaching the desk.
	res, raw := c.do("POST", "/api/issues", "application/json", body, "alice")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("retired direct create must 404, got %d body %s", res.StatusCode, raw)
	}
	if items := c.items(); len(items) != 0 {
		t.Fatalf("retired route must not create issues, got %d", len(items))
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

func TestActionsApproveRejectsStaleOrMissingHead(t *testing.T) {
	desk := newMockDesk()
	head := "abc123def456"
	desk.addItem("demo", protocol.Item{
		Status: "approval",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
		PR:     protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"},
	})
	for name, sent := range map[string]string{"missing": "", "stale": "old000aaa111", "padded": head + "x"} {
		h, err := New(desk, testConfig(t, ""))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		srv := httptest.NewServer(h)
		c := newClient(t, srv)
		body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "approve", "head": sent})
		res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice")
		if res.StatusCode != http.StatusConflict {
			t.Fatalf("%s head: must 409, got %d body %s", name, res.StatusCode, raw)
		}
		if len(desk.acts) != 0 {
			t.Fatalf("%s head: desk.Act must not run, got %+v", name, desk.acts)
		}
		srv.Close()
	}
}

func TestActionsApproveBindsOptionalBase(t *testing.T) {
	desk := newAuditDesk()
	head, base := "abc123def456", "base123456789"
	desk.addItem("demo", protocol.Item{
		Status: "approval",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
		PR:     protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: base},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	post := func(sentHead, sentBase, requestID string, includeBase bool) (*http.Response, []byte) {
		payload := map[string]any{"project": "demo", "issue": "d1", "action": "approve",
			"head": sentHead, "request_id": requestID}
		if includeBase {
			payload["base"] = sentBase
		}
		body, _ := json.Marshal(payload)
		return c.do("POST", "/api/actions", "application/json", string(body), "alice")
	}

	// A supplied baseline must match the current candidate even when the head
	// still matches; the mismatch keeps the existing 409 refusal and audit.
	for name, sent := range map[string]string{"stale": "oldbase000000", "padded": base + "x"} {
		res, raw := post(head, sent, "req-base-"+name, true)
		if res.StatusCode != http.StatusConflict {
			t.Fatalf("%s base: must 409, got %d body %s", name, res.StatusCode, raw)
		}
		if acts := desk.actSnapshot(); len(acts) != 0 {
			t.Fatalf("%s base: desk.Act must not run, got %+v", name, acts)
		}
	}
	audits := desk.auditEvents()
	if len(audits) != 2 {
		t.Fatalf("base refusals audits = %d, want 2: %+v", len(audits), audits)
	}
	for _, ev := range audits {
		if ev.Candidate != head || ev.Audit == nil || ev.Audit.Outcome != "rejected" ||
			!strings.Contains(ev.Audit.Reason, "base") || !strings.Contains(ev.Audit.Reason, "基线") ||
			!strings.Contains(ev.Audit.Effect, head) || !strings.Contains(ev.Audit.Effect, base) {
			t.Fatalf("base refusal audit facts: %+v %+v", ev, ev.Audit)
		}
	}

	// Omitting the base keeps the legacy head-only approval path.
	res, raw := post(head, "", "req-base-legacy", false)
	if res.StatusCode != 200 {
		t.Fatalf("legacy approve status %d body %s", res.StatusCode, raw)
	}
	// A matching seen baseline is forwarded to the Server for its lock check.
	res, raw = post(head, base, "req-base-ok", true)
	if res.StatusCode != 200 {
		t.Fatalf("matching base approve status %d body %s", res.StatusCode, raw)
	}
	acts := desk.actSnapshot()
	if len(acts) != 2 || acts[0].Head != head || acts[0].Base != "" ||
		acts[1].Head != head || acts[1].Base != base {
		t.Fatalf("approve base forwarding: %+v", acts)
	}
}

func TestContentTypeStrictAndTrailingJSON(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	body := `{"project":"demo","text":"需求"}`
	// Parameters on the media type are fine.
	res, _ := c.do("POST", "/api/conversations/talk", "application/json; charset=utf-8", body, "alice")
	if res.StatusCode != 200 {
		t.Fatalf("application/json with params must pass, got %d", res.StatusCode)
	}
	// Non-JSON media types are rejected even with a json-ish prefix.
	res, _ = c.do("POST", "/api/conversations/talk", "application/jsonp", body, "alice")
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("application/jsonp must 415, got %d", res.StatusCode)
	}
	// Trailing non-whitespace after the JSON value is rejected.
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", body+` {"x":1}`, "alice")
	if res.StatusCode != 400 {
		t.Fatalf("trailing JSON must 400, got %d body %s", res.StatusCode, raw)
	}
	// A stray closing bracket or brace after a valid value is also rejected:
	// dec.More() alone accepts it as the start of the next value.
	for _, suffix := range []string{"]", "}"} {
		res, raw = c.do("POST", "/api/conversations/talk", "application/json", body+suffix, "alice")
		if res.StatusCode != 400 {
			t.Fatalf("trailing %q must 400, got %d body %s", suffix, res.StatusCode, raw)
		}
	}
	// Trailing whitespace only is fine.
	res, _ = c.do("POST", "/api/conversations/talk", "application/json", body+"\n\t ", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("trailing whitespace must pass, got %d", res.StatusCode)
	}
	// Sec-Fetch-Site same-site (e.g. one subdomain to another) is refused.
	req, _ := http.NewRequest("POST", c.url+"/api/conversations/talk", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.SetBasicAuth("alice", "pw")
	res2, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusForbidden {
		t.Fatalf("same-site fetch must 403, got %d", res2.StatusCode)
	}
}

func TestIdentityPrefixesDoNotCollide(t *testing.T) {
	srv := newTestServer(t, nil, "")
	// alice via Basic creates a conversation.
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "需求"})
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk: %s", raw)
	}
	var turn Turn
	json.Unmarshal(raw, &turn)
	// The same name via Bearer is a different identity key.
	req, _ := http.NewRequest("GET", c.url+"/api/conversations/"+turn.ConversationID, nil)
	req.Header.Set("Authorization", "Bearer alice")
	res2, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode != 403 {
		t.Fatalf("bearer alice must not read basic alice's conversation, got %d", res2.StatusCode)
	}
	// Basic alice still reads her own conversation.
	res3, _ := c.do("GET", "/api/conversations/"+turn.ConversationID, "", "", "alice")
	if res3.StatusCode != 200 {
		t.Fatalf("owner must keep access, got %d", res3.StatusCode)
	}
	// An anonymous sid user is a third identity.
	res4, _ := newClient(t, srv).do("GET", "/api/conversations/"+turn.ConversationID, "", "", "")
	if res4.StatusCode != 403 {
		t.Fatalf("sid user must not read basic alice's conversation, got %d", res4.StatusCode)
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

func TestProjectsRoundTimeout(t *testing.T) {
	for _, tc := range []struct{ seconds, wantMS int }{{780, 790000}, {0, 220000}} {
		cfg := testConfig(t, "ok")
		cfg.Intake.Timeout = tc.seconds
		h, err := New(newMockDesk(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		_, raw := newClient(t, srv).do("GET", "/api/projects", "", "", "alice")
		var out struct {
			RoundTimeoutMS int `json:"round_timeout_ms"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.RoundTimeoutMS != tc.wantMS {
			t.Errorf("intake timeout %ds: want round_timeout_ms=%d, got %s", tc.seconds, tc.wantMS, raw)
		}
	}
}

func TestProjectsConsoleVersion(t *testing.T) {
	res, raw := newClient(t, newTestServer(t, nil, "")).do("GET", "/api/projects", "", "", "alice")
	var out struct {
		Version string `json:"version"`
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil || out.Version != buildinfo.Version {
		t.Fatalf("console version %q, want %q", out.Version, buildinfo.Version)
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
