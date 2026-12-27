package connector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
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
	if _, err := e.StartDevelopment(context.Background(), "alice", turn.ConversationID, turn.DevRound, ""); err != nil {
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
	if _, err := e.StartDevelopment(context.Background(), "alice", turn.ConversationID, turn.DevRound, ""); err == nil {
		t.Fatal("stale create must fail")
	}
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 0 {
		t.Fatalf("stale create must not write, created=%+v", desk.created)
	}
}

// The archive anchor and the trigger binding must both come from the same
// accepted message: the freshly appended message itself, never the previous
// tail and never zero on the first turn.
func TestRoundArchiveAnchorAndTriggerShareAcceptedMessage(t *testing.T) {
	desk := newArchiveMockDesk()
	cap := &captureStub{}
	cfg := archiveTestConfig(t, t.TempDir(), cap.discuss)
	h := newArchiveHandler(t, desk, cfg)
	e := h.eng

	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "web:basic:alice", Text: "第一轮需求"})
	if err != nil {
		t.Fatalf("first talk: %v", err)
	}
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	firstMsg := c.Messages[0]
	prevTail := c.Messages[len(c.Messages)-1]
	e.mu.Unlock()
	cap.mu.Lock()
	q1 := cap.reqs[0]
	cap.mu.Unlock()
	if q1.TriggerMessageID() != firstMsg.ID || q1.Event() != dialog.TriggerMessage {
		t.Fatalf("first trigger = %q/%q, want accepted message %q", q1.Event(), q1.TriggerMessageID(), firstMsg.ID)
	}
	if q1.ArchiveSeq != firstMsg.Seq || q1.ArchiveSeq == 0 {
		t.Fatalf("first archive anchor = %d, want accepted message seq %d (never zero or previous tail)", q1.ArchiveSeq, firstMsg.Seq)
	}

	turn2, err := e.Talk(context.Background(), TalkInput{
		Project: "demo", User: "web:basic:alice", ConversationID: turn.ConversationID, Text: "第二轮补充",
	})
	if err != nil {
		t.Fatalf("second talk: %v", err)
	}
	e.mu.Lock()
	c = e.st.st.Convs[turn2.ConversationID]
	secondMsg := c.Messages[len(c.Messages)-2] // user trigger, then assistant reply
	e.mu.Unlock()
	cap.mu.Lock()
	q2 := cap.reqs[1]
	cap.mu.Unlock()
	if q2.TriggerMessageID() != secondMsg.ID {
		t.Fatalf("second trigger id = %q, want accepted message %q", q2.TriggerMessageID(), secondMsg.ID)
	}
	if q2.ArchiveSeq != secondMsg.Seq || q2.ArchiveSeq == 0 {
		t.Fatalf("second archive anchor = %d, want accepted message seq %d", q2.ArchiveSeq, secondMsg.Seq)
	}
	if q2.ArchiveSeq == prevTail.Seq {
		t.Fatalf("second archive anchor reused previous tail seq %d instead of the trigger %d", prevTail.Seq, secondMsg.Seq)
	}
}

// A queued message's round anchors both its trigger and its archive sequence
// to that queued message, not to the earlier round that was running when it
// arrived.
func TestQueuedRoundArchiveAnchorMatchesQueuedMessage(t *testing.T) {
	desk := newArchiveMockDesk()
	cap := &captureStub{}
	release := make(chan struct{})
	var callMu sync.Mutex
	calls := 0
	cap.fn = func(dialog.Request) dialog.Response {
		callMu.Lock()
		calls++
		n := calls
		callMu.Unlock()
		if n == 1 {
			<-release
			return dialog.Response{Question: "第一条过时。"}
		}
		return dialog.Response{Question: "收到补充。"}
	}
	cfg := archiveTestConfig(t, t.TempDir(), cap.discuss)
	h := newArchiveHandler(t, desk, cfg)
	e := h.eng
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	type result struct {
		turn Turn
		err  error
	}
	run := func(in TalkInput) <-chan result {
		ch := make(chan result, 1)
		go func() {
			turn, err := e.Talk(ctx, in)
			ch <- result{turn, err}
		}()
		return ch
	}
	firstCh := run(TalkInput{Project: "demo", User: "web:basic:alice", Text: "第一句"})
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, c := range e.st.st.Convs {
			for _, m := range c.Messages {
				if m.Role == "user" && m.Text == "第一句" {
					return true
				}
			}
		}
		return false
	})
	e.mu.Lock()
	var convID string
	for id, c := range e.st.st.Convs {
		for _, m := range c.Messages {
			if m.Role == "user" && m.Text == "第一句" {
				convID = id
			}
		}
	}
	e.mu.Unlock()
	queued := run(TalkInput{ConversationID: convID, Project: "demo", User: "web:basic:alice", Text: "补充第二句"})
	var queuedID string
	var queuedSeq int64
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, m := range e.st.st.Convs[convID].Messages {
			if m.Text == "补充第二句" && m.RequestID != "" {
				queuedID, queuedSeq = m.ID, m.Seq
				return true
			}
		}
		return false
	})
	close(release)
	firstRes := <-firstCh
	if firstRes.err == nil || !strings.Contains(firstRes.err.Error(), "已过期") {
		t.Fatalf("first round must be discarded, got %v", firstRes.err)
	}
	if res := <-queued; res.err != nil {
		t.Fatalf("queued talk: %v", res.err)
	}
	cap.mu.Lock()
	reqs := append([]dialog.Request(nil), cap.reqs...)
	cap.mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected first + queued round, got %d requests", len(reqs))
	}
	q := reqs[1]
	if q.TriggerMessageID() != queuedID {
		t.Fatalf("queued trigger id = %q, want queued message %q", q.TriggerMessageID(), queuedID)
	}
	if q.ArchiveSeq != queuedSeq || queuedSeq == 0 {
		t.Fatalf("queued archive anchor = %d, want queued message seq %d", q.ArchiveSeq, queuedSeq)
	}
	foundTrigger := false
	for _, m := range q.Messages {
		if m.ID == queuedID {
			foundTrigger = true
		}
	}
	if !foundTrigger {
		t.Fatalf("queued round window must include its trigger %q", queuedID)
	}
}

// Several user messages journal while the first round is running. Only the
// latest accepted event may open a round; every older queued event is
// discarded without calling the model or writing, even when its own trigger
// has been pushed out of the recent 21-message window.
func TestMultipleQueuedEventsOnlyLatestRunsAndWrites(t *testing.T) {
	const queuedCount = 23
	desk := newMockDesk()
	cfg := Config{
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
		Feishu: FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret",
			Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}},
	}
	regSrv := httptest.NewServer(cfg.Registry)
	defer regSrv.Close()
	var reqMu sync.Mutex
	var reqs []dialog.Request
	releaseFirst := make(chan struct{})
	cfg.discussFn = func(ctx context.Context, q dialog.Request) (dialog.Response, error) {
		reqMu.Lock()
		reqs = append(reqs, q)
		n := len(reqs)
		reqMu.Unlock()
		if n == 1 {
			<-releaseFirst
			return dialog.Response{Question: "第一条过时。"}, nil
		}
		title := "最新范围-" + q.TriggerMessageID()
		client := intakeapi.NewClient(regSrv.URL, cfg.Token, q.Scope)
		if _, err := client.Create(ctx, q.Project, title, "## Goal\n- "+title, "req-"+q.TriggerMessageID()); err != nil {
			return dialog.Response{}, err
		}
		return dialog.Response{}, nil
	}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type result struct {
		turn Turn
		err  error
	}
	run := func(in TalkInput) <-chan result {
		ch := make(chan result, 1)
		go func() {
			turn, err := e.Talk(ctx, in)
			ch <- result{turn, err}
		}()
		return ch
	}
	firstCh := run(TalkInput{Project: "demo", User: "alice", Text: "第一条"})
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, c := range e.st.st.Convs {
			for _, m := range c.Messages {
				if m.Role == "user" && m.Text == "第一条" {
					return true
				}
			}
		}
		return false
	})
	e.mu.Lock()
	var convID string
	for id, c := range e.st.st.Convs {
		for _, m := range c.Messages {
			if m.Role == "user" && m.Text == "第一条" {
				convID = id
			}
		}
	}
	e.mu.Unlock()
	queued := make([]<-chan result, 0, queuedCount)
	var ids []string
	var seqs []int64
	for i := 0; i < queuedCount; i++ {
		text := fmt.Sprintf("排队消息-%02d", i)
		queued = append(queued, run(TalkInput{ConversationID: convID, Project: "demo", User: "alice", Text: text}))
		want := i + 2 // first user + queued messages so far
		waitUntil(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			c := e.st.st.Convs[convID]
			return c != nil && len(c.Messages) == want
		})
		e.mu.Lock()
		msg := e.st.st.Convs[convID].Messages[len(e.st.st.Convs[convID].Messages)-1]
		ids = append(ids, msg.ID)
		seqs = append(seqs, msg.Seq)
		e.mu.Unlock()
	}
	oldestID, latestID := ids[0], ids[len(ids)-1]
	latestSeq := seqs[len(seqs)-1]
	close(releaseFirst)

	if res := <-firstCh; res.err == nil || !strings.Contains(res.err.Error(), "已过期") {
		t.Fatalf("first round must be discarded, got %v", res.err)
	}
	for i, ch := range queued {
		res := <-ch
		if i == queuedCount-1 {
			if res.err != nil || res.turn.Item == nil {
				t.Fatalf("latest queued round must succeed with issue, got %+v %v", res.turn, res.err)
			}
			continue
		}
		if res.err == nil {
			t.Fatalf("older queued event %d must not run a round, got %+v", i, res.turn)
		}
		if !strings.Contains(res.err.Error(), "已过期") && !strings.Contains(res.err.Error(), "已绑定") {
			t.Fatalf("older queued event %d must be refused as superseded/bound, got %v", i, res.err)
		}
	}

	reqMu.Lock()
	gotReqs := append([]dialog.Request(nil), reqs...)
	reqMu.Unlock()
	if len(gotReqs) != 2 {
		t.Fatalf("only first + latest may reach the model, got %d requests", len(gotReqs))
	}
	latest := gotReqs[1]
	if latest.TriggerMessageID() != latestID {
		t.Fatalf("latest round trigger = %q, want latest queued %q", latest.TriggerMessageID(), latestID)
	}
	if latest.ArchiveSeq != latestSeq || latestSeq == 0 {
		t.Fatalf("latest archive anchor = %d, want latest queued seq %d", latest.ArchiveSeq, latestSeq)
	}
	for _, q := range gotReqs {
		if q.TriggerMessageID() == oldestID {
			t.Fatalf("out-of-window stale trigger %q must never reach the model", oldestID)
		}
	}
	desk.mu.Lock()
	if len(desk.created) != 1 || desk.created[0].Title != "最新范围-"+latestID {
		createdTitles := make([]string, 0, len(desk.created))
		for _, iss := range desk.created {
			createdTitles = append(createdTitles, iss.Title)
		}
		desk.mu.Unlock()
		t.Fatalf("exactly the latest scope may write, created=%v", createdTitles)
	}
	if len(desk.createReqs) != 1 || desk.createReqs[0] != "demo/req-"+latestID {
		createReqs := append([]string(nil), desk.createReqs...)
		desk.mu.Unlock()
		t.Fatalf("stale authorization must produce zero writes, createReqs=%v", createReqs)
	}
	desk.mu.Unlock()
}

// The explicit trigger identity is always present in the round window, even
// when it is older than the ordinary 21-message tail.
func TestRoundMessageWindowIncludesOutOfWindowTrigger(t *testing.T) {
	c := &conversation{}
	for i := 0; i < 30; i++ {
		c.Messages = append(c.Messages, dialog.Message{
			ID: fmt.Sprintf("m%d", i), Seq: int64(i+1) * 1000, Role: "user", At: time.Now(), Text: "历史",
		})
	}
	w := roundMessageWindow(c, "m2")
	if len(w) != 28 || w[0].ID != "m2" || w[len(w)-1].ID != "m29" {
		t.Fatalf("window with old trigger: len=%d first=%q last=%q", len(w), w[0].ID, w[len(w)-1].ID)
	}
	if normal := roundMessageWindow(c, "m29"); len(normal) != 21 || normal[0].ID != "m9" {
		t.Fatalf("normal window = len %d first %q", len(normal), normal[0].ID)
	}
}

// Freshness and the durable Pending/draft write intent share one e.mu
// critical section: a correction cannot be accepted between validation and
// commit. Before commit the create refuses with zero writes; after the intent
// is durable the external create proceeds normally and the correction is
// accepted after that commit.
func TestCreateFreshnessAndPendingAtomicUnderLock(t *testing.T) {
	desk := newMockDesk()
	e := stubEngine(t, desk, readyStub(false, "先确认范围。"), "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "初始需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	e.mu.Unlock()

	// Stale predicate is false: while it runs under e.mu no correction can
	// enter, and the refusal leaves no Pending/local intent or desk write.
	freshSeen := make(chan struct{})
	releaseFresh := make(chan struct{})
	var staleErr error
	staleDone := make(chan struct{})
	go func() {
		_, staleErr = e.createGuarded(ctx, c, dialog.Request{NextVersion: 1}, "旧范围", "## Goal\n- 旧范围", "req-stale-atomic", func() bool {
			close(freshSeen)
			<-releaseFresh
			return false
		})
		close(staleDone)
	}()
	<-freshSeen
	correctionDone := make(chan struct{})
	go func() {
		e.mu.Lock()
		e.appendMessageLocked(c, dialog.Message{Role: "user", At: time.Now(), Text: "更正：旧范围作废"})
		e.mu.Unlock()
		close(correctionDone)
	}()
	select {
	case <-correctionDone:
		t.Fatal("correction was accepted during freshness check before intent commit")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFresh)
	<-staleDone
	<-correctionDone
	if staleErr == nil {
		t.Fatal("stale guarded create must fail")
	}
	desk.mu.Lock()
	if len(desk.created) != 0 {
		created := len(desk.created)
		desk.mu.Unlock()
		t.Fatalf("stale guarded create wrote %d issues", created)
	}
	desk.mu.Unlock()
	e.mu.Lock()
	if c.Pending != nil || c.IssueID != "" || len(c.Drafts) != 0 {
		pending, issueID, drafts := c.Pending != nil, c.IssueID, len(c.Drafts)
		e.mu.Unlock()
		t.Fatalf("stale guarded create left intent: pending=%v issue=%q drafts=%d", pending, issueID, drafts)
	}
	e.mu.Unlock()

	// Fresh predicate is true and blocks under e.mu. A correction arriving now
	// must wait until Pending is durably committed; then it is accepted while
	// the already-authorized external create completes, with one write total.
	writeStarted := make(chan struct{})
	allowWrite := make(chan struct{})
	var releaseWriteOnce sync.Once
	releaseWrite := func() { releaseWriteOnce.Do(func() { close(allowWrite) }) }
	defer releaseWrite()
	desk.mu.Lock()
	desk.createHook = func() {
		close(writeStarted)
		<-allowWrite
	}
	desk.mu.Unlock()

	fresh2Seen := make(chan struct{})
	releaseFresh2 := make(chan struct{})
	var createdID string
	var freshErr error
	freshDone := make(chan struct{})
	go func() {
		iss, err := e.createGuarded(ctx, c, dialog.Request{NextVersion: 1}, "新范围", "## Goal\n- 新范围", "req-fresh-atomic", func() bool {
			close(fresh2Seen)
			<-releaseFresh2
			return true
		})
		createdID, freshErr = iss.ID, err
		close(freshDone)
	}()
	<-fresh2Seen
	correction2Done := make(chan struct{})
	go func() {
		e.mu.Lock()
		e.appendMessageLocked(c, dialog.Message{Role: "user", At: time.Now(), Text: "更正：新范围补充"})
		e.mu.Unlock()
		close(correction2Done)
	}()
	select {
	case <-correction2Done:
		t.Fatal("correction was accepted during fresh validation before intent commit")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFresh2)
	select {
	case <-writeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("external create never started after durable intent")
	}
	select {
	case <-correction2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("correction must be accepted after durable Pending commit (e.mu released for the external call)")
	}
	releaseWrite()
	<-freshDone
	if freshErr != nil || createdID == "" {
		t.Fatalf("fresh guarded create: issue=%q err=%v", createdID, freshErr)
	}
	desk.mu.Lock()
	defer desk.mu.Unlock()
	if len(desk.created) != 1 || desk.created[0].Title != "新范围" {
		t.Fatalf("expected one fresh write, created=%+v", desk.created)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if c.Pending != nil || c.IssueID != createdID {
		t.Fatalf("fresh create binding: pending=%v issue=%q want %q", c.Pending != nil, c.IssueID, createdID)
	}
}

// A user correction queued while a failing Start round is still running
// invalidates the Start button token immediately: the old click can no longer
// authorize the superseded scope, and the correction opens its own round.
func TestQueuedCorrectionInvalidatesStartTokenDuringFailingStart(t *testing.T) {
	desk := newMockDesk()
	var mu sync.Mutex
	calls := 0
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	cfg := Config{
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
		Feishu: FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret",
			Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}},
	}
	cfg.discussFn = func(context.Context, dialog.Request) (dialog.Response, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		switch n {
		case 1:
			return dialog.Response{Question: "范围清楚了。", Ready: true}, nil
		case 2:
			close(startEntered)
			<-releaseStart
			return dialog.Response{}, fmt.Errorf("start round failed")
		default:
			return dialog.Response{Question: "已按更正继续。"}, nil
		}
	}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ready, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "自动扩容"})
	if err != nil || ready.DevRound == "" {
		t.Fatalf("ready round: %+v %v", ready, err)
	}
	startCh := make(chan error, 1)
	go func() {
		_, err := e.StartDevelopment(ctx, "alice", ready.ConversationID, ready.DevRound, "")
		startCh <- err
	}()
	select {
	case <-startEntered:
	case <-ctx.Done():
		t.Fatal("start round never reached model")
	}
	followCh := make(chan struct {
		turn Turn
		err  error
	}, 1)
	go func() {
		turn, err := e.Talk(ctx, TalkInput{
			ConversationID: ready.ConversationID, Project: "demo", User: "alice", Text: "更正：改成手动扩容",
		})
		followCh <- struct {
			turn Turn
			err  error
		}{turn, err}
	}()
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, m := range e.st.st.Convs[ready.ConversationID].Messages {
			if m.Text == "更正：改成手动扩容" && m.RequestID != "" {
				return true
			}
		}
		return false
	})
	e.mu.Lock()
	tokenDuringStart := e.st.st.Convs[ready.ConversationID].DevRound
	e.mu.Unlock()
	if tokenDuringStart != "" {
		t.Fatalf("queued correction must clear the Start token immediately, still %q", tokenDuringStart)
	}
	close(releaseStart)
	if err := <-startCh; err == nil {
		t.Fatal("start round failure must be reported")
	}
	follow := <-followCh
	if follow.err != nil || follow.turn.Question == "" {
		t.Fatalf("correction round must continue: %+v %v", follow.turn, follow.err)
	}
	if _, err := e.StartDevelopment(context.Background(), "alice", ready.ConversationID, ready.DevRound, ""); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("superseded Start click must be refused as expired, got %v", err)
	}
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 0 {
		t.Fatalf("superseded Start click must not write, created=%d", created)
	}
}

// The three Pending interleavings must stay distinct: a verified success
// binds the conversation and clears Pending, an uncertain write keeps
// Pending and reconciles by the original request id, and a known failure
// before dispatch permits continued discussion. A follow-up message arriving
// while an uncertain create is outstanding must still be journalled with its
// provenance — never silently dropped, never a second create.
func TestPendingInterleavingJournalsFollowupAndReconcilesByRequestID(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.Draft == nil {
		t.Fatalf("draft round: %+v %v", turn, err)
	}

	// Uncertain write: the authorized create dispatches, the desk fails, so
	// the outcome is unknown — Pending stays, no binding, write_unknown fact.
	desk.mu.Lock()
	desk.createErr = fmt.Errorf("desk down")
	desk.mu.Unlock()
	if _, cerr := e.Confirm(ctx, "alice", turn.ConversationID, 1, nil); cerr == nil {
		t.Fatal("confirm must fail while the desk is down")
	} else {
		t.Logf("confirm error: %v", cerr)
	}
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	pendingID := ""
	if c.Pending == nil || c.IssueID != "" {
		e.mu.Unlock()
		t.Fatal("failed create with unknown outcome must keep Pending and no binding")
	}
	pendingID = c.Pending.RequestID
	e.mu.Unlock()
	if pendingID == "" {
		t.Fatal("uncertain create must keep a durable request id")
	}

	// Known-failure interleaving with a follow-up message: previously this
	// message was silently dropped (never journalled nor run). It must be
	// journalled durably with its provenance while the same authorized
	// request reconciles — never a second request id.
	// The desk is still down, so the reconciliation itself fails with the
	// uncertain-create error; the message must nevertheless be journalled.
	ft, ferr := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", ConversationID: turn.ConversationID, Text: "补充：顺带处理注册超时"})
	if ferr == nil && !strings.Contains(ft.Reply, "没有发到工单") {
		t.Fatalf("follow-up reply must state it did not reach the desk, got %q", ft.Reply)
	}
	e.mu.Lock()
	found := false
	for _, m := range c.Messages {
		if m.Role == "user" && m.Text == "补充：顺带处理注册超时" {
			found = m.ID != ""
		}
	}
	stillPending := c.Pending != nil && c.Pending.RequestID == pendingID
	e.mu.Unlock()
	if !found {
		t.Fatal("follow-up message must be journalled with provenance during uncertain create")
	}
	if !stillPending {
		t.Fatal("resume must reuse the original request id, never a second create")
	}
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 0 {
		t.Fatalf("uncertain create must not bind while the desk fails, created=%d", created)
	}

	// The desk recovers: the next interaction reconciles the same request id
	// exactly once, binds the conversation, and keeps the journalled message.
	desk.mu.Lock()
	desk.createErr = nil
	desk.mu.Unlock()
	if _, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", ConversationID: turn.ConversationID, Text: "再试一次"}); err != nil {
		t.Fatalf("resume after recovery: %v", err)
	}
	desk.mu.Lock()
	defer desk.mu.Unlock()
	if len(desk.created) != 1 || len(desk.createReqs) != 1 || desk.createReqs[0] != "demo/"+pendingID {
		t.Fatalf("resume must reconcile the original request once, created=%d reqs=%v",
			len(desk.created), desk.createReqs)
	}
}

// gatingDesk parks the resumed create inside its external desk.Create call,
// so a concurrent Talk deterministically observes busy=true while the
// click-driven resume owns the reconciliation (roundDone is nil there).
type gatingDesk struct {
	*mockDesk
	entered chan struct{}
	release chan struct{}
}

func (d *gatingDesk) Create(ctx context.Context, project, title, body, requestID string) (protocol.Issue, error) {
	d.mu.Lock()
	rel := d.release
	d.mu.Unlock()
	if rel != nil {
		d.entered <- struct{}{}
		<-rel
	}
	return d.mockDesk.Create(ctx, project, title, body, requestID)
}

// A Talk that lands while a click-driven resume (Confirm or StartDevelopment)
// is inside its external desk.Create call must be journalled durably and
// return promptly with a truthful response. It must never park on the nil
// roundDone channel until context death and reply with a spurious
// cancellation. Both click routes share the same resume path.
func TestPendingClickResumeTalkJournalledAndPromptWhileResumeInFlight(t *testing.T) {
	for _, route := range []string{"confirm", "startdev"} {
		t.Run(route, func(t *testing.T) {
			g := &gatingDesk{mockDesk: newMockDesk(), entered: make(chan struct{}, 1)}
			e := mustEngineDesk(t, g, draftScript(testDraftJSON))
			ctx := context.Background()
			var conv string
			var resumeClick func() error
			g.mu.Lock()
			g.createErr = fmt.Errorf("desk down")
			g.mu.Unlock()
			// The first click dispatches the create through the real intake
			// entry with the desk down: outcome unknown, Pending stays.
			if route == "confirm" {
				draft, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
				if err != nil || draft.Draft == nil {
					t.Fatalf("draft round: %+v %v", draft, err)
				}
				conv = draft.ConversationID
				resumeClick = func() error { _, err := e.Confirm(ctx, "alice", conv, 1, nil); return err }
				if _, cerr := e.Confirm(ctx, "alice", conv, 1, nil); cerr == nil {
					t.Fatal("confirm must fail while the desk is down")
				}
			} else {
				e.cfg.setModel(t, readyScript("范围已经清楚了。"))
				dev, derr := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
				if derr != nil || dev.DevRound == "" {
					t.Fatalf("ready round: %+v %v", dev, derr)
				}
				conv = dev.ConversationID
				devRound := dev.DevRound
				e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, ""))
				resumeClick = func() error { _, err := e.StartDevelopment(ctx, "alice", conv, devRound, ""); return err }
				// The token stays valid so the failed or uncertain round can
				// be retried; the resume settles the uncertain create.
				if _, serr := e.StartDevelopment(ctx, "alice", conv, devRound, ""); serr == nil {
					t.Fatal("start click must fail while the desk is down")
				}
			}
			e.mu.Lock()
			c := e.st.st.Convs[conv]
			if c.Pending == nil || c.IssueID != "" {
				e.mu.Unlock()
				t.Fatal("uncertain create must keep Pending without binding")
			}
			pendingID := c.Pending.RequestID
			e.mu.Unlock()

			// The desk recovers, but the resumed create parks inside its
			// external call: busy=true with no round channel.
			g.mu.Lock()
			g.createErr = nil
			g.release = make(chan struct{}) // arm the gate for the resume
			g.mu.Unlock()
			resumeDone := make(chan error, 1)
			go func() { resumeDone <- resumeClick() }()
			select {
			case <-g.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("resume click never reached desk.Create")
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				e.mu.Lock()
				parked := c.busy && c.roundDone == nil
				e.mu.Unlock()
				if parked {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("resume must hold busy without a round channel during desk.Create")
				}
				time.Sleep(5 * time.Millisecond)
			}

			// The concurrent Talk must be journalled and return promptly with
			// a truthful busy response — not the spurious 499 cancellation of
			// a wait that parked until context death.
			talkCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, terr := e.Talk(talkCtx, TalkInput{Project: "demo", User: "alice", ConversationID: conv, Text: "补充：顺带处理注册超时"})
			elapsed := time.Since(start)
			if terr == nil || !strings.Contains(terr.Error(), "会话正在处理上一条消息") {
				t.Fatalf("talk during click resume must return the truthful busy error promptly, got %v (elapsed %v)", terr, elapsed)
			}
			if phase, ok := terr.(*dialog.PhaseError); !ok || phase.Status != 409 {
				t.Fatalf("busy response must keep its 409 status, got %T %v", terr, terr)
			}
			if elapsed > time.Second {
				t.Fatalf("talk must not park until context death, elapsed %v", elapsed)
			}
			e.mu.Lock()
			journalled := false
			for _, m := range c.Messages {
				if m.Role == "user" && m.Text == "补充：顺带处理注册超时" && m.ID != "" {
					journalled = true
				}
			}
			e.mu.Unlock()
			if !journalled {
				t.Fatal("concurrent talk must be journalled durably before returning")
			}

			// The resume fails again (outcome stays unknown, Pending kept, the
			// journalled message survives), then the desk truly recovers and
			// the same request reconciles exactly once with the message kept.
			g.mu.Lock()
			g.createErr = fmt.Errorf("desk down again")
			close(g.release)
			g.release = nil // later reconciliations pass straight through
			g.mu.Unlock()
			if rerr := <-resumeDone; rerr == nil || !strings.Contains(rerr.Error(), "结果尚未确认") {
				t.Fatalf("released resume must keep the uncertain-outcome contract, got %v", rerr)
			}
			e.mu.Lock()
			if c.Pending == nil || c.Pending.RequestID != pendingID || c.IssueID != "" {
				e.mu.Unlock()
				t.Fatal("failed reconciliation must keep the original Pending")
			}
			e.mu.Unlock()
			g.mu.Lock()
			g.createErr = nil
			g.mu.Unlock()
			if _, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", ConversationID: conv, Text: "恢复后再试"}); err != nil {
				t.Fatalf("resume after recovery: %v", err)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if len(g.created) != 1 || len(g.createReqs) != 1 || g.createReqs[0] != "demo/"+pendingID {
				t.Fatalf("recovery must reconcile the original request once, created=%d reqs=%v", len(g.created), g.createReqs)
			}
			e.mu.Lock()
			bound, kept := c.IssueID != "", false
			for _, m := range c.Messages {
				if m.Role == "user" && m.Text == "补充：顺带处理注册超时" {
					kept = true
				}
			}
			e.mu.Unlock()
			if !bound || !kept {
				t.Fatalf("recovery must bind and keep the journalled follow-up, bound=%v kept=%v", bound, kept)
			}
		})
	}
}

func mustEngineDesk(t *testing.T, desk protocol.Desk, argv []string) *Engine {
	t.Helper()
	cfg := testIntake(t, argv)
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e
}
