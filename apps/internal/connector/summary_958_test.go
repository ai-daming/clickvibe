package connector

import (
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Wave-1 contract tests for #958: the delivery fact group semantics —
// settle predicate, versioned summary DTO, per-group read entry — stay
// pure derivations of the durable Connector facts, with no send path.

func group958(items []ScopeItemOutcome) StartGroup {
	return StartGroup{ID: "sg-958", Round: "rnd-958", Revision: 7,
		Phase: RoundDone, Items: items,
		UpdatedAt: time.Unix(1700000000, 0).UTC()}
}

func conv958(g StartGroup) *conversation {
	c := &conversation{ID: "c958", StartGroups: []StartGroup{g},
		ProgFacts: map[string]scopeProgFact{}}
	return c
}

// RoundDone only marks the submission end: an item whose runtime tick has
// not confirmed a terminal fact keeps the whole group unsettled, and so do
// partial rounds, failed rounds and missing issue readbacks. Withdrawn
// items never block the settle and a settled group never fires twice the
// other way: an unsettled group stays unsettled regardless of counts.
func TestDeliveryGroupSettle958(t *testing.T) {
	releasedDone := ScopeItemOutcome{LocalID: "a", State: protocol.DeskItemReleased, IssueID: "i-1"}
	releasedLive := ScopeItemOutcome{LocalID: "b", State: protocol.DeskItemReleased, IssueID: "i-2"}
	withdrawn := ScopeItemOutcome{LocalID: "c", State: protocol.DeskItemCreated, IssueID: "i-3", Withdrawn: true}
	uncreated := ScopeItemOutcome{LocalID: "d", State: protocol.DeskItemPending}

	cases := []struct {
		name    string
		phase   string
		items   []ScopeItemOutcome
		prog    map[string]scopeProgFact
		settled bool
	}{
		{"all terminal", RoundDone,
			[]ScopeItemOutcome{releasedDone, releasedLive, withdrawn},
			map[string]scopeProgFact{"i-1": {Stage: "已完成", Terminal: true}, "i-2": {Stage: "已完成", Terminal: true}},
			true},
		{"rounddone but one still live", RoundDone,
			[]ScopeItemOutcome{releasedDone, releasedLive},
			map[string]scopeProgFact{"i-1": {Stage: "已完成", Terminal: true}, "i-2": {Stage: "执行中"}},
			false},
		{"round running despite terminal ticks", RoundRunning,
			[]ScopeItemOutcome{releasedDone},
			map[string]scopeProgFact{"i-1": {Stage: "已完成", Terminal: true}},
			false},
		{"round failed", RoundFailed,
			[]ScopeItemOutcome{releasedDone},
			map[string]scopeProgFact{"i-1": {Stage: "已完成", Terminal: true}},
			false},
		{"missing issue readback", RoundDone,
			[]ScopeItemOutcome{releasedDone, uncreated},
			map[string]scopeProgFact{"i-1": {Stage: "已完成", Terminal: true}},
			false},
		{"withdrawn only settles", RoundDone,
			[]ScopeItemOutcome{withdrawn},
			map[string]scopeProgFact{},
			true},
		{"no tick at all", RoundDone,
			[]ScopeItemOutcome{releasedDone},
			map[string]scopeProgFact{},
			false},
	}
	for _, tc := range cases {
		g := group958(tc.items)
		g.Phase = tc.phase
		c := conv958(g)
		c.ProgFacts = tc.prog
		if got := deliveryGroupSettledLocked(c, g); got != tc.settled {
			t.Fatalf("%s: settled = %v, want %v", tc.name, got, tc.settled)
		}
	}
}

// The digest is a pure projection: group identity, per-item Desk states,
// withdrawn/reused flags, last confirmed tick per actual issue — nothing
// invented for facts that are absent, and the version is stable across
// identical facts and distinct across changed facts.
func TestDeliveryDigest958(t *testing.T) {
	g := group958([]ScopeItemOutcome{
		{LocalID: "a", Title: "分享登录", State: protocol.DeskItemReleased, IssueID: "i-1"},
		{LocalID: "b", State: protocol.DeskItemReused, IssueID: "i-2", Reused: true},
		{LocalID: "c", State: protocol.DeskItemCreated, IssueID: "i-3", Withdrawn: true},
	})
	c := conv958(g)
	c.ProgFacts = map[string]scopeProgFact{"i-1": {Stage: "已完成", Terminal: true}}

	s := deliveryDigestLocked(c, g)
	if s.GroupID != "sg-958" || s.Round != "rnd-958" || s.Revision != 7 || !s.At.Equal(g.UpdatedAt) {
		t.Fatalf("identity fields wrong: %+v", s)
	}
	if s.Settled {
		t.Fatalf("digest must repeat the unsettled fact")
	}
	if len(s.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(s.Items))
	}
	a, b, w := s.Items[0], s.Items[1], s.Items[2]
	if a.Stage != "已完成" || !a.Terminal {
		t.Fatalf("item a tick not carried: %+v", a)
	}
	if b.Stage != "" || b.Terminal || !b.Reused {
		t.Fatalf("item b must keep absent facts explicit: %+v", b)
	}
	if !w.Withdrawn || w.Stage != "" {
		t.Fatalf("withdrawn item must never gain a runtime tick: %+v", w)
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
