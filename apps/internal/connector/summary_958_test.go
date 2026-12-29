package connector

import (
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Wave-1/2 contract tests for #958: the delivery fact group semantics —
// settle predicate, versioned summary DTO, per-group read entry — stay
// pure derivations of the durable Connector facts (the confirmed
// authoritative 工单 facts in DeliverySettles), with no send path.

func group958(items []ScopeItemOutcome) StartGroup {
	return StartGroup{ID: "sg-958", Round: "rnd-958", Revision: 7,
		Phase: RoundDone, Items: items,
		UpdatedAt: time.Unix(1700000000, 0).UTC()}
}

func conv958(g StartGroup) *conversation {
	c := &conversation{ID: "c958", StartGroups: []StartGroup{g},
		DeliverySettles: map[string]deliverySettle{}}
	return c
}

// fact958 builds a confirmed 工单 fact; terminal statuses are closed
// (merged or no-changes) and cancelled; everything else — paused (even
// with a merged PR), running, approval — is a real fact but no end.
func fact958(status string) deliveryIssueFact {
	f := deliveryIssueFact{Status: status, At: time.Unix(1700000001, 0).UTC()}
	switch status {
	case "closed", "cancelled":
	case "closed-merged":
		f.Status, f.Merged = "closed", true
	case "closed-nochanges":
		f.Status, f.NoChanges = "closed", true
	}
	return f
}

// RoundDone only marks the submission end: an item whose authoritative
// 工单 fact has not confirmed a real end keeps the whole group unsettled,
// and so do partial rounds, failed rounds and missing issue readbacks.
// Withdrawn items never block the settle. A paused item with a merged PR
// is still awaiting its human decision — never a settle. A cancelled item
// is a real end but never passes as completed in the digest.
func TestDeliveryGroupSettle958(t *testing.T) {
	releasedDone := ScopeItemOutcome{LocalID: "a", State: protocol.DeskItemReleased, IssueID: "i-1"}
	releasedLive := ScopeItemOutcome{LocalID: "b", State: protocol.DeskItemReleased, IssueID: "i-2"}
	withdrawn := ScopeItemOutcome{LocalID: "c", State: protocol.DeskItemCreated, IssueID: "i-3", Withdrawn: true}
	uncreated := ScopeItemOutcome{LocalID: "d", State: protocol.DeskItemPending}

	cases := []struct {
		name    string
		phase   string
		items   []ScopeItemOutcome
		facts   map[string]string // issue → status
		settled bool
	}{
		{"all closed", RoundDone,
			[]ScopeItemOutcome{releasedDone, releasedLive, withdrawn},
			map[string]string{"i-1": "closed-merged", "i-2": "closed"}, true},
		{"cancelled is an end", RoundDone,
			[]ScopeItemOutcome{releasedDone, releasedLive},
			map[string]string{"i-1": "closed", "i-2": "cancelled"}, true},
		{"no-changes close is an end", RoundDone,
			[]ScopeItemOutcome{releasedDone},
			map[string]string{"i-1": "closed-nochanges"}, true},
		{"rounddone but one still running", RoundDone,
			[]ScopeItemOutcome{releasedDone, releasedLive},
			map[string]string{"i-1": "closed", "i-2": "running"}, false},
		{"paused with merged pr is no end", RoundDone,
			[]ScopeItemOutcome{releasedDone, releasedLive},
			map[string]string{"i-1": "closed", "i-2": "paused-merged"}, false},
		{"round running despite closed issues", RoundRunning,
			[]ScopeItemOutcome{releasedDone},
			map[string]string{"i-1": "closed"}, false},
		{"round failed", RoundFailed,
			[]ScopeItemOutcome{releasedDone},
			map[string]string{"i-1": "closed"}, false},
		{"missing issue readback", RoundDone,
			[]ScopeItemOutcome{releasedDone, uncreated},
			map[string]string{"i-1": "closed"}, false},
		{"withdrawn only settles", RoundDone,
			[]ScopeItemOutcome{withdrawn},
			map[string]string{}, true},
		{"no confirmed fact at all", RoundDone,
			[]ScopeItemOutcome{releasedDone},
			map[string]string{}, false},
	}
	for _, tc := range cases {
		g := group958(tc.items)
		g.Phase = tc.phase
		c := conv958(g)
		if len(tc.facts) > 0 {
			c.DeliverySettles[g.ID] = deliverySettle{Facts: map[string]deliveryIssueFact{}}
			rec := c.DeliverySettles[g.ID]
			for issue, st := range tc.facts {
				switch st {
				case "paused-merged":
					rec.Facts[issue] = deliveryIssueFact{Status: "paused", Merged: true, At: fact958("closed").At}
				default:
					rec.Facts[issue] = fact958(st)
				}
			}
			c.DeliverySettles[g.ID] = rec
		}
		if got := deliveryGroupSettledLocked(c, g); got != tc.settled {
			t.Fatalf("%s: settled = %v, want %v", tc.name, got, tc.settled)
		}
	}
}

// The digest is a pure projection: group identity, per-item Desk states,
// withdrawn/reused flags, the last confirmed authoritative 工单 status per
// actual issue — nothing invented for facts that are absent, bounded gap
// lines for every unconfirmed fact, and a version stable across identical
// facts and distinct across changed facts.
func TestDeliveryDigest958(t *testing.T) {
	g := group958([]ScopeItemOutcome{
		{LocalID: "a", Title: "分享登录", State: protocol.DeskItemReleased, IssueID: "i-1"},
		{LocalID: "b", State: protocol.DeskItemReused, IssueID: "i-2", Reused: true},
		{LocalID: "c", State: protocol.DeskItemCreated, IssueID: "i-3", Withdrawn: true},
		{LocalID: "d", State: protocol.DeskItemPending},
	})
	c := conv958(g)
	c.DeliverySettles[g.ID] = deliverySettle{Facts: map[string]deliveryIssueFact{
		"i-1": fact958("closed"),
	}}

	s := deliveryDigestLocked(c, g)
	if s.GroupID != "sg-958" || s.Round != "rnd-958" || s.Revision != 7 || !s.At.Equal(g.UpdatedAt) {
		t.Fatalf("identity fields wrong: %+v", s)
	}
	if s.Settled {
		t.Fatalf("digest must repeat the unsettled fact")
	}
	if len(s.Items) != 4 {
		t.Fatalf("items = %d, want 4", len(s.Items))
	}
	a, b, w, d := s.Items[0], s.Items[1], s.Items[2], s.Items[3]
	if a.Stage != "closed" || !a.Terminal {
		t.Fatalf("item a closed fact not carried: %+v", a)
	}
	if b.Stage != "" || b.Terminal || !b.Reused {
		t.Fatalf("item b must keep absent facts explicit: %+v", b)
	}
	if !w.Withdrawn || w.Stage != "" {
		t.Fatalf("withdrawn item must never gain a runtime fact: %+v", w)
	}
	if d.IssueID != "" || d.Terminal {
		t.Fatalf("uncreated item must stay explicit: %+v", d)
	}
	if len(s.Gaps) != 2 {
		t.Fatalf("gaps = %v, want one per unconfirmed non-withdrawn item", s.Gaps)
	}

	v1 := s.Version()
	s.At = s.At.Add(time.Minute)
	if s.Version() == v1 {
		t.Fatalf("version must change when the facts change")
	}
	o := deliveryDigestLocked(c, g)
	if !o.Equal(deliveryDigestLocked(c, g)) {
		t.Fatalf("identical facts must produce Equal digests")
	}
	if o.Equal(s) {
		t.Fatalf("changed facts must not be Equal")
	}
}

// The Web read entry resolves exactly the named group of the named
// conversation — never the conversation-wide newest group — and reports
// unknown identities as absent, not as an empty summary.
func TestEngineDeliveryDigestLookup958(t *testing.T) {
	e := &Engine{st: &store{}}
	e.st.st.Convs = map[string]*conversation{}
	gA := group958([]ScopeItemOutcome{{LocalID: "a", State: protocol.DeskItemReleased, IssueID: "i-1"}})
	gA.ID = "sg-A"
	gB := group958(nil)
	gB.ID = "sg-B"
	e.st.st.Convs["c1"] = &conversation{ID: "c1", StartGroups: []StartGroup{gA, gB}}

	if s, ok := e.DeliveryDigest("c1", "sg-A"); !ok || s.GroupID != "sg-A" {
		t.Fatalf("named lookup returned %+v ok=%v", s, ok)
	}
	if _, ok := e.DeliveryDigest("c1", "sg-nope"); ok {
		t.Fatalf("unknown group must report absent")
	}
	if _, ok := e.DeliveryDigest("c-nope", "sg-A"); ok {
		t.Fatalf("unknown conversation must report absent")
	}
}
