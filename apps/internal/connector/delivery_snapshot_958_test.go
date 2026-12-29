package connector

// Tests for the #958 connector injection: the round's dialog request
// carries the conversation's own settled delivery snapshots, scoped to
// this round's associated issues and built purely from the durable
// settlement records.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestDeliverySnapshots958InjectionScopeAndOrder: only durably settled
// groups whose items hit the round's associated issues travel; each entry
// keeps the settled group's own evidence payload with its version binding;
// an unsettled group's facts never masquerade as a delivered version; the
// newest settled group comes first.
func TestDeliverySnapshots958InjectionScopeAndOrder(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), t.TempDir())
	e.SetDeliveryEvidenceSource(&stubEvidence{evs: map[string]p.DeliveryItemEvidence{
		"demo-1": {IssueID: "demo-1", PRHead: "head-v1-1", PRBase: "base", Tests: "go test ./internal/connector -count=1（v1）", Models: "zai/glm-5.3"},
		"demo-4": {IssueID: "demo-4", PRHead: "head-v1-4", PRBase: "base", Tests: "go test ./internal/connector -count=1（v1-4）"},
	}})
	deskSetItem(h, "demo-1", "closed", true)
	deskSetItem(h, "demo-2", "running", false) // start B still executing
	deskSetItem(h, "demo-4", "closed", true)
	gOld := StartGroup{ID: "sg-old", Round: "rnd-old", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000000, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "o1", Key: "o1", State: p.DeskItemReleased, IssueID: "demo-1"}}}
	gNew := StartGroup{ID: "sg-new", Round: "rnd-new", Revision: 2, Phase: RoundDone, UpdatedAt: time.Unix(1700000001, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "n1", Key: "n1", State: p.DeskItemReleased, IssueID: "demo-2"}}}
	c := settleConv(t, e, []StartGroup{gOld, gNew})
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 || got[0] != "sg-old" {
		t.Fatalf("settle = %v, want only sg-old", got)
	}

	// Associated issue of the settled group: exactly one snapshot, newest
	// settled group first, minimal binding payload intact — no summary
	// digest with other items' titles travels, only the group binding and
	// this issue's own evidence entry (which re-states the group/version/
	// project binding itself).
	got := e.deliverySnapshotsLocked(c, []string{"demo-1"}, false)
	if len(got) != 1 || got[0].GroupID != "sg-old" {
		t.Fatalf("snapshots for demo-1: %+v", got)
	}
	s := got[0]
	if s.At.IsZero() {
		t.Fatalf("snapshot must carry the settle time: %+v", s)
	}
	if len(got[0].Evidence) != 1 {
		t.Fatalf("snapshot evidence: %+v", got[0].Evidence)
	}
	ev := got[0].Evidence[0]
	if ev.IssueID != "demo-1" || ev.PRHead != "head-v1-1" || ev.Tests != "go test ./internal/connector -count=1（v1）" || ev.Models != "zai/glm-5.3" {
		t.Fatalf("snapshot payload wrong: %+v", ev)
	}
	if ev.GroupID != "sg-old" || ev.Version == "" || ev.Project != "demo" {
		t.Fatalf("snapshot binding incomplete: %+v", ev)
	}

	// An issue of the still-executing group travels nothing: its group is
	// not settled, so its partial facts can never present as delivered.
	if got := e.deliverySnapshotsLocked(c, []string{"demo-2"}, false); len(got) != 0 {
		t.Fatalf("unsettled group leaked: %+v", got)
	}

	// A second settled group delivering the same issue replaces the older
	// snapshot position (newest first), and an unassociated issue stays out.
	gOld2 := StartGroup{ID: "sg-old2", Round: "rnd-old2", Revision: 3, Phase: RoundDone, UpdatedAt: time.Unix(1700000005, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "o2", Key: "o2", State: p.DeskItemReleased, IssueID: "demo-1"}}}
	c.StartGroups = append(c.StartGroups, gOld2)
	e.SetDeliveryEvidenceSource(&stubEvidence{evs: map[string]p.DeliveryItemEvidence{
		"demo-1": {IssueID: "demo-1", PRHead: "head-v2-1", PRBase: "base", Tests: "v2"},
	}})
	e.mu.Lock()
	if err := e.saveLocked(); err != nil {
		t.Fatal("save:", err)
	}
	e.mu.Unlock()
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 || got[0] != "sg-old2" {
		t.Fatalf("second settle = %v", got)
	}
	got = e.deliverySnapshotsLocked(c, []string{"demo-1", "demo-99"}, false)
	if len(got) != 2 || got[0].GroupID != "sg-old2" || got[0].Evidence[0].PRHead != "head-v2-1" ||
		got[1].GroupID != "sg-old" || got[1].Evidence[0].PRHead != "head-v1-1" {
		t.Fatalf("snapshots order/binding wrong: %+v", got)
	}
}

// TestDeliverySnapshots958SharedRoundScope drives the real shared-round
// entry (roundLocked) of a Feishu group-topic conversation whose settled
// group delivered two issues: demo-1 was card-disclosed to the topic
// (structured SharedIssues ledger fact), demo-4 was never disclosed. The
// dispatched request must carry only demo-1's evidence entry — demo-4's
// tests and title stay in the connector's durable state — and the payload
// must stay minimal: no digest text naming demo-4 anywhere in the request.
func TestDeliverySnapshots958SharedRoundScope(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	var mu sync.Mutex
	var reqs []dialog.Request
	e := stubEngineDesk(t, h, func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		mu.Lock()
		reqs = append(reqs, q)
		mu.Unlock()
		return dialog.Response{Question: "已回查该版本的交付事实。"}, nil
	}, t.TempDir())
	e.SetDeliveryEvidenceSource(&stubEvidence{evs: map[string]p.DeliveryItemEvidence{
		"demo-1": {IssueID: "demo-1", PRHead: "head-v1-1", PRBase: "base", Merged: true,
			Tests: "go test ./internal/connector -count=1（v1）", Models: "zai/glm-5.3",
			GroupID: "sg-1", Version: "sg-1@" + "1700000001", Project: "demo"},
		"demo-4": {IssueID: "demo-4", PRHead: "head-v1-4", PRBase: "base", Merged: true,
			Tests: "登录组的私有测试依据", Models: "私有模型",
			GroupID: "sg-1", Version: "sg-1@" + "1700000001", Project: "demo"},
	}})
	deskSetItem(h, "demo-1", "closed", true)
	deskSetItem(h, "demo-4", "closed", true)
	g := StartGroup{ID: "sg-1", Round: "rnd-1", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000000, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "i1", Key: "i1", State: p.DeskItemReleased, IssueID: "demo-1", Title: "分享需求"},
			{LocalID: "i4", Key: "i4", State: p.DeskItemReleased, IssueID: "demo-4", Title: "登录需求（未向话题披露）"},
		}}
	e.mu.Lock()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), "oc_g", "om_root")
	c.Bot = "cli_x"
	c.Root = "om_root"
	c.StartGroups = append(c.StartGroups, g)
	// The durable association facts issueLinks reads (#952): the settled
	// round delivered both issues to this conversation.
	c.Issues = []issueLink{
		{ID: "demo-1", At: time.Unix(1700000002, 0).UTC()},
		{ID: "demo-4", At: time.Unix(1700000002, 0).UTC()},
	}
	c.DeliverySettles = map[string]deliverySettle{"sg-1": {
		Settled: true, At: time.Unix(1700000002, 0).UTC(), Version: "sg-1@1700000001",
		Facts: map[string]deliveryIssueFact{
			"demo-1": {Status: "closed", Merged: true, At: time.Unix(1700000002, 0).UTC(),
				Head: "head-v1-1", PRBase: "base",
				Evidence: &p.DeliveryItemEvidence{IssueID: "demo-1", PRHead: "head-v1-1", PRBase: "base", Merged: true,
					Tests: "go test ./internal/connector -count=1（v1）", Models: "zai/glm-5.3",
					GroupID: "sg-1", Version: "sg-1@1700000001", Project: "demo"}},
			"demo-4": {Status: "closed", Merged: true, At: time.Unix(1700000002, 0).UTC(),
				Head: "head-v1-4", PRBase: "base",
				Evidence: &p.DeliveryItemEvidence{IssueID: "demo-4", PRHead: "head-v1-4", PRBase: "base", Merged: true,
					Tests: "登录组的私有测试依据", Models: "私有模型",
					GroupID: "sg-1", Version: "sg-1@1700000001", Project: "demo"}},
		},
	}}
	// The structured disclosure ledger: a confirmed card render showed
	// demo-1's number to this exact topic; demo-4 has no such fact.
	e.st.st.Refs = append(e.st.st.Refs, fsRef{
		AppID: "cli_x", Project: "demo", Chat: "oc_g", Root: "om_root",
		Kind: fsRefCard, Issue: "demo-1", Disclosed: true,
	})
	if err := e.saveLocked(); err != nil {
		t.Fatal("save:", err)
	}
	_, roundErr := e.roundLocked(ctx, c, dialog.Request{}, 0)
	e.mu.Unlock()
	if roundErr != nil {
		t.Fatalf("shared round dispatch: %v", roundErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("round must dispatch exactly once, got %d", len(reqs))
	}
	q := reqs[0]
	if q.SessionKey == "" || len(q.SharedIssues) != 1 || q.SharedIssues[0] != "demo-1" {
		t.Fatalf("shared round facts wrong: key=%q shared=%v", q.SessionKey, q.SharedIssues)
	}
	if len(q.DeliverySnapshots) != 1 || q.DeliverySnapshots[0].GroupID != "sg-1" {
		t.Fatalf("snapshots: %+v", q.DeliverySnapshots)
	}
	ev := q.DeliverySnapshots[0].Evidence
	if len(ev) != 1 || ev[0].IssueID != "demo-1" || ev[0].PRHead != "head-v1-1" {
		t.Fatalf("snapshot evidence must be demo-1 only: %+v", ev)
	}
	// Shared round: the disclosed item's own free-text fields still never
	// carry private-record fragments — the shared rule replaces them with
	// the connector-authored statement; the structured safe facts stay.
	if ev[0].Tests != "测试依据仅保留在其工单会话" || ev[0].Models != "zai/glm-5.3" || ev[0].Description != "" {
		t.Fatalf("shared snapshot free text must be redacted to the safe statement: %+v", ev[0])
	}
	for _, banned := range []string{"demo-4", "登录需求", "私有测试", "私有模型"} {
		if strings.Contains(q.DeliverySnapshots[0].GroupID+fmtEvidence(ev), banned) {
			t.Fatalf("undisclosed issue %q leaked into the shared round request", banned)
		}
	}
}

// fmtEvidence renders the snapshot evidence for a leak assertion; it is a
// test helper, not production serialization.
func fmtEvidence(evs []p.DeliveryItemEvidence) string {
	s := ""
	for _, e := range evs {
		s += e.IssueID + e.PRHead + e.PRBase + e.Tests + e.Models + e.Description
	}
	return s
}
