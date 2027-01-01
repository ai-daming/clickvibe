package connector

// The explicit completion mark of an original Feishu topic: the 🎉 banner in
// the completion reply and exactly one ✅ reaction on the topic root. The
// marker persists before the POST, so duplicate completion notices, a
// restart, or an unknown reaction outcome never post the reaction twice;
// a failed reaction logs one bounded redacted line and blocks nothing.

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func doneSetup(t *testing.T) (*notifyDesk, *fakeFeishu, *Engine, *feishuHub) {
	t.Helper()
	f := newFakeFeishu("secret-done")
	cfg := FeishuConfig{AppID: "test", AppSecret: f.secret, VerificationToken: "token", BaseURL: f.server(t).URL, AllowedUsers: []string{"uid"}, Project: "demo"}
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, Config{Feishu: cfg})
	if err != nil {
		t.Fatal(err)
	}
	h := newFeishuHub(e, cfg)
	if d.send == nil {
		t.Fatal("server comments are not connected to Feishu")
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original")
	c.Auto = true
	c.IssueID = "7"
	return d, f, e, h
}

func doneItem() protocol.Item {
	return protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "closed",
		PR: protocol.PR{Merged: true, URL: "https://github.com/ai-daming/clickvibe/pull/1"}, TargetBranch: "dev"}
}

// noReact asserts that no reaction POST arrives within a short window.
func noReact(t *testing.T, f *fakeFeishu) {
	t.Helper()
	select {
	case req := <-f.reacts:
		t.Fatalf("an unexpected reaction landed: %q", req)
	case <-time.After(300 * time.Millisecond):
	}
}

// A completed issue's completion notice carries the explicit completion
// banner, and the topic root receives exactly one ✅ reaction; a duplicate
// completion notice never posts a second one.
func TestCompletionMarksTopicDoneExactlyOnce(t *testing.T) {
	t.Parallel()
	d, f, e, _ := doneSetup(t)
	done := doneItem()
	d.send(done, protocol.Comment{Role: "server", Text: "本次执行结束。" + done.Reply(), RequestID: "finish-1"})
	rep := f.waitReply(t)
	if rep.rootID != "original" || !strings.Contains(rep.text, "🎉 已完成") || !strings.Contains(rep.text, "dev") {
		t.Fatalf("the completion reply lost its explicit banner: %+v", rep)
	}
	if got := f.waitReact(t); got != "original\x00DONE" {
		t.Fatalf("the root message must receive one DONE reaction: %q", got)
	}
	if c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original"); c.DoneMarked == "" {
		t.Fatal("the completion marker must persist after the POST")
	}
	// A duplicate completion notice (a new request id, as a repeated state
	// callback or a second lease release would carry) replies but never
	// reacts again.
	d.send(done, protocol.Comment{Role: "server", Text: "本次执行结束。" + done.Reply(), RequestID: "finish-2"})
	f.waitReply(t)
	noReact(t, f)
}

// A pre-armed persisted marker — what a restart reads back — suppresses the
// reaction POST entirely: the fact was already carried once.
func TestDoneMarkerSuppressesReactionAfterRestart(t *testing.T) {
	t.Parallel()
	d, f, e, _ := doneSetup(t)
	e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original").DoneMarked = fsProgressSentinel
	d.send(doneItem(), protocol.Comment{Role: "server", Text: "本次执行结束。", RequestID: "finish-3"})
	f.waitReply(t)
	noReact(t, f)
}

// A failed reaction POST leaves one bounded redacted line and no duplicate
// attempt: the completion reply still lands, and a later completion notice
// does not retry the reaction (the outcome may be unknown).
func TestCompletionReactionFailureIsBoundedAndQuiet(t *testing.T) {
	t.Parallel()
	d, f, _, h := doneSetup(t)
	f.setFailReact(true)
	var buf bytes.Buffer
	prev := h.logf
	h.logf = func(format string, args ...any) { fmt.Fprintf(&buf, format, args...) }
	t.Cleanup(func() { h.logf = prev })
	done := doneItem()
	d.send(done, protocol.Comment{Role: "server", Text: "本次执行结束。" + done.Reply(), RequestID: "finish-4"})
	if rep := f.waitReply(t); !strings.Contains(rep.text, "🎉 已完成") {
		t.Fatalf("a failed reaction must not block the completion reply: %+v", rep)
	}
	noReact(t, f)
	d.send(done, protocol.Comment{Role: "server", Text: "本次执行结束。" + done.Reply(), RequestID: "finish-5"})
	f.waitReply(t)
	noReact(t, f)
	line := buf.String()
	if !strings.Contains(line, "feishu 完成 reaction") {
		t.Fatalf("the failure must stay diagnosable in one line: %q", line)
	}
	if strings.Contains(line, f.secret) || strings.Contains(line, "internal error from fake feishu") {
		t.Fatalf("the failure line must not leak credentials or raw provider text: %q", line)
	}
}

// An open issue's server notice never arms the completion reaction, and a
// closed-but-unmerged (partially delivered) notice does not either.
func TestCompletionReactionOnlyOnClosedAndMerged(t *testing.T) {
	t.Parallel()
	d, f, _, _ := doneSetup(t)
	open := doneItem()
	open.Status = "approval"
	open.PR.Merged = false
	d.send(open, protocol.Comment{Role: "server", Text: "等待批准", RequestID: "gate"})
	f.waitReply(t)
	noReact(t, f)
	partial := doneItem()
	partial.Status = "paused"
	partial.PR.Merged = true
	d.send(partial, protocol.Comment{Role: "server", Text: "已部分交付", RequestID: "partial"})
	f.waitReply(t)
	noReact(t, f)
}

// When the completion reply itself fails, the topic root still receives its
// ✅ reaction exactly once: the terminal mark must not depend on the
// banner reply's delivery.
func TestCompletionReactionDespiteFailedReply(t *testing.T) {
	t.Parallel()
	// The hub's own log sink is captured: the process-wide logger stays
	// untouched, so parallel tests never clobber it.
	d, f, _, h := doneSetup(t)
	f.setFailReply(true)
	var buf bytes.Buffer
	prev := h.logf
	h.logf = func(format string, args ...any) { fmt.Fprintf(&buf, format, args...) }
	t.Cleanup(func() { h.logf = prev })
	d.send(doneItem(), protocol.Comment{Role: "server", Text: "本次执行结束。", RequestID: "finish-6"})
	if got := f.waitReact(t); got != "original\x00DONE" {
		t.Fatalf("a failed completion reply must still arm the reaction: %q", got)
	}
	noReact(t, f)
	line := buf.String()
	if !strings.Contains(line, "飞书话题通知未确认") {
		t.Fatalf("the failed reply must stay diagnosable in one line: %q", line)
	}
	if strings.Contains(line, f.secret) {
		t.Fatalf("the failure line must not leak credentials: %q", line)
	}
}
