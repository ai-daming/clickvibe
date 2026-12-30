package connector

import (
	"runtime"
	"testing"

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
