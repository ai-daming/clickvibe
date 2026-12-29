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
	"os"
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
	// The settle pass re-reads the item through (*mockDesk).Item on its own
	// goroutine, so the mutation must take the mock's own lock — h.mu guards
	// the scopeHost revision fields, not the embedded mockDesk's items map.
	h.mockDesk.mu.Lock()
	defer h.mockDesk.mu.Unlock()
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
	// Quiesce the settle pass the start scheduled, so the desk-event settle
	// below is the pass that settles the group, deterministically.
	e.waitSettlePasses()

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

// settleForIssueSync is the synchronous form of the shared wake used by
// tests (the production hooks only schedule their own goroutine). It
// proves the real callback path: exact (project, issue) matching, then
// the same SettleDeliveries pass the hooks run.
func (e *Engine) settleForIssueSync(convID, issue string) []string {
	e.mu.Lock()
	var project string
	var hit bool
	if c := e.st.st.Convs[convID]; c != nil {
		project = c.Project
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
	// The exact (project, issue) match the shared wake performs, then the
	// same pass.
	return e.settleForIssue(project, issue)
}

// settleFactsOf reads one group's durable settle record (test helper).
func settleFactsOf(t *testing.T, e *Engine, convID, groupID string) deliverySettle {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[convID]
	if c == nil {
		t.Fatal("conversation missing")
	}
	return c.DeliverySettles[groupID]
}

// waitFor polls until cond holds or the bounded window expires — the
// assertion window for settle passes that run on their own goroutine.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met in time: %s", what)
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

// TestSettle958StaggeredEndsSettleOnSecondWake pins the hosted flake's
// root cause (#1030, run 52438441770): a two-item group settles one item
// terminal in a first pass (the first cancel's decision wake); the second
// end then arrives through its own wake. That second pass re-confirms
// every group item — including the issue whose terminal fact an earlier
// pass already recorded — so the settle fires exactly on the pass that
// observed the last end. A pass that re-read only its own issue could
// never satisfy the settle's own-successful-read condition and the group
// stayed unsettled forever: both facts terminal, no summary, no retry.
// The same re-read keeps the reopen guard: a terminal fact whose desk
// truth changed before the settle keeps the group unsettled.
func TestSettle958StaggeredEndsSettleOnSecondWake(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	deskSetItem(h, "demo-1", "cancelled", false) // first cancel: real end
	deskSetItem(h, "demo-2", "running", false)    // second item still live
	g := StartGroup{ID: "sg-E", Round: "rnd-e", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000003, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "e1", Key: "e1", State: p.DeskItemReleased, IssueID: "demo-1"},
			{LocalID: "e2", Key: "e2", State: p.DeskItemReleased, IssueID: "demo-2"},
		}}
	c := settleConv(t, e, []StartGroup{g})

	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)

	// First wake: one pass confirms demo-1's terminal fact and keeps the
	// group unsettled (demo-2 still runs).
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 0 {
		t.Fatalf("partially ended group settled: %v", got)
	}
	if recF := settleFactsOf(t, e, c.ID, g.ID); recF.Settled || recF.Facts["demo-1"].Status != "cancelled" {
		t.Fatalf("first pass fact: settled=%v %+v", recF.Settled, recF.Facts)
	}
	if rec.count() != 0 {
		t.Fatal("unsettled group dispatched")
	}

	// Reopen guard: the desk says demo-1 changed back before the settle;
	// the re-confirm must keep the group unsettled and downgrade the fact.
	deskSetItem(h, "demo-1", "running", false)
	deskSetItem(h, "demo-2", "cancelled", false) // second cancel: the last end
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 0 {
		t.Fatalf("reopened item must not settle the group: %v", got)
	}
	if recF := settleFactsOf(t, e, c.ID, g.ID); recF.Settled || recF.Facts["demo-1"].Status != "running" {
		t.Fatalf("reopen must overwrite the stale terminal fact: settled=%v %+v", recF.Settled, recF.Facts)
	}

	// The desk truth settles back: the next wake's pass settles the group
	// on its own successful reads of every item.
	deskSetItem(h, "demo-1", "cancelled", false)
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 || got[0] != g.ID {
		t.Fatalf("staggered ends never settled: %v", got)
	}
	if rec.count() != 1 {
		t.Fatalf("dispatches = %d, want 1", rec.count())
	}
	if recF := settleFactsOf(t, e, c.ID, g.ID); !recF.Settled || recF.Version == "" {
		t.Fatalf("durable settle: %+v", recF)
	}
	// A further pass is a no-op.
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 0 || rec.count() != 1 {
		t.Fatalf("repeat pass re-settled/dispatched: %v / %d", got, rec.count())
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

// stubEvidence is a conditional DeliveryEvidenceReader for tests: it
// answers only the issues it holds confirmed evidence for.
type stubEvidence struct {
	evs map[string]protocol.DeliveryItemEvidence
}

func (s *stubEvidence) DeliveryItemEvidence(_ context.Context, _ string, issueIDs []string) []protocol.DeliveryItemEvidence {
	out := make([]protocol.DeliveryItemEvidence, 0, len(issueIDs))
	for _, id := range issueIDs {
		if ev, ok := s.evs[id]; ok {
			out = append(out, ev)
		}
	}
	return out
}

// wrongIssueEvidence answers with a payload bound to a different issue —
// the settlement must refuse to persist a mismatched payload.
type wrongIssueEvidence struct{}

func (wrongIssueEvidence) DeliveryItemEvidence(_ context.Context, _ string, _ []string) []protocol.DeliveryItemEvidence {
	return []protocol.DeliveryItemEvidence{{IssueID: "other-9", Tests: "t1"}}
}

// wakeDesk is a scopeHost that reports the committed-decision-event
// capability, so newEngine wires the shared wake onto it exactly as onto
// the in-process Server.
type wakeDesk struct {
	*scopeHost
	sink func(project, issue string)
}

func (d *wakeDesk) OnDecisionEvent(fn func(project, issue string)) { d.sink = fn }

// TestSettle958SaveFailureRollsBack: a settlement whose durable save
// fails marks nothing settled, dispatches nothing, and keeps the
// confirmed 工单 facts; the next trigger after the store recovers settles
// and dispatches exactly once.
func TestSettle958SaveFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	h := newScopeHost()
	e := stubEngineDesk(t, h, readyStub(false, ""), dir)
	deskSetItem(h, "demo-1", "closed", true)
	g := StartGroup{ID: "sg-F", Round: "rnd-f", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000010, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "f1", Key: "f1", State: p.DeskItemReleased, IssueID: "demo-1"}}}
	c := settleConv(t, e, []StartGroup{g})
	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if got := e.SettleDeliveries(context.Background(), c.ID); len(got) != 0 {
		t.Fatalf("settled despite failed save: %v", got)
	}
	if rec.count() != 0 {
		t.Fatal("failed save must not dispatch")
	}
	if s, ok := e.DeliveryDigest(c.ID, "sg-F"); !ok || s.Settled {
		t.Fatalf("digest after failed save must stay unsettled: %+v ok=%v", s, ok)
	}
	if facts := settleFactsOf(t, e, c.ID, "sg-F"); facts.Settled || facts.Facts["demo-1"].Status != "closed" {
		t.Fatalf("confirmed partial fact lost on failed save: %+v", facts)
	}

	// Store recovers: the same pass re-derives the settle, persists it and
	// dispatches the one summary.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod back: %v", err)
	}
	if got := e.SettleDeliveries(context.Background(), c.ID); len(got) != 1 || got[0] != "sg-F" {
		t.Fatalf("recovered settle = %v, want [sg-F]", got)
	}
	if rec.count() != 1 {
		t.Fatalf("dispatches after recovery = %d, want 1", rec.count())
	}
}

// TestSettle958FactsScopedPerGroupAndReconfirm: one pass reading several
// groups of one conversation writes each issue's fact only into the group
// that holds it; a previously terminal fact is re-confirmed against the
// desk at settle time, so a reopen keeps the group unsettled and the
// confirmed truth (running) replaces the stale fact.
func TestSettle958FactsScopedPerGroupAndReconfirm(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	deskSetItem(h, "demo-1", "closed", false) // group A: terminal
	deskSetItem(h, "demo-2", "running", false)
	deskSetItem(h, "demo-3", "running", false) // group B, stale closed fact below
	gA := StartGroup{ID: "sg-A", Round: "rnd-a", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000011, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "a1", Key: "a1", State: p.DeskItemReleased, IssueID: "demo-1"}}}
	gB := StartGroup{ID: "sg-B", Round: "rnd-b", Revision: 2, Phase: RoundDone, UpdatedAt: time.Unix(1700000012, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "b1", Key: "b1", State: p.DeskItemReleased, IssueID: "demo-3"}}}
	c := settleConv(t, e, []StartGroup{gA, gB})
	e.mu.Lock()
	if c.DeliverySettles == nil {
		c.DeliverySettles = map[string]deliverySettle{}
	}
	c.DeliverySettles["sg-B"] = deliverySettle{Facts: map[string]deliveryIssueFact{
		"demo-3": {Status: "closed", At: time.Unix(1700000000, 0).UTC()},
	}}
	e.mu.Unlock()
	_ = e.saveLocked()

	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 || got[0] != "sg-A" {
		t.Fatalf("settled = %v, want only sg-A", got)
	}
	factsA := settleFactsOf(t, e, c.ID, "sg-A")
	if len(factsA.Facts) != 1 || factsA.Facts["demo-1"].Status == "" {
		t.Fatalf("group A absorbed foreign facts: %+v", factsA.Facts)
	}
	if _, foreign := factsA.Facts["demo-2"]; foreign {
		t.Fatal("group A must never borrow another group's issue fact")
	}
	// sg-B's stale terminal fact was re-confirmed: the desk says running,
	// so the group stays unsettled and the confirmed truth overwrites.
	factsB := settleFactsOf(t, e, c.ID, "sg-B")
	if factsB.Settled || factsB.Facts["demo-3"].Status != "running" {
		t.Fatalf("stale terminal fact not re-confirmed: %+v", factsB)
	}
	if s, ok := e.DeliveryDigest(c.ID, "sg-B"); !ok || s.Settled || s.Items[0].Stage != "running" {
		t.Fatalf("reopened digest: %+v ok=%v", s, ok)
	}

	// The real end arrives: the next pass settles on the fresh reads.
	deskSetItem(h, "demo-3", "cancelled", false)
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 || got[0] != "sg-B" {
		t.Fatalf("post-reopen settle = %v, want [sg-B]", got)
	}
}

// TestSettle958DecisionEventWake: the real shared wake — a committed
// decision event on exactly (project, issue) — settles and dispatches
// with no manual pass; an unrelated issue or project wakes nothing.
func TestSettle958DecisionEventWake(t *testing.T) {
	w := &wakeDesk{scopeHost: newScopeHost()}
	e := stubEngineDesk(t, w, readyStub(false, ""), "")
	if w.sink == nil {
		t.Fatal("decision-event capability not wired by newEngine")
	}
	deskSetItem(w.scopeHost, "demo-1", "closed", false)
	deskSetItem(w.scopeHost, "demo-2", "closed", true)
	g := StartGroup{ID: "sg-W", Round: "rnd-w", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000013, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "w1", Key: "w1", State: p.DeskItemReleased, IssueID: "demo-1"},
			{LocalID: "w2", Key: "w2", State: p.DeskItemReleased, IssueID: "demo-2"},
		}}
	c := settleConv(t, e, []StartGroup{g})
	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)

	// Exact-match guards: a foreign project and an unrelated issue of the
	// same project wake no pass and no dispatch.
	w.sink("other-project", "demo-1")
	w.sink("demo", "demo-999")
	if rec.count() != 0 {
		t.Fatalf("foreign wake dispatched: %d", rec.count())
	}
	// The real event wakes the settle — no settleForIssueSync anywhere.
	w.sink("demo", "demo-1")
	waitFor(t, func() bool { return rec.count() == 1 }, "decision-event settle dispatch")
	s, ok := e.DeliveryDigest(c.ID, "sg-W")
	if !ok || !s.Settled {
		t.Fatalf("digest after wake: %+v ok=%v", s, ok)
	}
}

// TestSettle958GroupDoneTriggersSettle: the durable RoundDone transition
// of a real start — reached through the explicit「开始开发」entry — is
// itself the settle trigger, so issues already closed before the group
// finished settle in the same pass, not at the next restart or desk event.
func TestSettle958GroupDoneTriggersSettle(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	deskSetItem(h, "i-alpha", "closed", false)
	deskSetItem(h, "i-beta", "closed", true)
	c, token := scopeConv(t, e, h)
	rec := &recordingNotifier{}
	e.AddDeliveryNotifier(rec)
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	g := groupState(t, e, c.ID)
	if g.Phase != RoundDone {
		t.Fatalf("group phase: %+v", g)
	}
	waitFor(t, func() bool { return rec.count() == 1 }, "group-done settle dispatch")
	s, ok := e.DeliveryDigest(c.ID, g.ID)
	if !ok || !s.Settled {
		t.Fatalf("digest after group-done settle: %+v ok=%v", s, ok)
	}
}

// TestSettle958EvidencePersisted: the settlement reads the conditional
// evidence (outside the lock, timeout-bounded, exactly bound), persists
// the full payload with the group version + issue + candidate anchors in
// the same transaction as the settle fact, dispatches only after that
// save, and the payload survives a restart without consulting the reader
// again. A mismatched payload is never persisted — it stays an explicit
// gap; a missing reader leaves the gap too.
func TestSettle958EvidencePersisted(t *testing.T) {
	dir := t.TempDir()
	newEng := func() (*scopeHost, *Engine) {
		h := newScopeHost()
		e := stubEngineDesk(t, h, readyStub(false, ""), dir)
		return h, e
	}
	h, e := newEng()
	ctx := context.Background()
	e.SetDeliveryEvidenceSource(&stubEvidence{evs: map[string]protocol.DeliveryItemEvidence{
		"demo-1": {IssueID: "demo-1", Tests: "go test ./...", Models: "m1", Unknowns: []string{"flaky 网络用例"}, HowTo: "如何验证：跑包内测试"},
	}})
	deskSetItem(h, "demo-1", "closed", true)
	deskSetItem(h, "demo-2", "closed", false)
	g := StartGroup{ID: "sg-E", Round: "rnd-e", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000014, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "e1", Key: "e1", State: p.DeskItemReleased, IssueID: "demo-1"},
			{LocalID: "e2", Key: "e2", State: p.DeskItemReleased, IssueID: "demo-2"},
		}}
	c := settleConv(t, e, []StartGroup{g})
	if got := e.SettleDeliveries(ctx, c.ID); len(got) != 1 {
		t.Fatalf("settle: %v", got)
	}
	s, ok := e.DeliveryDigest(c.ID, "sg-E")
	if !ok || !s.Settled {
		t.Fatalf("digest: %+v ok=%v", s, ok)
	}
	// The summary keeps its wave-1 gap contract: only unconfirmed facts
	// produce gaps; evidence absence is read through DeliveryEvidence,
	// not invented as a summary gap.
	if len(s.Gaps) != 0 {
		t.Fatalf("gaps = %v, want none", s.Gaps)
	}
	version, evs, ok := e.DeliveryEvidence(c.ID, "sg-E")
	if !ok || len(evs) != 1 || evs[0].IssueID != "demo-1" {
		t.Fatalf("evidence read: ok=%v evs=%+v", ok, evs)
	}
	if evs[0].GroupID != "sg-E" || evs[0].Version == "" || evs[0].Version != version || evs[0].Project != "demo" {
		t.Fatalf("evidence binding incomplete: %+v version=%q", evs[0], version)
	}
	if len(evs[0].Tests) == 0 || evs[0].Tests != "go test ./..." || evs[0].Models != "m1" || len(evs[0].Unknowns) != 1 || evs[0].HowTo == "" {
		t.Fatalf("evidence-owned fields not persisted verbatim: %+v", evs[0])
	}
	if evs[0].PRHead != "" || evs[0].Status != "closed" || !evs[0].Merged {
		t.Fatalf("candidate binding incomplete: %+v", evs[0])
	}

	// Restart: the persisted payload reads back without the reader.
	_, e2 := newEng()
	version2, evs2, ok := e2.DeliveryEvidence(c.ID, "sg-E")
	if !ok || len(evs2) != 1 || evs2[0].Version != version || version2 != version || evs2[0].GroupID != "sg-E" {
		t.Fatalf("persisted evidence lost across restart: ok=%v evs=%+v v=%q/%q", ok, evs2, version2, version)
	}

	// A mismatched payload is refused: the fact keeps no evidence and the
	// gap names it.
	h3, e3 := newEng()
	e3.SetDeliveryEvidenceSource(wrongIssueEvidence{})
	deskSetItem(h3, "demo-9", "closed", false)
	g3 := StartGroup{ID: "sg-E2", Round: "rnd-e2", Revision: 1, Phase: RoundDone, UpdatedAt: time.Unix(1700000015, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "x1", Key: "x1", State: p.DeskItemReleased, IssueID: "demo-9"}}}
	c3 := settleConv(t, e3, []StartGroup{g3})
	if got := e3.SettleDeliveries(ctx, c3.ID); len(got) != 1 {
		t.Fatalf("settle without valid evidence: %v", got)
	}
	s3, ok := e3.DeliveryDigest(c3.ID, "sg-E2")
	if !ok || !s3.Settled {
		t.Fatalf("mismatched payload must not block the settle: %+v ok=%v", s3, ok)
	}
	if _, evs3, _ := e3.DeliveryEvidence(c3.ID, "sg-E2"); len(evs3) != 0 {
		t.Fatalf("mismatched payload persisted: %+v", evs3)
	}
}
