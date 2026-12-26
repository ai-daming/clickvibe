package server

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// failingListHost injects a list-read failure for the console error path.
type failingListHost struct {
	*fixture
	err error
}

func (h *failingListHost) List(context.Context) ([]protocol.Issue, error) { return nil, h.err }

// markerPath rebuilds the enrollment marker path the way enrollProject does.
func markerPath(root string, pr protocol.Project) string {
	return filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
}

// writeMarker seeds the enrollment boundary directly so tests control the
// cutoff instead of deriving it from the latest open issue.
func writeMarker(t *testing.T, s *Server, root string, pr protocol.Project, at time.Time) {
	t.Helper()
	if err := s.atomicWrite(markerPath(root, pr), enrollment{At: at.UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Issue #974: the console list keeps only issues created strictly after the
// project's own enrollment time — pre-enrollment issues stay invisible even
// after a later host update, equal instants are excluded — while Items, the
// data source for operational readers (todo reference checks, intake),
// stays unfiltered. A legacy "true" marker without a verified time keeps
// everything visible.
func TestEnrolledItemsCreationCutoff(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.now = func() time.Time { return base }
	f.issues = []protocol.Issue{
		{ID: "seed1", CreatedAt: base.Add(-2 * time.Hour)},
		{ID: "seed2", CreatedAt: base.Add(-1 * time.Hour)},
	}
	writeMarker(t, s, root, pr, base)
	if !s.pl(pr.Name).enrolledAt().Equal(base) {
		t.Fatalf("enrolledAt %v", s.pl(pr.Name).enrolledAt())
	}
	// The list the console would read today: a pre-enrollment issue that
	// was updated after enrollment, one created exactly at the boundary,
	// and one created after it.
	f.issues = []protocol.Issue{
		{ID: "old", CreatedAt: base.Add(-1 * time.Hour)},
		{ID: "equal", CreatedAt: base},
		{ID: "new", CreatedAt: base.Add(time.Hour)},
	}
	items, err := s.EnrolledItems(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, it := range items {
		ids = append(ids, it.Issue.ID)
	}
	if !slices.Equal(ids, []string{"new"}) {
		t.Fatalf("EnrolledItems %v", ids)
	}
	// Operational readers keep the unfiltered visibility.
	all, err := s.Items(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	ids = ids[:0]
	for _, it := range all {
		ids = append(ids, it.Issue.ID)
	}
	if !slices.Equal(ids, []string{"old", "equal", "new"}) {
		t.Fatalf("Items %v", ids)
	}

	// Legacy "true" marker: no verified time inside, so nothing is hidden.
	s2, f2, pr2, root2 := setup(t, false)
	if err := s2.atomicWrite(markerPath(root2, pr2), true); err != nil {
		t.Fatal(err)
	}
	if err := s2.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	if !s2.pl(pr2.Name).enrolledAt().IsZero() {
		t.Fatalf("legacy enrolledAt %v", s2.pl(pr2.Name).enrolledAt())
	}
	f2.issues = []protocol.Issue{
		{ID: "old", CreatedAt: base.Add(-time.Hour)},
		{ID: "new", CreatedAt: base.Add(time.Hour)},
	}
	got, err := s2.EnrolledItems(ctx, pr2.Name)
	if err != nil || len(got) != 2 {
		t.Fatalf("legacy EnrolledItems %v %v", got, err)
	}
}

// A legacy project whose marker is later backfilled with a verified time
// (JSON {"enrolled_at": ...}) applies the same strict rule on the next
// enrollment load: pre-enrollment issues leave the console list without
// their recorded task state changing.
func TestLegacyMarkerBackfillAppliesVerifiedTime(t *testing.T) {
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
	f.issues = []protocol.Issue{
		{ID: "paused-old", CreatedAt: base.Add(-time.Hour)},
		{ID: "fresh", CreatedAt: base.Add(time.Hour)},
	}
	if got, err := s.EnrolledItems(ctx, pr.Name); err != nil || len(got) != 2 {
		t.Fatalf("before backfill %v %v", got, err)
	}
	if item, err := s.Item(ctx, pr.Name, "paused-old"); err != nil || item.Status == "" {
		t.Fatalf("pre-backfill status %q %v", item.Status, err)
	}
	writeMarker(t, s, root, pr, base)
	got, err := s.EnrolledItems(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Issue.ID != "fresh" {
		t.Fatalf("after backfill %v", got)
	}
	// The list filter never changes recorded task state.
	if item, err := s.Item(ctx, pr.Name, "paused-old"); err != nil || item.Status == "" {
		t.Fatalf("post-backfill status %q %v", item.Status, err)
	}
}

// Hosted history keeps the source's own continuation cursor: even when the
// enrollment boundary filters out an entire page, next_cursor survives so
// paging keeps its place and later eligible pages still load.
func TestEnrolledHistoryKeepsCursorAcrossFilteredPage(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	writeMarker(t, s, root, pr, base)
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{next: "a", issues: []protocol.Issue{
		{ID: "old", Closed: true, CreatedAt: base.Add(-time.Hour)},
	}}
	h.pages["a"] = historyPage{next: "b", issues: []protocol.Issue{
		{ID: "equal", Closed: true, CreatedAt: base},
	}}
	h.pages["b"] = historyPage{issues: []protocol.Issue{
		{ID: "fresh", Closed: true, CreatedAt: base.Add(time.Hour)},
	}}
	s = rehost(t, root, []protocol.Project{pr}, map[string]protocol.Host{pr.Name: h})
	writeMarker(t, s, root, pr, base)
	page, err := s.History(ctx, pr.Name, "")
	if err != nil || page.NextCursor != "a" || len(page.Items) != 0 {
		t.Fatalf("first page %v %v", page, err)
	}
	page, err = s.History(ctx, pr.Name, page.NextCursor)
	if err != nil || page.NextCursor != "b" || len(page.Items) != 0 {
		t.Fatalf("filtered page %v %v", page, err)
	}
	page, err = s.History(ctx, pr.Name, page.NextCursor)
	if err != nil || page.NextCursor != "" || len(page.Items) != 1 || page.Items[0].Issue.ID != "fresh" {
		t.Fatalf("last page %v %v", page, err)
	}
}

// Fallback pagination (hosts without paged history) applies the enrollment
// boundary before the page window: ineligible records never consume cursor
// slots, and the page's next_cursor covers eligible records only.
func TestEnrolledFallbackHistoryBeforePagination(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	writeMarker(t, s, root, pr, base)
	f.issues = []protocol.Issue{
		{ID: "old", Closed: true, CreatedAt: base.Add(-2 * time.Hour)},
		{ID: "equal", Closed: true, CreatedAt: base},
		{ID: "a", Closed: true, CreatedAt: base.Add(time.Hour)},
		{ID: "b", Closed: true, CreatedAt: base.Add(2 * time.Hour)},
	}
	page, err := s.History(ctx, pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, it := range page.Items {
		ids = append(ids, it.Issue.ID)
	}
	if !slices.Equal(ids, []string{"a", "b"}) || page.NextCursor != "" {
		t.Fatalf("fallback page %v cursor %q", ids, page.NextCursor)
	}
	if !page.Partial {
		t.Fatalf("fallback scope note missing")
	}
}

// Failure path: a list read failure stays a diagnosable error on the
// enrolled console list — never an empty filtered result.
func TestEnrolledItemsListFailureKeepsDiagnostic(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	base := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	writeMarker(t, s, root, pr, base)
	hostErr := errors.New("host down")
	s.hosts[pr.Name] = &failingListHost{fixture: f, err: hostErr}
	if _, err := s.EnrolledItems(ctx, pr.Name); err == nil || err.Error() != "host down" {
		t.Fatalf("EnrolledItems error %v", err)
	}
}
