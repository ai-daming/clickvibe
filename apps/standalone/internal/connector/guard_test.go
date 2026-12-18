package connector

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Reproduction: any new user message must immediately invalidate the
// previously drafted version, even when the round ends in a question or an
// error rather than a new draft.
func TestNewMessageInvalidatesDraftEvenOnQuestionTurn(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "第一版需求"})
	if err != nil {
		t.Fatalf("talk1: %v", err)
	}
	if turn.Draft == nil || turn.Draft.Version != 1 {
		t.Fatalf("expected draft v1, got %+v", turn)
	}
	// Next round only asks a question; v1 must be dead afterwards.
	e2 := mustEngine(t, desk, draftScript(`目标分支是什么？`), dir)
	turn2, err := e2.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "补充说明"})
	if err != nil {
		t.Fatalf("talk2: %v", err)
	}
	if turn2.Question == "" || turn2.Draft != nil {
		t.Fatalf("expected question turn, got %+v", turn2)
	}
	if _, err := e2.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "过期") {
		t.Fatalf("expected stale draft v1 to be refused, got %v", err)
	}
}

// Reproduction: the talk lock must be released while the model runs; a second
// message for the same conversation is refused as busy instead of queueing.
func TestTalkBusyRejectsConcurrentSameConversation(t *testing.T) {
	desk := newMockDesk()
	slow := draftScript(testDraftJSON)
	slow[2] = "sleep 1; " + slow[2]
	e := mustEngine(t, desk, slow, "")
	ctx := context.Background()
	done := make(chan struct{})
	var first Turn
	go func() {
		first, _ = e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "第一条"})
		close(done)
	}()
	var convID string
	deadline := time.Now().Add(3 * time.Second)
	for convID == "" && time.Now().Before(deadline) {
		if vs := e.Conversations("alice"); len(vs) == 1 {
			convID = vs[0].ID
		}
		time.Sleep(10 * time.Millisecond)
	}
	if convID == "" {
		t.Fatal("conversation not visible while model runs")
	}
	if _, err := e.Talk(ctx, TalkInput{ConversationID: convID, Project: "demo", User: "alice", Text: "第二条"}); err == nil || !strings.Contains(err.Error(), "正在处理") {
		t.Fatalf("expected busy refusal, got %v", err)
	}
	<-done
	if first.Draft == nil || first.Draft.Version != 1 {
		t.Fatalf("expected first talk to draft v1, got %+v", first)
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
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	e.mu.Lock()
	conv := e.st.st.Convs[turn.ConversationID]
	msgs, confirmable := len(conv.Messages), conv.Confirmable
	e.mu.Unlock()
	_, err = e.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "再改一版"})
	if err == nil || !strings.Contains(err.Error(), "已绑定") {
		t.Fatalf("expected bound-issue refusal, got %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(conv.Messages) != msgs {
		t.Fatalf("bound refusal must not append messages: %d -> %d", msgs, len(conv.Messages))
	}
	if conv.Confirmable != confirmable {
		t.Fatalf("bound refusal must not clear Confirmable: %d -> %d", confirmable, conv.Confirmable)
	}
	if len(desk.created) != 1 {
		t.Fatalf("model round must not run again, created: %d", len(desk.created))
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
	if err != nil || turn2.Draft == nil {
		t.Fatalf("talk2: %v %+v", err, turn2)
	}
	cv, err := e2.Conversation("alice", turn1.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if len(cv.Drafts) != 1 || cv.Drafts[0].Version != 2 {
		t.Fatalf("expired v1 must be hidden, got %+v", cv.Drafts)
	}
	if _, err := e2.Confirm(ctx, "alice", turn1.ConversationID, 2, nil); err != nil {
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
	if _, err := e4.Talk(ctx, TalkInput{ConversationID: turn3.ConversationID, Project: "demo", User: "alice", Text: "补充"}); err != nil {
		t.Fatalf("talk4 question round: %v", err)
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

// Conversations must not be operated across projects.
func TestCrossProjectTalkForbidden(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if _, err := e.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "other", User: "alice", Text: "跨项目"}); err == nil || !strings.Contains(err.Error(), "跨项目") {
		t.Fatalf("expected cross-project refusal, got %v", err)
	}
}

// A Web private conversation already bound to an issue must not accept a
// new draft version: the round is refused before any model or desk call.
func TestBoundIssueRejectsNewDraftVersion(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	turn2, err := e.Talk(context.Background(), TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "再改一版"})
	if err == nil || !strings.Contains(err.Error(), "已绑定") {
		t.Fatalf("expected bound-issue refusal, got turn %+v err %v", turn2, err)
	}
	if turn2.Draft != nil {
		t.Fatalf("expected no new draft, got %+v", turn2.Draft)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected single create, got %d", len(desk.created))
	}
}

// Confirm must re-run duplicate detection right before creating: a candidate
// that appeared after the draft is only allowed with an explicit ack.
func TestConfirmRequeriesDuplicatesBeforeCreate(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "登录总是超时，需要修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if len(turn.Draft.Duplicates) != 0 {
		t.Fatalf("expected no duplicates at draft time, got %+v", turn.Draft.Duplicates)
	}
	// A similar issue appears after the draft; the confirm-time recheck runs
	// the model read-only and its machine arguments now report d9.
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d9", Title: "修复登录超时"}})
	e.mu.Lock()
	e.cfg.setModel(t, draftScript(duplicateDraftJSON("d9")))
	e.mu.Unlock()
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "d9") {
		t.Fatalf("expected fresh-duplicate ack error, got %v", err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("expected no create before ack, got %d", len(desk.created))
	}
	issue, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, []string{"d9"})
	if err != nil || issue.ID == "" {
		t.Fatalf("confirm after ack: %v %v", issue, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected single create, got %d", len(desk.created))
	}
	again, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, []string{"d9"})
	if err != nil || again.ID != issue.ID {
		t.Fatalf("retry confirm must be idempotent: %v %v", again, err)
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
	if _, err := e.Reuse(ctx, "alice", turn.ConversationID, 1, "d1"); err == nil || !strings.Contains(err.Error(), "已绑定") {
		t.Fatalf("expected already-bound refusal, got %v", err)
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
