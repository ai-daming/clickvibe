package connector

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

// Two bot configurations sharing one data directory must never cross:
// conversations, drafts, confirms and pending notifications stay with the
// app that created them, and a conversation recorded before bot
// attribution has no provable owner: neither configuration may continue it
// — a fresh message opens a new conversation with recorded attribution —
// while bindings with a trusted owner keep working across a restart.
func TestBotSwapKeepsConversationsIsolated(t *testing.T) {
	dir := t.TempDir()
	mk := func(app string) *Engine {
		cfg := testIntake(t, draftScript(testDraftJSON))
		cfg.DataDir = dir
		cfg.Feishu = FeishuConfig{AppID: app, AppSecret: "s3cret", VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"}}
		e, err := newEngine(newMockDesk(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	a := mk("cli_a")
	turn, err := a.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc1", Root: "om1"}, "ou_a", "需求A")
	if err != nil || turn.Draft == nil {
		t.Fatalf("bot A first talk: %v", err)
	}
	a.mu.Lock()
	var convAID string
	for _, c := range a.st.st.Convs {
		convAID = c.ID
		if c.Bot != "cli_a" {
			a.mu.Unlock()
			t.Fatalf("bot A conversation must record its app, got %q", c.Bot)
		}
	}
	draftsA := len(a.st.st.Convs[convAID].Drafts)
	a.mu.Unlock()

	// The same data directory now served by another app: the new bot must
	// open its own conversation and never touch bot A's session or drafts.
	b := mk("cli_b")
	turnB, err := b.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc1", Root: "om1"}, "ou_a", "需求B")
	if err != nil || turnB.Draft == nil {
		t.Fatalf("bot B first talk: %v", err)
	}
	b.mu.Lock()
	if len(b.st.st.Convs) != 2 {
		b.mu.Unlock()
		t.Fatalf("bot B must open its own conversation, got %d", len(b.st.st.Convs))
	}
	var convB *conversation
	for _, c := range b.st.st.Convs {
		if c.Bot == "cli_b" {
			convB = c
		}
	}
	if convB == nil || convB.ID == convAID {
		b.mu.Unlock()
		t.Fatal("bot B conversation missing or crossed into bot A's")
	}
	b.mu.Unlock()

	if v, ok := b.ConversationByFeishu("oc1", "ou_a"); !ok || strings.Contains(v.ID, "") && v.ID == convAID {
		t.Fatalf("bot B routing view must not see bot A's conversation: %v %v", ok, v)
	}

	// Swapping back to bot A continues bot A's own conversation with its
	// draft intact.
	turnA2, err := a.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc1", Root: "om1"}, "ou_a", "继续")
	if err != nil {
		t.Fatalf("bot A second talk: %v", err)
	}
	if turnA2.ConversationID != turn.ConversationID || turnA2.ConversationID == turnB.ConversationID {
		t.Fatalf("bot A must keep its own conversation: %s vs %s/%s", turnA2.ConversationID, turn.ConversationID, turnB.ConversationID)
	}
	a.mu.Lock()
	if got := len(a.st.st.Convs[convAID].Drafts); got != draftsA+1 {
		a.mu.Unlock()
		t.Fatalf("bot A drafts must gain exactly its own new draft: %d != %d", got, draftsA)
	}
	a.mu.Unlock()
}

func TestBotSwapKeepsQueueAndLegacyBindingAttributed(t *testing.T) {
	dir := t.TempDir()
	cfgA := testIntake(t, draftScript(testDraftJSON))
	cfgA.DataDir = dir
	cfgA.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"}}
	openA := func() *Engine {
		e, err := newEngine(newMockDesk(), cfgA)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	// Bot A receives a message that is ACKed but never starts: it stays a
	// pending notification of bot A.
	hA := &feishuHub{eng: openA(), cfg: cfgA.Feishu, queue: make(chan fsJob, 2)}
	req := httptest.NewRequest("POST", "/feishu/webhook", strings.NewReader(fsMsgBody("e-one", "om-one", "", "oc-test", "p2p", "user", fsOIDA, "需求")))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	hA.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	hA.eng = openA() // interrupt after ACK
	hA.queue = make(chan fsJob, 2)

	// Bot B on the same data directory must not restore bot A's pending job.
	cfgB := cfgA
	cfgB.Feishu.AppID = "cli_b"
	eB, err := newEngine(newMockDesk(), cfgB)
	if err != nil {
		t.Fatal(err)
	}
	hB := &feishuHub{eng: eB, cfg: cfgB.Feishu, queue: make(chan fsJob, 2)}
	hB.restore()
	if len(hB.queue) != 0 {
		t.Fatal("bot B must never send bot A's pending notification")
	}
	hA.restore()
	if len(hA.queue) != 1 {
		t.Fatal("bot A's own pending job must survive for bot A")
	}

	// A conversation recorded before bot attribution has no provable
	// owner in the persisted store: it must not be continued by either
	// configuration. Whoever speaks next opens their own conversation with
	// recorded attribution; the old session stays untouched and blocked.
	a := hA.eng
	a.mu.Lock()
	legacy := a.st.newConversation("feishu", "ou_a", "demo", "oc-legacy")
	legacy.Bot = ""
	a.st.st.Feishu["oc-legacy\x00ou_a"] = legacy.ID
	if err := a.st.save(); err != nil {
		a.mu.Unlock()
		t.Fatal(err)
	}
	a.mu.Unlock()
	// Bot B runs after a config swap (one webhook process per bot): it
	// speaks first to the legacy chat and must open its own session.
	eB, err = newEngine(newMockDesk(), cfgB)
	if err != nil {
		t.Fatal(err)
	}
	turnB, err := eB.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc-legacy"}, "ou_a", "B")
	if err != nil || turnB.ConversationID == legacy.ID {
		t.Fatalf("无归属旧会话不得被续用，应开新会话: %v %s", err, turnB.ConversationID)
	}
	// Bot A has no provable ownership either: after the config swap back
	// to A (fresh process on the same data directory), it cannot continue
	// the unattributable session any more than bot B could.
	ea, err := newEngine(newMockDesk(), cfgA)
	if err != nil {
		t.Fatal(err)
	}
	turnA, err := ea.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc-legacy"}, "ou_a", "A")
	if err != nil || turnA.ConversationID == legacy.ID || turnA.ConversationID == turnB.ConversationID {
		t.Fatalf("任一 Bot 都不得续用无归属旧会话: %v %s", err, turnA.ConversationID)
	}
	ea.mu.Lock()
	got := ea.st.st.Convs[legacy.ID]
	if got.Bot != "" || len(got.Drafts) != 0 || got.IssueID != "" {
		ea.mu.Unlock()
		t.Fatalf("无归属旧会话必须保持原样不被污染: bot=%q drafts=%d issue=%q", got.Bot, len(got.Drafts), got.IssueID)
	}
	ea.mu.Unlock()
	// Neither configuration may confirm on the unproven session either.
	if _, err := ea.Confirm(context.Background(), "ou_a", legacy.ID, 1, nil); err == nil || !strings.Contains(err.Error(), "归属未经本 Bot 配置证明") {
		t.Fatalf("无归属旧会话不得被确认: %v", err)
	}

	// A binding with trusted persisted attribution keeps working across a
	// restart: the conversation bot A just opened (owner recorded) survives
	// the process and stays exclusively bot A's.
	eA2, err := newEngine(newMockDesk(), cfgA)
	if err != nil {
		t.Fatal(err)
	}
	turnR, err := eA2.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc-legacy"}, "ou_a", "重启后续用")
	if err != nil || turnR.ConversationID != turnA.ConversationID {
		t.Fatalf("有可信归属的旧绑定重启后必须可用: %v %s vs %s", err, turnR.ConversationID, turnA.ConversationID)
	}
	eA2.mu.Lock()
	if got := eA2.st.st.Convs[turnR.ConversationID].Bot; got != "cli_a" {
		eA2.mu.Unlock()
		t.Fatalf("重启后归属必须保持, got %q", got)
	}
	eA2.mu.Unlock()
}
