package connector

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

// Two bot configurations sharing one data directory must never cross:
// conversations, drafts, confirms and pending notifications stay with the
// app that created them, and a legacy conversation recorded before bot
// attribution keeps its unknown owner: no responding bot claims it and the
// chat binding stays intact.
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

	// A legacy conversation recorded before bot attribution has no
	// provable owner in the persisted store: it is never stamped by the
	// first bot that responds, and its chat/user binding stays intact.
	// Regression: bot B appears first and must not claim it.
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
	// speaks first to the legacy chat and must not adopt it.
	eB, err = newEngine(newMockDesk(), cfgB)
	if err != nil {
		t.Fatal(err)
	}
	turnB, err := eB.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc-legacy"}, "ou_a", "B")
	if err != nil || turnB.ConversationID != legacy.ID {
		t.Fatalf("legacy 会话应原地续用保持绑定: %v %s", err, turnB.ConversationID)
	}
	eB.mu.Lock()
	got := eB.st.st.Convs[legacy.ID].Bot
	eB.mu.Unlock()
	if got != "" {
		t.Fatalf("未知归属 legacy 不得被首先接话的 Bot 认领盖章, got %q", got)
	}
	// The persisted binding still proves the chat/user link: bot A's
	// configuration keeps serving the same conversation in place, still
	// without inventing an owner.
	turnA, err := a.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc-legacy"}, "ou_a", "A")
	if err != nil || turnA.ConversationID != legacy.ID {
		t.Fatalf("原绑定必须保留可供原 Bot 续用: %v %s", err, turnA.ConversationID)
	}
	a.mu.Lock()
	if got := a.st.st.Convs[legacy.ID].Bot; got != "" {
		a.mu.Unlock()
		t.Fatalf("legacy 会话归属必须保持未知, got %q", got)
	}
	a.mu.Unlock()
}
