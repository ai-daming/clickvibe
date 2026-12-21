package connector

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// The Web console claims its own first round by the exact client_ref it
// submitted with the talk POST; the engine echoes it back on the round and
// on every view derived from it. A reference never outlives its round, is
// never guessed from project or start time, and matching an already terminal
// round is allowed so a short round is not missed.
func TestClientRefEchoedOnFirstRound(t *testing.T) {
	var once sync.Once
	desk := newMockDesk()
	block := make(chan struct{})
	started := make(chan string, 1)
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("查看代码", "apps/x.go")
		started <- "in"
		<-block
		return dialog.Response{Question: "需要更多信息"}, nil
	}
	e, _ := stubStreamEngine(t, desk, fn, "")
	closeIt := func() { once.Do(func() { close(block) }) }
	t.Cleanup(closeIt)

	var turn Turn
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		turn, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求", ClientRef: "cr-abc123"})
	}()
	<-started
	closeIt()
	<-done
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	conv, err := e.Conversation("alice", turn.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if conv.Round == nil || conv.Round.Ref != "cr-abc123" || conv.Round.State != RoundDone {
		t.Fatalf("round did not echo the client reference: %+v", conv.Round)
	}
	// The conversation list carries the same round shape as the snapshot.
	for _, v := range e.Conversations("alice") {
		if v.ID != turn.ConversationID {
			continue
		}
		if v.Round == nil || v.Round.Ref != "cr-abc123" {
			t.Fatalf("list item lost the client reference: %+v", v.Round)
		}
	}

	// A later round of the same conversation can never reclaim the old
	// reference: it is consumed when its round opens.
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: turn.ConversationID, Text: "补充", ClientRef: "cr-again"}); err != nil {
		t.Fatalf("second talk: %v", err)
	}
	conv, _ = e.Conversation("alice", turn.ConversationID)
	if conv.Round.Ref != "" || conv.Round.Seq != 2 {
		t.Fatalf("second round must not carry a client reference: %+v", conv.Round)
	}
}

// Concurrent first rounds in the same project each keep their own reference;
// reading the list never lets one submission claim another's round.
func TestClientRefSameProjectConcurrency(t *testing.T) {
	var gate sync.WaitGroup
	gate.Add(1)
	started := make(chan string, 2)
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		started <- "in"
		gate.Wait()
		return dialog.Response{Question: "问"}, nil
	}
	e, _ := stubStreamEngine(t, desk, fn, "")
	type result struct {
		user string
		turn Turn
	}
	done := make(chan result, 2)
	for _, user := range []string{"alice", "bob"} {
		go func(user string) {
			turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: user, Text: "需求", ClientRef: "cr-" + user})
			if err != nil {
				t.Errorf("talk %s: %v", user, err)
			}
			done <- result{user, turn}
		}(user)
	}
	<-started
	<-started
	gate.Done()
	// The completions arrive in any order; key each result by its own user.
	results := map[string]result{}
	for range 2 {
		r := <-done
		results[r.user] = r
	}
	for _, user := range []string{"alice", "bob"} {
		r := results[user]
		conv, err := e.Conversation(r.user, r.turn.ConversationID)
		if err != nil {
			t.Fatalf("conversation %s: %v", user, err)
		}
		if conv.Round == nil || conv.Round.Ref != "cr-"+user {
			t.Fatalf("%s's round lost its own reference: %+v", user, conv.Round)
		}
	}
	// Every list item carries exactly one distinct reference.
	seen := map[string]bool{}
	for _, user := range []string{"alice", "bob"} {
		for _, v := range e.Conversations(user) {
			if v.Round != nil && v.Round.Ref != "" {
				if seen[v.Round.Ref] {
					t.Fatalf("reference %s claimed twice", v.Round.Ref)
				}
				seen[v.Round.Ref] = true
			}
		}
	}
	if !seen["cr-alice"] || !seen["cr-bob"] {
		t.Fatalf("missing references in list views: %v", seen)
	}
}

// A short round that already ended before the first read is still matched by
// its reference: the terminal state is rendered, never a stuck loading state.
func TestClientRefMatchesTerminalRound(t *testing.T) {
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("整理需求", "整理结论")
		return dialog.Response{Question: "问"}, nil
	}
	e, _ := stubStreamEngine(t, desk, fn, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求", ClientRef: "cr-short"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	conv, _ := e.Conversation("alice", turn.ConversationID)
	if conv.Round == nil || conv.Round.State != RoundDone || conv.Round.Ref != "cr-short" {
		t.Fatalf("terminal round lost the reference: %+v", conv.Round)
	}
}

// The reference is validated, never clipped: an over-long submission is a
// client fix, not a silently truncated claim key.
func TestClientRefRejectedWhenTooLong(t *testing.T) {
	e, _ := stubStreamEngine(t, newMockDesk(), func(_ context.Context, _ dialog.Request, _ func(string, string)) (dialog.Response, error) {
		return dialog.Response{Question: "问"}, nil
	}, "")
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求", ClientRef: strings.Repeat("r", maxRoundRefRunes+1)})
	if err == nil || !strings.Contains(err.Error(), "client_ref") {
		t.Fatalf("expected a client_ref rejection, got %v", err)
	}
	// A multi-line reference collapses to one line before it is stored.
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求", ClientRef: "cr-x\ninject"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	conv, _ := e.Conversation("alice", turn.ConversationID)
	if conv.Round == nil || conv.Round.Ref != "cr-x inject" {
		t.Fatalf("reference not collapsed to one line: %+v", conv.Round)
	}
}

// The talk POST accepts the console's client_ref and the conversation read
// echoes it back on the round: the full HTTP path keeps the contract.
func TestClientRefThroughTalkHTTP(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "需求", "client_ref": "cr-http-1"})
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk status %d %s", res.StatusCode, raw)
	}
	var turn Turn
	if json.Unmarshal(raw, &turn) != nil {
		t.Fatalf("turn: %s", raw)
	}
	res, raw = c.do("GET", "/api/conversations/"+turn.ConversationID, "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("conversation status %d", res.StatusCode)
	}
	var conv ConvView
	if json.Unmarshal(raw, &conv) != nil || conv.Round == nil || conv.Round.Ref != "cr-http-1" || conv.Round.State != RoundDone {
		t.Fatalf("round over HTTP lost the reference: %s", raw)
	}
	if conv.Round.Events != nil && conv.Round.Events[0].Seq != 1 {
		t.Fatalf("event numbering broken: %+v", conv.Round.Events)
	}
	if time.Time.IsZero(conv.Round.StartedAt) || conv.Round.EndedAt.IsZero() {
		t.Fatalf("round timestamps missing: %+v", conv.Round)
	}
}

// The engine accepts exactly the transport layer's fixed Chinese phase
// labels; anything else collapses to the generic action phase instead of
// being trusted as display copy.
func TestRoundPhasesMatchTransportVocabulary(t *testing.T) {
	e, _ := stubStreamEngine(t, newMockDesk(), func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("查看文件", "项目文件")
		emit("搜索代码", "关键词")
		emit("读取文件", "apps/x.go")
		emit("查看附件", "需求截图.png")
		emit("整理附件", "获取原件")
		emit("整理需求", "整理草稿")
		emit("创建工单", "创建工单")
		emit("totally-unknown", "不应展示的原文")
		return dialog.Response{Question: "问"}, nil
	}, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求", ClientRef: "cr-phases"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	conv, _ := e.Conversation("alice", turn.ConversationID)
	want := []string{"查看文件", "搜索代码", "读取文件", "查看附件", "整理附件", "整理需求", "创建工单", "action"}
	if len(conv.Round.Events) != len(want) {
		t.Fatalf("event count %d, want %d", len(conv.Round.Events), len(want))
	}
	for i, ev := range conv.Round.Events {
		if ev.Phase != want[i] || ev.Seq != i+1 {
			t.Fatalf("event %d: got (%s,%d) want (%s,%d)", i, ev.Phase, ev.Seq, want[i], i+1)
		}
	}
}
