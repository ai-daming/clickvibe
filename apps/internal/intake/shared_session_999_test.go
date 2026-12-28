package intake

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regressions for the shared Feishu group-topic session boundary (#999):
// the shared key is topic-derived and disjoint from per-conversation keys,
// and the shared bootstrap carries only the Connector-rendered disclosable
// transcript — never a member's private archive.

func TestSessionScopeKeySharedTopicDisjoint(t *testing.T) {
	scopeA := &protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-a", Project: "demo"}
	scopeB := &protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-b", Project: "demo"}
	shared := "cli_a\x00oc_g\x00om_root"

	// Two members of the same topic, different private scopes and
	// conversations: the shared SessionKey collapses both onto exactly one
	// session boundary, so the topic's rounds serialize and reuse one
	// native session.
	qa := dialog.Request{IntakeScope: scopeA, SessionKey: shared}
	qb := dialog.Request{IntakeScope: scopeB, SessionKey: shared}
	if sessionScopeKey(qa) == "" || sessionScopeKey(qa) != sessionScopeKey(qb) {
		t.Fatalf("same topic must share one session key: %q vs %q", sessionScopeKey(qa), sessionScopeKey(qb))
	}
	if !sharedSessionRound(qa) || !sharedSessionRound(qb) {
		t.Fatal("SessionKey rounds must be recognized as shared")
	}
	// The shared keyspace stays disjoint from any per-conversation key, so
	// a topic and a member conversation can never collide onto one session.
	plain := dialog.Request{IntakeScope: scopeA}
	if sessionScopeKey(plain) == sessionScopeKey(qa) {
		t.Fatalf("shared key %q must never equal a per-conversation key", sessionScopeKey(qa))
	}
	// Without SessionKey the legacy scope key is unchanged.
	if want := scopeA.Channel + "\x00" + scopeA.Conversation + "\x00" + scopeA.Project; sessionScopeKey(plain) != want {
		t.Fatalf("legacy key = %q, want %q", sessionScopeKey(plain), want)
	}
	// A round without any scope keeps the empty key.
	if got := sessionScopeKey(dialog.Request{}); got != "" {
		t.Fatalf("scopeless key = %q, want empty", got)
	}
}

func TestSharedSessionBootstrapUsesTranscriptOnly(t *testing.T) {
	mem := []dialog.Message{
		{ID: "om_1", Role: "user", Text: "成员 ID 尾号 1111：登录超时"},
		{ID: "om_2", Role: "assistant", Text: "助手回复：先复现"},
		// Defensive intake filtering: non-conversation roles, attachment-
		// bearing entries, record rides and spoken-boundary entries never
		// enter the shared bootstrap, and oversized text is clipped.
		{ID: "om_3", Role: "server", Text: "服务通知不该进共享记忆"},
		{ID: "om_4", Role: "user", Text: "带附件的发言", Attachments: []dialog.Attachment{{ID: "att1"}}},
		{ID: "om_5", Role: "user", Text: "前缀", SpokenFrom: func() *int { i := 6; return &i }()},
	}
	q := dialog.Request{SessionKey: "cli_a\x00oc_g\x00om_root", SharedMemory: mem}

	rec := sharedSessionRecovery(q, true)
	if !rec.Complete {
		t.Fatal("shared bootstrap must not fail on completeness: an empty transcript is a valid empty topic")
	}
	if len(rec.Hist) != 2 {
		t.Fatalf("bootstrap hist = %d entries, want only the 2 disclosable ones: %+v", len(rec.Hist), rec.Hist)
	}
	if rec.Hist[0].Text != mem[0].Text || rec.Hist[1].Role != "assistant" {
		t.Fatalf("bootstrap entries changed: %+v", rec.Hist)
	}
	for _, m := range rec.Hist {
		if strings.Contains(m.Text, "私聊里说的成本上限") || strings.Contains(m.Text, "服务通知") || strings.Contains(m.Text, "带附件") {
			t.Fatalf("private or filtered content entered the shared bootstrap: %q", m.Text)
		}
		if len(m.Attachments) != 0 {
			t.Fatalf("attachments never ride the shared bootstrap: %+v", m)
		}
	}
	// Long entries are clipped defensively even if a future Connector bug
	// stops bounding them.
	long := []dialog.Message{{ID: "om_big", Role: "user", Text: strings.Repeat("长", sharedMemoryEntryRunes+500)}}
	rec2 := sharedSessionRecovery(dialog.Request{SessionKey: "k", SharedMemory: long}, true)
	// ClipRunes may append an ellipsis, so allow one extra rune.
	if len(rec2.Hist) != 1 || len([]rune(rec2.Hist[0].Text)) > sharedMemoryEntryRunes+1 {
		t.Fatalf("oversized entry must be clipped: %d runes", len([]rune(rec2.Hist[0].Text)))
	}
	// Entry cap keeps the newest.
	many := make([]dialog.Message, sharedMemoryMaxEntries+30)
	for i := range many {
		many[i] = dialog.Message{ID: "om_i", Role: "user", Text: "条目"}
	}
	rec3 := sharedSessionRecovery(dialog.Request{SessionKey: "k", SharedMemory: many}, true)
	if len(rec3.Hist) != sharedMemoryMaxEntries {
		t.Fatalf("entry cap: %d, want %d", len(rec3.Hist), sharedMemoryMaxEntries)
	}

	// A resumed shared session reads nothing: no private catch-up may
	// happen, because archive records are private per member.
	recLive := sharedSessionRecovery(q, false)
	if !recLive.Complete || len(recLive.Hist) != 0 || len(recLive.CatchUp) != 0 {
		t.Fatalf("resumed shared round must carry no history: %+v", recLive)
	}
}

