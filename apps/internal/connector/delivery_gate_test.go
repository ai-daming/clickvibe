package connector

import (
	"context"
	"strings"
	"testing"
)

// In the original Feishu topic, consent does not take effect while a
// draft-round attachment has no confirmed delivery: 关键附件未送达时不视为
// 同意. Once every part is recorded delivered, the same confirmation
// proceeds; the facts survive a restart.
func TestConfirmBlockedUntilDraftAttachmentsDelivered(t *testing.T) {
	dir := t.TempDir()
	cfg := testIntake(t, draftScript(testDraftJSON))
	cfg.DataDir = dir
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"}}
	e, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc1", Root: "om1"}, "ou_a", "需求")
	if err != nil || turn.Draft == nil {
		t.Fatalf("talk: %v", err)
	}
	// The draft round carried an annotated image; its send result is not
	// back yet, so consent must be refused.
	e.mu.Lock()
	msgs := e.st.st.Convs[turn.ConversationID].Messages
	msgs[len(msgs)-1].Attachments = []Attachment{{ID: "m1", Name: "标注.png", ContentType: "image/png"}}
	e.st.st.Convs[turn.ConversationID].Delivery = map[string]bool{"m1": false}
	if err := e.st.save(); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()

	_, err = e.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "标注.png") || !strings.Contains(err.Error(), "尚未确认送达") {
		t.Fatalf("未送达附件必须拦下确认: %v", err)
	}
	_, err = e.Reuse(context.Background(), "ou_a", turn.ConversationID, 1, "i1")
	if err == nil || !strings.Contains(err.Error(), "尚未确认送达") {
		t.Fatalf("复用候选同样被拦下: %v", err)
	}

	if err := e.SetDelivery(turn.ConversationID, map[string]bool{"m1": true}); err != nil {
		t.Fatalf("set delivery: %v", err)
	}
	issue, err := e.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil)
	if err != nil || issue.ID == "" {
		t.Fatalf("全部送达后确认应放行: %v %v", issue.ID, err)
	}

	// The delivery fact survives a restart: the same confirm stays a
	// repeat of the same issue, and the recorded fact is still readable.
	e2, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e2.mu.Lock()
	got := e2.st.st.Convs[turn.ConversationID].Delivery["m1"]
	e2.mu.Unlock()
	if !got {
		t.Fatal("分项投递事实必须持久化")
	}
	issue2, err := e2.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil)
	if err != nil || issue2.ID != issue.ID {
		t.Fatalf("重启后重复确认不得重复建单: %v %v", issue2.ID, err)
	}
}

// A conversation without any recorded delivery fact (legacy or Web) is
// never blocked by the gate: the facts cannot be backfilled there.
func TestDeliveryGatePassesLegacyConversations(t *testing.T) {
	e := mustEngine(t, newMockDesk(), draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	msgs := e.st.st.Convs[turn.ConversationID].Messages
	msgs[len(msgs)-1].Attachments = []Attachment{{ID: "m1", Name: "标注.png"}}
	e.mu.Unlock()
	issue, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil)
	if err != nil || issue.ID == "" {
		t.Fatalf("无投递记录的会话不得被拦下: %v %v", issue.ID, err)
	}
}

// A legacy Feishu conversation carries no delivery ledger at all (nil), and
// the gate treats that provable pre-tracking state as pass-through instead
// of inventing facts it cannot backfill.
func TestDeliveryGatePassesNilLedgerLegacyFeishu(t *testing.T) {
	cfg := testIntake(t, draftScript(testDraftJSON))
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"}}
	e, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc1", Root: "om1"}, "ou_a", "需求")
	if err != nil || turn.Draft == nil {
		t.Fatalf("talk: %v", err)
	}
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	msgs := c.Messages
	msgs[len(msgs)-1].Attachments = []Attachment{{ID: "m1", Name: "标注.png"}}
	c.Delivery = nil // legacy state: no ledger was ever recorded
	e.mu.Unlock()
	issue, err := e.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil)
	if err != nil || issue.ID == "" {
		t.Fatalf("无账本的 legacy 飞书会话不得被拦下: %v %v", issue.ID, err)
	}
}

// Every new Feishu conversation starts with an empty (non-nil) delivery
// ledger, so the gate covers the windows the nil passthrough used to miss:
// before the first send, after a failed write-back, and across a restart —
// until each part is confirmed delivered, consent does not take effect.
func TestDeliveryGateCoversPreSendAndLostWriteBackWindows(t *testing.T) {
	dir := t.TempDir()
	cfg := testIntake(t, draftScript(testDraftJSON))
	cfg.DataDir = dir
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"}}
	e, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc-gate", Root: "om-gate"}, "ou_a", "需求")
	if err != nil || turn.Draft == nil {
		t.Fatalf("talk: %v", err)
	}
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	if c.Delivery == nil {
		e.mu.Unlock()
		t.Fatal("新飞书会话必须自带空投递账本")
	}
	msgs := c.Messages
	msgs[len(msgs)-1].Attachments = []Attachment{{ID: "m1", Name: "标注.png", ContentType: "image/png"}}
	if err := e.st.save(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()

	// Window 1: the draft round is not sent yet (ledger still empty).
	if _, err := e.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "尚未确认送达") {
		t.Fatalf("首次发送前必须拦下确认: %v", err)
	}

	// Window 2: the send write-back was lost or the process restarted
	// before any fact was recorded; the persisted empty ledger must
	// still keep the gate closed.
	e2, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e2.mu.Lock()
	if got := e2.st.st.Convs[turn.ConversationID].Delivery; got == nil || len(got) != 0 {
		e2.mu.Unlock()
		t.Fatalf("空账本必须以空账本持久化，不得退化成无账本: %v", got)
	}
	e2.mu.Unlock()
	if _, err := e2.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "尚未确认送达") {
		t.Fatalf("回写失败/重启窗口必须拦下确认: %v", err)
	}

	// Once every part is recorded delivered, the same confirmation proceeds.
	if err := e2.SetDelivery(turn.ConversationID, map[string]bool{"m1": true}); err != nil {
		t.Fatal(err)
	}
	issue, err := e2.Confirm(context.Background(), "ou_a", turn.ConversationID, 1, nil)
	if err != nil || issue.ID == "" {
		t.Fatalf("逐件确认送达后应放行: %v %v", issue.ID, err)
	}
}
