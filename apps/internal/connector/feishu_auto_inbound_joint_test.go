package connector

// Joint acceptance over the real HTTP boundaries for the #1144 routes:
// an ordinary demand round through the real webhook HTTP and the real
// Intake HTTP produces an observable conversational reply, and a message
// in the dedicated auto topic lands as one comment on the REAL Server
// desk (server.Server as the Desk, its real Comment/Discussion execution),
// where the send-ledger replay reconciles against the Server's own
// discussion without a second write. Import cycles are not a concern: the
// connector's joint tests already import the Server package.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestDemandRoundRealHTTPReply: an ordinary demand message through the real
// webhook HTTP boundary, real Intake HTTP and a scripted model round comes
// back as an observable conversational reply in the same topic.
func TestDemandRoundRealHTTPReply(t *testing.T) {
	ft := newFeishuTest(t, "？", nil)
	t.Cleanup(func() { drainHub(t, ft.hub) })

	const chat, root = "oc_dem", "om_dem_root"
	if code := ft.postAndWait(fsMsgBody("evt_dem_http1", "om_dem_http1", root, chat, "group", "user", fsOIDA, "帮我理一下这个需求的范围")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	if !strings.Contains(rep.text, "？") {
		t.Fatalf("the demand round must answer through real HTTP, got %q", rep.text)
	}
	if rep.rootID != root {
		t.Fatalf("the reply must land in the demand topic, got %q", rep.rootID)
	}
	if len(ft.desk.comments) != 0 {
		t.Fatalf("an ordinary demand round never writes a desk comment: %+v", ft.desk.comments)
	}
}

// deskCommentHost records the comments the real Server writes through the
// deterministic platform host, so the test can read the authoritative
// discussion back through the Server's real Comment/Discussion execution.
type deskCommentHost struct {
	*deskAcceptHost
	mu       sync.Mutex
	comments []p.Comment
}

func (h *deskCommentHost) Comment(_ context.Context, _ string, c p.Comment) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.comments = append(h.comments, c)
	return nil
}

func (h *deskCommentHost) Comments(context.Context, string) ([]p.Comment, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]p.Comment(nil), h.comments...), nil
}

// TestAutoTopicRealServerDeskComment: a dedicated auto topic message drives
// the real Server's Comment execution; the authoritative discussion holds
// exactly one user comment keyed by the Feishu message identity, a
// send-ledger replay reconciles against the Server's own discussion and
// writes nothing, and Intake is never called.
func TestAutoTopicRealServerDeskComment(t *testing.T) {
	// The recording wrapper is the registered backend: the Server's real
	// Comment execution must be observable at the host boundary, so the
	// authoritative Discussion the replay reconciles against is the one
	// the Server itself wrote.
	desk := &deskCommentHost{deskAcceptHost: newDeskAcceptHost("ready", p.Issue{ID: "7", Title: "修复审批", Body: "让审批通知及时送达", Labels: []string{"ready"}})}
	s, _, _ := deskSetup955Host(t, desk.deskAcceptHost, desk)

	stub := &intakeStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/discuss", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		stub.hits++
		stub.mu.Unlock()
		http.Error(w, "intake unavailable", http.StatusServiceUnavailable)
	})
	intakeSrv := httptest.NewServer(mux)
	t.Cleanup(intakeSrv.Close)

	ft := &feishuTest{t: t, desk: newMockDesk(), feishu: newFakeFeishu("fs-secret-xyz")}
	cfg := testIntake(t, draftScript("？"))
	cfg.DataDir = t.TempDir()
	cfg.Intake = Endpoint{URL: intakeSrv.URL, Timeout: 10}
	cfg.Feishu = FeishuConfig{
		BaseURL: ft.feishu.server(t).URL, AppID: "cli_x", AppSecret: ft.feishu.secret, VerificationToken: "vtok-1",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app", "ou_c"}, Approvers: []string{"ou_app"},
	}
	eng, err := newEngine(s, cfg) // the REAL Server is the desk
	if err != nil {
		t.Fatalf("newEngine over the real Server: %v", err)
	}
	ft.eng = eng
	ft.hub = newFeishuHub(eng, cfg.Feishu)
	muxFeishu := http.NewServeMux()
	muxFeishu.Handle("/feishu/webhook", ft.hub)
	ft.srv = httptest.NewServer(muxFeishu)
	t.Cleanup(ft.srv.Close)
	drainHub(t, ft.hub)
	t.Cleanup(func() { drainHub(t, ft.hub) })

	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "7")

	if code := ft.postAndWait(autoEventBody("evt_rs1", "om_rs1", root, chat, "真实 Server 边界的评论")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	assertNoIntakeCall(t, stub)

	key := sendKey(fsAutoUser, "demo", "7", "feishu-om_rs1")
	ctx := context.Background()
	discussion := func() []p.Comment {
		t.Helper()
		it, cs, err := s.Discussion(ctx, "demo", "7")
		if err != nil {
			t.Fatalf("real Server discussion: %v", err)
		}
		if it.Issue.ID != "7" {
			t.Fatalf("the discussion must be issue 7, got %+v", it.Issue)
		}
		return cs
	}
	cs := discussion()
	if len(cs) != 1 || cs[0].Role != "user" ||
		cs[0].Text != "真实 Server 边界的评论" || cs[0].RequestID != key {
		t.Fatalf("the real Server must hold exactly one keyed user comment: %+v", cs)
	}

	// A replay of the same message identity enters like a restored queue
	// entry: the committed send ledger replays its own result, the desk is
	// only read and never written again.
	if _, err := ft.eng.TalkByFeishuIssue(ctx,
		FeishuRef{Chat: chat, Root: root, OpenID: "ou_a", MsgID: "om_rs1"}, "ou_a", "真实 Server 边界的评论"); err != nil {
		t.Fatalf("the committed replay must succeed: %v", err)
	}
	assertNoIntakeCall(t, stub)
	if got := desk.comments; len(got) != 1 {
		t.Fatalf("the replay must never write a second Server comment: %+v", got)
	}
	// The authoritative discussion after the replay: still exactly the one
	// original comment, read back through the Server's real execution.
	if cs := discussion(); len(cs) != 1 || cs[0].RequestID != key {
		t.Fatalf("the replay must leave exactly the original comment: %+v", cs)
	}
}
