package connector

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// pendingConv creates a conversation whose legacy create is outstanding with
// the given request id — the uncertain outcome that must keep reconciling by
// its original request id even after the channel opted in (#952).
func pendingConv(t *testing.T, e *Engine, reqID string) *conversation {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.newConversation("web", "alice", "demo", "")
	c.Pending = &draft{Version: 1, RequestID: reqID, Title: "登录超时修复", Body: "把超时从 30s 提到 60s"}
	return c
}

func phaseOf(t *testing.T, err error) (int, string) {
	t.Helper()
	var pe *dialog.PhaseError
	if !errors.As(err, &pe) {
		t.Fatalf("expected phase error, got %v", err)
	}
	return pe.Status, pe.Phase()
}

func userMessageCount(e *Engine, id, text string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, m := range e.st.st.Convs[id].Messages {
		if m.Role == "user" && m.Text == text {
			n++
		}
	}
	return n
}

func lastRequest(cap *captureStub) (int, dialog.Request) {
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) == 0 {
		return 0, dialog.Request{}
	}
	return len(cap.reqs), cap.reqs[len(cap.reqs)-1]
}

// Opted-in normal talk arriving while the legacy create is outstanding (the
// direct-resume branch): the resume keeps the original request id (one desk
// create, no replay under a fresh id, no comment), and after the verified
// resolution the journalled question continues as its own Intake round over
// the new association.
func TestOptInPendingTalkResumesThenContinuesRound(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss)
	c := pendingConv(t, e, "req-1")
	turn, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "那测试怎么覆盖？"})
	if err != nil {
		t.Fatalf("pending talk: %v", err)
	}
	// The create reconciled under the original request id, exactly once.
	if len(desk.created) != 1 {
		t.Fatalf("expected one create, got %d (%+v)", len(desk.created), desk.created)
	}
	for _, key := range desk.createReqs {
		if key != "demo/req-1" {
			t.Fatalf("create must reconcile by the original request id, got %v", desk.createReqs)
		}
	}
	if len(desk.comments) != 0 {
		t.Fatalf("reconcile must not write comments: %+v", desk.comments)
	}
	// The journalled question continued through Intake with the new scope.
	n, q := lastRequest(cap)
	if n != 1 {
		t.Fatalf("expected exactly one continued intake round, got %d", n)
	}
	if len(q.Issues) != 1 || q.Issues[0] != desk.created[0].ID {
		t.Fatalf("continued round issues = %v, want [%s]", q.Issues, desk.created[0].ID)
	}
	if got := userMessageCount(e, c.ID, "那测试怎么覆盖？"); got != 1 {
		t.Fatalf("journalled input must be appended exactly once, got %d", got)
	}
	e.mu.Lock()
	var lastID string
	for _, m := range e.st.st.Convs[c.ID].Messages {
		if m.Role == "user" {
			lastID = m.ID
		}
	}
	e.mu.Unlock()
	if q.TriggerMessageID() != lastID {
		t.Fatalf("continued round trigger = %q, want the journalled message %q", q.TriggerMessageID(), lastID)
	}
	if !strings.Contains(turn.Reply, "已创建 Issue") || !strings.Contains(turn.Reply, "继续说说。") {
		t.Fatalf("reply should carry the create receipt and the intake answer: %q", turn.Reply)
	}
}

// The already-resolved in-flight branch: the talk arrives while a round owns
// the reconciliation; by the time it stops waiting, Pending is cleared with a
// verified binding, so the journalled question continues without any create.
func TestOptInPendingResolvedInFlightContinues(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss)
	c := pendingConv(t, e, "req-1")
	e.mu.Lock()
	done := make(chan struct{})
	c.busy = true
	c.roundDone = done
	e.mu.Unlock()
	release := make(chan struct{})
	go func() {
		<-release
		e.mu.Lock()
		c.Pending = nil
		c.associateIssue("demo-7", "https://example.test/demo/issues/7", e.st.now())
		c.busy = false
		c.roundDone = nil
		e.mu.Unlock()
		close(done)
	}()
	type result struct {
		turn Turn
		err  error
	}
	out := make(chan result, 1)
	go func() {
		turn, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "刚才建的单进展如何？"})
		out <- result{turn, err}
	}()
	// The durable accept happens before the wait; once the message is
	// journalled, let the in-flight owner resolve the create.
	deadline := time.Now().Add(5 * time.Second)
	for userMessageCount(e, c.ID, "刚才建的单进展如何？") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("input must be journalled before the wait")
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(release)
	res := <-out
	if res.err != nil {
		t.Fatalf("resolved in-flight talk: %v", res.err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("already-resolved branch must not create again: %+v", desk.created)
	}
	n, q := lastRequest(cap)
	if n != 1 {
		t.Fatalf("expected one continued round, got %d", n)
	}
	if len(q.Issues) != 1 || q.Issues[0] != "demo-7" {
		t.Fatalf("continued round issues = %v, want [demo-7]", q.Issues)
	}
}

// Queue-during-round branch: a talk queued behind a running round whose
// create outcome stayed uncertain resumes the original request id after the
// wait, then continues the journalled message as its own round.
func TestOptInQueueDuringRoundResumesThenContinues(t *testing.T) {
	desk := newMockDesk()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	calls := 0
	var mu sync.Mutex
	var eng *Engine
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			once.Do(func() { close(entered) })
			<-release
			// The running round ends with an uncertain create outcome; the
			// queued message already arrived, so the round itself expires.
			eng.mu.Lock()
			for _, cc := range eng.st.st.Convs {
				cc.Pending = &draft{Version: 1, RequestID: "req-1", Title: "登录超时修复", Body: "把超时从 30s 提到 60s"}
			}
			eng.mu.Unlock()
		}
		return dialog.Response{Question: "第一轮答复。"}
	}}
	e := discussionEngine(t, desk, cap.discuss)
	eng = e
	// Round 1 runs in the background while the queued message arrives.
	type result struct {
		turn Turn
		err  error
	}
	out1 := make(chan result, 1)
	go func() {
		turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复"})
		out1 <- result{turn, err}
	}()
	<-entered
	// The first conversation only exists once Talk1 created it.
	var convID string
	deadline := time.Now().Add(5 * time.Second)
	for convID == "" {
		e.mu.Lock()
		for id := range e.st.st.Convs {
			convID = id
		}
		e.mu.Unlock()
		if convID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first conversation must exist")
		}
		time.Sleep(2 * time.Millisecond)
	}
	out2 := make(chan result, 1)
	go func() {
		turn, err := e.Talk(context.Background(), TalkInput{ConversationID: convID, Project: "demo", User: "alice", Text: "那测试怎么覆盖？"})
		out2 <- result{turn, err}
	}()
	deadline = time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		var found bool
		for _, cv := range e.st.st.Convs {
			for _, m := range cv.Messages {
				if m.Role == "user" && m.Text == "那测试怎么覆盖？" {
					found = true
				}
			}
		}
		e.mu.Unlock()
		if found || time.Now().After(deadline) {
			if !found {
				t.Fatal("queued input must be journalled before the wait")
			}
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(release)
	res1 := <-out1
	if res1.err == nil || !strings.Contains(res1.err.Error(), "已过期") {
		t.Fatalf("superseded round must expire, got %v", res1.err)
	}
	res2 := <-out2
	if res2.err != nil {
		t.Fatalf("queued talk: %v", res2.err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected one create, got %d (%+v)", len(desk.created), desk.created)
	}
	for _, key := range desk.createReqs {
		if key != "demo/req-1" {
			t.Fatalf("create must reconcile by the original request id, got %v", desk.createReqs)
		}
	}
	n, q := lastRequest(cap)
	if n != 2 {
		t.Fatalf("expected the continued round as the second call, got %d", n)
	}
	if len(q.Issues) != 1 || q.Issues[0] != desk.created[0].ID {
		t.Fatalf("continued round issues = %v, want [%s]", q.Issues, desk.created[0].ID)
	}
	if got := userMessageCount(e, convID, "那测试怎么覆盖？"); got != 1 {
		t.Fatalf("journalled input must be appended exactly once, got %d", got)
	}
	if !strings.Contains(res2.turn.Reply, "已创建 Issue") || !strings.Contains(res2.turn.Reply, "第一轮答复。") {
		t.Fatalf("reply should carry receipt and intake answer: %q", res2.turn.Reply)
	}
}

// Disabled discussion service with the channel opted in: the pending talk is
// journalled exactly once, reconciles the original request id, and returns
// the truthful kept-input phase — never a second append of the same input.
func TestOptInPendingTalkWithoutServiceKeepsInputOnce(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss)
	e.cfg.Intake.URL = ""
	c := pendingConv(t, e, "req-1")
	_, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "那测试怎么覆盖？"})
	status, phase := phaseOf(t, err)
	if status != 503 || phase != "discuss" {
		t.Fatalf("expected 503/discuss, got %d/%s (%v)", status, phase, err)
	}
	if !strings.Contains(err.Error(), "已保留") {
		t.Fatalf("kept-input wording missing: %v", err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("reconcile must still run: %+v", desk.created)
	}
	for _, key := range desk.createReqs {
		if key != "demo/req-1" {
			t.Fatalf("original request id required, got %v", desk.createReqs)
		}
	}
	if got := userMessageCount(e, c.ID, "那测试怎么覆盖？"); got != 1 {
		t.Fatalf("input must be journalled exactly once, got %d", got)
	}
	if n, _ := lastRequest(cap); n != 0 {
		t.Fatalf("no intake round may run while disabled, got %d", n)
	}
}

// A failed resume reports the truthful 建单 phase with the input kept
// durable; no intake round runs and Pending keeps its original request id.
func TestOptInPendingResumeFailureTruthfulPhase(t *testing.T) {
	desk := newMockDesk()
	desk.createErr = errors.New("desk down")
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss)
	c := pendingConv(t, e, "req-1")
	_, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "那测试怎么覆盖？"})
	status, phase := phaseOf(t, err)
	if status != 503 || phase != "建单" {
		t.Fatalf("expected 503/建单, got %d/%s (%v)", status, phase, err)
	}
	if !strings.Contains(err.Error(), "核对原请求") {
		t.Fatalf("reconcile-by-original-request wording missing: %v", err)
	}
	if got := userMessageCount(e, c.ID, "那测试怎么覆盖？"); got != 1 {
		t.Fatalf("input must stay journalled, got %d", got)
	}
	if n, _ := lastRequest(cap); n != 0 {
		t.Fatalf("no intake round may run on a failed resume, got %d", n)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.st.st.Convs[c.ID].Pending; p == nil || p.RequestID != "req-1" {
		t.Fatalf("pending must keep the original request id, got %+v", p)
	}
}

// A pending talk resumes the create with the original request id, then the
// journalled message continues as its own Intake round (#999): the reply
// carries both the create receipt and the round answer, and no comment.
func TestPendingTalkResumesThenRounds(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "继续说说。"}
	}}
	e := discussionEngine(t, desk, cap.discuss)
	c := pendingConv(t, e, "req-1")
	turn, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "那测试怎么覆盖？"})
	if err != nil {
		t.Fatalf("pending talk: %v", err)
	}
	if !strings.Contains(turn.Reply, "已创建 Issue") || !strings.Contains(turn.Reply, "继续说说。") {
		t.Fatalf("reply must carry receipt and round answer: %q", turn.Reply)
	}
	for _, key := range desk.createReqs {
		if key != "demo/req-1" {
			t.Fatalf("reconcile must keep the original request id, got %v", desk.createReqs)
		}
	}
	if len(desk.comments) != 0 {
		t.Fatalf("pending talk must not comment: %+v", desk.comments)
	}
	if n, _ := lastRequest(cap); n != 1 {
		t.Fatalf("expected exactly one intake round, got %d", n)
	}
}
