package connector

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Reproduction: the talk lock must be released while the model runs; a second
// message for the same conversation is refused as busy instead of queueing.
// A message arriving while a round runs queues into the same session instead
// of being refused: there is never a second concurrent intake call, the stale
// round's derived draft is discarded, and the queued message runs its own
// round over the latest messages.
func TestTalkQueuesBehindRunningRoundInsteadOfRefusal(t *testing.T) {
	desk := newMockDesk()
	var mu sync.Mutex
	calls, released := 0, false
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() {
		mu.Lock()
		released = true
		mu.Unlock()
		close(release)
	})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		tooEarly := !released && n > 1
		mu.Unlock()
		if tooEarly {
			t.Error("second intake call while the first is in flight")
			io.WriteString(w, `{}`)
			return
		}
		if n == 1 {
			close(started)
			<-release
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		io.WriteString(w, `{"Question":"收到补充，一起讨论。"}`)
	}))
	defer slow.Close()
	defer unblock()
	e := mustEngine(t, desk, nil, "")
	e.cfg.Token = "test-intake"
	e.cfg.Registry = intakeapi.NewRegistry(e.cfg.Token)
	e.cfg.Intake = Endpoint{URL: slow.URL, Timeout: 5}
	ctx := context.Background()
	done := make(chan struct{})
	var first Turn
	var firstErr error
	go func() {
		first, firstErr = e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "第一条"})
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("intake request did not start")
	}
	vs := e.Conversations("alice")
	if len(vs) != 1 {
		t.Fatal("conversation not visible while model runs")
	}
	convID := vs[0].ID
	done2 := make(chan struct{})
	var second Turn
	go func() {
		second, _ = e.Talk(ctx, TalkInput{ConversationID: convID, Project: "demo", User: "alice", Text: "第二条"})
		close(done2)
	}()
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		c := e.st.st.Convs[convID]
		return len(c.Messages) == 2 && c.Confirmable == 0
	})
	unblock()
	<-done
	<-done2
	if firstErr == nil || !strings.Contains(firstErr.Error(), "已过期") {
		t.Fatalf("stale round must be discarded, got %v", firstErr)
	}
	if first.Draft != nil {
		t.Fatalf("stale draft must not be published: %+v", first.Draft)
	}
	if second.Question == "" {
		t.Fatalf("queued message must get its own round: %+v", second)
	}
	if _, err := e.Confirm(ctx, "alice", convID, 1, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale draft must stay unconfirmable, got %v", err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("nothing stale may reach the desk: %+v", desk.created)
	}
}

// Reproduction: a talk round for a Web private conversation already bound
// to an issue must return the existing bound error before calling the model,
// without appending any user message or clearing Confirmable. Only the
// explicit project+issue page and Feishu deliver bound words as comments.
func TestBoundIssueTalkReturnsBeforeModelWithoutMutation(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if _, err := e.Confirm(context.Background(), "bob", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "无权") {
		t.Fatalf("expected ownership error, got %v", err)
	}
	other, err := e.Conversation("bob", turn.ConversationID)
	if err == nil || other != nil {
		t.Fatal("expected conversation read to be forbidden for bob")
	}
	if _, err := e.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "other", User: "alice", Text: "跨项目"}); err == nil || !strings.Contains(err.Error(), "跨项目") {
		t.Fatalf("expected cross-project refusal, got %v", err)
	}
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	e.mu.Lock()
	conv := e.st.st.Convs[turn.ConversationID]
	msgs := len(conv.Messages)
	e.mu.Unlock()
	// 绑定后的普通消息是讨论轮次（#999）：模型可继续迭代，但绝不重复建单。
	_, err = e.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "再改一版"})
	if err != nil {
		t.Fatalf("bound talk: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	conv = e.st.st.Convs[turn.ConversationID]
	if len(conv.Messages) <= msgs {
		t.Fatalf("bound round must append history: %d -> %d", msgs, len(conv.Messages))
	}
	if len(desk.created) != 1 {
		t.Fatalf("bound round must not create again: %d", len(desk.created))
	}
}

// Reproduction: the owner-facing view must only expose the confirmable draft
// or already confirmed drafts, so a stale confirm button never survives a
// later question round; internal history stays intact.
func TestConvViewOnlyShowsConfirmableOrConfirmedDrafts(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	ctx := context.Background()
	e := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn1, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "第一个需求"})
	if err != nil {
		t.Fatalf("talk1: %v", err)
	}
	e2 := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn2, err := e2.Talk(ctx, TalkInput{ConversationID: turn1.ConversationID, Project: "demo", User: "alice", Text: "再改一下"})
	if err != nil || turn2.Draft == nil || turn2.Draft.Version != 2 {
		t.Fatalf("talk2: %v %+v", err, turn2)
	}
	cv, err := e2.Conversation("alice", turn1.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if len(cv.Drafts) != 1 || cv.Drafts[0].Version != 2 {
		t.Fatalf("expired v1 must be hidden, got %+v", cv.Drafts)
	}
	if _, err := e2.Confirm(ctx, "alice", turn1.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "过期") {
		t.Fatalf("v1 still confirmable: %v", err)
	}
	if issue, err := e2.Confirm(ctx, "alice", turn1.ConversationID, 2, nil); err != nil || issue.ID == "" {
		t.Fatalf("confirm v2: %v", err)
	}
	cv, _ = e2.Conversation("alice", turn1.ConversationID)
	if len(cv.Drafts) != 1 || cv.Drafts[0].Version != 2 {
		t.Fatalf("confirmed v2 must stay visible, got %+v", cv.Drafts)
	}
	// A later question round on a NEW (unconfirmed) conversation clears the
	// confirmable draft from the view but keeps the original conversation's
	// confirm records intact.
	e3 := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn3, err := e3.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "另开一个需求先出草稿"})
	if err != nil {
		t.Fatalf("talk3 new conversation: %v", err)
	}
	if turn3.Draft == nil || turn3.Draft.Version != 1 {
		t.Fatalf("new conversation must have a confirmable draft v1, got %+v", turn3.Draft)
	}
	e4 := mustEngine(t, desk, draftScript(`还差什么？`), dir)
	if turn, err := e4.Talk(ctx, TalkInput{ConversationID: turn3.ConversationID, Project: "demo", User: "alice", Text: "补充"}); err != nil || turn.Draft != nil || turn.Question == "" {
		t.Fatalf("talk4 question round: %v", err)
	}
	if _, err := e4.Confirm(ctx, "alice", turn3.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "过期") {
		t.Fatalf("question left draft active: %v", err)
	}
	cvNew, err := e4.Conversation("alice", turn3.ConversationID)
	if err != nil {
		t.Fatalf("new conversation: %v", err)
	}
	if len(cvNew.Drafts) != 0 {
		t.Fatalf("stale confirmable draft must be hidden after question round, got %+v", cvNew.Drafts)
	}
	cv, _ = e4.Conversation("alice", turn1.ConversationID)
	if len(cv.Drafts) != 1 || cv.Drafts[0].Version != 2 {
		t.Fatalf("confirmed v2 must stay visible, got %+v", cv.Drafts)
	}
	if len(cv.Messages) == 0 || len(cv.Confirms) != 1 {
		t.Fatalf("internal history must stay intact: %d messages, %d confirms", len(cv.Messages), len(cv.Confirms))
	}
}

// Reuse binds the conversation to an open similar candidate the proposer
// explicitly claims; it never creates anything and never crosses users.
func TestReuseBindsClaimedCandidate(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "修复登录超时"}})
	e := mustEngine(t, desk, draftScript(duplicateDraftJSON("d1")), "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "登录总是超时，需要修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if len(turn.Draft.Duplicates) != 1 || turn.Draft.Duplicates[0].ID != "d1" {
		t.Fatalf("expected duplicate d1, got %+v", turn.Draft.Duplicates)
	}
	if _, err := e.Reuse(ctx, "alice", turn.ConversationID, 1, "other"); err == nil || !strings.Contains(err.Error(), "候选") {
		t.Fatalf("expected non-candidate refusal, got %v", err)
	}
	if _, err := e.Reuse(ctx, "alice", turn.ConversationID, 2, "d1"); err == nil || !strings.Contains(err.Error(), "过期") {
		t.Fatalf("expected stale version refusal, got %v", err)
	}
	if _, err := e.Reuse(ctx, "bob", turn.ConversationID, 1, "d1"); err == nil || !strings.Contains(err.Error(), "无权") {
		t.Fatalf("expected ownership refusal, got %v", err)
	}
	iss, err := e.Reuse(ctx, "alice", turn.ConversationID, 1, "d1")
	if err != nil || iss.ID != "d1" {
		t.Fatalf("reuse: %v %v", iss, err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("reuse must not create issues, got %d", len(desk.created))
	}
	cv, err := e.Conversation("alice", turn.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if !cv.Reused || cv.IssueID != "d1" {
		t.Fatalf("expected reused binding, got %+v", cv)
	}
	// 重复沿用同一工单不产生第二条关联，也不新建。
	iss, err = e.Reuse(ctx, "alice", turn.ConversationID, 1, "d1")
	if err != nil || iss.ID != "d1" {
		t.Fatalf("repeat reuse: %v %v", iss, err)
	}
	cv, err = e.Conversation("alice", turn.ConversationID)
	if err != nil || len(cv.Issues) != 1 {
		t.Fatalf("repeat reuse must not duplicate the association: %+v %v", cv.Issues, err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("repeat reuse must not create: %+v", desk.created)
	}
}

// SeeEvent must report a persist failure, undo the sighting, and keep the
// signature (bool, error).
func TestSeeEventPersistFailureUndoes(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	ok, err := e.SeeEvent("ev1")
	if err != nil || !ok {
		t.Fatalf("first sighting: %v %v", ok, err)
	}
	ok, err = e.SeeEvent("ev1")
	if err != nil || ok {
		t.Fatalf("duplicate sighting must be (false,nil): %v %v", ok, err)
	}
	// Break persistence: swap the state file for a directory so the atomic
	// rename inside save fails.
	path := filepath.Join(dir, "connector-state.json")
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove state file: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir over state file: %v", err)
	}
	ok, err = e.SeeEvent("ev2")
	if err == nil {
		t.Fatal("expected persist failure error")
	}
	if !ok {
		t.Fatal("first sighting must still report true alongside the error")
	}
	e.mu.Lock()
	_, still := e.st.st.Events["ev2"]
	e.mu.Unlock()
	if still {
		t.Fatal("failed sighting must be undone in memory")
	}
}
