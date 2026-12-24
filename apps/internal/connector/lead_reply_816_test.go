package connector

import (
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestLeadReplyReplayAfterLostReceipt816(t *testing.T) {
	dir := t.TempDir()
	d, f, _, _ := dedupSetup(t, dir)
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "running"}
	reply := protocol.Comment{Role: "lead", RequestID: "lead-reply", Text: "有空间后可以继续验证"}
	f.setDropReply(true) // Feishu received the POST, but its response is lost.
	d.send(it, reply)
	if got := f.waitReply(t); got.rootID != "original" || !strings.Contains(got.text, reply.Text) {
		t.Fatalf("wrong delivered reply: %+v", got)
	}
	match := func(e protocol.Event) bool {
		return e.Audit.Entry == auditEntryTopicReply && e.Audit.RequestID == reply.RequestID
	}
	event := waitAudit(t, d.mockDesk, func(e protocol.Event) bool {
		return match(e) && e.Audit.Outcome == auditUnconfirmed
	})
	if !strings.Contains(event.Audit.Reason, "feishu reply") || event.Audit.MessageID != "" ||
		countAudit(d.mockDesk, func(e protocol.Event) bool { return match(e) && e.Audit.Outcome == auditSent }) != 0 {
		t.Fatalf("unknown delivery should retain its phase without claiming receipt: %+v", event.Audit)
	}

	// This provider does not deduplicate UUIDs, simulating replay after the
	// provider's UUID window. Reopening the store also drops in-memory state.
	restarted, provider, _, _ := dedupSetup(t, dir)
	restarted.send(it, reply)
	if n := provider.replyLandedCount(); n != 0 {
		t.Fatalf("unknown reply was sent again after restart: %d additional messages", n)
	}

	next := reply
	next.RequestID = "lead-follow-up"
	restarted.send(it, next)
	if got := provider.waitReply(t); got.rootID != "original" || !strings.Contains(got.text, next.Text) {
		t.Fatalf("a distinct follow-up must still reach the original topic: %+v", got)
	}
	restarted.send(it, next)
	if n := provider.replyLandedCount(); n != 1 {
		t.Fatalf("a confirmed reply was sent again: %d landed messages", n)
	}
}

func TestLeadReplyWithoutReceipt816(t *testing.T) {
	d, _, e, _ := dedupSetup(t, t.TempDir())
	h := newFeishuHub(e, e.cfg.Feishu)
	h.cli = newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	cachePatchToken(h.cli)
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "running"}
	reply := protocol.Comment{Role: "lead", RequestID: "missing-receipt", Text: "检查剩余空间"}
	h.notifyIssue(it, reply)
	event := waitAudit(t, d.mockDesk, func(e protocol.Event) bool {
		return e.Audit.Entry == auditEntryTopicReply && e.Audit.RequestID == reply.RequestID && e.Audit.Outcome != auditAttemptOutcome
	})
	if event.Audit.Outcome != auditUnconfirmed || !strings.Contains(event.Audit.Reason, "message_id") {
		t.Fatalf("reply with no receipt must remain unconfirmed: %+v", event.Audit)
	}
}

func TestLeadReplyDefiniteFailureCanRetry816(t *testing.T) {
	d, f, _, _ := dedupSetup(t, t.TempDir())
	f.mu.Lock()
	f.failToken = true
	f.mu.Unlock()
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "running"}
	reply := protocol.Comment{Role: "lead", RequestID: "token-failure", Text: "检查剩余空间"}
	d.send(it, reply)
	event := waitAudit(t, d.mockDesk, func(e protocol.Event) bool {
		return e.Audit.Entry == auditEntryTopicReply && e.Audit.RequestID == reply.RequestID && e.Audit.Outcome != auditAttemptOutcome
	})
	if event.Audit.Outcome != auditFailed || !strings.Contains(event.Audit.Reason, "99991663") ||
		strings.Contains(event.Audit.Reason, "app_secret") || f.replyLandedCount() != 0 {
		t.Fatalf("token failure should prove the reply was never sent: %+v", event.Audit)
	}

	f.mu.Lock()
	f.failToken = false
	f.mu.Unlock()
	d.send(it, reply)
	if got := f.waitReply(t); got.rootID != "original" || !strings.Contains(got.text, reply.Text) {
		t.Fatalf("wrong reply after provider recovered: %+v", got)
	}
}

func TestLeadReplyIntentSaveFailureIsDiagnosed816(t *testing.T) {
	d, f, e, _ := dedupSetup(t, t.TempDir())
	e.mu.Lock()
	statePath := e.st.path
	e.st.path = t.TempDir() // An existing directory cannot be replaced by the state file.
	e.mu.Unlock()
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "running"}
	reply := protocol.Comment{Role: "lead", RequestID: "save-failure", Text: "检查剩余空间"}
	d.send(it, reply)
	event := waitAudit(t, d.mockDesk, func(e protocol.Event) bool {
		return e.Audit.Entry == auditEntryTopicReply && e.Audit.RequestID == reply.RequestID
	})
	// Replacing a directory with a regular file reports EEXIST on macOS
	// and EISDIR on Linux.
	cause := event.Audit.Reason
	if event.Audit.Outcome != auditFailed || !strings.Contains(cause, "保存飞书话题发送记录") ||
		!(strings.HasSuffix(cause, syscall.EEXIST.Error()) || strings.HasSuffix(cause, syscall.EISDIR.Error())) ||
		f.replyLandedCount() != 0 {
		t.Fatalf("failed intent persistence must show its cause and leave Feishu untouched: %+v", event.Audit)
	}

	e.mu.Lock()
	e.st.path = statePath
	e.mu.Unlock()
	d.send(it, reply)
	if got := f.waitReply(t); got.rootID != "original" || !strings.Contains(got.text, reply.Text) {
		t.Fatalf("wrong reply after local persistence recovered: %+v", got)
	}
}
