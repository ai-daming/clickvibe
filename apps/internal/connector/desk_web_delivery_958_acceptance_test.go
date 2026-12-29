package connector

// Issue #958 integrated acceptance over the #957 real-wire world: the
// production Connector constructor (no test-side registration) installs the
// real Server itself as the conditional evidence source and the decision
// wake, a scope start reaches the conversation through the production Web
// HTTP talk entry (the scripted model boundary is the only fixture), and the
// group settles only after real status events on the Server's own durable
// records — the Act cancel path with no active lease — and the settled,
// version-bound summary is served by the existing conversation GET the Web
// console already calls.
//
// TestDelivery958WebDeskActCancelRealServerEvidenceEndToEnd drives that one
// journey: while the issues are open the group must stay unsettled with no
// summary; each real Act cancel persists its own decision record and fires
// the committed-transition wake; the settle pass reads both issues through
// the real Desk (Server.Item over the real local host), reads the evidence
// through the real Server projection (which honestly reports the absence of
// a local delivery record — no run ever executed in this fixture), persists
// the settle fact with the evidence bound to the group's version, and the
// conversation GET serves exactly one summary per version.
//
// Real vs fixture: real Server (Desk, evidence projection, decision records,
// Act cancel, decision wake), real local Git backend, real Web HTTP entries,
// real Connector engine and store; the scripted Intake model response is the
// only stand-in, and no Feishu network send happens.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDelivery958WebDeskActCancelRealServerEvidenceEndToEnd(t *testing.T) {
	w := newWebDesk957(t, nil, scopeScript957(dependentScope957()))
	ctx := context.Background()

	// The authorized round executes the two-item scope itself (#957) and
	// leaves one RoundDone start group over two real issues.
	turn := webTalk957(w, "", "做一个两步修复")
	if turn.ConversationID == "" || turn.StartGroupID == "" {
		t.Fatalf("talk round missing the executed start: %+v", turn)
	}
	convID := turn.ConversationID
	v := webConv957(w, convID)
	g, ok := groupOf(v)
	if !ok || g.Phase != RoundDone || len(g.Items) != 2 {
		t.Fatalf("projected receipt: %+v ok=%v", g, ok)
	}
	alphaID, betaID := g.Items[0].IssueID, g.Items[1].IssueID
	if alphaID == "" || betaID == "" {
		t.Fatalf("receipt items carry no real issue identities: %+v", g.Items)
	}

	// While both issues are open, no status event may settle the group:
	// the group-done trigger has already run by now and the summary must
	// still be absent.
	v = webConv957(w, convID)
	if len(v.DeliverySummaries) != 0 {
		t.Fatalf("unsettled group must serve no summary: %+v", v.DeliverySummaries)
	}
	if rec := settleFactsOf(t, w.eng, convID, g.ID); rec.Settled {
		t.Fatalf("open issues must not settle the group: %+v", rec)
	}

	// The cancel status events: the real Act entry with no active lease —
	// the path that never emits an issue message and can only reach the
	// connector through the committed-transition decision wake. The first
	// cancel alone must not settle (the second item is still open).
	if err := w.server.Act(ctx, p.Action{Project: "demo", Issue: alphaID, Action: "cancel", Text: "验收：取消第一项"}); err != nil {
		t.Fatalf("Act cancel alpha: %v", err)
	}
	if rec := settleFactsOf(t, w.eng, convID, g.ID); rec.Settled {
		t.Fatalf("a partially ended group must not settle: %+v", rec)
	}
	if err := w.server.Act(ctx, p.Action{Project: "demo", Issue: betaID, Action: "cancel", Text: "验收：取消第二项"}); err != nil {
		t.Fatalf("Act cancel beta: %v", err)
	}

	// The committed decision saves wake the settle pass through the real
	// OnDecisionEvent chain; the summary appears in the conversation GET
	// without any manual settle call.
	var summary RenderedDelivery
	deadline := time.Now().Add(10 * time.Second)
	for {
		v = webConv957(w, convID)
		if len(v.DeliverySummaries) == 1 {
			summary = v.DeliverySummaries[0]
			break
		}
		if len(v.DeliverySummaries) > 1 {
			t.Fatalf("one settled group must serve one summary: %+v", v.DeliverySummaries)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the decision wake never settled the group; view=%+v", v.DeliverySummaries)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The served summary is the settled group's own versioned rendering:
	// version evidence keyed by the group identity, both real issue
	// identities named, both reads as cancelled, and nothing reads as
	// delivered or deployed.
	if summary.GroupID != g.ID || summary.Version == "" {
		t.Fatalf("served summary lacks the version binding: %+v", summary)
	}
	want := g.ID + "/"
	if !strings.HasPrefix(summary.Version, want) {
		t.Fatalf("version must be keyed by the group: %q", summary.Version)
	}
	if suffix := summary.Version[len(want):]; !timeParse958(suffix) {
		t.Fatalf("version suffix must be a parseable timestamp: %q", summary.Version)
	}
	for _, id := range []string{alphaID, betaID} {
		if !strings.Contains(summary.Text, id) {
			t.Fatalf("summary must name real issue %s: %s", id, summary.Text)
		}
	}
	if strings.Count(summary.Text, "已取消，不计入本次交付") != 2 {
		t.Fatalf("both cancelled items must read as cancelled: %s", summary.Text)
	}
	for _, absent := range []string{"已完成", "已合并", "已上线", "已部署"} {
		if strings.Contains(summary.Text, absent) {
			t.Fatalf("cancelled items must never read as delivered (%q): %s", absent, summary.Text)
		}
	}

	// The durable settle fact binds the same version and carries the
	// evidence the real Server projection returned: consulted, and honest
	// about the delivery record this fixture never produced.
	rec := settleFactsOf(t, w.eng, convID, g.ID)
	if !rec.Settled || rec.Version != summary.Version {
		t.Fatalf("durable settle version must match the served summary: %+v vs %q", rec, summary.Version)
	}
	for _, it := range g.Items {
		f, okF := rec.Facts[it.IssueID]
		if !okF || !deliveryFactTerminal(f) {
			t.Fatalf("missing terminal fact for %s: %+v", it.IssueID, rec.Facts)
		}
		if f.Status != "cancelled" {
			t.Fatalf("the real Act cancel must be the recorded status: %+v", f)
		}
		if f.Evidence == nil {
			t.Fatalf("the default constructor must wire the real Server evidence source; no payload for %s", it.IssueID)
		}
		if f.Evidence.GroupID != g.ID || f.Evidence.Version != rec.Version || f.Evidence.Project != "demo" {
			t.Fatalf("evidence not bound to the group's version: %+v", f.Evidence)
		}
		if len(f.Evidence.Unknowns) == 0 {
			t.Fatalf("without a delivery record the real Server projection must say so: %+v", f.Evidence)
		}
		if !strings.Contains(f.Evidence.Unknowns[0], "没有本地交付记录") && !strings.Contains(f.Evidence.Unknowns[0], "交付记录读取失败") {
			t.Fatalf("unknown must name the honest cause: %+v", f.Evidence.Unknowns)
		}
	}
}

// timeParse958 reports whether s reads as the settle version's timestamp
// suffix (060102150405 in UTC).
func timeParse958(s string) bool {
	if len(s) != 12 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
