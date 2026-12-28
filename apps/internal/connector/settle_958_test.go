package connector

// Wave-2 behaviour tests for #958: shared settlement and trigger over the
// real entries — a real two-item start's association persists, settlement
// judges the authoritative 工单 facts (close / cancel / no-changes end;
// paused+merged and still-executing do not), the trigger covers desk
// events, restart recovery reuses already-closed facts and re-dispatches
// by version, concurrency settles exactly once, and withdrawal marking no
// longer misflags historical or interleaved starts.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordingNotifier records every dispatched summary; failN makes the
// first N deliveries fail (like a lost channel write) without affecting
// the persisted settle facts.
type recordingNotifier struct {
	mu       sync.Mutex
	delivery []string // "convID/root/groupID"
	failN    int
}

func (r *recordingNotifier) NotifyDeliverySummary(convID, root, groupID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failN > 0 {
		r.failN--
		return
	}
	r.delivery = append(r.delivery, convID+"/"+root+"/"+groupID)
}

func (r *recordingNotifier) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.delivery)
}

func (r *recordingNotifier) first() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.delivery) == 0 {
		return ""
	}
	return r.delivery[0]
}

func (r *recordingNotifier) deliveries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.delivery...)
}

// settleConv handcrafts one conversation with the given start groups,
// mimicking the durable facts a real start leaves behind, and returns it.
func settleConv(t *testing.T, e *Engine, groups []StartGroup) *conversation {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp958", "root-958", "uid"), "grp958", "root-958")
	if _, _, err := e.ensureDeskClosureLocked(c); err != nil {
		t.Fatal("closure:", err)
	}
	c.StartGroups = append(c.StartGroups, groups...)
	if err := e.saveLocked(); err != nil {
		t.Fatal("save:", err)
	}
	return c
}

// deskSetItem writes/updates one desk item status the settlement reads.
func deskSetItem(h *scopeHost, issue, status string, merged bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.items["demo"] {
		if h.items["demo"][i].Issue.ID == issue {
			h.items["demo"][i].Status = status
			h.items["demo"][i].PR.Merged = merged
			return
		}
	}
	h.items["demo"] = append(h.items["demo"], protocol.Item{
		Project: "demo", Issue: protocol.Issue{ID: issue}, Status: status, PR: protocol.PR{Merged: merged},
	})
}

// TestSettle958RealStartAssociationAndTrigger drives a real two-item start
// (per-item explicit authorization, duplicate click refused, association
// persisted in the group), then settles it only after the desk itself
// confirms the ends: running keeps the group unsettled, a desk event
// trigger settles on the confirmed close, and a repeated pass is a no-op.
func TestSettle958RealStartAssociationAndTrigger(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	turn, err := e.StartDevelopment(ctx, c.User, c.ID, token, "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	_ = turn
	g := groupState(t, e, c.ID)
	if g.Phase != RoundDone || len(g.Items) != 2 || g.Items[0].IssueID == "" || g.Items[1].IssueID == "" {
		t.Fatalf("start association: %+v", g)
	}
	issue1 := g.Items[0].IssueID
	// Duplicate click after the round is consumed: refused, no second group.
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err == nil {
		t.Fatal("duplicate click must be refused")
	}
	if groups := e.startGroupsOf(c.ID); len(groups) != 1 {
		t.Fatalf("duplicate click appended a group: %d", len(groups))
	}

	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)

	// The issues still run: no settle, no dispatch — and the pass is
	// idempotent against a desk that says nothing new.
	deskSetItem(h, issue1, "running", false)
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 0 {
		t.Fatalf("running issues settled: %v", got)
	}
	if rec.count() != 0 {
		t.Fatal("unsettled group dispatched")
	}

	// The desk event path (close) settles exactly the one group and
	// dispatches once with the stable identities.
	deskSetItem(h, issue1, "closed", false)
	deskSetItem(h, g.Items[1].IssueID, "closed", true)
	if got := e.settleForIssueSync(c.ID, issue1); len(got) != 1 || got[0] != g.ID {
		t.Fatalf("settleForIssue = %v, want [%s]", got, g.ID)
	}
	if rec.count() != 1 {
		t.Fatalf("dispatch count = %d, want 1", rec.count())
	}
	if want := c.ID + "/" + c.Root + "/" + g.ID; rec.first() != want {
		t.Fatalf("dispatch identities: %q, want %q", rec.first(), want)
	}
	// The settle fact and the version survive a re-read; a second pass is
	// a no-op with zero dispatches.
	s, ok := e.DeliveryDigest(c.ID, g.ID)
	if !ok || !s.Settled {
		t.Fatalf("digest after settle: %+v ok=%v", s, ok)
	}
	if s.Version() != g.ID+"/"+s.At.UTC().Format("060102150405") {
		t.Fatalf("digest version: %q", s.Version())
	}
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 0 || rec.count() != 1 {
		t.Fatalf("repeat pass re-settled/dispatched: %v / %d", got, rec.count())
	}
}

// settleForIssueSync is the synchronous form of the desk-event trigger
// used by tests (the production hook only schedules the goroutine).
func (e *Engine) settleForIssueSync(convID, issue string) []string {
	e.mu.Lock()
	var hit bool
	if c := e.st.st.Convs[convID]; c != nil {
		for _, g := range c.StartGroups {
			if g.Phase != RoundDone {
				continue
			}
			if rec := c.DeliverySettles[g.ID]; rec.Settled {
				continue
			}
			for _, it := range g.Items {
				if !it.Withdrawn && it.IssueID == issue {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
	}
	e.mu.Unlock()
	if !hit {
		return nil
	}
	return e.SettleDeliveries(context.Background(), convID)
}

// TestSettle958TwoInterleavedStartsSettleIndependently: two multi-item
// starts on one conversation each carry their own group; a partially
// finished earlier start never waits for — or borrows — the later one,
// and a partial release (one item still pending) keeps its group
// unsettled even though the released item's issue already closed.
func TestSettle958TwoInterleavedStartsSettleIndependently(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	deskSetItem(h, "demo-1", "closed", false) // start A item 1: done
	deskSetItem(h, "demo-2", "running", false)
	deskSetItem(h, "demo-3", "cancelled", false) // start B item 1: cancelled
	deskSetItem(h, "demo-4", "closed", true)     // start B item 2: merged close
	gA := StartGroup{ID: "sg-A", Round: "rnd-a", Revision: 1, Phase: RoundRunning, UpdatedAt: time.Unix(1700000000, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "a1", Key: "a1", State: p.DeskItemReleased, IssueID: "demo-1"},
			{LocalID: "a2", Key: "a2", State: p.DeskItemReleased, IssueID: "demo-2"},
		}}
	gB := StartGroup{ID: "sg-B", Round: "rnd-b", Revision: 2, Phase: RoundDone, UpdatedAt: time.Unix(1700000001, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "b1", Key: "b1", State: p.DeskItemReleased, IssueID: "demo-3"},
			{LocalID: "b2", Key: "b2", State: p.DeskItemReleased, IssueID: "demo-4"},
		}}
	c := settleConv(t, e, []StartGroup{gA, gB})

	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)
	got := e.SettleDeliveries(ctx, c.ID)
	if len(got) != 1 || got[0] != "sg-B" {
		t.Fatalf("settled = %v, want only sg-B (A still executing)", got)
	}
	if rec.count() != 1 {
		t.Fatalf("dispatched %d, want 1", rec.count())
	}
	sB, ok := e.DeliveryDigest(c.ID, "sg-B")
	if !ok || !sB.Settled {
		t.Fatalf("sg-B digest: %+v ok=%v", sB, ok)
	}
	cancelled := sB.Items[0]
	if !cancelled.Terminal || cancelled.Stage != "cancelled" {
		t.Fatalf("cancelled item must read as a real end, never completed: %+v", cancelled)
	}
	// The interleaved earlier start keeps its own readable, still-unsettled
	// summary; nothing borrows B's receipt.
	sA, ok := e.DeliveryDigest(c.ID, "sg-A")
	if !ok || sA.Settled || sA.Items[1].Terminal {
		t.Fatalf("sg-A digest: %+v ok=%v", sA, ok)
	}
	// A repeat pass settles nothing further: A's second item's issue still
	// runs.
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 0 {
		t.Fatalf("partial group settled: %v", got)
	}
}

// TestSettle958ConcurrentSingleSettle: concurrent passes settle the group
// exactly once and dispatch exactly once.
func TestSettle958ConcurrentSingleSettle(t *testing.T) {
	h := newScopeHost()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	deskSetItem(h, "demo-1", "closed", false)
	g := StartGroup{ID: "sg-C", Round: "rnd-c", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000002, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "c1", Key: "c1", State: p.DeskItemReleased, IssueID: "demo-1"}}}
	c := settleConv(t, e, []StartGroup{g})
	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var settled int
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := e.SettleDeliveries(context.Background(), c.ID); len(got) > 0 {
				mu.Lock()
				settled += len(got)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if settled != 1 {
		t.Fatalf("concurrent settle transitions = %d, want 1", settled)
	}
	if rec.count() != 1 {
		t.Fatalf("dispatches = %d, want 1", rec.count())
	}
}

// TestSettle958RestartRecovery: the settle facts persist across a restart;
// already-closed issues settle at first read (已结单沿用); a lost send
// (failing notifier at settle time) is recovered by the same version —
// the recovery re-dispatches once and the consumer's version gate sees the
// identical group — without ever creating a second settle.
func TestSettle958RestartRecovery(t *testing.T) {
	dir := t.TempDir()
	newEng := func() (*scopeHost, *Engine) {
		h := newScopeHost()
		e := stubEngineDesk(t, h, readyStub(false, ""), dir)
		return h, e
	}
	h, e := newEng()
	ctx := context.Background()
	deskSetItem(h, "demo-1", "running", false)
	g := StartGroup{ID: "sg-R", Round: "rnd-r", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000003, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "r1", Key: "r1", State: p.DeskItemReleased, IssueID: "demo-1"}}}
	c := settleConv(t, e, []StartGroup{g})
	lost := &recordingNotifier{failN: 1}
	e.AddDeliveryNotifier(lost)
	deskSetItem(h, "demo-1", "closed", false)
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 {
		t.Fatalf("settle: %v", got)
	}
	if lost.count() != 0 {
		t.Fatal("failed send must not record a delivery")
	}
	if s, ok := e.DeliveryDigest(c.ID, "sg-R"); !ok || !s.Settled {
		t.Fatalf("digest before restart: %+v ok=%v", s, ok)
	}

	// Restart: same data dir, fresh engine. The settle fact is already on
	// disk; recovery re-dispatches the same group for the version gate to
	// deduplicate, and an already-closed new group settles at first read.
	h2, e2 := newEng()
	rec := &recordingNotifier{}
	e2.AddDeliveryNotifier(rec)
	if got := e2.RecoverDeliveries(ctx); len(got) != 0 {
		t.Fatalf("already settled group re-settled: %v", got)
	}
	if rec.count() != 1 || rec.first() != c.ID+"/"+c.Root+"/sg-R" {
		t.Fatalf("recovery dispatch: %q", rec.first())
	}

	// A second group whose issue closed before any settle: recovery
	// settles it at first read (已结单沿用) and dispatches it.
	deskSetItem(h2, "demo-2", "closed", true)
	g2 := StartGroup{ID: "sg-R2", Round: "rnd-r2", Revision: 2, Phase: RoundDone, UpdatedAt: time.Unix(1700000004, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "r2", Key: "r2", State: p.DeskItemReleased, IssueID: "demo-2"}}}
	c2 := settleConv(t, e2, []StartGroup{g2})
	if got := e2.RecoverDeliveries(ctx); len(got) != 1 || got[0] != "sg-R2" {
		t.Fatalf("already-closed recovery settle = %v, want [sg-R2]", got)
	}
	// Every recovery re-dispatches all settled groups once — sg-R replays
	// the identical version and the consumer's gate dedupes it; sg-R2 is
	// newly delivered exactly once.
	if rec.count() != 4 || rec.first() == "" {
		t.Fatalf("dispatches = %d, want 4 (2×sg-R replay + 2×sg-R2)", rec.count())
	}
	sgR2 := 0
	for _, d := range rec.deliveries() {
		if strings.HasSuffix(d, "/sg-R2") {
			sgR2++
		}
	}
	if sgR2 != 2 {
		t.Fatalf("sg-R2 dispatches = %d, want 2", sgR2)
	}
	if s, ok := e2.DeliveryDigest(c2.ID, "sg-R2"); !ok || !s.Settled {
		t.Fatalf("recovered digest: %+v ok=%v", s, ok)
	}
}

// TestMarkWithdrawn958Scopes: withdrawal only touches facts that can
// still change — a finished group's receipt and a released item of a
// still-executing interleaved start are never re-flagged (LocalIDs repeat
// across starts), while a not-yet-created item of a still-running group
// the new revision drops stays withdrawn so its ignore label is never
// removed by a later release.
func TestMarkWithdrawn958Scopes(t *testing.T) {
	e := &Engine{st: &store{}}
	e.st.now = func() time.Time { return time.Unix(1700000009, 0).UTC() }
	oldUpdated := time.Unix(1700000000, 0).UTC()
	c := &conversation{
		StartGroups: []StartGroup{
			{ID: "sg-old", Round: "rnd-1", Revision: 1, Phase: RoundDone, UpdatedAt: oldUpdated,
				Items: []ScopeItemOutcome{
					{LocalID: "alpha", Key: "alpha", State: p.DeskItemReleased, IssueID: "demo-1"},
				}},
			{ID: "sg-live", Round: "rnd-2", Revision: 2, Phase: RoundRunning,
				Items: []ScopeItemOutcome{
					{LocalID: "beta", Key: "beta", State: p.DeskItemReleased, IssueID: "demo-2"},
					{LocalID: "gamma", Key: "gamma", State: p.DeskItemCreated, IssueID: "demo-3"},
					{LocalID: "delta", Key: "delta", State: p.DeskItemPending},
				}},
		},
	}
	// The new revision contains only "delta" — every other key is dropped,
	// and "alpha"/"beta"/"gamma" are LocalIDs a future start could reuse.
	e.markWithdrawnLocked(c, map[string]bool{"delta": true})
	if c.StartGroups[0].Items[0].Withdrawn {
		t.Fatal("finished group's released item must never be re-flagged")
	}
	if c.StartGroups[0].UpdatedAt != oldUpdated {
		t.Fatal("historical group's facts version must not move")
	}
	live := c.StartGroups[1]
	if live.Items[0].Withdrawn {
		t.Fatal("released item of a still-executing start must not be overwritten")
	}
	if !live.Items[1].Withdrawn {
		t.Fatal("created dropped item must stay withdrawn (ignore label kept)")
	}
	if live.Items[2].Withdrawn {
		t.Fatal("item the new revision still contains must not be withdrawn")
	}
}
