package connector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// captureStub records every discuss request so tests can assert on the
// current-event identity the connector actually sends.
type captureStub struct {
	mu   sync.Mutex
	reqs []dialog.Request
	done chan struct{} // closed after the first request when non-nil
	fn   func(dialog.Request) dialog.Response
}

func (c *captureStub) discuss(ctx context.Context, q dialog.Request) (dialog.Response, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, q)
	if c.done != nil && len(c.reqs) == 1 {
		close(c.done)
		c.done = nil
	}
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		return fn(q), nil
	}
	return dialog.Response{Question: "继续说说。"}, nil
}

// The connector must label an ordinary message round with TriggerMessage
// bound to the accepted triggering message's own ID, not just "the last
// message".
func TestTalkTriggerMessageBoundToAcceptedMessage(t *testing.T) {
	cap := &captureStub{}
	e := stubEngine(t, newMockDesk(), cap.discuss, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	cap.mu.Unlock()
	if got := q.Event(); got != dialog.TriggerMessage {
		t.Fatalf("message round event = %q, want %q", got, dialog.TriggerMessage)
	}
	e.mu.Lock()
	var msgID string
	for _, m := range e.st.st.Convs[turn.ConversationID].Messages {
		if m.Role == "user" && m.Text == "修复登录超时" {
			msgID = m.ID
		}
	}
	e.mu.Unlock()
	if msgID == "" {
		t.Fatal("accepted user message must carry a stable ID")
	}
	if q.TriggerMessageID() != msgID {
		t.Fatalf("trigger message id = %q, want accepted message id %q", q.TriggerMessageID(), msgID)
	}
}

// The「开始开发」click is an operation event: no message in the window may be
// presented as the user's current utterance, even the assistant suggestion
// the button came with.
func TestStartDevelopmentTriggerStartWithoutUtterance(t *testing.T) {
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "范围已经清楚了。", Ready: true}
	}}
	e := stubEngine(t, newMockDesk(), cap.discuss, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	cap.mu.Lock()
	n := len(cap.reqs)
	cap.mu.Unlock()
	if _, err := e.StartDevelopment(context.Background(), "alice", turn.ConversationID, turn.DevRound); err != nil {
		t.Fatalf("click: %v", err)
	}
	cap.mu.Lock()
	q := cap.reqs[n]
	last := q.Messages[len(q.Messages)-1]
	cap.mu.Unlock()
	if got := q.Event(); got != dialog.TriggerStart {
		t.Fatalf("start round event = %q, want %q", got, dialog.TriggerStart)
	}
	if q.TriggerMessageID() != "" {
		t.Fatalf("start round must carry no triggering message, got %q", q.TriggerMessageID())
	}
	if last.Role != "assistant" {
		t.Fatalf("start window should end with the assistant reply, got role %q", last.Role)
	}
}

// A message queued behind a running round opens its own round bound to that
// queued message, not to the message the earlier round consumed.
func TestQueuedMessageBindsItsOwnTrigger(t *testing.T) {
	cap := &captureStub{}
	first := make(chan struct{})
	release := make(chan struct{})
	cap.mu.Lock()
	cap.done = first
	cap.mu.Unlock()
	cap.fn = func(dialog.Request) dialog.Response {
		// The first (ordinary) round blocks until the follow-up is queued.
		<-release
		return dialog.Response{Question: "收到。"}
	}
	desk := newMockDesk()
	e := stubEngine(t, desk, cap.discuss, "")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	type result struct {
		turn Turn
		err  error
	}
	runTalk := func(in TalkInput) <-chan result {
		ch := make(chan result, 1)
		go func() {
			turn, err := e.Talk(ctx, in)
			ch <- result{turn, err}
		}()
		return ch
	}
	runTalk(TalkInput{Project: "demo", User: "alice", Text: "第一句"})
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("first round never started")
	}
	convID := ""
	deadline0 := time.Now().Add(5 * time.Second)
	for convID == "" && time.Now().Before(deadline0) {
		e.mu.Lock()
		for id, c := range e.st.st.Convs {
			for _, m := range c.Messages {
				if m.Role == "user" && m.Text == "第一句" {
					convID = id
				}
			}
		}
		e.mu.Unlock()
		if convID == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if convID == "" {
		t.Fatal("conversation never created")
	}
	// Queue behind the running first round; its wait closes the first round
	// before the queued message runs as its own round.
	queuedTalk := runTalk(TalkInput{ConversationID: convID, Project: "demo", User: "alice", Text: "补充第二句"})
	// Wait until the queued message is journalled, then let the first round
	// finish so the queued message can run.
	deadline := time.Now().Add(5 * time.Second)
	queued := false
	for !queued && time.Now().Before(deadline) {
		e.mu.Lock()
		for _, m := range e.st.st.Convs[convID].Messages {
			if m.Role == "user" && m.Text == "补充第二句" {
				queued = true
			}
		}
		e.mu.Unlock()
		if !queued {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !queued {
		t.Fatal("follow-up was never queued")
	}
	close(release)
	if res := <-queuedTalk; res.err != nil {
		t.Fatalf("queued talk: %v", res.err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for cap.lenReqs() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	cap.mu.Unlock()
	if got := q.Event(); got != dialog.TriggerMessage || q.TriggerMessageID() == "" {
		t.Fatalf("queued round event=%q id=%q", got, q.TriggerMessageID())
	}
	e.mu.Lock()
	want := ""
	for _, m := range e.st.st.Convs[convID].Messages {
		if m.Role == "user" && m.Text == "补充第二句" {
			want = m.ID
		}
	}
	e.mu.Unlock()
	if want == "" || q.TriggerMessageID() != want {
		t.Fatalf("queued trigger id = %q, want queued message id %q", q.TriggerMessageID(), want)
	}
}

func (c *captureStub) lenReqs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}

// fillMessages pre-loads a conversation at the live trim cap so a mid-round
// append plus trim keeps the length at the baseline while the tail sequence
// still moves.
func fillMessages(t *testing.T, e *Engine, id string) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[id]
	for len(c.Messages) < maxMessagesPerCov {
		c.Messages = append(c.Messages, dialog.Message{Role: "user", At: time.Now(), Text: "历史"})
	}
}

// A newer accepted message invalidates the in-flight round even when
// trimming keeps the message count at the baseline: no stale draft may be
// published over it.
func TestStaleRoundInvalidatedAcrossTrimming(t *testing.T) {
	cap := &captureStub{}
	e := stubEngine(t, newMockDesk(), cap.discuss, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "第一句"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	fillMessages(t, e, turn.ConversationID)
	var injected bool
	cap.fn = func(dialog.Request) dialog.Response {
		if !injected {
			injected = true
			e.mu.Lock()
			c := e.st.st.Convs[turn.ConversationID]
			e.appendMessageLocked(c, dialog.Message{Role: "user", At: time.Now(), Text: "补充：还要支持深色模式"})
			trimMessages(c)
			e.mu.Unlock()
		}
		return dialog.Response{Question: "过时的追问。"}
	}
	_, err = e.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "再来一句"})
	if err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale round must be invalidated across trimming, got %v", err)
	}
	// The stale derived question must not appear as a published reply.
	e.mu.Lock()
	last := e.st.st.Convs[turn.ConversationID].Messages[len(e.st.st.Convs[turn.ConversationID].Messages)-1]
	e.mu.Unlock()
	if strings.Contains(last.Text, "过时的追问") {
		t.Fatalf("stale derived result must not be published: %q", last.Text)
	}
}

// A create that races a newer accepted message across trimming must be
// refused by the create gate: zero writes reach the desk.
func TestStaleCreateRefusedAcrossTrimming(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, readyScript("范围已经清楚了。"), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	fillMessages(t, e, turn.ConversationID)

	inject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		c := e.st.st.Convs[turn.ConversationID]
		e.appendMessageLocked(c, dialog.Message{Role: "user", At: time.Now(), Text: "补充：还要支持深色模式"})
		trimMessages(c)
		e.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer inject.Close()

	script := []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
curl -fsS --noproxy '*' "$INJECT/inject" >/dev/null || exit 24
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_create_issue","arguments":{"title":"修复登录超时","body":"正文"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 已提交。`, "start"}
	e.cfg.setModel(t, script)
	t.Setenv("INJECT", inject.URL)
	// setModel passes argv only; the script reads INJECT from the process
	// environment seeded above.
	if _, err := e.StartDevelopment(context.Background(), "alice", turn.ConversationID, turn.DevRound); err == nil {
		t.Fatal("stale create must fail")
	}
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 0 {
		t.Fatalf("stale create must not write, created=%+v", desk.created)
	}
}
