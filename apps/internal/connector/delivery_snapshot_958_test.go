package connector

// Tests for the #958 connector injection: the round's dialog request
// carries the conversation's own settled delivery snapshots, scoped to
// this round's associated issues and built purely from the durable
// settlement records.

import (
	"context"
	"testing"
	"time"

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
	// settled group first, digest and payload intact.
	got := e.deliverySnapshotsLocked(c, []string{"demo-1"})
	if len(got) != 1 || got[0].Summary.GroupID != "sg-old" {
		t.Fatalf("snapshots for demo-1: %+v", got)
	}
	s := got[0].Summary
	if !s.Settled || s.Round != "rnd-old" || len(s.Items) != 1 || s.Items[0].IssueID != "demo-1" {
		t.Fatalf("snapshot digest wrong: %+v", s)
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
	if got := e.deliverySnapshotsLocked(c, []string{"demo-2"}); len(got) != 0 {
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
	got = e.deliverySnapshotsLocked(c, []string{"demo-1", "demo-99"})
	if len(got) != 2 || got[0].Summary.GroupID != "sg-old2" || got[0].Evidence[0].PRHead != "head-v2-1" ||
		got[1].Summary.GroupID != "sg-old" || got[1].Evidence[0].PRHead != "head-v1-1" {
		t.Fatalf("snapshots order/binding wrong: %+v", got)
	}
}
