package connector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type archiveFeishuEnv struct {
	desk  *archiveMockDesk
	fake  *fakeFeishu
	eng   *Engine
	srv   *httptest.Server
	dir   string
	cfg   Config
	cfgFn func(string, string) Config
}

func newArchiveFeishuTest(t *testing.T) *archiveFeishuEnv {
	t.Helper()
	desk := newArchiveMockDesk()
	fake := newFakeFeishu("fs-secret-xyz")
	baseURL := fake.server(t).URL
	dir := t.TempDir()
	cfgFn := func(dir, appID string) Config {
		cfg := Config{
			DataDir:  dir,
			Token:    "intake-test-only",
			Registry: intakeapi.NewRegistry("intake-test-only"),
			Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
			Feishu: FeishuConfig{
				BaseURL:           baseURL,
				AppID:             appID,
				AppSecret:         fake.secret,
				VerificationToken: "vtok-1",
				Project:           "demo",
				AllowedUsers:      []string{"ou_a", "ou_b", "ou_app"},
				Approvers:         []string{"ou_app"},
			},
		}
		cfg.discussFn = func(_ context.Context, _ dialog.Request) (dialog.Response, error) {
			return dialog.Response{Question: "已记录你的需求。"}, nil
		}
		return cfg
	}
	cfg := cfgFn(dir, "cli_x")
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	hub := newFeishuHub(eng, cfg.Feishu)
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &archiveFeishuEnv{desk: desk, fake: fake, eng: eng, srv: srv, dir: dir, cfg: cfg, cfgFn: cfgFn}
}

func postWebhook(t *testing.T, srv *httptest.Server, body string) int {
	t.Helper()
	res, err := http.Post(srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	defer res.Body.Close()
	return res.StatusCode
}

func waitDM(t *testing.T, fake *fakeFeishu, cond func([]fsDMReq) bool) []fsDMReq {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		dms := fake.dmSnapshot()
		if cond(dms) {
			return dms
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for Feishu direct message; got %+v", dms)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFeishuArchiveCommandDeliversPrivatelyToOriginalOwner(t *testing.T) {
	env := newArchiveFeishuTest(t)
	desk, fake, eng, srv := env.desk, env.fake, env.eng, env.srv
	const chat = "oc_archive"
	// Original owner discusses in a group topic; the first message anchors it.
	if code := postWebhook(t, srv, fsMsgBody("evt-a1", "om-root", "", chat, "group", "user", fsOIDA, "原始需求正文")); code != 200 {
		t.Fatalf("first webhook: %d", code)
	}
	if rep := fake.waitReply(t); !strings.Contains(rep.text, "已记录") {
		t.Fatalf("first reply: %q", rep.text)
	}
	// An original attachment uploaded by the owner is archived with its bytes.
	fake.addMedia("om-file", "fk_priv", "private.txt", "text/plain", []byte("feishu-original-bytes"))
	content := fsPost(fsPostFile("fk_priv", "private.txt"))
	if code := postWebhook(t, srv, fsMediaBody("evt-a2", "om-file", "om-root", chat, "group", "post", content)); code != 200 {
		t.Fatalf("attachment webhook: %d", code)
	}
	_ = fake.waitReply(t)

	eng.mu.Lock()
	var scope protocol.IntakeScope
	var conv *conversation
	for _, c := range eng.st.st.Convs {
		if c.Kind == "feishu" && c.Chat == chat {
			conv = c
			scope = c.archiveScope()
		}
	}
	eng.mu.Unlock()
	if conv == nil {
		t.Fatal("feishu conversation missing")
	}
	rows := desk.allRecords(t, scope)
	var digest string
	for _, r := range rows {
		if r.Kind == protocol.IntakeKindMessage && r.Message != nil && r.Message.Text == "原始需求正文" {
			// original word captured
		}
		if r.Kind == protocol.IntakeKindAttachment && r.Attachment != nil && r.Attachment.Name == "private.txt" {
			digest = r.Attachment.Digest
		}
	}
	if digest == "" {
		t.Fatalf("feishu original attachment not archived: %+v", rows)
	}
	b, err := desk.IntakeAttachment(context.Background(), scope, digest)
	if err != nil || string(b) != "feishu-original-bytes" {
		t.Fatalf("archived feishu bytes: %q %v", b, err)
	}

	// Explicit owner command from the same verified bot/chat/root/openid.
	if code := postWebhook(t, srv, fsMsgBody("evt-cmd", "om-cmd", "om-root", chat, "group", "user", fsOIDA, fsArchiveCommand)); code != 200 {
		t.Fatalf("archive command webhook: %d", code)
	}
	ack := fake.waitReply(t)
	if strings.Contains(ack.text, "原始需求正文") || strings.Contains(ack.text, "feishu-original-bytes") ||
		strings.Contains(ack.text, "http") || strings.Contains(ack.text, "/api/") {
		t.Fatalf("group ack leaked private content or link: %q", ack.text)
	}
	if !strings.Contains(ack.text, "私聊") {
		t.Fatalf("group ack should point to private delivery: %q", ack.text)
	}
	dms := waitDM(t, fake, func(dms []fsDMReq) bool {
		hasText, hasFile := false, false
		for _, dm := range dms {
			if dm.receiveID != "ou_a" {
				t.Errorf("private archive message addressed to wrong identity: %+v", dm)
			}
			if dm.kind == "text" && strings.Contains(dm.text, "原始需求正文") {
				hasText = true
			}
			if dm.kind == "file" && dm.fileKey != "" {
				hasFile = true
			}
		}
		return hasText && hasFile
	})
	_ = dms
	// The private file upload carries the exact original bytes.
	foundOriginal := false
	for _, u := range fake.uploadsSnapshot() {
		if u.name == "private.txt" && string(u.data) == "feishu-original-bytes" {
			foundOriginal = true
		}
	}
	if !foundOriginal {
		t.Fatalf("original bytes not delivered privately: %+v", fake.uploadsSnapshot())
	}

	// Another allowed group member cannot retrieve the owner's private archive.
	before := len(fake.dmSnapshot())
	if code := postWebhook(t, srv, fsMsgBody("evt-b", "om-b", "om-root", chat, "group", "user", fsOIDB, "导出原始记录")); code != 200 {
		t.Fatalf("other member command webhook: %d", code)
	}
	_ = fake.waitReply(t) // group ack (no private content)
	after := fake.dmSnapshot()
	if len(after) <= before {
		t.Fatal("expected an empty-result private notice to the other member")
	}
	for _, dm := range after[before:] {
		if dm.receiveID != "ou_b" {
			t.Fatalf("other member notice went to %q", dm.receiveID)
		}
		if strings.Contains(dm.text, "原始需求正文") || strings.Contains(dm.text, "feishu-original") {
			t.Fatalf("other member received private body: %+v", dm)
		}
	}
	// Same owner but a different topic root is a different conversation and
	// cannot retrieve the original topic's archive.
	before = len(fake.dmSnapshot())
	if code := postWebhook(t, srv, fsMsgBody("evt-root2", "om-r2", "", chat, "group", "user", fsOIDA, "另一个话题")); code != 200 {
		t.Fatalf("other topic webhook: %d", code)
	}
	_ = fake.waitReply(t)
	if code := postWebhook(t, srv, fsMsgBody("evt-cmd2", "om-cmd2", "om-r2", chat, "group", "user", fsOIDA, "导出原始记录")); code != 200 {
		t.Fatalf("other topic command webhook: %d", code)
	}
	_ = fake.waitReply(t)
	after = fake.dmSnapshot()
	for _, dm := range after[before:] {
		if strings.Contains(dm.text, "原始需求正文") || dm.kind == "file" {
			t.Fatalf("different topic retrieved another conversation archive: %+v", dm)
		}
	}
}

func TestFeishuArchiveCommandRejectsUnauthenticatedOrForeignBot(t *testing.T) {
	env := newArchiveFeishuTest(t)
	desk, fake, srv := env.desk, env.fake, env.srv
	const chat = "oc_auth"
	if code := postWebhook(t, srv, fsMsgBody("evt-a", "om-root", "", chat, "group", "user", fsOIDA, "私密内容")); code != 200 {
		t.Fatalf("seed webhook: %d", code)
	}
	_ = fake.waitReply(t)
	// Unauthorized sender is rejected by the webhook before any archive read.
	if code := postWebhook(t, srv, fsMsgBody("evt-x", "om-x", "om-root", chat, "group", "user", `{"open_id":"ou_stranger"}`, fsArchiveCommand)); code != http.StatusForbidden {
		t.Fatalf("unauthorized archive command must 403, got %d", code)
	}
	if len(fake.dmSnapshot()) != 0 {
		t.Fatalf("unauthenticated command produced direct messages: %+v", fake.dmSnapshot())
	}
	// A different configured bot on the same shared data directory cannot
	// bind the conversation by the same chat/root/openid.
	cfg2 := env.cfgFn(env.dir, "cli_other")
	eng2, err := newEngine(desk, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	hub2 := newFeishuHub(eng2, cfg2.Feishu)
	mux2 := http.NewServeMux()
	mux2.Handle("/feishu/webhook", hub2)
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	before := len(fake.dmSnapshot())
	if code := postWebhook(t, srv2, fsMsgBody("evt-cmd", "om-cmd", "om-root", chat, "group", "user", fsOIDA, fsArchiveCommand)); code != 200 {
		t.Fatalf("foreign bot command webhook: %d", code)
	}
	_ = fake.waitReply(t)
	for _, dm := range fake.dmSnapshot()[before:] {
		if strings.Contains(dm.text, "私密内容") || dm.kind == "file" {
			t.Fatalf("foreign bot retrieved private archive: %+v", dm)
		}
	}
	_ = desk
}

func TestFeishuArchiveCommandDeliversToP2PIdentityPrivately(t *testing.T) {
	env := newArchiveFeishuTest(t)
	fake, eng, srv := env.fake, env.eng, env.srv
	const chat = "oc_p2p"
	if code := postWebhook(t, srv, fsMsgBody("evt-p1", "om-p1", "", chat, "p2p", "user", fsOIDA, "私聊原始内容")); code != 200 {
		t.Fatalf("p2p webhook: %d", code)
	}
	_ = fake.waitReply(t)
	if code := postWebhook(t, srv, fsMsgBody("evt-p2", "om-p2", "", chat, "p2p", "user", fsOIDA, fsArchiveCommand)); code != 200 {
		t.Fatalf("p2p command webhook: %d", code)
	}
	waitDM(t, fake, func(dms []fsDMReq) bool {
		for _, dm := range dms {
			if dm.receiveID == "ou_a" && dm.kind == "text" && strings.Contains(dm.text, "私聊原始内容") {
				return true
			}
		}
		return false
	})
	// p2p archive delivery is private too and never echoed into a group.
	for _, dm := range fake.dmSnapshot() {
		if dm.receiveID != "ou_a" {
			t.Fatalf("p2p private archive sent to wrong identity: %+v", dm)
		}
	}
	eng.mu.Lock()
	n := len(eng.st.st.Convs)
	eng.mu.Unlock()
	if n != 1 {
		t.Fatalf("archive command must not create an extra conversation, got %d", n)
	}
}
