package connector

import (
	"runtime"

	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regressions for the shared Feishu group-topic session boundary (#999):
// the shared bootstrap transcript carries the full disclosable same-topic
// ledger — beyond the per-request follow-up window — with stable speaker
// tails and strict scope isolation, and the topic session key derives only
// from a persisted, bot-attributed group-topic conversation.

func fsSeedSharedRefs(t *testing.T, hub *feishuHub, n int) {
	t.Helper()
	speakers := []string{"ou_aaaa1111", "ou_bbbb2222", "ou_cccc3333", "ou_dddd4444"}
	for i := 0; i < n; i++ {
		job := fsTopicGroupJob(speakers[i%len(speakers)], "om_m"+string(rune('a'+i/26))+string(rune('a'+i%26)), "插话 "+string(rune('A'+i)))
		if err := hub.recordFSRef(job.ref()); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
}

// More than the retired per-request window (formerly fsQuoteRecentMax=20)
// members interleave in one topic: the shared bootstrap transcript must
// carry the whole ledger — beyond any per-request window — labelled by real
// speaker tails, with cross-topic, p2p, card and foreign bot content
// strictly excluded and no raw open ids.
func TestFSSharedMemoryCarriesBeyondWindowAndIsolates(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	const n = 20 + 5
	fsSeedSharedRefs(t, hub, n)
	// Noise that must never enter the shared transcript.
	other := fsTopicGroupJob("ou_aaaa1111", "om_xtopic", "另一话题")
	other.Root = "om_root2"
	if err := hub.recordFSRef(other.ref()); err != nil {
		t.Fatalf("record other topic: %v", err)
	}
	p2p := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_p",
		Who: "feishu:p2p:oc_p:ou_aaaa1111", Kind: fsChatP2P,
		MsgID: "om_p1", User: "ou_aaaa1111", Text: "私聊补充"}
	if err := hub.recordFSRef(p2p.ref()); err != nil {
		t.Fatalf("record p2p: %v", err)
	}
	card := fsCardRef(fsTopicGroupJob("ou_aaaa1111", "om_card", ""), "om_card_msg", "42", "")
	card.Text = "卡片文字"
	if err := hub.recordFSRef(card); err != nil {
		t.Fatalf("record card: %v", err)
	}
	foreign := fsTopicGroupJob("ou_aaaa1111", "om_foreign", "别的 bot")
	foreign.AppID = "cli_b"
	if err := hub.recordFSRef(foreign.ref()); err != nil {
		t.Fatalf("record foreign bot: %v", err)
	}

	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()

	if len(msgs) != n {
		t.Fatalf("shared transcript = %d entries, want all %d same-topic entries (> window)", len(msgs), n)
	}
	if msgs[0].Role != "user" || msgs[0].Text == "" || strings.Contains(msgs[0].ID, "om_xtopic") {
		t.Fatalf("oldest entry wrong: %+v", msgs[0])
	}
	joined := ""
	for _, m := range msgs {
		joined += m.Text + "\n"
		if m.Role != "user" && m.Role != "assistant" {
			t.Fatalf("only conversation kinds may enter: %+v", m)
		}
		if len(m.Attachments) > 0 {
			t.Fatalf("shared transcript never carries attachments: %+v", m)
		}
	}
	for _, tail := range []string{"1111", "2222", "3333", "4444"} {
		if !strings.Contains(joined, "ID 尾号 "+tail) {
			t.Fatalf("shared transcript must label speaker tail %s: %q", tail, joined)
		}
	}
	for _, banned := range []string{"ou_", "另一话题", "私聊补充", "卡片文字", "别的 bot"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("shared transcript leaked %q: %q", banned, joined)
		}
	}
}

// The transcript bounds keep the newest entries: both the entry cap and the
// total-rune cap drop from the oldest side.
func TestFSSharedMemoryBoundsKeepNewest(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	fsSeedSharedRefs(t, hub, fsSharedMemoryMax+10)
	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()
	if len(msgs) != fsSharedMemoryMax {
		t.Fatalf("entry cap: got %d, want %d", len(msgs), fsSharedMemoryMax)
	}
	// The dropped side is the oldest: the first kept entry is entry #10.
	if !strings.Contains(msgs[0].Text, "插话 K") { // 'A'+10
		t.Fatalf("entry cap must drop the oldest entries, first kept = %q", msgs[0].Text)
	}

	// Total-rune cap: seed a fresh ledger of long entries.
	hub2, eng2 := newFSRefHub(t, "")
	long := strings.Repeat("长", fsQuoteRunes)
	for i := 0; i < 300; i++ {
		job := fsTopicGroupJob("ou_aaaa1111", "om_long"+string(rune('a'+i/26))+string(rune('a'+i%26)), long)
		if err := hub2.recordFSRef(job.ref()); err != nil {
			t.Fatalf("record long %d: %v", i, err)
		}
	}
	eng2.mu.Lock()
	msgs2 := eng2.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng2.mu.Unlock()
	total := 0
	for _, m := range msgs2 {
		total += len([]rune(m.Text))
	}
	if total > fsSharedMemoryRunes {
		t.Fatalf("rune cap exceeded: %d > %d", total, fsSharedMemoryRunes)
	}
	if !strings.Contains(msgs2[len(msgs2)-1].Text, long[len(long)-1:]) {
		t.Fatalf("newest entry must survive the rune cap")
	}
}

// The topic session key derives only from a persisted, bot-attributed
// group-topic conversation; p2p, Web, rootless and legacy non-attributed
// conversations keep their own per-conversation session scope.
func TestFeishuSessionKeyRequiresAttributedGroupTopic(t *testing.T) {
	base := conversation{ID: "c1", Kind: "feishu", Project: "demo", User: "feishu:group:oc_g:om_root:ou_a", Chat: "oc_g", Root: "om_root", Bot: "cli_a"}
	if got := feishuSessionKeyLocked(&base); got != "cli_a\x00oc_g\x00om_root" {
		t.Fatalf("group topic key = %q", got)
	}
	for name, mutate := range map[string]func(*conversation){
		"p2p (empty root)": func(c *conversation) { c.Root = "" },
		"web kind":         func(c *conversation) { c.Kind = "web"; c.Bot = ""; c.Root = "" },
		"legacy unbound":   func(c *conversation) { c.Bot = "" },
		"missing chat":     func(c *conversation) { c.Chat = "" },
		"nil conversation": func(c *conversation) {},
	} {
		c := base
		c.ID = "c-" + name
		mutate(&c)
		var nilConv *conversation
		if name == "nil conversation" {
			if got := feishuSessionKeyLocked(nilConv); got != "" {
				t.Fatalf("%s: key = %q, want empty", name, got)
			}
			continue
		}
		if got := feishuSessionKeyLocked(&c); got != "" {
			t.Fatalf("%s: key = %q, want empty", name, got)
		}
	}
}

// A reply that failed or stayed unconfirmed on the platform is not provably
// disclosed to the topic: the shared-topic conversation is flagged once, the
// next round consumes the flag into the one-shot request field, and the
// intake then rebuilds the shared session generation from the ledger-only
// transcript — the undisclosed model output never reaches the next member's
// resume (#999). P2p and legacy conversations are never flagged.
func TestSharedTopicReplyFailureFlagsRebuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	ft := newFeishuTest(t, `目标分支？`, nil)
	// Member A opens the topic; the reply send fails definitely.
	ft.feishu.mu.Lock()
	ft.feishu.failReply = true
	ft.feishu.mu.Unlock()
	if res, _ := ft.postEvent(fsMsgBody("evt-1", "om_a", "", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "需求A")); res != 200 {
		t.Fatalf("first event: %d", res)
	}
	// The fake's HTTP 500 is treated as unconfirmed: the reply may or may
	// not have landed, so in both cases the model output is not provably
	// disclosed and must not linger in the shared session.
	waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == auditEntryReply && e.Audit.Outcome == auditUnconfirmed
	})
	ft.eng.mu.Lock()
	var conv *conversation
	for _, c := range ft.eng.st.st.Convs {
		if c.User == "feishu:group:oc_g:om_a:ou_a" {
			conv = c
		}
	}
	flagged := conv != nil && conv.SharedRebuild != ""
	ft.eng.mu.Unlock()
	if !flagged {
		t.Fatalf("failed shared-topic reply must flag the conversation for rebuild")
	}
	// The next round consumes the flag exactly once.
	ft.feishu.mu.Lock()
	ft.feishu.failReply = false
	ft.feishu.mu.Unlock()
	if res, _ := ft.postEvent(fsMsgBody("evt-2", "om_a2", "om_a", "oc_g", "group", "user", `{"open_id":"ou_a"}`, "继续")); res != 200 {
		t.Fatalf("second event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	ft.eng.mu.Lock()
	cleared := conv.SharedRebuild == ""
	ft.eng.mu.Unlock()
	if !cleared {
		t.Fatalf("rebuild flag must be consumed by exactly one round")
	}
}

// A member referring to another by bare nickname ("按李四刚才的建议继续")
// stays data: the only trusted speaker representation is the Connector-
// rendered stable tail of the real platform id, so a nickname can never
// select, impersonate or authorize another member, and a nickname typed by
// one member never becomes a second speaker in the shared transcript.
func TestSharedTranscriptSpeakerAttributionIsTailOnly(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	// 李四's real id is ou_lisi9999; member A (ou_aaaa1111) merely types
	// the nickname "李四" inside their own words.
	lisi := fsTopicGroupJob("ou_lisi9999", "om_l", "先复现，再看网关日志")
	if err := hub.recordFSRef(lisi.ref()); err != nil {
		t.Fatalf("record 李四: %v", err)
	}
	a := fsTopicGroupJob("ou_aaaa1111", "om_a", "按李四刚才的建议继续，我先试了")
	if err := hub.recordFSRef(a.ref()); err != nil {
		t.Fatalf("record A: %v", err)
	}
	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()
	if len(msgs) != 2 {
		t.Fatalf("transcript entries = %d, want 2", len(msgs))
	}
	if !strings.Contains(msgs[0].Text, "ID 尾号 9999") || strings.Contains(msgs[0].Text, "ou_lisi") {
		t.Fatalf("李四's entry must be attributed by tail only: %q", msgs[0].Text)
	}
	if !strings.Contains(msgs[1].Text, "ID 尾号 1111") || !strings.Contains(msgs[1].Text, "按李四刚才的建议") {
		t.Fatalf("the nickname mention stays inside A's own tail-labelled entry: %q", msgs[1].Text)
	}
}
