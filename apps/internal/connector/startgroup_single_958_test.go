package connector

// #958 single-item durable start-group association: the real entries that
// never went through the #957 Desk chain — the「开始开发」button on a plain
// draft (including the recovery click of an uncertain create) and the
// explicit reuse of a similar issue — must record exactly one durable
// start group per request, and the group must settle like any other.
// Ordinary discussion rounds never reach the association call sites, so
// they add no group. The evidence boundary is installed by the default
// constructor from the Desk itself, without any test-side registration.

import (
	"context"
	"errors"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskItemSet958 writes/updates one desk item the settle pass re-reads.
func deskItemSet958(t *testing.T, desk *mockDesk, issue, status string, pr protocol.PR) {
	t.Helper()
	desk.mu.Lock()
	defer desk.mu.Unlock()
	for i := range desk.items["demo"] {
		if desk.items["demo"][i].Issue.ID == issue {
			desk.items["demo"][i].Status = status
			desk.items["demo"][i].PR = pr
			return
		}
	}
	desk.items["demo"] = append(desk.items["demo"], protocol.Item{
		Project: "demo", Issue: protocol.Issue{ID: issue}, Status: status, PR: pr,
	})
}

func deskItemClose958(t *testing.T, desk *mockDesk, issue string, merged bool) {
	t.Helper()
	deskItemSet958(t, desk, issue, "closed", protocol.PR{Merged: merged})
}

// singleGroupOf958 returns the conversation's only start group, failing
// the test unless there is exactly one with exactly one item.
func singleGroupOf958(t *testing.T, e *Engine, convID string) StartGroup {
	t.Helper()
	groups := e.startGroupsOf(convID)
	if len(groups) != 1 || len(groups[0].Items) != 1 {
		t.Fatalf("want exactly one single-item start group, got %+v", groups)
	}
	g := groups[0]
	if g.Phase != RoundDone || g.Items[0].Key == "" || g.Items[0].IssueID == "" {
		t.Fatalf("single group not durably associated: %+v", g)
	}
	if g.ID != singleGroupID(g.Items[0].Key) {
		t.Fatalf("single group identity not request-keyed: %+v", g)
	}
	return g
}

// The「开始开发」button on a plain (non-scope) draft: the confirmed create
// appends exactly one request-keyed group; the failed click appends none;
// the recovery click settles the SAME journalled request into the SAME
// single group; a discussion round before any of it adds no group; the
// settled group settles once the desk confirms the end.
func TestSingleStartGroup958StartButtonRecoveryAndSettle(t *testing.T) {
	desk := newMockDesk()
	desk.createErr = errors.New("git remote: rejected")
	ctx := context.Background()
	e := mustEngine(t, desk, readyScript("范围已经清楚了。"), "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	// Ordinary discussion rounds never create a group.
	if groups := e.startGroupsOf(turn.ConversationID); len(groups) != 0 {
		t.Fatalf("discussion round appended a group: %+v", groups)
	}
	e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, ""))
	// Uncertain write: nothing confirmed, no group.
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, ""); err == nil {
		t.Fatal("expected desk failure")
	}
	if groups := e.startGroupsOf(turn.ConversationID); len(groups) != 0 {
		t.Fatalf("uncertain create appended a group: %+v", groups)
	}
	// Recovery: the same journalled request binds, one group, no twin.
	desk.mu.Lock()
	desk.createErr = nil
	desk.mu.Unlock()
	got, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, "")
	if err != nil || got.Item == nil {
		t.Fatalf("recovery click: %v %+v", err, got)
	}
	issueID := desk.created[0].ID
	g := singleGroupOf958(t, e, turn.ConversationID)
	if g.Items[0].IssueID != issueID || g.Items[0].Reused {
		t.Fatalf("group item not bound to the created issue: %+v", g.Items[0])
	}
	// A replay of the already-created receipt must never append a twin:
	// the association is keyed by the same request ID.
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	key := g.Items[0].Key
	appended := appendSingleStartGroupLocked(c, key, "修复登录超时", issueID, false, "", e.st.now())
	e.mu.Unlock()
	if appended {
		t.Fatal("same request key appended a second group")
	}
	if groups := e.startGroupsOf(turn.ConversationID); len(groups) != 1 {
		t.Fatalf("replay duplicated the group: %+v", groups)
	}
	// Still running: no settle, no dispatch.
	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)
	deskItemSet958(t, desk, issueID, "running", protocol.PR{})
	if got := e.SettleDeliveries(ctx, turn.ConversationID); len(got) != 0 {
		t.Fatalf("unsettled run settled: %v", got)
	}
	// Desk-confirmed end: the single group settles through the shared pass.
	deskItemClose958(t, desk, issueID, false)
	if got := e.settleForIssueSync(turn.ConversationID, issueID); len(got) != 1 || got[0] != g.ID {
		t.Fatalf("settle = %v, want [%s]", got, g.ID)
	}
	if rec.count() != 1 {
		t.Fatalf("dispatch count = %d, want 1", rec.count())
	}
	if s, ok := e.DeliveryDigest(turn.ConversationID, g.ID); !ok || !s.Settled {
		t.Fatalf("digest after settle: %+v ok=%v", s, ok)
	}
}

// The reuse entry (确认/沿用): adopting a similar issue records the same
// request-keyed durable group, marked reused; a refusal never appends;
// the group settles through the shared pass once the desk confirms the
// end.
func TestSingleStartGroup958ReuseEntryAndSettle(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "登录超时修复"}})
	ctx := context.Background()
	e := mustEngine(t, desk, draftScript(duplicateDraftJSON("d1")), "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "登录总是超时，需要修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if len(turn.Draft.Duplicates) != 1 {
		t.Fatalf("expected duplicate draft, got %+v", turn.Draft)
	}
	if groups := e.startGroupsOf(turn.ConversationID); len(groups) != 0 {
		t.Fatalf("draft round appended a group: %+v", groups)
	}
	// A refused reuse (stale version) appends nothing.
	if _, err := e.Reuse(ctx, "alice", turn.ConversationID, 2, "d1"); err == nil {
		t.Fatal("expected stale version refusal")
	}
	if groups := e.startGroupsOf(turn.ConversationID); len(groups) != 0 {
		t.Fatalf("refused reuse appended a group: %+v", groups)
	}
	iss, err := e.Reuse(ctx, "alice", turn.ConversationID, 1, "d1")
	if err != nil || iss.ID != "d1" {
		t.Fatalf("reuse: %v %v", iss, err)
	}
	g := singleGroupOf958(t, e, turn.ConversationID)
	if g.Items[0].IssueID != "d1" || !g.Items[0].Reused {
		t.Fatalf("reuse group item: %+v", g.Items[0])
	}
	deskItemClose958(t, desk, "d1", true)
	if got := e.settleForIssueSync(turn.ConversationID, "d1"); len(got) != 1 || got[0] != g.ID {
		t.Fatalf("settle = %v, want [%s]", got, g.ID)
	}
}

// The default constructor installs the production evidence boundary from
// the Desk itself, before any recovery or wake can fire: a settle through
// the real entry carries the Desk's evidence payload without any manual
// SetDeliveryEvidenceSource registration.
type evidenceDesk958 struct {
	*mockDesk
	payload protocol.DeliveryItemEvidence
}

func (d *evidenceDesk958) DeliveryItemEvidence(_ context.Context, project string, issueIDs []string) []protocol.DeliveryItemEvidence {
	var out []protocol.DeliveryItemEvidence
	for _, id := range issueIDs {
		ev := d.payload
		ev.IssueID = id
		ev.Project = project
		out = append(out, ev)
	}
	return out
}

func TestSingleStartGroup958EvidenceWiredByDefaultConstructor(t *testing.T) {
	desk := &evidenceDesk958{mockDesk: newMockDesk(), payload: protocol.DeliveryItemEvidence{PRHead: "h1", PRBase: "main"}}
	ctx := context.Background()
	e := mustEngineDesk(t, desk, readyScript("范围已经清楚了。"))
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, ""))
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	issueID := desk.created[0].ID
	g := singleGroupOf958(t, e, turn.ConversationID)
	// The desk's confirmed end carries the matching candidate anchors.
	deskItemSet958(t, desk.mockDesk, issueID, "closed", protocol.PR{Head: "h1", Base: "main", Merged: true})
	if got := e.settleForIssueSync(turn.ConversationID, issueID); len(got) != 1 {
		t.Fatalf("settle = %v", got)
	}
	ev := settleFactsOf(t, e, turn.ConversationID, g.ID).Facts[issueID].Evidence
	if ev == nil {
		t.Fatal("evidence source not wired by the default constructor")
	}
	if ev.PRHead != "h1" || ev.PRBase != "main" || ev.GroupID != g.ID || !ev.Merged {
		t.Fatalf("evidence binding: %+v", ev)
	}
}
