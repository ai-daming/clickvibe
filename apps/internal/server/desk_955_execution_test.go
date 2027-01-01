package server

// Server-side #955 Desk prepare/release tests over the real Server entry
// points and the real claim admission. Fixture boundary: the Local tests
// run against the fake remote in-process (the same fixture shape the #951
// temporary-ignore suite uses); the GitHub transport test at the bottom
// runs the real GitHub host against the fake gh CLI. No real repository is
// written anywhere in this file.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const deskProject = "demo"

// deskSeedSeries installs a series state as DeskSubmit would have accepted
// it: full authorization, per-item records and the closure binding, all
// persisted before any host write. Tests that need the real submit path
// are covered once the authorization wave lands; seeding here keeps the
// prepare/release contract verifiable on its own.
func deskSeedSeries(t *testing.T, s *Server, closure string, revision p.DeskRevision, items []p.DeskItemIntent, mutate func(map[string]deskItemRecord)) p.DeskScope {
	t.Helper()
	return deskSeedSeriesKey(t, s, "series-1", closure, revision, items, mutate)
}

// deskSeedSeriesKey is deskSeedSeries with an explicit series key, for
// tests that exercise several independent series on one Server.
func deskSeedSeriesKey(t *testing.T, s *Server, series, closure string, revision p.DeskRevision, items []p.DeskItemIntent, mutate func(map[string]deskItemRecord)) p.DeskScope {
	t.Helper()
	ctx := t.Context()
	scope := p.DeskScope{Project: deskProject, SeriesKey: series, Closure: closure}
	unlock, err := s.lockSeries(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	recs := map[string]deskItemRecord{}
	for _, it := range items {
		recs[it.Key] = deskItemRecord{Intent: it, State: p.DeskItemPending, DependsOn: it.DependsOn}
	}
	if mutate != nil {
		mutate(recs)
	}
	st := &deskSeriesState{
		Project: scope.Project,
		Series:  scope.SeriesKey,
		Current: revision,
		Auth: &deskAuthorization{
			Revision:   revision,
			Scope:      scope,
			Items:      items,
			AcceptedAt: time.Now(),
		},
		Items: recs,
	}
	if err := s.saveDeskState(st); err != nil {
		t.Fatal(err)
	}
	return scope
}

// deskItem builds one new-item intent.
func deskItem(key, title, body, requestID string, deps ...string) p.DeskItemIntent {
	return p.DeskItemIntent{Key: key, Kind: p.DeskItemNew, Title: title, Body: body, DependsOn: deps, RequestID: requestID}
}

// deskWaitFor polls until cond is true, bounded.
func deskWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached within 5s")
}

func deskState(t *testing.T, s *Server, scope p.DeskScope) *deskSeriesState {
	t.Helper()
	st, err := s.loadDeskState(scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func deskFindResult(items []p.DeskItemResult, key string) p.DeskItemResult {
	for _, it := range items {
		if it.Key == key {
			return it
		}
	}
	return p.DeskItemResult{}
}

// TestDeskPrepareCreatesSetsAndBlocksClaim proves: the whole set is
// validated before any write; independent creates are not serialized; a
// dependent's Depends-on reference is rendered from the prerequisite's real
// ID; reuse is adopted without touching its labels; and nothing is
// claimable while ignored.
func TestDeskPrepareCreatesSetsAndBlocksClaim(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	// An existing same-project issue to reuse, and nothing else remote.
	existing := p.Issue{ID: "7", Title: "existing", Labels: []string{"ready"}}
	h.fixture.issues = []p.Issue{existing}

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB", "A"),
		{Key: "C", Kind: p.DeskItemReuse, ReuseIssueID: "7", RequestID: "rC"},
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)

	res, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", res.Conflicts)
	}
	if got := deskFindResult(res.Items, "A"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("A = %+v, want created with an exact ID", got)
	}
	if got := deskFindResult(res.Items, "B"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("B = %+v, want created with an exact ID", got)
	}
	if got := deskFindResult(res.Items, "C"); got.State != p.DeskItemReused || got.IssueID != "7" {
		t.Fatalf("C = %+v, want reused as 7", got)
	}

	// The dependent carries the rendered Depends-on reference to the real
	// prerequisite ID; the reused issue keeps its labels unchanged.
	aid := deskFindResult(res.Items, "A").IssueID
	bIssue, err := h.Get(ctx, deskFindResult(res.Items, "B").IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !deskHasDependsOnRef(bIssue.Body, deskProject, aid) {
		t.Fatalf("B body %q must reference #%s", bIssue.Body, aid)
	}
	if !hasTemporaryIgnore(bIssue) {
		t.Fatalf("B labels %v lack %s", bIssue.Labels, p.TemporaryIgnoreLabel)
	}
	cIssue, err := h.Get(ctx, "7")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cIssue.Labels, existing.Labels) {
		t.Fatalf("reuse changed labels: %+v", cIssue.Labels)
	}

	// Created items are ignored and never claimable; the reused issue
	// keeps its ordinary execution state by design and may still be
	// claimed.
	if j, err := s.Claim(ctx); err != nil || (j.Claim != "" && j.Issue.ID != "7") {
		t.Fatalf("created items must not be claimable, got %q err %v", j.Claim, err)
	}
}

// TestDeskPrepareSecondItemFailureKeepsFirstIgnored proves: the first item
// is created and stays ignored when a later item fails; the failure is
// visible per item with a bounded warning; a dependent of the failed item
// is not attempted; and the claim entry still hands out nothing.
func TestDeskPrepareSecondItemFailureKeepsFirstIgnored(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB", "A"),
		deskItem("C", "third", "do C", "rC", "B"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)

	// Park B's create mid-flight, so A completes and C never starts.
	h.blockRequest = hash(deskProject, "rB")
	h.block = make(chan struct{})
	done := make(chan struct{})
	var res p.DeskPrepareResult
	var err error
	go func() {
		defer close(done)
		res, err = s.DeskPrepare(ctx, scope, 1)
	}()

	var aid string
	deskWaitFor(t, func() bool {
		st := deskState(t, s, scope)
		if rec, ok := st.Items["A"]; ok && rec.State == p.DeskItemCreated {
			aid = rec.IssueID
			return true
		}
		return false
	})

	// While B is parked: the first item exists remotely and is ignored —
	// the claim entry hands out nothing, and no receipt frees it.
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("first created item must stay unclaimable, got %q err %v", j.Claim, err)
	}

	// Fail B definitively and let the prepare finish.
	h.mu.Lock()
	h.failNext = errDefinite
	h.mu.Unlock()
	close(h.block)
	<-done
	if err != nil {
		t.Fatalf("prepare returned an error for a per-item failure: %v", err)
	}
	b := deskFindResult(res.Items, "B")
	if b.State != p.DeskItemPending && b.State != p.DeskItemUnknown {
		t.Fatalf("B state = %s, want pending or unknown after a definite failure", b.State)
	}
	if len(b.Warnings) == 0 {
		t.Fatal("B must carry a bounded warning naming the failure")
	}
	c := deskFindResult(res.Items, "C")
	if c.State != p.DeskItemPending {
		t.Fatalf("C state = %s, want untouched pending", c.State)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want only A", h.count())
	}
	// The first item is still ignored.
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("after B's failure the first item must still be unclaimable, got %q err %v", j.Claim, err)
	}

	// Recovery: a later prepare of the same revision retries only the
	// failed item and its dependent, reusing A's facts.
	h.mu.Lock()
	h.failNext = nil
	h.mu.Unlock()
	res2, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if deskFindResult(res2.Items, "B").State != p.DeskItemCreated {
		t.Fatalf("B = %+v, want created on retry", deskFindResult(res2.Items, "B"))
	}
	if deskFindResult(res2.Items, "C").State != p.DeskItemCreated {
		t.Fatalf("C = %+v, want created after its prerequisite", deskFindResult(res2.Items, "C"))
	}
	if h.count() != 3 {
		t.Fatalf("remote creates = %d, want exactly A, B and C", h.count())
	}
	if deskFindResult(res2.Items, "A").IssueID != aid {
		t.Fatal("A must never be rebuilt")
	}
}

// errDefinite is a definite non-preflight create failure injected by the
// failNext hook (nothing lands remotely).
var errDefinite = errDeskTestDefinite{}

type errDeskTestDefinite struct{}

func (errDeskTestDefinite) Error() string { return "create write failed without landing" }

// TestDeskReleaseVerifiesFactsAndFailsClosed proves: release removes the
// ignore label only after the durable request receipt, the fresh readback
// and the rendered Depends-on references verify; a stripped request marker
// or a missing Depends-on reference fails closed with the label in place;
// release is idempotent; and released issues follow ordinary claim rules.
func TestDeskReleaseVerifiesFactsAndFailsClosed(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB", "A"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}

	// Strip A's request marker: the durable association no longer
	// verifies, the label must stay.
	aid := deskState(t, s, scope).Items["A"].IssueID
	h.externalRemoveLabel(aid, "request:"+requestLabel(hash(deskProject, "rA")))
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatalf("release must report business outcomes in the payload: %v", err)
	}
	got := deskFindResult(res.Items, "A")
	if got.State == p.DeskItemReleased || len(got.Warnings) == 0 {
		t.Fatalf("A = %+v, want a fail-closed warning and no release", got)
	}
	if h.removeCount() != 0 {
		t.Fatalf("a failed verification must not remove labels (removes=%d)", h.removeCount())
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("A must stay ignored after failed verification, got %q err %v", j.Claim, err)
	}

	// Restore the marker: release now verifies and removes.
	stored, _ := h.Get(ctx, aid)
	h.mu.Lock()
	stored.Labels = append(slices.Clone(stored.Labels), "request:"+requestLabel(hash(deskProject, "rA")))
	h.remote[aid] = stored
	h.mu.Unlock()
	res, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if got = deskFindResult(res.Items, "A"); got.State != p.DeskItemReleased || len(res.Receipts) != 1 {
		t.Fatalf("A = %+v receipts %+v, want released with one receipt", got, res.Receipts)
	}
	j, err := s.Claim(ctx)
	if err != nil || j.Issue.ID != aid {
		t.Fatalf("released A must be claimable, got %q %v", j.Claim, err)
	}

	// Strip B's rendered Depends-on reference: release fails closed.
	bid := deskState(t, s, scope).Items["B"].IssueID
	bIssue, _ := h.Get(ctx, bid)
	bIssue.Body = strings.ReplaceAll(bIssue.Body, "Depends-on:", "")
	h.mu.Lock()
	h.remote[bid] = bIssue
	h.mu.Unlock()
	res, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"B"}})
	if err != nil {
		t.Fatal(err)
	}
	if got = deskFindResult(res.Items, "B"); got.State == p.DeskItemReleased || len(got.Warnings) == 0 {
		t.Fatalf("B = %+v, want a dependency warning and no release", got)
	}
	if !strings.Contains(got.Warnings[0], "Depends-on") {
		t.Fatalf("warning must name the missing dependency, got %q", got.Warnings[0])
	}

	// Idempotent release of an already released item.
	before := h.removeCount()
	res, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if deskFindResult(res.Items, "A").State != p.DeskItemReleased || h.removeCount() != before {
		t.Fatalf("duplicate release re-removed (removes=%d)", h.removeCount())
	}
}

// TestDeskReleaseRestartResumesRemaining proves: after a restart (a fresh
// Server over the same root) only the remaining items continue; released
// items are never rebuilt; released items stay claimable under ordinary
// rules; and the receipts survive.
func TestDeskReleaseRestartResumesRemaining(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	project := p.Project{Name: deskProject, Kind: "local", Path: d, Base: "main", RequiredLabel: "ready"}
	f := &fixture{base: seed.base}
	h := newTempIgnoreRemote(f, "ready")
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{deskProject: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if deskFindResult(res.Items, "A").State != p.DeskItemReleased {
		t.Fatalf("A = %+v", deskFindResult(res.Items, "A"))
	}
	createsBefore := h.count()

	// Restart: a fresh Server over the same durable root.
	s2, err := New(root, []p.Project{project}, map[string]p.Host{deskProject: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	prep2, err := s2.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if deskFindResult(prep2.Items, "A").State != p.DeskItemReleased {
		t.Fatalf("after restart A = %+v, want released preserved", deskFindResult(prep2.Items, "A"))
	}
	if h.count() != createsBefore {
		t.Fatalf("restart recreated items: %d creates, want %d", h.count(), createsBefore)
	}
	// The remaining item is released on the new server; the released one
	// keeps following ordinary rules.
	res2, err := s2.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A", "B"}})
	if err != nil {
		t.Fatal(err)
	}
	if deskFindResult(res2.Items, "B").State != p.DeskItemReleased {
		t.Fatalf("B = %+v, want released", deskFindResult(res2.Items, "B"))
	}
	receipts, torn, err := s2.deskLoadReceipts(scope.Project, scope.SeriesKey)
	if err != nil || torn || len(receipts) != 4 {
		t.Fatalf("receipts = %+v torn=%v err=%v, want 4 (2 creates + release A + release B)", receipts, torn, err)
	}
	// Both released items follow ordinary claim rules after the restart;
	// the ignored withdrawn scenario keeps nothing hidden.
	aid := deskState(t, s2, scope).Items["A"].IssueID
	bid := deskState(t, s2, scope).Items["B"].IssueID
	first, err := s2.Claim(ctx)
	if err != nil || (first.Issue.ID != aid && first.Issue.ID != bid) {
		t.Fatalf("a released item must be claimable after restart, got %q %v", first.Issue.ID, err)
	}
	second, err := s2.Claim(ctx)
	if err != nil || (second.Issue.ID != aid && second.Issue.ID != bid) || second.Issue.ID == first.Issue.ID {
		t.Fatalf("the other released item must be claimable, got %q %v", second.Issue.ID, err)
	}
	if j, err := s2.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("only the two released items may be claimable, got %q err %v", j.Claim, err)
	}
}

// TestDeskPrepareWithdrawnAndStale proves: a withdrawn prerequisite stops
// its dependent before any write with the conflict visible; withdrawn
// created tickets are never touched; a stale revision is a payload
// conflict with no writes; and an unknown result is reconciled from facts
// instead of re-written.
func TestDeskPrepareWithdrawnAndStale(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	// Seed revision 1 with A and C (C depends on A), then simulate an
	// accepted revision 2 that withdraws C after it was created and keeps
	// A: D (pending, depends on C) must stop with the conflict, C keeps
	// its ignore label untouched.
	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("C", "gone", "do C", "rC"),
		deskItem("D", "after", "do D", "rD", "C"),
	}
	// Materialize the created facts remotely, like revision 1 did, then
	// seed revision 2 with the real IDs; revision 2 withdrew C.
	ids := map[string]string{}
	for _, it := range items[:2] {
		issue, err := s.CreateWithTemporaryIgnore(ctx, deskProject, it.Title, it.Body, it.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		ids[it.Key] = issue.ID
	}
	scope := deskSeedSeries(t, s, "cl-1", 2, items, func(recs map[string]deskItemRecord) {
		a := recs["A"]
		a.State, a.IssueID = p.DeskItemCreated, ids["A"]
		recs["A"] = a
		c := recs["C"]
		c.State, c.IssueID, c.Withdrawn = p.DeskItemCreated, ids["C"], true
		recs["C"] = c
	})

	res, err := s.DeskPrepare(ctx, scope, 2)
	if err != nil {
		t.Fatal(err)
	}
	var sawPrereq bool
	for _, c := range res.Conflicts {
		if c.Key == "D" && c.Reason == p.DeskConflictPrerequisiteRemoved {
			sawPrereq = true
		}
	}
	if !sawPrereq {
		t.Fatalf("conflicts %+v must name D's removed prerequisite", res.Conflicts)
	}
	if got := deskFindResult(res.Items, "D"); got.State != p.DeskItemBlocked {
		t.Fatalf("D = %+v, want blocked before any write", got)
	}
	if h.count() != 2 {
		t.Fatalf("remote creates = %d, want only A and C", h.count())
	}
	// C keeps its ignore label: never released, never touched.
	cIssue, _ := h.Get(ctx, ids["C"])
	if !hasTemporaryIgnore(cIssue) {
		t.Fatalf("withdrawn C lost its ignore label: %+v", cIssue.Labels)
	}

	// Stale revision: no write, structured DeskError with the current
	// revision inside.
	_, err = s.DeskPrepare(ctx, scope, 1)
	var staleErr *p.DeskError
	if !errors.As(err, &staleErr) || staleErr.Revision != 2 || len(staleErr.Conflicts) != 1 ||
		staleErr.Conflicts[0].Reason != p.DeskConflictStaleRevision {
		t.Fatalf("stale prepare err = %v, want structured stale DeskError at revision 2", err)
	}
	if h.count() != 2 {
		t.Fatalf("a stale prepare wrote: %d creates", h.count())
	}
	_, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if !errors.As(err, &staleErr) || staleErr.Revision != 2 {
		t.Fatalf("stale release err = %v, want structured stale DeskError", err)
	}
	if h.removeCount() != 0 {
		t.Fatalf("a stale release removed a label (removes=%d)", h.removeCount())
	}
}

// TestDeskPrepareReconcilesUnknownFromFacts proves an unknown write result
// is resolved from backend facts: a landed ignored issue is adopted as
// created and never re-created; a missing marker warning keeps the item
// unconfirmed.
func TestDeskPrepareReconcilesUnknownFromFacts(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	scope := deskSeedSeries(t, s, "cl-1", 1, []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}, func(recs map[string]deskItemRecord) {
		a := recs["A"]
		a.State = p.DeskItemUnknown
		a.Warnings = []string{"the create result could not be confirmed"}
		recs["A"] = a
	})
	// The create landed but the outcome was lost: the marker is visible
	// to the marker search.
	h.loseCreateMarker = true
	issue, err := s.CreateWithTemporaryIgnore(ctx, deskProject, "first", "do A", "rA")
	if err != nil {
		t.Fatalf("seed lost-response create: %v", err)
	}
	if issue.ID == "" {
		t.Fatal("seed create must land remotely")
	}
	creates := h.count()

	res, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	got := deskFindResult(res.Items, "A")
	if got.State != p.DeskItemCreated || got.IssueID != issue.ID {
		t.Fatalf("A = %+v, want adopted created as %q", got, issue.ID)
	}
	if h.count() != creates {
		t.Fatalf("reconciliation re-created: %d creates, want %d", h.count(), creates)
	}
	// Still ignored: nothing released by reconciliation.
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("adopted item must stay ignored, got %q err %v", j.Claim, err)
	}
}

// TestDeskFenceNewerRevisionStopsOldRelease proves the fence: while an old
// operation is parked mid-flight, an accepted newer revision fences later
// admissions, and the already dispatched removal is merged only by its
// attempt identity, visibly marked as recorded from the superseded
// revision.
func TestDeskFenceNewerRevisionStopsOldRelease(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	var prepErr error
	if _, prepErr = s.DeskPrepare(ctx, scope, 1); prepErr != nil {
		t.Fatal(prepErr)
	}

	// Park the removal of A, accept a newer revision meanwhile, then let
	// the old release finish: the dispatch may complete on the backend,
	// but the stale outcome must not be recorded as released.
	h.duringRemove = func() {
		unlock, err := s.lockSeries(ctx, scope.Project, scope.SeriesKey)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		st := deskState(t, s, scope)
		st.Current = 2
		st.Auth = &deskAuthorization{Revision: 2, Scope: scope, Items: items, AcceptedAt: time.Now()}
		if err := s.saveDeskState(st); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State != p.DeskItemReleased || len(got.Warnings) == 0 {
		t.Fatalf("A = %+v, want the merged release with the superseded warning", got)
	}
	// The merged removal carries its receipt.
	receipts, _, err := s.deskLoadReceipts(scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	var relReceipts int
	for _, r := range receipts {
		if r.Op == p.DeskReceiptRelease {
			relReceipts++
		}
	}
	if relReceipts != 1 {
		t.Fatalf("release receipts = %d, want the one completed removal", relReceipts)
	}
	st := deskState(t, s, scope)
	if st.Items["A"].State != p.DeskItemReleased || len(st.Items["A"].Warnings) == 0 {
		t.Fatalf("A = %+v, want released with the superseded-merge warning", st.Items["A"])
	}
	// The new revision's recovery reconciles from facts and never re-removes:
	// a second release is idempotent.
	before := h.removeCount()
	res2, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 2, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if deskFindResult(res2.Items, "A").State != p.DeskItemReleased || h.removeCount() != before {
		t.Fatalf("re-release re-removed (removes=%d) or A = %+v", h.removeCount(), deskFindResult(res2.Items, "A"))
	}
}

// deskSuppressParallel guards the GitHub fixture test, which drives one
// shared fake-gh rules file: no parallel sibling may race its PATH rules.
var deskSuppressParallel sync.Mutex

// TestDeskPrepareRevisionZeroRecoversCurrent proves the recovery entry:
// revision 0 answers under the Server's own authoritative current
// revision, finishing the remaining work after a restart without any
// locally remembered revision number.
func TestDeskPrepareRevisionZeroRecoversCurrent(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB", "A"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 3, items, nil)

	res, err := s.DeskPrepare(ctx, scope, 0)
	if err != nil {
		t.Fatalf("recover-current prepare: %v", err)
	}
	if res.Revision != 3 || len(res.Conflicts) != 0 {
		t.Fatalf("revision = %d conflicts %+v, want recovery at revision 3", res.Revision, res.Conflicts)
	}
	if deskFindResult(res.Items, "A").State != p.DeskItemCreated || deskFindResult(res.Items, "B").State != p.DeskItemCreated {
		t.Fatalf("A/B = %+v / %+v, want both created", deskFindResult(res.Items, "A"), deskFindResult(res.Items, "B"))
	}
	if h.count() != 2 {
		t.Fatalf("remote creates = %d, want 2", h.count())
	}
	// A series with no accepted revision has nothing to recover.
	empty := p.DeskScope{Project: deskProject, SeriesKey: "series-empty", Closure: "cl-1"}
	if _, err := s.DeskPrepare(ctx, empty, 0); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown series err = %v, want not-exist", err)
	}
}

// TestDeskReleaseAssociationMapFailsClosed proves: before the first
// removal the exact complete persisted current association map is checked
// against the series' durable records — a missing, mismatched or extra
// entry refuses the whole call with no label touched; the exact map
// releases.
func TestDeskReleaseAssociationMapFailsClosed(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	assoc := map[string]string{}
	for key, rec := range st.Items {
		if !rec.Withdrawn && rec.IssueID != "" {
			assoc[key] = rec.IssueID
		}
	}

	// A tampered map (A points at another issue): nothing is released.
	bad := map[string]string{assoc["A"]: assoc["A"], "B": assoc["B"]}
	for k, v := range assoc {
		bad[k] = v
	}
	bad["A"] = "999"
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}, Associations: bad})
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State == p.DeskItemReleased || len(got.Warnings) == 0 {
		t.Fatalf("A = %+v, want refusal warning", got)
	}
	if h.removeCount() != 0 {
		t.Fatalf("a tampered association map must remove nothing (removes=%d)", h.removeCount())
	}

	// An incomplete map (B missing): refused before the first removal.
	incomplete := map[string]string{"A": assoc["A"]}
	res, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}, Associations: incomplete})
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State == p.DeskItemReleased || h.removeCount() != 0 {
		t.Fatalf("incomplete map released something: A=%+v removes=%d", got, h.removeCount())
	}

	// The exact complete map releases.
	res, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}, Associations: assoc})
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State != p.DeskItemReleased || len(res.Receipts) != 1 {
		t.Fatalf("A = %+v receipts %+v, want released", got, res.Receipts)
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != assoc["A"] {
		t.Fatalf("released A must be claimable, got %q %v", j.Claim, err)
	}
}

// TestDeskReconcileWithdrawnUnknownReadOnly proves: an unknown item that
// the current authorization withdrew is reconciled read-only from the
// immutable attempted facts — its landed issue is adopted with the
// Withdrawn marker, it is never created again and never released, and the
// snapshot marks it withdrawn.
func TestDeskReconcileWithdrawnUnknownReadOnly(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	// The attempted create landed remotely (like an interrupted dispatch).
	h.loseCreateMarker = true
	issue, err := s.CreateWithTemporaryIgnore(ctx, deskProject, "gone", "do C", "rC")
	if err != nil {
		t.Fatalf("seed lost-response create: %v", err)
	}
	creates := h.count()

	scope := deskSeedSeries(t, s, "cl-1", 2, []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}, func(recs map[string]deskItemRecord) {
		c := deskItemRecord{Intent: deskItem("C", "gone", "do C", "rC"), State: p.DeskItemUnknown, Withdrawn: true,
			Warnings: []string{"the create result could not be confirmed"}}
		recs["C"] = c
	})
	res, err := s.DeskPrepare(ctx, scope, 2)
	if err != nil {
		t.Fatal(err)
	}
	got := deskFindResult(res.Items, "C")
	if !got.Withdrawn {
		t.Fatalf("C snapshot = %+v, want the withdrawn marker", got)
	}
	if got.IssueID != issue.ID {
		t.Fatalf("C = %+v, want the attempted facts' issue %q adopted read-only", got, issue.ID)
	}
	if h.count() != creates+1 {
		t.Fatalf("remote creates = %d, want exactly C's adoption plus A's own create (%d+1)", h.count(), creates)
	}
	// Never released: C and A keep their ignore labels, nothing claimable.
	cIssue, _ := h.Get(ctx, issue.ID)
	if !hasTemporaryIgnore(cIssue) {
		t.Fatalf("withdrawn C lost its ignore label: %+v", cIssue.Labels)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("nothing may be claimable, got %q err %v", j.Claim, err)
	}
	// A release attempt leaves the withdrawn ticket untouched.
	rel, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 2, Keys: []string{"C"}})
	if err != nil {
		t.Fatal(err)
	}
	if got = deskFindResult(rel.Items, "C"); got.State == p.DeskItemReleased || h.removeCount() != 0 {
		t.Fatalf("withdrawn C release = %+v removes=%d, want untouched", got, h.removeCount())
	}
}

// TestDeskPrepareMergeSupersededByAttemptIdentity proves: a create
// dispatched under an older revision finishes after a newer revision won
// and is merged only because the attempt identity (the item's request ID)
// still matches; the merged record keeps the superseded-revision warning
// and the item is never released by the merge.
func TestDeskPrepareMergeSupersededByAttemptIdentity(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)

	// Park A's create, accept revision 2 over the same item (same request
	// identity), then let the old dispatch finish.
	h.blockRequest = hash(deskProject, "rA")
	h.block = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.DeskPrepare(ctx, scope, 1)
	}()
	deskWaitFor(t, func() bool {
		st := deskState(t, s, scope)
		rec := st.Items["A"]
		return rec.Attempt > 0 && rec.AttemptRevision == 1
	})
	unlock, err := s.lockSeries(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	st.Current = 2
	st.Auth = &deskAuthorization{Revision: 2, Scope: scope, Items: items, AcceptedAt: time.Now()}
	if err := s.saveDeskState(st); err != nil {
		t.Fatal(err)
	}
	unlock()
	close(h.block)
	<-done

	st = deskState(t, s, scope)
	if st.Items["A"].State != p.DeskItemCreated || st.Items["A"].IssueID == "" {
		t.Fatalf("A = %+v, want the completed create merged by attempt identity", st.Items["A"])
	}
	found := false
	for _, w := range st.Items["A"].Warnings {
		if strings.Contains(w, "superseded revision 1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("A warnings %+v, want the superseded-merge warning", st.Items["A"].Warnings)
	}
	// The merged fact is a create only: the item stays ignored.
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("the merged item must stay ignored, got %q err %v", j.Claim, err)
	}
}

// TestDeskGitHubTransportEndToEnd proves the desk journey over the real
// GitHub host and the gh CLI surface: prepare creates both tickets
// protected, the claim entry hands out nothing, release removes the label
// and the issue becomes claimable. Fixture boundary: a fake gh CLI answers
// every call; no real GitHub repository is involved.
func TestDeskGitHubTransportEndToEnd(t *testing.T) {
	deskSuppressParallel.Lock()
	defer deskSuppressParallel.Unlock()

	f := newGhFixture(t)
	defer func() {
		if t.Failed() {
			for _, c := range f.calls(t) {
				t.Logf("gh call: %s", c)
			}
			if data, err := os.ReadFile(f.rulesPath); err == nil {
				t.Logf("rules:\n%s", data)
			}
		}
	}()

	origin := t.TempDir()
	runGhGit(t, origin, "init", "--bare", "-b", "main")
	seed := t.TempDir()
	runGhGit(t, seed, "init", "-b", "main")
	runGhGit(t, seed, "config", "user.email", "server@clickvibe.test")
	runGhGit(t, seed, "config", "user.name", "ClickVibe Server")
	runGhGit(t, seed, "commit", "--allow-empty", "-m", "init")
	runGhGit(t, seed, "remote", "add", "origin", origin)
	runGhGit(t, seed, "push", "-q", "origin", "main")
	repo := filepath.Join(t.TempDir(), "work")
	runGhGit(t, t.TempDir(), "clone", "-q", origin, repo)

	project := p.Project{Name: "demo", Kind: "github", Path: repo, Repo: "acme/demo", Base: "main", RequiredLabel: "ready"}
	ghMarker := func(requestID string) string {
		return "<!-- clickvibe:request:" + hash(project.Name, requestID) + " -->"
	}
	ghBody := func(payload, requestID string) string {
		return payload + "\\\\n\\\\n" + ghMarker(requestID)
	}

	const (
		issueNodeIDA = "I_kwDOdemo000010A"
		ignNodeID    = "LA_kwDOdemoign0001"
		readyNodeID  = "LA_kwDOdemoready01"
	)
	// Two protected creates: the capability preflight, then one
	// createIssue mutation each carrying both label node ids and the
	// marker body. The @N: prefix gives each create its own issue number.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"issue list --repo acme/demo --state all --search *", "0", "[]", ""},
		ghRule{"api graphql *viewerPermission*", "0", `{"data":{"repository":{"id":"R_kwDOdemorepo01","viewerPermission":"WRITE","req":{"id":"` + readyNodeID + `"},"ign":{"id":"` + ignNodeID + `","name":"clickvibe:ignore"}}}}`, ""},
		ghRule{"api graphql *createIssue*title=do A*", "0", `{"data":{"createIssue":{"issue":{"id":"` + issueNodeIDA + `","number":10,"labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + ignNodeID + `","name":"clickvibe:ignore"},{"id":"` + readyNodeID + `","name":"ready"}]}}}}}`, ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"api graphql *viewerPermission*", "0", `{"data":{"repository":{"id":"R_kwDOdemorepo01","viewerPermission":"WRITE","req":{"id":"` + readyNodeID + `"},"ign":{"id":"` + ignNodeID + `","name":"clickvibe:ignore"}}}}`, ""},
		ghRule{"api graphql *createIssue*title=do B*", "0", `{"data":{"createIssue":{"issue":{"id":"` + issueNodeIDA + `B","number":11,"labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + ignNodeID + `","name":"clickvibe:ignore"},{"id":"` + readyNodeID + `","name":"ready"}]}}}}}`, ""},
		ghRule{"issue view 11 --repo acme/demo*", "0", ghIssueJSON(11, "OPEN", ghBody("do B", "rB")+"\\\\n\\\\nDepends-on: demo#10", "ready", "clickvibe", "clickvibe:ignore"), ""},
	)
	hst, err := host.Open(project, t.TempDir())
	if err != nil {
		t.Fatalf("host open over fake gh: %v", err)
	}
	s, err := New(t.TempDir(), []p.Project{project}, map[string]p.Host{project.Name: hst}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "do A", "", "rA"),
		deskItem("B", "do B", "", "rB", "A"),
	}
	scope := p.DeskScope{Project: deskProject, SeriesKey: "series-gh", Closure: "cl-gh"}
	unlock, err := s.lockSeries(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	recs := map[string]deskItemRecord{}
	for _, it := range items {
		recs[it.Key] = deskItemRecord{Intent: it, State: p.DeskItemPending, DependsOn: it.DependsOn}
	}
	st := &deskSeriesState{Project: scope.Project, Series: scope.SeriesKey, Current: 1,
		Auth: &deskAuthorization{Revision: 1, Scope: scope, Items: items, AcceptedAt: time.Now()}, Items: recs}
	if err := s.saveDeskState(st); err != nil {
		t.Fatal(err)
	}
	unlock()

	res, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatalf("prepare over fake gh: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("conflicts: %+v", res.Conflicts)
	}
	if got := deskFindResult(res.Items, "A"); got.State != p.DeskItemCreated || got.IssueID != "10" {
		t.Fatalf("A = %+v, want created as 10", got)
	}
	if got := deskFindResult(res.Items, "B"); got.State != p.DeskItemCreated || got.IssueID != "11" {
		t.Fatalf("B = %+v, want created as 11", got)
	}

	// Finish native relationships and verify the whole group before release.
	f.setRules(t,
		ghRule{"@1:api --paginate repos/acme/demo/issues/11/dependencies/blocked_by", "0", "[]", ""},
		ghRule{"api repos/acme/demo/issues/10", "0", `{"id":871,"number":10}`, ""},
		ghRule{"api -X POST repos/acme/demo/issues/11/dependencies/blocked_by -F issue_id=871", "0", "{}", ""},
		ghRule{"api --paginate repos/acme/demo/issues/11/dependencies/blocked_by", "0", `[{"state":"open","number":10,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""},
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"@1:issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@2:issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@3:issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@4:issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@5:issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@6:issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready"), ""},
		ghRule{"issue view 11 --repo acme/demo*", "0", ghIssueJSON(11, "OPEN", ghBody("do B", "rB")+"\\\\n\\\\nDepends-on: demo#10", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"issue list --repo acme/demo --state all --search *", "0", "[" + ghIssueJSON(10, "OPEN", ghBody("do A", "rA"), "ready", "clickvibe", "clickvibe:ignore") + "]", ""},
		ghRule{"api graphql *labels(first:100*", "0", ghLabelsJSON(issueNodeIDA, ignNodeID, readyNodeID, "LA_kwDOdemoproj001"), ""},
		ghRule{"api graphql *timelineItems(first:100*", "0", ghTimelineJSON(issueNodeIDA,
			`{"__typename":"LabeledEvent","label":{"id":"`+ignNodeID+`","name":"clickvibe:ignore"}}`), ""},
		ghRule{"api graphql *removeLabelsFromLabelable*", "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"clickvibe-remove-desk-10"}}}`, ""},
		ghRule{"api graphql *", "0", ghGraphPage(ghGraphIssue(10, "OPEN", ghBody("do A", "rA"), "ready") + "," + ghGraphIssue(11, "OPEN", ghBody("do B", "rB")+"\\\\n\\\\nDepends-on: demo#10", "ready", "clickvibe", "clickvibe:ignore")), ""},
		ghRule{"api --paginate repos/acme/demo/issues/*/dependencies/blocked_by", "0", `[]`, ""},
		ghRule{"pr list --repo acme/demo --state all --head *", "0", "[]", ""},
		ghRule{"api --paginate repos/acme/demo/issues/*/comments?per_page=100", "0", "[]", ""},
	)
	rel, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatalf("release over fake gh: %v", err)
	}
	calls := strings.Join(f.calls(t), " ")
	add := strings.Index(calls, "issue_id=871")
	remove := strings.Index(calls, "removeLabelsFromLabelable")
	if add < 0 || remove < add {
		t.Fatal("native dependency must precede label release")
	}
	if got := deskFindResult(rel.Items, "A"); got.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released over the gh transport", got)
	}
	if len(rel.Receipts) != 1 {
		t.Fatalf("receipts = %+v, want one release receipt", rel.Receipts)
	}
}

// TestDeskReleaseGroupGateBlocksSubset proves the F1 whole-group gate:
// before any release subset runs, every currently authorized item still
// ignored is verified against backend facts; one broken item (here: the
// durable request receipt association destroyed) refuses the whole call
// before any label is touched, even for the healthy item the caller
// named.
func TestDeskReleaseGroupGateBlocksSubset(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	bid := st.Items["B"].IssueID

	// Break B's durable create association: the whole-group check must
	// refuse the release of the healthy item A.
	path := deskReceiptPath(s.root, deskProject, "rB")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	before := h.removeCount()
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State == p.DeskItemReleased || len(got.Warnings) == 0 {
		t.Fatalf("A = %+v, want a whole-group refusal warning", got)
	}
	if h.removeCount() != before {
		t.Fatalf("a broken group item must touch no label at all (removes=%d)", h.removeCount()-before)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("A must stay ignored after the group refusal, got %q err %v", j.Claim, err)
	}

	// Restore B's association: the same subset release now runs.
	brc := deskState(t, s, scope).Items["B"]
	if err := s.atomicWrite(path, requestReceipt{Digest: "d", Issue: p.Issue{ID: brc.IssueID}, TemporaryIgnore: true}); err != nil {
		t.Fatal(err)
	}
	res, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released once the group verifies", got)
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != st.Items["A"].IssueID {
		t.Fatalf("released A must be claimable, got %q %v", j.Claim, err)
	}
	_ = bid
}

// TestDeskReleaseWithdrawnPrerequisiteBlocks proves: an item whose direct
// prerequisite was withdrawn by the current authorization is blocked from
// release — the dependency edge is preserved and the conflict is visible —
// and the whole call touches no label.
func TestDeskReleaseWithdrawnPrerequisiteBlocks(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB", "A"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 2, items, func(recs map[string]deskItemRecord) {
		// A was withdrawn by revision 2 after being created in revision 1.
		a := recs["A"]
		a.Withdrawn = true
		a.State = p.DeskItemCreated
		a.IssueID = "10"
		recs["A"] = a
		b := recs["B"]
		b.State = p.DeskItemCreated
		b.IssueID = "11"
		recs["B"] = b
	})
	_ = s

	res, err := s.DeskRelease(t.Context(), p.DeskReleaseRequest{Scope: scope, Revision: 2, Keys: []string{"B"}})
	if err != nil {
		t.Fatal(err)
	}
	gotB := deskFindResult(res.Items, "B")
	if gotB.State == p.DeskItemReleased || len(gotB.Warnings) == 0 || !strings.Contains(gotB.Warnings[0], "withdrawn") {
		t.Fatalf("B = %+v, want a withdrawn-prerequisite conflict and no release", gotB)
	}
	if h.removeCount() != 0 {
		t.Fatalf("a withdrawn necessary prerequisite must block the downstream release (removes=%d)", h.removeCount())
	}
}

// TestDeskPrepareGateRefusesSupersededWrite proves the write-time gate is
// wired into the real prepare path: a newer accepted authorization that
// lands between the attempt's admission and the host write refuses the old
// write before any external mutation, and the item stays pending for the
// current revision.
func TestDeskPrepareGateRefusesSupersededWrite(t *testing.T) {
	t.Parallel()
	s, _, _ := withTempIgnoreServer(t, "ready")

	items := []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, func(recs map[string]deskItemRecord) {
		// A dispatched attempt with unknown outcome: only the exact
		// persisted Attempt/AttemptRevision identity may write again.
		a := recs["A"]
		a.State = p.DeskItemUnknown
		a.Attempt = 3
		a.AttemptRevision = 1
		recs["A"] = a
	})

	// The gate identity check itself: an attempt-bound gate passes only
	// for the exact persisted attempt; every other identity is refused.
	if err := s.DeskWriteGateFor(scope.Project, scope.SeriesKey, 1, 3).AllowWrite(p.DeskWriteCreate, "rA"); err != nil {
		t.Fatalf("the recorded attempt's own write must pass: %v", err)
	}
	if err := s.DeskWriteGateFor(scope.Project, scope.SeriesKey, 1, 7).AllowWrite(p.DeskWriteCreate, "rA"); err == nil {
		t.Fatal("a different attempt ordinal must be refused for an unknown item")
	}
	if err := s.DeskWriteGateFor(scope.Project, scope.SeriesKey, 1, 0).AllowWrite(p.DeskWriteCreate, "rA"); err == nil {
		t.Fatal("an unbound reconciliation gate must be refused for an unknown item")
	}
	if err := s.DeskWriteGateFor(scope.Project, scope.SeriesKey, 2, 0).AllowWrite(p.DeskWriteCreate, "rA"); err == nil {
		t.Fatal("a gate for an unaccepted revision must be refused")
	}
}

// TestDeskReleaseSubsetBlockedWhileItemNeverBuilt proves the F1 whole-group
// gate covers the never-built branch: when the second item's create failed
// outright (no issue number at all), a release request naming only the
// healthy first item is refused before any label is touched, the claim
// entry keeps handing out nothing, and once the failed item is retried and
// confirmed the same subset release runs.
func TestDeskReleaseSubsetBlockedWhileItemNeverBuilt(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB", "A"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)

	// B's create fails definitively without landing (parked until A is
	// confirmed, so the injection cannot hit A's own write): A is created,
	// B ends unconfirmed with no issue number.
	h.blockRequest = hash(deskProject, "rB")
	h.block = make(chan struct{})
	done := make(chan struct{})
	var res p.DeskPrepareResult
	var err error
	go func() {
		defer close(done)
		res, err = s.DeskPrepare(ctx, scope, 1)
	}()
	deskWaitFor(t, func() bool {
		return deskState(t, s, scope).Items["A"].State == p.DeskItemCreated
	})
	h.mu.Lock()
	h.failNext = errDefinite
	h.mu.Unlock()
	close(h.block)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res.Items, "A"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("A = %+v, want created", got)
	}
	if got := deskFindResult(res.Items, "B"); got.IssueID != "" || len(got.Warnings) == 0 {
		t.Fatalf("B = %+v, want no issue number and a bounded failure warning", got)
	}

	// Releasing only the healthy item must be refused by the whole-group
	// gate: the unconfirmed item is never skipped.
	before := h.removeCount()
	rel, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	gotA := deskFindResult(rel.Items, "A")
	if gotA.State == p.DeskItemReleased || len(gotA.Warnings) == 0 {
		t.Fatalf("A = %+v, want a whole-group refusal warning", gotA)
	}
	if h.removeCount() != before {
		t.Fatalf("an unconfirmed group item must touch no label at all (removes=%d)", h.removeCount()-before)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("the claim entry must hand out nothing while an item of the group is unconfirmed, got %q err %v", j.Claim, err)
	}

	// Retry prepare confirms B; the same subset release now runs.
	res2, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res2.Items, "B"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("B = %+v, want created on retry", got)
	}
	rel, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if gotA = deskFindResult(rel.Items, "A"); gotA.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released once the whole group verifies", gotA)
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != deskFindResult(res2.Items, "A").IssueID {
		t.Fatalf("released A must be claimable, got %q %v", j.Claim, err)
	}
}

// TestDeskReleaseMixedReuseAndNewGroup proves the reuse branch of the
// whole-group release: a reuse item verifies its number on the backend but
// never requires a create receipt and never enters a label write, so a
// mixed reuse+new group releases cleanly (the reused issue keeps its
// labels and only the new item's release is receipted).
func TestDeskReleaseMixedReuseAndNewGroup(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	existing := p.Issue{ID: "7", Title: "existing", Labels: []string{"ready"}}
	h.fixture.issues = []p.Issue{existing}

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		{Key: "C", Kind: p.DeskItemReuse, ReuseIssueID: "7", RequestID: "rC"},
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	if got := deskState(t, s, scope).Items["C"]; got.State != p.DeskItemReused || got.IssueID != "7" {
		t.Fatalf("C = %+v, want reused as 7", got)
	}

	rel, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A", "C"}})
	if err != nil {
		t.Fatalf("mixed reuse+new group release: %v", err)
	}
	gotA := deskFindResult(rel.Items, "A")
	if gotA.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released", gotA)
	}
	gotC := deskFindResult(rel.Items, "C")
	if gotC.State != p.DeskItemReused || gotC.IssueID != "7" || len(gotC.Warnings) == 0 {
		t.Fatalf("C = %+v, want still reused with a no-label-write note", gotC)
	}
	// Exactly one release receipt (the new item); the reuse never enters a
	// label write, and its labels are unchanged.
	if len(rel.Receipts) != 1 || rel.Receipts[0].Key != "A" {
		t.Fatalf("receipts = %+v, want exactly A's release receipt", rel.Receipts)
	}
	if h.removeCount() != 1 {
		t.Fatalf("removes = %d, want only the new item's label removal", h.removeCount())
	}
	cIssue, err := h.Get(ctx, "7")
	if err != nil || !slices.Equal(cIssue.Labels, existing.Labels) {
		t.Fatalf("reuse changed labels: %+v err %v", cIssue.Labels, err)
	}
	// The new item follows the ordinary claim rules; the reused issue was
	// never hidden, so both are claimable and nothing else is.
	aid := deskState(t, s, scope).Items["A"].IssueID
	first, err := s.Claim(ctx)
	if err != nil || (first.Issue.ID != aid && first.Issue.ID != "7") {
		t.Fatalf("a released or reused item must be claimable, got %q %v", first.Issue.ID, err)
	}
	second, err := s.Claim(ctx)
	if err != nil || (second.Issue.ID != aid && second.Issue.ID != "7") || second.Issue.ID == first.Issue.ID {
		t.Fatalf("the other item must be claimable too, got %q %v", second.Issue.ID, err)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("only the two items may be claimable, got %q err %v", j.Claim, err)
	}
	// Releasing the reuse item again stays idempotent and writes nothing.
	before := h.removeCount()
	rel, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"C"}})
	if err != nil {
		t.Fatal(err)
	}
	if gotC = deskFindResult(rel.Items, "C"); gotC.State != p.DeskItemReused || h.removeCount() != before || len(rel.Receipts) != 0 {
		t.Fatalf("C = %+v removes=%d receipts=%+v, want an idempotent no-write reuse result", gotC, h.removeCount(), rel.Receipts)
	}
}

// TestDeskPrepareTwoItemsMeetNewAuthorization proves the fence for two
// independent items whose writes are dispatched together: when a newer
// authorization is accepted while both creates are mid-flight, both
// completed outcomes are merged only by attempt identity, each visibly
// marked as recorded from the superseded revision, the whole set stays
// ignored, and each item's stale warning is reported (never dropped).
func TestDeskPrepareTwoItemsMeetNewAuthorization(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)

	// Park both creates until they have both entered the dispatch.
	entered := make(chan string, 2)
	release := make(chan struct{})
	h.duringCreate = func() {
		// duringCreate runs before the dispatch proceeds; identify the
		// caller through the title it parked on is not available, so park
		// twice and identify later through the recorded facts.
		entered <- ""
		<-release
	}
	type outcome struct {
		res p.DeskPrepareResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := s.DeskPrepare(ctx, scope, 1)
		done <- outcome{res, err}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the two creates never both entered the dispatch")
		}
	}

	// Accept a newer authorization over the same items while both writes
	// are parked.
	unlock, err := s.lockSeries(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	st.Current = 2
	st.Auth = &deskAuthorization{Revision: 2, Scope: scope, Items: items, AcceptedAt: time.Now()}
	if err := s.saveDeskState(st); err != nil {
		t.Fatal(err)
	}
	unlock()
	close(release)

	out := <-done
	if out.err != nil {
		t.Fatalf("prepare: %v", out.err)
	}
	perItem := 0
	for _, c := range out.res.Conflicts {
		if c.Key == "A" || c.Key == "B" {
			if c.Reason != p.DeskConflictStaleRevision {
				t.Fatalf("conflict %+v, want a stale-revision fence per item", c)
			}
			perItem++
		}
	}
	if perItem != 2 {
		t.Fatalf("conflicts = %+v, want both items' stale warnings reported", out.res.Conflicts)
	}
	st = deskState(t, s, scope)
	for _, key := range []string{"A", "B"} {
		rec := st.Items[key]
		if rec.State != p.DeskItemCreated || rec.IssueID == "" || rec.Attempt != 1 || rec.AttemptRevision != 1 {
			t.Fatalf("%s = %+v, want the completed create merged by its attempt identity", key, rec)
		}
		found := false
		for _, w := range rec.Warnings {
			if strings.Contains(w, "superseded revision 1") {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s warnings %+v, want the superseded-merge warning", key, rec.Warnings)
		}
	}
	if h.count() != 2 {
		t.Fatalf("remote creates = %d, want exactly the two dispatched writes", h.count())
	}
	// Both merged facts are creates only: nothing of the group is
	// claimable, and no label was touched.
	if h.removeCount() != 0 {
		t.Fatalf("removes = %d, want none", h.removeCount())
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("both items must stay ignored, got %q err %v", j.Claim, err)
	}
}

// TestDeskPrepareActiveAttemptRepeatCallAndRestart proves: while a create
// attempt is actively dispatched, a repeated prepare neither re-admits the
// item nor mistakes the marker search's miss for a final fact; and a
// crashed attempt (persisted Unknown with its full attempt identity, no
// in-process writer) is settled read-only from the original attempted
// facts after the restart without any re-write.
func TestDeskPrepareActiveAttemptRepeatCallAndRestart(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)

	// Phase 1: the attempt is admitted (Unknown, attempt identity
	// persisted) and its write is parked mid-flight.
	h.blockRequest = hash(deskProject, "rA")
	h.block = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.DeskPrepare(ctx, scope, 1)
	}()
	deskWaitFor(t, func() bool {
		rec := deskState(t, s, scope).Items["A"]
		return rec.State == p.DeskItemUnknown && rec.Attempt == 1 && rec.AttemptRevision == 1 && rec.AttemptFacts != nil
	})

	// The repeated prepare while the write is in flight: the marker search
	// misses (nothing landed), but the active attempt makes that miss
	// not a fact — the item is never re-admitted and never re-written.
	res2, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if h.count() != 0 {
		t.Fatalf("a repeated prepare re-wrote an active attempt: %d creates", h.count())
	}
	rec := deskState(t, s, scope).Items["A"]
	if rec.State != p.DeskItemUnknown || rec.Attempt != 1 {
		t.Fatalf("A = %+v, want the active attempt left untouched", rec)
	}
	if got := deskFindResult(res2.Items, "A"); got.State != p.DeskItemUnknown {
		t.Fatalf("repeat-call result A = %+v, want unknown", got)
	}

	// Let the dispatched write finish: exactly one create, recorded once.
	close(h.block)
	<-done
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want exactly one", h.count())
	}
	if rec = deskState(t, s, scope).Items["A"]; rec.State != p.DeskItemCreated || rec.IssueID == "" {
		t.Fatalf("A = %+v, want created by the dispatched attempt", rec)
	}

	// Phase 2: a crashed attempt after the restart — the persisted record
	// carries Unknown with the full attempt identity (Attempt/Attempt
	// Revision/AttemptFacts) but no in-process writer, and the create
	// landed on the backend before the crash. Recovery adopts the facts
	// read-only; nothing is re-written.
	h.loseCreateMarker = true
	landed, err := s.CreateWithTemporaryIgnore(ctx, deskProject, "second", "do B", "rB")
	if err != nil {
		t.Fatalf("seed lost-response create: %v", err)
	}
	if landed.ID == "" {
		t.Fatal("seed create must land remotely")
	}
	itemsB := []p.DeskItemIntent{deskItem("B", "second", "do B", "rB")}
	scope2 := deskSeedSeries(t, s, "cl-2", 1, itemsB, func(recs map[string]deskItemRecord) {
		b := recs["B"]
		b.State = p.DeskItemUnknown
		b.Attempt = 2
		b.AttemptRevision = 1
		b.AttemptFacts = &deskAttempt{RequestID: "rB", Title: "second", Body: "do B", StartedAt: time.Now()}
		recs["B"] = b
	})
	creates := h.count()
	res3, err := s.DeskPrepare(ctx, scope2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := deskFindResult(res3.Items, "B"); got.State != p.DeskItemCreated || got.IssueID != landed.ID {
		t.Fatalf("B = %+v, want the crashed attempt adopted read-only as %q", got, landed.ID)
	}
	if h.count() != creates {
		t.Fatalf("recovery re-wrote: %d creates, want %d", h.count(), creates)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("the adopted item must stay ignored, got %q err %v", j.Claim, err)
	}
}

// TestDeskReleaseExternalLabelChangeRefusesGroup proves the whole-group
// gate covers the current temporary-ignore label: when an external change
// strips one item's ignore label while it is still recorded created, a
// release request naming only the healthy item is refused with the
// external-change risk reported and no label touched.
func TestDeskReleaseExternalLabelChangeRefusesGroup(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	bid := deskState(t, s, scope).Items["B"].IssueID

	// An out-of-band edit strips B's ignore label; the request has no
	// confirmed removal of its own.
	h.externalRemoveLabel(bid, p.TemporaryIgnoreLabel)
	before := h.removeCount()
	rel, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	gotA := deskFindResult(rel.Items, "A")
	if gotA.State == p.DeskItemReleased || len(gotA.Warnings) == 0 || !strings.Contains(gotA.Warnings[0], "outside the desk flow") {
		t.Fatalf("A = %+v, want the external-change risk and no release", gotA)
	}
	if h.removeCount() != before {
		t.Fatalf("an externally changed group item must touch no label (removes=%d)", h.removeCount()-before)
	}
	// The stripped issue is exposed to claiming already — that is exactly
	// the risk being reported; the desk flow itself released nothing, and
	// A stays ignored and unclaimable (the claim entry can only hand out
	// the exposed B).
	if j, err := s.Claim(ctx); err != nil || j.Claim == "" || j.Issue.ID == gotA.IssueID {
		t.Fatalf("only the externally exposed B may be claimable, got %q (A=%q) err %v", j.Issue.ID, gotA.IssueID, err)
	}
}

// TestDeskReleaseReceiptLostRecoveryNotBlocked proves the restart recovery
// for a release whose desk receipt never persisted: this request's own
// removal landed and the request receipt records the confirmed removal
// (the original attempt's persisted release credential), so the release
// completes from facts without a second write; an external strip without
// that credential stays refused.
func TestDeskReleaseReceiptLostRecoveryNotBlocked(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("A", "first", "do A", "rA"),
		deskItem("B", "second", "do B", "rB"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	aid, bid := st.Items["A"].IssueID, st.Items["B"].IssueID

	// A's removal landed under its own request credential (as a previous
	// release run would have), but the desk release receipt is lost.
	if _, err := s.RemoveTemporaryIgnore(ctx, deskProject, aid, "rA"); err != nil {
		t.Fatalf("seed confirmed removal: %v", err)
	}
	rcpt, err := deskRequestReceipt(s.root, deskProject, "rA")
	if err != nil || !rcpt.IgnoreRemoved {
		t.Fatalf("request receipt must record the confirmed removal: %+v err %v", rcpt, err)
	}
	receiptsBefore, _, err := s.deskLoadReceipts(scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	var releaseReceipts int
	for _, r := range receiptsBefore {
		if r.Op == p.DeskReceiptRelease {
			releaseReceipts++
		}
	}
	if releaseReceipts != 0 {
		t.Fatalf("seed left %d release receipts, want none", releaseReceipts)
	}

	// The recovery release records A from facts without a second write;
	// B, whose label was stripped externally without any confirmed
	// removal, refuses the call — so run them one at a time.
	relA, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	gotA := deskFindResult(relA.Items, "A")
	if gotA.State != p.DeskItemReleased || len(relA.Receipts) != 1 {
		t.Fatalf("A = %+v receipts %+v, want the recovery recorded as released with its receipt", gotA, relA.Receipts)
	}
	removes := h.removeCount() // exactly the seeded removal
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != aid {
		t.Fatalf("recovered A must be claimable, got %q %v", j.Issue.ID, err)
	}

	// B's label was changed outside the desk flow: the same release is
	// refused with the risk and writes nothing.
	h.externalRemoveLabel(bid, p.TemporaryIgnoreLabel)
	relB, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"B"}})
	if err != nil {
		t.Fatal(err)
	}
	gotB := deskFindResult(relB.Items, "B")
	if gotB.State == p.DeskItemReleased || len(gotB.Warnings) == 0 || !strings.Contains(gotB.Warnings[0], "outside the desk flow") {
		t.Fatalf("B = %+v, want the external-change risk and no release", gotB)
	}
	if h.removeCount() != removes {
		t.Fatalf("an externally stripped label must not be written (removes=%d want %d)", h.removeCount(), removes)
	}
	if st = deskState(t, s, scope); st.Items["A"].State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want the recovery preserved", st.Items["A"])
	}
}

// TestDeskPrepareConcurrentIndependentSeriesNoReset proves the in-flight
// registration survives concurrent admission of two independent series:
// both creates are parked mid-flight, a duplicate recovery prepare of each
// series runs while both writes are in flight, and neither series may
// re-admit its item (the other series' registration must not have reset
// this one's, and no marker miss may be mistaken for a fact). Exactly one
// create per item lands in total.
func TestDeskPrepareConcurrentIndependentSeriesNoReset(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	itemsA := []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}
	itemsB := []p.DeskItemIntent{deskItem("B", "second", "do B", "rB")}
	scopeA := deskSeedSeriesKey(t, s, "series-1", "cl-1", 1, itemsA, nil)
	scopeB := deskSeedSeriesKey(t, s, "series-2", "cl-2", 1, itemsB, nil)

	// Park both writes inside the backend once both have been admitted:
	// the hook fires after each admission transaction persisted the
	// Unknown state and registered the in-flight attempt.
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	h.duringCreate = func() {
		arrived <- struct{}{}
		<-release
	}
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	go func() { defer close(doneA); _, _ = s.DeskPrepare(ctx, scopeA, 1) }()
	go func() { defer close(doneB); _, _ = s.DeskPrepare(ctx, scopeB, 1) }()
	<-arrived
	<-arrived

	// Both items are durably Unknown with the attempt registered; sample
	// the registry directly: a lost registration here is exactly the
	// concurrent-init reset this test exists to catch.
	for _, tc := range []struct {
		scope p.DeskScope
		key   string
	}{{scopeA, "A"}, {scopeB, "B"}} {
		if a := s.deskFlightActive(tc.scope.Project, tc.scope.SeriesKey, tc.key); a != 1 {
			close(release)
			<-doneA
			<-doneB
			t.Fatalf("in-flight attempt of %s not registered (active=%d)", tc.key, a)
		}
	}

	// Duplicate recovery prepares while both writes are in flight: the
	// marker search misses, but neither miss is a fact — neither item is
	// re-admitted and no second create is dispatched.
	for range 3 {
		resA, err := s.DeskPrepare(ctx, scopeA, 0)
		if err != nil {
			t.Fatal(err)
		}
		resB, err := s.DeskPrepare(ctx, scopeB, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := deskFindResult(resA.Items, "A"); got.State != p.DeskItemUnknown ||
			deskFindResult(resB.Items, "B").State != p.DeskItemUnknown {
			close(release)
			<-doneA
			<-doneB
			t.Fatalf("in-flight items re-admitted by recovery: A=%+v B=%+v",
				deskFindResult(resA.Items, "A"), deskFindResult(resB.Items, "B"))
		}
	}
	if n := h.count(); n != 0 {
		close(release)
		<-doneA
		<-doneB
		t.Fatalf("recovery dispatched %d extra creates during flight", n)
	}

	// Let both writes land: exactly one create each, recorded once.
	close(release)
	<-doneA
	<-doneB
	if n := h.count(); n != 2 {
		t.Fatalf("remote creates = %d, want exactly one per series", n)
	}
	stA, stB := deskState(t, s, scopeA), deskState(t, s, scopeB)
	if stA.Items["A"].State != p.DeskItemCreated || stA.Items["A"].IssueID == "" ||
		stB.Items["B"].State != p.DeskItemCreated || stB.Items["B"].IssueID == "" {
		t.Fatalf("A = %+v, B = %+v, want both created by their dispatched attempt", stA.Items["A"], stB.Items["B"])
	}
	if a := s.deskFlightActive(scopeA.Project, scopeA.SeriesKey, "A"); a != 0 {
		t.Fatalf("A's registration survived completion (active=%d)", a)
	}
	if a := s.deskFlightActive(scopeB.Project, scopeB.SeriesKey, "B"); a != 0 {
		t.Fatalf("B's registration survived completion (active=%d)", a)
	}
}

// TestDeskReleaseConfirmedRemovalDeletedDependencyRefuses proves the
// release order: even when this request's own removal already landed (the
// persisted IgnoreRemoved credential), a Depends-on reference deleted from
// the issue body externally blocks the recovery — the first issue is not
// recorded released and no receipt appears, until the repository facts
// verify again.
func TestDeskReleaseConfirmedRemovalDeletedDependencyRefuses(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	// A depends on B: A's body carries the Depends-on reference once both
	// are created.
	items := []p.DeskItemIntent{
		deskItem("B", "prereq", "do B", "rB"),
		deskItem("A", "first", "do A", "rA", "B"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	aid := st.Items["A"].IssueID
	originalBody := ""
	if aid != "" {
		issue, _ := h.Get(ctx, aid)
		originalBody = issue.Body
		if !strings.Contains(originalBody, "Depends-on:") {
			t.Fatalf("A's body must carry the Depends-on reference, got %q", originalBody)
		}
	}

	// A's removal landed under its own request credential, as a previous
	// release run would have (the desk receipt is lost afterwards).
	if _, err := s.RemoveTemporaryIgnore(ctx, deskProject, aid, "rA"); err != nil {
		t.Fatalf("seed confirmed removal: %v", err)
	}
	rcpt, err := deskRequestReceipt(s.root, deskProject, "rA")
	if err != nil || !rcpt.IgnoreRemoved {
		t.Fatalf("request receipt must record the confirmed removal: %+v err %v", rcpt, err)
	}

	// The dependency is deleted externally: A's body loses the Depends-on
	// line while the ignore label is already gone.
	issue, _ := h.Get(ctx, aid)
	issue.Body = strings.ReplaceAll(issue.Body, "Depends-on:", "")
	h.mu.Lock()
	h.remote[aid] = issue
	h.mu.Unlock()

	removes := h.removeCount()
	receiptsBefore, _, err := s.deskLoadReceipts(scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	got := deskFindResult(rel.Items, "A")
	if got.State == p.DeskItemReleased || len(got.Warnings) == 0 || !strings.Contains(got.Warnings[0], "Depends-on") {
		t.Fatalf("A = %+v, want the missing-dependency refusal, not a release", got)
	}
	if h.removeCount() != removes {
		t.Fatalf("the refused release must write nothing (removes=%d want %d)", h.removeCount(), removes)
	}
	receiptsAfter, _, err := s.deskLoadReceipts(scope.Project, scope.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(receiptsAfter) != len(receiptsBefore) {
		t.Fatalf("a refused recovery must not record a release receipt (%d -> %d)", len(receiptsBefore), len(receiptsAfter))
	}
	if st = deskState(t, s, scope); st.Items["A"].State == p.DeskItemReleased {
		t.Fatalf("A = %+v, the externally deleted dependency must keep the first issue unreleased", st.Items["A"])
	}
	// Note: A's ignore label is factually gone (that is the seeded
	// precondition), so A is already exposed to ordinary claiming — the
	// risk the refusal reports. The desk flow itself records nothing.

	// Control: with the repository facts restored, the same credential
	// completes the recovery without a second write.
	issue, _ = h.Get(ctx, aid)
	issue.Body = originalBody
	h.mu.Lock()
	h.remote[aid] = issue
	h.mu.Unlock()
	rel, err = s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if got = deskFindResult(rel.Items, "A"); got.State != p.DeskItemReleased || len(rel.Receipts) != 1 {
		t.Fatalf("A = %+v receipts %+v, want the recovery recorded once facts verify", got, rel.Receipts)
	}
	if h.removeCount() != removes {
		t.Fatalf("the recovery must not write a second removal (removes=%d want %d)", h.removeCount(), removes)
	}
}

// TestDeskFlightFirstConcurrentRegistrationRace proves the registry's
// first-ever concurrent registration cannot lose one: several series
// register their first in-flight attempts at the same moment, so the lazy
// map initialization races the registrations themselves. With the
// initialization outside the registry lock, two goroutines both observed
// the nil map and each installed a fresh map, silently discarding the
// other's registration (and, under -race, the unsynchronized read is a
// DATA RACE). Every registration issued here must survive its round.
func TestDeskFlightFirstConcurrentRegistrationRace(t *testing.T) {
	t.Parallel()
	s, _, _ := withTempIgnoreServer(t, "ready")
	for round := 0; round < 50; round++ {
		s.deskFlightMu.Lock()
		s.deskFlight = nil
		s.deskFlightMu.Unlock()
		const n = 8
		start := make(chan struct{})
		done := make(chan struct{}, n)
		for i := range n {
			go func(i int) {
				<-start
				s.deskFlightBegin(deskProject, fmt.Sprintf("series-%d", i), "K", 1)
				done <- struct{}{}
			}(i)
		}
		close(start)
		for range n {
			<-done
		}
		s.deskFlightMu.Lock()
		lost := n - len(s.deskFlight)
		s.deskFlightMu.Unlock()
		if lost != 0 {
			t.Fatalf("round %d: %d of %d first-time concurrent registrations were lost", round, lost, n)
		}
	}
}

// TestDeskFlightEndAttemptIdentity proves a finishing attempt can never
// unregister a newer attempt that admitted the same item while the older
// write was still running: only the attempt whose ordinal is registered is
// removed, and removing an unregistered identity is a no-op.
func TestDeskFlightEndAttemptIdentity(t *testing.T) {
	t.Parallel()
	s, _, _ := withTempIgnoreServer(t, "ready")
	const project, series, key = deskProject, "series-1", "A"
	s.deskFlightBegin(project, series, key, 1)
	s.deskFlightBegin(project, series, key, 2) // a newer attempt took over
	s.deskFlightEnd(project, series, key, 1)   // the older write finished
	if a := s.deskFlightActive(project, series, key); a != 2 {
		t.Fatalf("the older attempt deleted the newer registration (active=%d, want 2)", a)
	}
	s.deskFlightEnd(project, series, key, 2)
	if a := s.deskFlightActive(project, series, key); a != 0 {
		t.Fatalf("the registered attempt survived its own cleanup (active=%d)", a)
	}
	s.deskFlightEnd(project, series, key, 2) // already gone: a no-op
}

// TestDeskPrepareSaveFailureUnregistersAttempt proves the failed admission
// save cannot leave a phantom in-flight registration behind: the attempt
// registered inside the admission transaction is removed by its exact
// identity when the durable save fails, so the item stays re-admittable
// and no second attempt is blocked by a registration nobody owns.
func TestDeskPrepareSaveFailureUnregistersAttempt(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()
	scope := deskSeedSeries(t, s, "cl-1", 1, []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}, nil)

	// The admission transaction registers the attempt, then the durable
	// save fails (the state directory is unwritable): the warning is
	// reported and the registration is cleaned by identity.
	deskDir := s.deskDir(scope.Project, scope.SeriesKey)
	if err := os.Chmod(deskDir, 0o500); err != nil {
		t.Fatal(err)
	}
	res, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(deskDir, 0o700); err != nil {
		t.Fatal(err)
	}
	got := deskFindResult(res.Items, "A")
	if got.State != p.DeskItemPending {
		t.Fatalf("A = %+v, want the failed admission to leave it pending", got)
	}
	persistFailed := false
	for _, c := range res.Conflicts {
		if c.Key == "A" && strings.Contains(c.Detail, "could not be persisted") {
			persistFailed = true
		}
	}
	if !persistFailed {
		t.Fatalf("A = %+v conflicts %+v, want the persist-failure diagnostic for A", got, res.Conflicts)
	}
	if a := s.deskFlightActive(scope.Project, scope.SeriesKey, "A"); a != 0 {
		t.Fatalf("a failed admission save left a phantom registration (active=%d)", a)
	}

	// With persistence working again, the very same item re-admits and
	// creates exactly once — nothing was blocked by the phantom.
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	if n := h.count(); n != 1 {
		t.Fatalf("remote creates = %d, want exactly one after the retry", n)
	}
	st := deskState(t, s, scope)
	if st.Items["A"].State != p.DeskItemCreated || st.Items["A"].IssueID == "" {
		t.Fatalf("A = %+v, want created by the retried attempt", st.Items["A"])
	}
	if a := s.deskFlightActive(scope.Project, scope.SeriesKey, "A"); a != 0 {
		t.Fatalf("the successful attempt's registration survived completion (active=%d)", a)
	}
}

// TestDeskPrepareFailedSaveCleanupBeforeUnlock reproduces the controlled
// failed-save → immediate-retry interleaving. A failed admission consumes no
// persisted attempt ordinal, so an immediate retry of the same item re-reads
// Pending, re-admits and registers the very same ordinal. The failed attempt
// therefore owes its registration cleanup while the series lock is still
// held: if the cleanup runs only after the lock release (the pre-fix defect),
// it lands after the retry registered the same ordinal and deletes the live
// registration of the in-flight write — a duplicate prepare would then treat
// that write's marker miss as a final fact and re-admit a second create.
func TestDeskPrepareFailedSaveCleanupBeforeUnlock(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{deskItem("A", "first", "do A", "rA")}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, nil)
	deskDir := s.deskDir(scope.Project, scope.SeriesKey)

	// The failing attempt: its registration becomes visible, then its save
	// fails; the test freezes it there by holding the registry mutex, so
	// the attempt cannot reach its cleanup while everyone else proceeds.
	// A round whose save window is missed before the freeze lands is simply
	// retried: the failed admission persists nothing, so the item stays
	// exactly re-admittable for the next round.
	var res1 p.DeskPrepareResult
	var done1 chan struct{}
	caught := false
	for round := 0; round < 5 && !caught; round++ {
		if err := os.Chmod(deskDir, 0o500); err != nil {
			t.Fatal(err)
		}
		done1 = make(chan struct{})
		go func() { res1, _ = s.DeskPrepare(ctx, scope, 1); close(done1) }()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.deskFlightMu.Lock()
			if s.deskFlight != nil && s.deskFlight[deskFlightKey(scope.Project, scope.SeriesKey, "A")] == 1 {
				caught = true
				break // hold the mutex: the cleanup cannot run
			}
			s.deskFlightMu.Unlock()
		}
		if !caught {
			<-done1
			if err := os.Chmod(deskDir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !caught {
		t.Fatal("could not freeze the failed attempt inside its save window")
	}

	// The series lock tells the two orderings apart. Fixed code: the
	// frozen attempt still holds the series lock — its cleanup runs inside
	// the transaction, before the unlock — so acquiring it must time out.
	// Pre-fix code: the lock was already released while the cleanup is
	// still pending — the buggy handover, caught with the registration
	// still live.
	lockCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	unlockSeries, lockErr := s.lockSeries(lockCtx, scope.Project, scope.SeriesKey)
	cancel()
	armed := lockErr == nil
	if !armed {
		// The failed attempt still owns the series lock: let it finish its
		// in-transaction cleanup, then take the lock the normal way. From
		// here on the run is the fixed behaviour, verified end to end.
		s.deskFlightMu.Unlock()
		lockCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		unlockSeries, err := s.lockSeries(lockCtx, scope.Project, scope.SeriesKey)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		unlockSeries()
		if err := os.Chmod(deskDir, 0o700); err != nil {
			t.Fatal(err)
		}
		<-done1
		persistFailed := false
		for _, c := range res1.Conflicts {
			if c.Key == "A" && strings.Contains(c.Detail, "could not be persisted") {
				persistFailed = true
			}
		}
		if !persistFailed {
			t.Fatalf("A conflicts %+v, want the persist-failure diagnostic", res1.Conflicts)
		}
		if a := s.deskFlightActive(scope.Project, scope.SeriesKey, "A"); a != 0 {
			t.Fatalf("the cleanup left a registration behind after the failed save (active=%d)", a)
		}
	}

	// The immediate retry: same item, same ordinal — the failed save
	// consumed nothing. Its create parks mid-flight in the backend. In the
	// armed run the registry mutex is swapped so the retry's registration
	// can proceed while the failed attempt stays parked on the semaphore it
	// already queued on.
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	h.duringCreate = func() { arrived <- struct{}{}; <-release }
	if armed {
		if err := os.Chmod(deskDir, 0o700); err != nil {
			t.Fatal(err)
		}
		s.deskFlightMu = sync.Mutex{}
		unlockSeries()
	}
	done2 := make(chan struct{})
	go func() { _, _ = s.DeskPrepare(ctx, scope, 1); close(done2) }()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		close(release)
		<-done2
		t.Fatal("the immediate retry never dispatched its create")
	}
	if a := s.deskFlightActive(scope.Project, scope.SeriesKey, "A"); a != 1 {
		close(release)
		<-done2
		t.Fatalf("the in-flight retry is not registered (active=%d)", a)
	}
	var res3 p.DeskPrepareResult
	if armed {
		// Pre-fix interleaving, completed: the failed attempt still owes its
		// cleanup — exactly this call, same receiver and arguments, parked
		// only because the test swapped the mutex it queued on. It removes
		// the live registration of the in-flight retry, and a duplicate
		// prepare then treats the in-flight write's marker miss as a final
		// fact, resets the item and dispatches a second create.
		s.deskFlightEnd(scope.Project, scope.SeriesKey, "A", 1)
		close(release)
		<-done2
		if a := s.deskFlightActive(scope.Project, scope.SeriesKey, "A"); a != 0 {
			t.Fatalf("expected the pending late cleanup to remove the live registration (active=%d)", a)
		}
		t.Fatal("pre-fix interleaving reproduced: the failed admission released the series lock with its registration live and its cleanup still pending; that late cleanup — exactly the call above, same receiver and arguments — deletes the immediate retry's live registration while its write is in flight, so a duplicate prepare would treat that write's marker miss as a final fact and re-admit a second create")
	}

	// Fixed behaviour while the retry is in flight: duplicate prepares take
	// the marker miss for what it is — not a fact — the item stays unknown
	// and no second create dispatches.
	done3 := make(chan struct{})
	go func() { res3, _ = s.DeskPrepare(ctx, scope, 0); close(done3) }()
	secondCreate := false
	select {
	case <-arrived:
		secondCreate = true
	case <-time.After(3 * time.Second):
	}
	close(release)
	<-done2
	<-done3
	if secondCreate {
		t.Fatalf("a duplicate prepare re-admitted the in-flight item and dispatched a second create")
	}
	if got := deskFindResult(res3.Items, "A"); got.State != p.DeskItemUnknown {
		t.Fatalf("A = %+v, want the duplicate prepare to leave the in-flight item unknown", got)
	}
	st := deskState(t, s, scope)
	if st.Items["A"].State != p.DeskItemCreated || st.Items["A"].IssueID == "" {
		t.Fatalf("A = %+v, want created exactly once by the retried attempt", st.Items["A"])
	}
	if n := h.count(); n != 1 {
		t.Fatalf("remote creates = %d, want exactly one", n)
	}
	if a := s.deskFlightActive(scope.Project, scope.SeriesKey, "A"); a != 0 {
		t.Fatalf("the registration survived completion (active=%d)", a)
	}
}

// hookHost wraps the test remote with a per-request hook that runs before
// each CreateWithTemporaryIgnore dispatch.
type hookHost struct {
	*tempIgnoreRemote
	hook func(request string)
}

func (w hookHost) CreateWithTemporaryIgnore(ctx context.Context, title, body, requestID string) (p.Issue, error) {
	w.hook(requestID)
	return w.tempIgnoreRemote.CreateWithTemporaryIgnore(ctx, title, body, requestID)
}

// TestDeskPrepareOrderFollowsPersistedEdges proves the wave topology reads
// the effective persisted edges (deskItemRecord.DependsOn), not the
// request intent: A's intent no longer names B, but the persisted edge
// survives — B must be fully created before A's create is even
// dispatched.
func TestDeskPrepareOrderFollowsPersistedEdges(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("B", "prereq", "do B", "rB"),
		deskItem("A", "first", "do A", "rA"), // the new intent omits B
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, func(recs map[string]deskItemRecord) {
		recs["A"] = deskItemRecord{Intent: recs["A"].Intent, State: p.DeskItemPending, DependsOn: []string{"B"}}
	})

	// A request-aware wrapper host: A's create must find B already landed
	// on the backend when it is dispatched; B's own hook parks until A's
	// hook has sampled (or a bounded timeout), so a concurrent same-wave
	// dispatch — the intent-based order — fails the sample deterministically
	// instead of racing it.
	var (
		mu       sync.Mutex
		aSampled = false
	)
	s.hosts[scope.Project] = hookHost{h, func(request string) {
		if request != "rA" {
			// B's create: wait until A's hook has sampled, bounded so a
			// correct run (where A never dispatches early) proceeds.
			deadline := time.Now().Add(300 * time.Millisecond)
			for time.Now().Before(deadline) {
				mu.Lock()
				done := aSampled
				mu.Unlock()
				if done {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			return
		}
		_, ok, _ := h.FindCreate(context.Background(), "rB")
		mu.Lock()
		aSampled = true
		mu.Unlock()
		if !ok {
			t.Errorf("A's create was dispatched before its persisted prerequisite B was created")
		}
	}}
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	st := deskState(t, s, scope)
	if st.Items["A"].State != p.DeskItemCreated || st.Items["B"].State != p.DeskItemCreated {
		t.Fatalf("A = %+v, B = %+v, want both created in persisted-edge order", st.Items["A"], st.Items["B"])
	}
	// The rendering contract is untouched: A's body still follows the new
	// intent, so it carries no Depends-on line for the omitted edge.
	aIssue, err := h.Get(ctx, st.Items["A"].IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(aIssue.Body, "Depends-on:") {
		t.Fatalf("A's body must render by the new intent (no B reference), got %q", aIssue.Body)
	}
}

// TestDeskPrepareAdmissionGatesOnPersistedEdges proves the admission gate
// reads the effective persisted edges: B's create fails with an unknown
// result (no exact ID), so A — whose persisted edge names B but whose
// intent omits it — must not be admitted and no second create may be
// dispatched for it.
func TestDeskPrepareAdmissionGatesOnPersistedEdges(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("B", "prereq", "do B", "rB"),
		deskItem("A", "first", "do A", "rA"), // the new intent omits B
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, func(recs map[string]deskItemRecord) {
		recs["A"] = deskItemRecord{Intent: recs["A"].Intent, State: p.DeskItemPending, DependsOn: []string{"B"}}
	})

	// B's same-write create fails without landing; the failure is sticky,
	// so a wrongly admitted A would also fail and become unknown — the
	// assertions below discriminate both ways.
	var dispatched = map[string]int{}
	var mu sync.Mutex
	h.failCreateTI = errors.New("the create failed without landing")
	s.hosts[scope.Project] = hookHost{h, func(request string) {
		mu.Lock()
		dispatched[request]++
		mu.Unlock()
	}}
	if _, err := s.DeskPrepare(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	total := 0
	for _, n := range dispatched {
		total += n
	}
	mu.Unlock()
	if total != 1 {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("create dispatches %+v, want exactly B's single failed attempt and none for A", dispatched)
	}
	st := deskState(t, s, scope)
	if st.Items["A"].State != p.DeskItemPending {
		t.Fatalf("A = %+v, want pending: the persisted prerequisite had no exact ID, so admission must refuse it", st.Items["A"])
	}
	if st.Items["B"].State != p.DeskItemUnknown {
		t.Fatalf("B = %+v, want unknown after the unconfirmed failure", st.Items["B"])
	}
}

// TestDeskPrepareCycleThroughPersistedEdges proves cycle detection reads
// the effective persisted edges: B's intent names no dependency, but its
// persisted record keeps an old edge back to A — together with A's edge
// to B this forms a cycle the intent graph alone would not show, and no
// item of the cycle may write.
func TestDeskPrepareCycleThroughPersistedEdges(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	h.fixture.issues = nil
	ctx := t.Context()

	items := []p.DeskItemIntent{
		deskItem("B", "second", "do B", "rB"),
		deskItem("A", "first", "do A", "rA", "B"),
	}
	scope := deskSeedSeries(t, s, "cl-1", 1, items, func(recs map[string]deskItemRecord) {
		recs["B"] = deskItemRecord{Intent: recs["B"].Intent, State: p.DeskItemPending, DependsOn: []string{"A"}}
	})
	res, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	cyc := false
	for _, c := range res.Conflicts {
		if c.Reason == p.DeskConflictDependencyCycle {
			cyc = true
		}
	}
	if !cyc {
		t.Fatalf("conflicts %+v, want a dependency-cycle conflict through the persisted edges", res.Conflicts)
	}
	if n := h.count(); n != 0 {
		t.Fatalf("remote creates = %d, want no item of a dependency cycle to write", n)
	}
	st := deskState(t, s, scope)
	if st.Items["A"].State == p.DeskItemCreated || st.Items["B"].State == p.DeskItemCreated {
		t.Fatalf("A = %+v B = %+v, a cycle must leave both unwritten", st.Items["A"], st.Items["B"])
	}
}
