package server

import (
	"context"
	"encoding/base64"

	"errors"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// failingListHost injects a list-read failure for the console error path.
type failingListHost struct {
	*fixture
	err error
}

func (h *failingListHost) List(context.Context) ([]p.Issue, error) { return nil, h.err }

// markerPath rebuilds the enrollment marker path the way enrollProject does.
func markerPath(root string, pr p.Project) string {
	return filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
}

// writeMarker seeds the operational enrollment marker Enroll itself writes.
func writeMarker(t *testing.T, s *Server, root string, pr p.Project, at time.Time) {
	t.Helper()
	writeRawMarker(t, s, root, pr, enrollment{At: at.UTC()})
}

// writeVerifiedMarker seeds the display-only verified boundary a legacy
// "true" project gets when its real enrollment time was verified from
// operational evidence (#974). It never activates operational enrollment.
func writeVerifiedMarker(t *testing.T, s *Server, root string, pr p.Project, at time.Time) {
	t.Helper()
	writeRawMarker(t, s, root, pr, enrollment{VerifiedAt: at.UTC()})
}

func writeRawMarker(t *testing.T, s *Server, root string, pr p.Project, m enrollment) {
	t.Helper()
	if err := s.atomicWrite(markerPath(root, pr), m); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Issue #974: the enrollment boundary is a display annotation on the shared
// Items payload, never a global filter of GET /api/items — Workspace shares
// that read with TodoPage and the conversation todos, OpsOverview and the
// dependency graph call it too, so every row stays in the payload with its
// pre_enrollment flag and only the project issue list drops flagged rows.
// The flag follows each issue's stored original creation time against its
// own project's boundary: strictly-before and exactly-at rows are flagged,
// later rows are not, and a later host update never clears the flag.
func TestItemsAnnotateEnrollmentBoundary(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.now = func() time.Time { return base }
	writeMarker(t, s, root, pr, base)
	if !s.pl(pr.Name).enrolledAt().Equal(base) || !s.pl(pr.Name).displayBoundary().Equal(base) {
		t.Fatalf("boundary %v %v", s.pl(pr.Name).enrolledAt(), s.pl(pr.Name).displayBoundary())
	}
	// updated-old represents an issue actually updated after enrollment
	// (edited body, new label). The protocol's Issue carries no update time
	// and the rule reads only the stored original creation time, so it
	// stays flagged — a later update never makes an old issue new.
	f.issues = []p.Issue{
		{ID: "old", CreatedAt: base.Add(-1 * time.Hour)},
		{ID: "updated-old", CreatedAt: base.Add(-1 * time.Hour), Body: "edited after enrollment", Labels: []string{"changed-later"}},
		{ID: "equal", CreatedAt: base},
		{ID: "new", CreatedAt: base.Add(time.Hour)},
	}
	items, err := s.Items(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("the shared payload stays complete: %v", items)
	}
	for _, it := range items {
		want := it.Issue.ID != "new"
		if it.PreEnrollment != want {
			t.Fatalf("%s pre_enrollment %v", it.Issue.ID, it.PreEnrollment)
		}
	}

	// Cross-project regression: the same host rows read under a second
	// project with its own, later boundary are annotated per project — the
	// same issue can be eligible for one project and pre-enrollment for
	// another.
	pr2 := p.Project{Name: "beta", Kind: "local", Path: pr.Path, Base: "main"}
	f2 := &fixture{issues: f.issues}
	s = rehost(t, root, []p.Project{pr, pr2}, map[string]p.Host{pr.Name: f, pr2.Name: f2})
	writeMarker(t, s, root, pr, base)
	writeMarker(t, s, root, pr2, base.Add(90*time.Minute))
	perProject := func(name string) map[string]bool {
		t.Helper()
		items, err := s.Items(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, it := range items {
			out[it.Issue.ID] = it.PreEnrollment
		}
		return out
	}
	demo, beta := perProject(pr.Name), perProject(pr2.Name)
	// Issue "new" (created base+1h): eligible for demo, pre-enrollment for
	// beta, whose boundary is base+90m.
	if demo["new"] || !beta["new"] {
		t.Fatalf("cross-project new: demo %v beta %v", demo["new"], beta["new"])
	}
	if !demo["updated-old"] || !beta["updated-old"] {
		t.Fatal("updated-old must stay flagged for both projects")
	}

	// Legacy "true" marker: no time inside, so nothing is ever flagged.
	s2, f3, pr3, root2 := setup(t, false)
	if err := s2.atomicWrite(markerPath(root2, pr3), true); err != nil {
		t.Fatal(err)
	}
	if err := s2.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	if !s2.pl(pr3.Name).enrolledAt().IsZero() || !s2.pl(pr3.Name).displayBoundary().IsZero() {
		t.Fatalf("legacy boundaries %v %v", s2.pl(pr3.Name).enrolledAt(), s2.pl(pr3.Name).displayBoundary())
	}
	f3.issues = []p.Issue{
		{ID: "old", CreatedAt: base.Add(-time.Hour)},
		{ID: "new", CreatedAt: base.Add(time.Hour)},
	}
	got, err := s2.Items(ctx, pr3.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range got {
		if it.PreEnrollment {
			t.Fatalf("legacy %s flagged", it.Issue.ID)
		}
	}
}

// A legacy "true" project keeps its operational behavior exactly as before:
// a pre-cutoff issue that actually carries a persisted paused decision keeps
// that recorded state, and an otherwise-claimable pre-cutoff issue without
// any decision stays claimable on the paged host path (zero since, no
// Prior list) — the boundary never synthesizes or suppresses anything.
func TestLegacyTrueKeepsOperationalBehavior(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := s.atomicWrite(markerPath(root, pr), true); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	// An actually persisted paused decision: the record itself holds the
	// paused hold, not a list-filter side effect.
	seedDecision(t, pr, "paused-old", decision{Hold: "paused"})
	// The host list carries both issues so Get resolves them during
	// admission and display.
	f.issues = []p.Issue{{
		ID: "undecided-old", Title: "old work", Body: "goal",
		CreatedAt: base.Add(-time.Hour), OpenBlockers: []string{},
	}, {
		ID: "paused-old", Title: "paused work", Body: "goal",
		CreatedAt: base.Add(-2 * time.Hour), OpenBlockers: []string{},
	}}
	// An otherwise-claimable pre-cutoff issue without any decision.
	h := &pageHost{fixture: f}
	h.pages = [][]p.Issue{{f.issues[0]}}
	s.hosts[pr.Name] = h
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "undecided-old" {
		t.Fatalf("claim %v %v", j, err)
	}
	// The legacy paged path saw zero since and no Prior list.
	if !h.since.IsZero() || len(h.prior) != 0 {
		t.Fatalf("paged path since %v prior %v", h.since, h.prior)
	}
	// The paused record is still the persisted state, with the paused
	// status rendered from the record.
	d, err := readDecision(ctx, pr, "paused-old")
	if err != nil || d.Hold != "paused" {
		t.Fatalf("persisted decision %v %v", d.Hold, err)
	}
	item, err := s.Item(ctx, pr.Name, "paused-old")
	if err != nil || item.Status != "paused" {
		t.Fatalf("paused item %q %v", item.Status, err)
	}
}

// Backfilling a legacy "true" marker with a verified time applies the list
// boundary after a restart, while the operational behavior stays legacy:
// the pre-cutoff issue is flagged on the shared payload but remains
// claimable without a synthesized pause, and the recorded paused decision
// keeps its persisted hold.
func TestVerifiedTimeBackfillScopesListOnly(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := s.atomicWrite(markerPath(root, pr), true); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	seedDecision(t, pr, "paused-old", decision{Hold: "paused"})
	f.issues = []p.Issue{{
		ID: "undecided-old", Title: "old work", Body: "goal",
		CreatedAt: base.Add(-time.Hour), OpenBlockers: []string{},
	}, {
		ID: "paused-old", Title: "paused work", Body: "goal",
		CreatedAt: base.Add(-2 * time.Hour), OpenBlockers: []string{},
	}, {
		ID: "fresh", Title: "new work", Body: "goal",
		CreatedAt: base.Add(time.Hour), OpenBlockers: []string{},
	}}
	h := &pageHost{fixture: f}
	h.pages = [][]p.Issue{{f.issues[0], f.issues[2]}}
	s.hosts[pr.Name] = h
	writeVerifiedMarker(t, s, root, pr, base)
	if s.pl(pr.Name).enrolledAt().IsZero() == false {
		t.Fatalf("verified time must not activate operational enrollment: %v", s.pl(pr.Name).enrolledAt())
	}
	if !s.pl(pr.Name).displayBoundary().Equal(base) {
		t.Fatalf("display boundary %v", s.pl(pr.Name).displayBoundary())
	}

	// Restart: rebuild the server on the same root and reload the marker,
	// so the boundary and the legacy operational behavior both persist.
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})
	if err := s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	if !s.pl(pr.Name).displayBoundary().Equal(base) || !s.pl(pr.Name).enrolledAt().IsZero() {
		t.Fatalf("after restart %v %v", s.pl(pr.Name).displayBoundary(), s.pl(pr.Name).enrolledAt())
	}
	items, err := s.Items(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		want := it.Issue.ID != "fresh"
		if it.PreEnrollment != want {
			t.Fatalf("%s pre_enrollment %v", it.Issue.ID, it.PreEnrollment)
		}
	}
	// The recorded paused decision keeps its persisted hold; the flag never
	// rewrote it.
	d, err := readDecision(ctx, pr, "paused-old")
	if err != nil || d.Hold != "paused" {
		t.Fatalf("persisted paused decision %v %v", d.Hold, err)
	}
	item, err := s.Item(ctx, pr.Name, "paused-old")
	if err != nil || item.Status != "paused" {
		t.Fatalf("paused item %q %v", item.Status, err)
	}
	// The flagged but undecided pre-cutoff issue stays claimable on the
	// paged host path — legacy behavior with zero since and no Prior list.
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "undecided-old" {
		t.Fatalf("claim after backfill %v %v", j, err)
	}
	if !h.since.IsZero() || len(h.prior) != 0 {
		t.Fatalf("paged path since %v prior %v", h.since, h.prior)
	}
}

// Hosted history annotates records instead of filtering them: a page whose
// records carry no verified outcome still returns its source next_cursor
// (an empty page never ends paging), and records with outcomes come back
// with their per-project flag so the Web list can drop pre-enrollment rows
// while the cursor stays the source's own.
func TestEnrolledHistoryAnnotatesAndKeepsCursor(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	writeMarker(t, s, root, pr, base)
	// old-outcome: pre-enrollment with a verified cancelled outcome —
	// annotated, not dropped by the Server.
	seedDecision(t, pr, "old-outcome", decision{Hold: "cancelled"})
	seedDecision(t, pr, "fresh-outcome", decision{Hold: "closed", Delivery: &delivery{Issue: "fresh-outcome", PR: p.PR{ID: "prf", Merged: true}}})
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{next: "a", issues: []p.Issue{
		// Still open with no decision: no verified outcome, so the page's
		// items are empty while the cursor must survive.
		{ID: "old-open", CreatedAt: base.Add(-time.Hour)},
	}}
	h.pages["a"] = historyPage{next: "b", issues: []p.Issue{
		{ID: "old-outcome", CreatedAt: base.Add(-time.Hour)},
		{ID: "fresh-outcome", Closed: true, CreatedAt: base.Add(time.Hour)},
	}}
	h.pages["b"] = historyPage{issues: []p.Issue{
		{ID: "last-plain", Closed: true, CreatedAt: base.Add(-2 * time.Hour)},
	}}
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})
	writeMarker(t, s, root, pr, base)
	page, err := s.History(ctx, pr.Name, "")
	if err != nil || len(page.Items) != 0 || page.NextCursor != "a" {
		t.Fatalf("empty first page %v %v", page, err)
	}
	page, err = s.History(ctx, pr.Name, page.NextCursor)
	if err != nil || len(page.Items) != 2 || page.NextCursor != "b" {
		t.Fatalf("second page %v %v", page, err)
	}
	if !page.Items[0].PreEnrollment || page.Items[0].Status != "cancelled" {
		t.Fatalf("old-outcome %v", page.Items[0])
	}
	if page.Items[1].PreEnrollment || page.Items[1].Outcome != p.OutcomeDelivered {
		t.Fatalf("fresh-outcome %v", page.Items[1])
	}
	page, err = s.History(ctx, pr.Name, page.NextCursor)
	if err != nil || len(page.Items) != 1 || page.NextCursor != "" {
		t.Fatalf("last page %v %v", page, err)
	}
	// The closed pre-enrollment record comes back annotated, never dropped:
	// the Web list applies the boundary, the Server keeps the source row.
	if !page.Items[0].PreEnrollment || page.Items[0].Issue.ID != "last-plain" {
		t.Fatalf("last page item %v", page.Items[0])
	}
}

// Fallback pagination (hosts without paged history) annotates each record
// but never lets the boundary reshape the page: ineligible records keep
// their pagination slots, so the page window is crossed by real records and
// cursors stay stable across restarts.
func TestEnrolledFallbackHistoryAnnotationAcrossWindow(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	writeMarker(t, s, root, pr, base)
	// 25 verified-terminal records: the first page window is 20 rows, so
	// paging must actually cross it; the first 20 rows sit at or before the
	// boundary and are annotated, the rest after and not.
	f.issues = nil
	want := []p.Issue{}
	for n := 0; n < 25; n++ {
		id := "r" + string(rune('a'+n/10)) + string(rune('0'+n%10))
		want = append(want, p.Issue{ID: id, Closed: true, CreatedAt: base.Add(time.Duration(n-20) * time.Hour)})
	}
	f.issues = want
	page, err := s.History(ctx, pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 20 || page.NextCursor == "" {
		t.Fatalf("page1 items %d cursor %q", len(page.Items), page.NextCursor)
	}
	if cursor, e := base64.RawURLEncoding.DecodeString(page.NextCursor); e != nil || string(cursor) != "20" {
		t.Fatalf("page1 cursor %q %v", page.NextCursor, e)
	}
	flagged := 0
	for _, it := range page.Items {
		if it.Issue.ID < "rba" { // the first 20 rows carry created <= base
			if it.PreEnrollment {
				flagged++
			} else {
				t.Fatalf("%s must be flagged", it.Issue.ID)
			}
		} else if it.PreEnrollment {
			t.Fatalf("%s must not be flagged", it.Issue.ID)
		}
	}
	if flagged != 20 {
		t.Fatalf("flagged %d", flagged)
	}
	rest, err := s.History(ctx, pr.Name, page.NextCursor)
	if err != nil || len(rest.Items) != 5 || rest.NextCursor != "" {
		t.Fatalf("page2 %d %q %v", len(rest.Items), rest.NextCursor, err)
	}
}

// Failure path: a list read failure stays a diagnosable error on the shared
// Items read — never an empty filtered result.
func TestEnrolledItemsListFailureKeepsDiagnostic(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	writeMarker(t, s, root, pr, base)
	hostErr := errors.New("host down")
	s.hosts[pr.Name] = &failingListHost{fixture: f, err: hostErr}
	if _, err := s.Items(ctx, pr.Name); err == nil || err.Error() != "host down" {
		t.Fatalf("Items error %v", err)
	}
}

// The strictly-after rule is judged from the stored original creation time;
// this sanity check keeps the helper's contract explicit for the tests
// above.
func TestHistoricalHelperContract(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if !historical(p.Issue{CreatedAt: at.Add(-time.Second)}, at) ||
		!historical(p.Issue{CreatedAt: at}, at) ||
		historical(p.Issue{CreatedAt: at.Add(time.Second)}, at) ||
		historical(p.Issue{CreatedAt: at.Add(-time.Second)}, time.Time{}) {
		t.Fatal("historical contract")
	}
}
