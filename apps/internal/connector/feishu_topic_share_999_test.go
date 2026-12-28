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
// member continues without an explicit quote: the round carries no
// per-request window annotation anymore — the same-topic history travels as
// the SharedMemory transcript, with every entry labelled by its real
// speaker's stable tail, cross-topic and p2p content strictly out (#999).
func TestFSTopicFollowUpCarriesMoreThanTwoSharedMessages(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	speakers := []struct {
		openID, text string
	}{
		{"ou_aaaa1111", "需求：登录超时"},
		{"ou_bbbb2222", "建议先复现，再对比前后端超时配置"},
		{"ou_cccc3333", "补充：移动端也有"},
		{"ou_dddd4444", "日志显示网关侧先断开"},
	}
	for i, spk := range speakers {
		job := fsTopicGroupJob(spk.openID, "om_"+string(rune('a'+i)), spk.text)
		if err := hub.recordFSRef(job.ref()); err != nil {
			t.Fatalf("record %s: %v", spk.openID, err)
		}
	}
	// A plain follow-up by a fifth member carries no window annotation.
	fifth := fsTopicGroupJob("ou_eeee5555", "om_e", "按刚才的建议继续")
	if got := hub.quoteContext(fifth); got != "" {
		t.Fatalf("plain follow-up must ride the SharedMemory transcript, no window annotation: %q", got)
	}
	// The SharedMemory transcript carries every earlier entry, each labelled
	// by its real speaker's stable tail.
	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()
	joined := ""
	for _, m := range msgs {
		joined += m.Text + "\n"
	}
	for _, spk := range speakers {
		tail := spk.openID[len(spk.openID)-4:]
		if !strings.Contains(joined, "ID 尾号 "+tail) || !strings.Contains(joined, spk.text) {
			t.Fatalf("shared transcript must keep %s by tail %q: %q", spk.openID, tail, joined)
		}
	}
	if strings.Contains(joined, "ou_") {
		t.Fatalf("shared transcript must never carry raw open ids: %q", joined)
	}
	// Isolation: another topic and another member's p2p chat see none of it.
	other := fsTopicGroupJob("ou_aaaa1111", "om_other_topic", "新话题")
	other.Root = "om_root2"
	if err := hub.recordFSRef(other.ref()); err != nil {
		t.Fatalf("record other topic: %v", err)
	}
	p2p := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_p",
		Who: "feishu:p2p:oc_p:ou_aaaa1111", Kind: fsChatP2P,
		MsgID: "om_p1", User: "ou_aaaa1111", Text: "登录超时的私聊补充"}
	if err := hub.recordFSRef(p2p.ref()); err != nil {
		t.Fatalf("record p2p: %v", err)
	}
	eng.mu.Lock()
	msgs = eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	msgsOther := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root2")
	eng.mu.Unlock()
	for _, m := range msgs {
		if strings.Contains(m.Text, "私聊补充") {
			t.Fatalf("p2p content must never leak into a group topic: %q", m.Text)
		}
	}
	for _, m := range msgsOther {
		if strings.Contains(m.Text, "登录超时") {
			t.Fatalf("cross-topic isolation must hold: %q", m.Text)
		}
	}
}

// The SharedMemory trim is entry-bounded and rune-bounded, both keeping the
// newest, and the rune total is recomputed after the entry slice: a stale
// total that still counted sliced-off entries would over-drop live entries
// (#999 trim regression). Each entry is clipped at fsQuoteRunes first, so
// under the current constants the entry cap alone keeps the total within
// the rune budget — the recompute keeps that invariant true even if a
// future change loosens one of the bounds.
func TestFSSharedMemoryTrimCountsSlicedEntries(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	for i := 0; i < fsSharedMemoryMax+10; i++ {
		job := fsTopicGroupJob("ou_aaaa1111", "om_"+strings.Repeat("m", i+1), fmt.Sprintf("编号%02d", i+1))
		if err := hub.recordFSRef(job.ref()); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()
	if len(msgs) != fsSharedMemoryMax {
		t.Fatalf("entry cap must keep exactly %d, got %d", fsSharedMemoryMax, len(msgs))
	}
	if !strings.Contains(msgs[0].Text, "编号11") || !strings.Contains(msgs[len(msgs)-1].Text, "编号130") {
		t.Fatalf("trim must keep the newest window: first=%q last=%q", msgs[0].Text, msgs[len(msgs)-1].Text)
	}
	total := 0
	for _, m := range msgs {
		total += len([]rune(m.Text))
	}
	if total > fsSharedMemoryRunes {
		t.Fatalf("rune cap exceeded after trim: %d", total)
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
	// A shared-topic round (#999) now carries the Connector-rendered
	// speaker tail label ahead of any quote context, and the follow-up
	// window itself is replaced by the SharedMemory transcript; an
	// explicit quote annotation still rides the same boundary.
	label := "[本条发言人：成员 ID 尾号 " + fsIDTail("ou_e") + "]\n"
	quote := "[引用同话题成员（ID 尾号 2222）之前的消息：建议直接开工吧]"
	typed := "按李四刚才的建议，先补充复现步骤。"
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Root: "om_root", OpenID: "ou_e", Quote: quote}, fsIdentity(fsChatGrp, "chat1", "om_root", "ou_e"), typed)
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
	prefix := label + quote + "\n"
	if msg.SpokenFrom == nil || *msg.SpokenFrom != len(prefix) {
		t.Fatalf("trusted boundary missing or wrong: %v (len(prefix)=%d text=%q)", msg.SpokenFrom, len(prefix), msg.Text)
	}
	if got := msg.Text[*msg.SpokenFrom:]; got != typed {
		t.Fatalf("judgable words must be the typed text only, got %q", got)
	}
	if !strings.Contains(msg.Text, "直接开工吧") || !strings.Contains(msg.Text, "尾号 2222") {
		t.Fatalf("shared context must stay available to discussion: %q", msg.Text)
	}
	if !strings.Contains(msg.Text[:*msg.SpokenFrom], "本条发言人") {
		t.Fatalf("shared round must carry the speaker tail label ahead of the boundary: %q", msg.Text)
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
	if user.Record != nil || user.SpokenFrom == nil || *user.SpokenFrom != len(prefix) {
		t.Fatalf("persisted message lost the boundary or grew a record: %+v %+v", user.Record, user.SpokenFrom)
	}
}
