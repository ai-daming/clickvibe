package connector

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fsTopicGroupJob builds one group-scope job in the shared topic om_root.
func fsTopicGroupJob(user, msgID, text string) fsJob {
	return fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_g", Root: "om_root",
		Who:   "feishu:group:oc_g:om_root:" + user,
		Kind:  fsChatGrp,
		MsgID: msgID, User: user, Text: text}
}

// More than two members interject in turn inside one topic, then a later
// member continues without an explicit quote: the follow-up context must
// carry every recent same-topic entry with its stable per-speaker tail —
// including the earliest one that a two-message window would have dropped —
// so "按李四刚才的建议继续" still has its context basis (#999). The window
// stays bounded and keeps cross-topic and p2p content strictly out.
func TestFSTopicFollowUpCarriesMoreThanTwoSharedMessages(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	speakers := []struct {
		openID, text string
	}{
		{"ou_aaaa1111", "需求：登录超时"},
		{"ou_bbbb2222", "建议先复现，再对比前后端超时配置"},
		{"ou_cccc3333", "补充：移动端也有"},
		{"ou_dddd4444", "日志显示网关侧先断开"},
	}
	for i, s := range speakers {
		job := fsTopicGroupJob(s.openID, "om_"+string(rune('a'+i)), s.text)
		if err := hub.recordFSRef(job.ref()); err != nil {
			t.Fatalf("record %s: %v", s.openID, err)
		}
	}
	// A plain follow-up by a fifth member sees all four earlier entries,
	// each labelled by its real speaker's stable tail.
	fifth := fsTopicGroupJob("ou_eeee5555", "om_e", "按刚才的建议继续")
	got := hub.quoteContext(fifth)
	for _, s := range speakers {
		tail := s.openID[len(s.openID)-4:]
		if !strings.Contains(got, "ID 尾号 "+tail) {
			t.Fatalf("context must name speaker %s by tail %q: %q", s.openID, tail, got)
		}
		if !strings.Contains(got, s.text) {
			t.Fatalf("context must keep the excerpt of %s: %q", s.openID, got)
		}
	}
	if strings.Contains(got, "ou_") {
		t.Fatalf("context must never carry raw open ids: %q", got)
	}
	// Isolation untouched by the wider window: another topic and another
	// member's p2p chat see none of it.
	other := fsTopicGroupJob("ou_aaaa1111", "om_other_topic", "新话题")
	other.Root = "om_root2"
	if err := hub.recordFSRef(other.ref()); err != nil {
		t.Fatalf("record other topic: %v", err)
	}
	follow := fsTopicGroupJob("ou_aaaa1111", "om_other_follow", "继续新话题")
	follow.Root = "om_root2"
	follow.Who = "feishu:group:oc_g:om_root2:ou_aaaa1111"
	if got := hub.quoteContext(follow); strings.Contains(got, "登录超时") || strings.Contains(got, "建议先复现") {
		t.Fatalf("cross-topic isolation must hold with the wider window: %q", got)
	}
	p2p := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_p",
		Who: "feishu:p2p:oc_p:ou_aaaa1111", Kind: fsChatP2P,
		MsgID: "om_p1", User: "ou_aaaa1111", Text: "登录超时的私聊补充"}
	if err := hub.recordFSRef(p2p.ref()); err != nil {
		t.Fatalf("record p2p: %v", err)
	}
	if got := hub.quoteContext(fsTopicGroupJob("ou_eeee5555", "om_g", "群里继续")); strings.Contains(got, "私聊补充") {
		t.Fatalf("p2p content must never leak into a group topic: %q", got)
	}
}

// A bounded window: when more entries than fsQuoteRecentMax exist in the
// ledger, only the newest fsQuoteRecentMax conversation entries travel, in
// oldest-first order, and cards never squeeze conversation out.
func TestFSTopicFollowUpWindowStaysBounded(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	for i := 0; i < fsQuoteRecentMax+5; i++ {
		job := fsTopicGroupJob("ou_aaaa1111", "om_"+strings.Repeat("m", i+1), fmt.Sprintf("编号%02d", i+1))
		if err := hub.recordFSRef(job.ref()); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	job := fsTopicGroupJob("ou_aaaa1111", "om_now", "继续")
	refs := hub.recentFSRefs(job, fsQuoteRecentMax)
	if len(refs) != fsQuoteRecentMax {
		t.Fatalf("window must stay bounded at %d, got %d", fsQuoteRecentMax, len(refs))
	}
	got := hub.quoteContext(job)
	for i := 1; i <= 5; i++ {
		if strings.Contains(got, fmt.Sprintf("编号%02d", i)) {
			t.Fatalf("entries beyond the window must not travel: %q", got)
		}
	}
	if !strings.Contains(got, "编号06") {
		t.Fatalf("in-window oldest entry must travel: %q", got)
	}
}

// Discussion authority stays with the typed words even when the shared
// follow-up context carries another member's start-work wording: the
// trusted spoken boundary recorded at TalkByFeishu covers the whole
// multi-entry annotation, the intake receives no fabricated record
// identity, and the judgable text is exactly what the sender typed (#999,
// same contract as the explicit-quote boundary).
func TestFSTopicFollowUpContextKeepsAuthorityWithTypedSpeaker(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已有工单"}})
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss)
	quote := "[接话上下文（同话题最近消息）] 同话题成员（ID 尾号 2222）：建议直接开工吧；助手：已收到需求。"
	typed := "按李四刚才的建议，先补充复现步骤。"
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Root: "om_root", Quote: quote}, "ou_e", typed)
	if err != nil {
		t.Fatalf("feishu follow-up talk: %v", err)
	}
	if len(cap.reqs) != 1 {
		t.Fatalf("expected one intake round, got %d", len(cap.reqs))
	}
	msg := currentMessageOf(t, lastFSRequest(cap))
	if msg.Record != nil {
		t.Fatalf("follow-up context must not fabricate a record identity: %+v", msg.Record)
	}
	if msg.SpokenFrom == nil || *msg.SpokenFrom != len(quote)+1 {
		t.Fatalf("trusted boundary missing or wrong: %+v (len(quote)=%d)", msg.SpokenFrom, len(quote))
	}
	if got := msg.Text[*msg.SpokenFrom:]; got != typed {
		t.Fatalf("judgable words must be the typed text only, got %q", got)
	}
	if !strings.Contains(msg.Text, "直接开工吧") || !strings.Contains(msg.Text, "尾号 2222") {
		t.Fatalf("shared context must stay available to discussion: %q", msg.Text)
	}
	// The persisted message keeps the same facts.
	e.mu.Lock()
	conv := e.st.st.Convs[turn.ConversationID]
	var user message
	for _, m := range conv.Messages {
		if m.Role == "user" {
			user = m
		}
	}
	e.mu.Unlock()
	if user.Record != nil || user.SpokenFrom == nil || *user.SpokenFrom != len(quote)+1 {
		t.Fatalf("persisted message lost the boundary or grew a record: %+v %+v", user.Record, user.SpokenFrom)
	}
}
