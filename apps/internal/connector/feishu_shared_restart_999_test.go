package connector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// P2P isolation for the shared-session boundary (#999): a private-chat
// round also persists a Root (its first message id), so the shared-topic
// key must never derive from Kind/Bot/Chat/Root alone. A p2p round whose
// reply is never confirmed delivered must stay a PRIVATE session fact —
// no shared rebuild flag, no topic key — so another chat member can never
// resume the owner's private session. Drives the real webhook path with
// the fake Feishu as the platform stand-in.
func TestSharedSessionP2PKeepsPrivateSession999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	ft := newFeishuTest(t, `请问具体是哪条路径？`, nil)
	ft.feishu.setFailReply(true)
	if res, _ := ft.postEvent(fsMsgBody("evt-p1", "om_p1", "", "oc_p", "p2p", "user", `{"open_id":"ou_a"}`, "我的私有提问")); res != 200 {
		t.Fatalf("p2p event: %d", res)
	}
	waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == auditEntryReply && e.Audit.Outcome != auditSent
	})
	ft.eng.mu.Lock()
	flags := len(ft.eng.st.st.SharedRebuilds)
	var conv *conversation
	for _, c := range ft.eng.st.st.Convs {
		if c.Kind == "feishu" && c.Chat == "oc_p" {
			conv = c
		}
	}
	key := ""
	if conv != nil {
		key = feishuSessionKeyLocked(conv)
	}
	ft.eng.mu.Unlock()
	if flags != 0 {
		t.Fatalf("a p2p round must never flag a shared topic, got %d flags", flags)
	}
	if conv == nil {
		t.Fatalf("p2p conversation missing")
	}
	if key != "" {
		t.Fatalf("p2p conversation must keep a private session scope, got key %q", key)
	}
}

// Restart-window disclosure isolation for the controlled note relay (#999):
// the pending-disclosure flag is persisted BEFORE the Intake call, so a
// round whose reply is a system receipt (the model output became an issue
// comment the topic never saw) must keep the flag even though the receipt
// send itself is confirmed. Seeding a pending flag, then driving a bound
// topic round through the real webhook with a scripted Intake note result,
// asserts the flag survives the fully confirmed receipt delivery.
func TestSharedTopicNoteRelayKeepsPendingFlag999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	fake := newFakeFeishu("fs-secret-xyz")
	ld := &lostCommentDesk{mockDesk: newMockDesk()}
	cfg := Config{
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	resp := &dialog.Response{}
	cfg.streamFn = func(_ context.Context, _ dialog.Request, _ func(string, string)) (dialog.Response, error) {
		return *resp, nil
	}
	cfg.Feishu = FeishuConfig{
		BaseURL:           fake.server(t).URL,
		AppID:             "cli_x",
		AppSecret:         fake.secret,
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a"},
		Approvers:         []string{"ou_app"},
	}
	eng, err := newEngine(ld, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	issue, err := eng.directCreate(context.Background(), "demo", "上传格式扩展", "支持 HEIC 上传", "alice")
	if err != nil {
		t.Fatalf("directCreate: %v", err)
	}
	resp.Note = &dialog.RelayNote{Issue: issue.ID, Text: "上传还要支持 HEIC"}
	user := fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a")
	eng.mu.Lock()
	c := fsOwnedConv(eng, user, "demo", "oc_g")
	c.Root = "om_root"
	c.IssueID = issue.ID
	// A restart left a pending disclosure flag on this topic: the previous
	// round's session output was never provably delivered.
	if eng.st.st.SharedRebuilds == nil {
		eng.st.st.SharedRebuilds = map[string]string{}
	}
	key := "cli_x\x00oc_g\x00om_root"
	eng.st.st.SharedRebuilds[key] = "重启前一轮输出未确认公开送达"
	if err := eng.st.save(); err != nil {
		t.Fatalf("seed flag persist: %v", err)
	}
	eng.mu.Unlock()
	hub := newFeishuHub(eng, cfg.Feishu)
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	post := func(body string) {
		t.Helper()
		res, err := http.Post(srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post webhook: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("webhook status %d", res.StatusCode)
		}
	}
	post(fsMsgBody("evt-r1", "om_r1", "om_root", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "顺便告诉团队，上传还要支持 HEIC"))
	_ = fake.waitReply(t)
	// The controlled comment landed exactly once.
	var comments int
	for i := 0; i < 100; i++ {
		comments = len(ld.userComments("demo", issue.ID))
		if comments > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if comments != 1 {
		t.Fatalf("controlled handoff comment writes = %d, want 1", comments)
	}
	eng.mu.Lock()
	got := eng.st.st.SharedRebuilds[key]
	eng.mu.Unlock()
	if got == "" {
		t.Fatalf("a confirmed note-relay receipt must not clear the pending-disclosure flag: the model output stayed undisclosed to the topic")
	}
}
