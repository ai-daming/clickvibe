package connector

// The persistent dedup of outbound server notices: the Feishu dedup uuid is
// only honoured for one hour, while a terminal re-drive or a repeated state
// callback re-emits the same stable RequestID (hash of project/issue and the
// "finish" marker) long after that window. The intent persisted before the
// POST is what keeps one completion to exactly one reply: a replay of the
// same RequestID — in the same process or after a restart — never posts a
// second copy; a definite non-send releases the claim so the redelivered
// notice retries; an unknown outcome keeps it, trading a bounded loss risk
// for the invariant that a completion never duplicates.

import (
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// dedupSetup binds one original topic over a persistent store, so a second
// engine over the same data directory reads back the same state.
func dedupSetup(t *testing.T, dir string) (*notifyDesk, *fakeFeishu, *Engine, *conversation) {
	t.Helper()
	f := newFakeFeishu("secret-dedup")
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		AppID: "test", AppSecret: f.secret, VerificationToken: "token",
		BaseURL: f.server(t).URL, AllowedUsers: []string{"uid"}, Project: "demo"}}
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original")
	c.Auto = true
	c.IssueID = "7"
	newFeishuHub(e, cfg.Feishu) // registers the notify path on d
	return d, f, e, c
}

// noReply asserts that no in-thread reply arrives within a short window.
func noReply(t *testing.T, f *fakeFeishu) {
	t.Helper()
	select {
	case r := <-f.replies:
		t.Fatalf("an unexpected duplicate reply landed: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
}

// The same stable finish RequestID redelivered — here past Feishu's one-hour
// uuid window, simulated by a plain redelivery — must not post the completion
// reply twice, across a restart too: the persisted intent outlives the
// process that first carried the notice.
func TestCompletionReplaySameRequestIDDedupedAcrossRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, f, _, _ := dedupSetup(t, dir)
	done := doneItem()
	cm := protocol.Comment{Role: "server", Text: "本次执行结束。" + done.Reply(), RequestID: "finish-dup"}
	d.send(done, cm)
	if rep := f.waitReply(t); rep.rootID != "original" {
		t.Fatalf("first completion must land on the topic root: %+v", rep)
	}
	f.waitReact(t)

	// A restarted hub over the same persisted state sees the same redelivery.
	d2, f2, e2, _ := dedupSetup(t, dir)
	d2.send(doneItem(), cm)
	noReply(t, f2)
	noReact(t, f2)
	e2.mu.Lock()
	_, kept := e2.st.st.Events[fsDedupOut+"server/original/finish-dup/0"]
	e2.mu.Unlock()
	if !kept {
		t.Fatal("the persisted outbound intent must survive the restart")
	}
}

// A definite non-send — the request provably never reached the provider —
// releases the persisted claim, so the redelivered completion notice retries
// with the same stable key and lands exactly once.
func TestCompletionDefiniteFailureAllowsRetry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, f, e, c := dedupSetup(t, dir)
	// An invalid root message id fails the send before any request leaves
	// the process: a definite non-send.
	e.mu.Lock()
	c.Root = "bad/root"
	e.mu.Unlock()
	cm := protocol.Comment{Role: "server", Text: "本次执行结束。", RequestID: "finish-retry"}
	d.send(doneItem(), cm)
	e.mu.Lock()
	_, kept := e.st.st.Events[fsDedupOut+"server/bad/root/finish-retry/0"]
	e.mu.Unlock()
	if kept {
		t.Fatal("a definite non-send must release the persisted claim")
	}
	// Once the binding is reachable again, the same stable RequestID
	// redelivers and the reply goes out.
	e.mu.Lock()
	c.Root = "original"
	e.mu.Unlock()
	d.send(doneItem(), cm)
	if rep := f.waitReply(t); rep.rootID != "original" {
		t.Fatalf("the retried completion must land on the topic root: %+v", rep)
	}
	noReply(t, f)
}

// An unknown outcome — the provider may have processed the request — keeps
// the persisted claim: a redelivery never duplicates, and no second reaction
// is attempted either.
func TestCompletionUnknownOutcomeKeepsClaim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, f, e, _ := dedupSetup(t, dir)
	f.setFailReply(true) // HTTP 500: the outcome is unknown, not a non-send
	cm := protocol.Comment{Role: "server", Text: "本次执行结束。", RequestID: "finish-unknown"}
	d.send(doneItem(), cm)
	f.waitReact(t) // the failed reply still earns its one reaction attempt
	e.mu.Lock()
	_, kept := e.st.st.Events[fsDedupOut+"server/original/finish-unknown/0"]
	e.mu.Unlock()
	if !kept {
		t.Fatal("an unknown outcome must keep the persisted claim")
	}
	f.setFailReply(false)
	d.send(doneItem(), cm)
	noReply(t, f)
	noReact(t, f)
}
