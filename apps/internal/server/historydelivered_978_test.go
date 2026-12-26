package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #978: the delivered-only history view orders the whole project's
// delivered issues by their verifiable completed-delivery time, newest
// first, with a deterministic tie break and verified-unknown records last.

var (
	deliveredT3 = time.Date(2025, 6, 3, 9, 0, 0, 0, time.UTC) // today
	deliveredT2 = time.Date(2025, 6, 2, 9, 0, 0, 0, time.UTC) // yesterday
	deliveredT1 = time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC) // two days ago
)

// seededDelivered rehosts the fixture under a paged history host with one
// delivered decision per issue: an atomic CompletedAt when done is
// non-zero, otherwise a legacy record whose time (when legacy is
// non-zero) lives only in its completion audit event.
func seededDelivered(t *testing.T, pages map[string]historyPage) (*Server, *historyHost, p.Project) {
	t.Helper()
	s, f, pr, root := setup(t, false)
	h := newHistoryHost(t, f)
	h.pages = pages
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})
	return s, h, pr
}

func seedDeliveredDecision(t *testing.T, pr p.Project, id string, at, legacy time.Time) {
	t.Helper()
	d := completedDecision(id, "head-"+id, 1, at)
	if !legacy.IsZero() {
		// Legacy record: no atomic time, the audit event carries it.
		d.Delivery.CompletedAt = time.Time{}
	}
	seedDecision(t, pr, id, d)
}

func seedLegacyEvent(t *testing.T, s *Server, pr p.Project, id string, at time.Time) {
	t.Helper()
	writeCompletionEvent(t, s, pr, id, "head-"+id, 1, at)
}

func ids(items []p.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Issue.ID)
	}
	return out
}

// The global view: a later-created issue delivered today leads even though
// the earlier-delivered issue sits on a later source page and received a
// fresh comment; an ignored newest delivery never occupies a slot; a
// verified-unknown legacy record stays findable after every verified
// delivery; closed-only issues stay out; a refresh repeats the same page.
func TestDeliveredHistoryGlobalOrder(t *testing.T) {
	t.Parallel()
	legacyAt := deliveredT2
	s, _, pr := seededDelivered(t, map[string]historyPage{
		"": {issues: []p.Issue{
			{ID: "a4", Title: "closed plain", Body: "goal", Closed: true},
			{ID: "a6", Labels: []string{"clickvibe:ignore"}, Title: "ignored newest", Body: "goal", Closed: true},
			{ID: "a2", Title: "delivered yesterday", Body: "goal"},
			{ID: "a1", Title: "delivered today", Body: "goal"},
		}, next: "c2"},
		"c2": {issues: []p.Issue{
			{ID: "a3", Title: "delivered two days ago", Body: "goal"},
			{ID: "a5", Title: "legacy unknown", Body: "goal"},
		}},
	})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a2", time.Time{}, legacyAt) // legacy evidence below
	seedDeliveredDecision(t, pr, "a3", deliveredT1, time.Time{})
	seedDeliveredDecision(t, pr, "a5", time.Time{}, time.Time{}) // verified unknown
	// a4 stays closed plain: no decision record, host closure only.
	seedDeliveredDecision(t, pr, "a6", deliveredT3.Add(time.Hour), time.Time{})
	seedLegacyEvent(t, s, pr, "a2", legacyAt)

	page, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	got := ids(page.Items)
	want := []string{"a1", "a2", "a3", "a5"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v (page %+v)", got, want, page)
	}
	if page.Partial || page.Reason != "" {
		t.Fatalf("complete read marked partial: %+v", page)
	}
	if page.Items[0].Outcome != p.OutcomeDelivered || !page.Items[0].PR.Merged {
		t.Fatalf("delivered credentials: %+v", page.Items[0])
	}
	// Refresh: the first page is stable, the newest delivery still leads.
	again, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || strings.Join(ids(again.Items), ",") != strings.Join(want, ",") {
		t.Fatalf("refresh: %v %v", ids(again.Items), err)
	}
	// A complete view that fits on one page has no continuation; a
	// refresh returns the same page.
	if page.NextCursor != "" {
		t.Fatal("complete single-page view must not hand a continuation")
	}
	if _, err := s.DeliveredHistory(t.Context(), pr.Name, "not-a-cursor"); err == nil {
		t.Fatal("invalid cursor accepted")
	}
}

// Ties spanning output pages: deliveries at the same verified instant keep
// a deterministic order across page boundaries, with no duplicate and no
// gap, and the same order repeats after a refresh.
func TestDeliveredHistoryTiesSpanPages(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{}
	for n := 0; n < 25; n++ {
		issues = append(issues, p.Issue{ID: fmt.Sprintf("b%02d", n), Title: "same instant", Body: "goal"})
	}
	s, _, pr := seededDelivered(t, map[string]historyPage{"": {issues: issues}})
	for _, i := range issues {
		seedDeliveredDecision(t, pr, i.ID, deliveredT1, time.Time{})
	}
	page1, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || len(page1.Items) != deliveredHistoryPage {
		t.Fatalf("page1: %d items %v", len(page1.Items), err)
	}
	refresh, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || strings.Join(ids(refresh.Items), ",") != strings.Join(ids(page1.Items), ",") {
		t.Fatalf("refresh reshuffled the page: %v vs %v", ids(refresh.Items), ids(page1.Items))
	}
	page2, err := s.DeliveredHistory(t.Context(), pr.Name, page1.NextCursor)
	if err != nil || len(page2.Items) != 5 || page2.NextCursor != "" {
		t.Fatalf("page2: %+v %v", page2, err)
	}
	seen := map[string]bool{}
	for _, it := range append(append([]p.Item{}, page1.Items...), page2.Items...) {
		if seen[it.Issue.ID] {
			t.Fatalf("duplicate across pages: %s", it.Issue.ID)
		}
		seen[it.Issue.ID] = true
	}
	if len(seen) != 25 {
		t.Fatalf("missing rows across pages: %d seen", len(seen))
	}
	// The tie order is descending issue ID and page2 continues exactly
	// where page1 stopped.
	if page1.Items[0].Issue.ID != "b24" || page2.Items[0].Issue.ID != "b04" || page2.Items[4].Issue.ID != "b00" {
		t.Fatalf("tie order: p1 %v p2 %v", ids(page1.Items), ids(page2.Items))
	}
}

// A source page that fails mid-way keeps the verified rows already
// collected, marks the known scope with a locatable bounded cause, and the
// keyset continuation retries in order once the source recovers; a first
// page that fails with nothing verified is the error alone.
func TestDeliveredHistoryPartialSourceRecovers(t *testing.T) {
	t.Parallel()
	s, h, pr := seededDelivered(t, map[string]historyPage{
		"": {issues: []p.Issue{
			{ID: "a1", Title: "delivered today", Body: "goal"},
			{ID: "a2", Title: "delivered yesterday", Body: "goal"},
		}, next: "c2"},
		"c2": {issues: []p.Issue{{ID: "a3", Title: "delivered earlier", Body: "goal"}}},
	})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a2", deliveredT2, time.Time{})
	seedDeliveredDecision(t, pr, "a3", deliveredT1, time.Time{})
	h.fail["c2"] = errors.New("page read lost")

	page, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids(page.Items), ",") != "a1,a2" {
		t.Fatalf("partial rows: %v", ids(page.Items))
	}
	if !page.Partial || !strings.Contains(page.Reason, "读取中断") || !strings.Contains(page.Reason, "page read lost") {
		t.Fatalf("partial cause not locatable: %+v", page)
	}
	// While the source was down, a new delivery completed between a2 and
	// the failed page's older row. The recovered retry re-reads the global
	// view and resumes strictly after the keyset, so the new row appends
	// in the right position and no row belonging before the displayed
	// results can come back. A delivery completed between a2 and the
	// cursor — newer than everything displayed — is by design withheld
	// from the continuation: it would sort before already shown rows and
	// only a refresh surfaces it at the top.
	h.pages["c2"] = historyPage{issues: []p.Issue{
		{ID: "a3", Title: "delivered earlier", Body: "goal"},
		{ID: "a2b", Title: "delivered between a2 and a3", Body: "goal"},
		{ID: "a2c", Title: "delivered after a2", Body: "goal"},
	}}
	seedDeliveredDecision(t, pr, "a2b", deliveredT1.Add(time.Hour), time.Time{})
	seedDeliveredDecision(t, pr, "a2c", deliveredT2.Add(time.Hour), time.Time{})
	delete(h.fail, "c2")
	rest, err := s.DeliveredHistory(t.Context(), pr.Name, page.NextCursor)
	if err != nil || strings.Join(ids(rest.Items), ",") != "a2b,a3" || rest.Partial {
		t.Fatalf("retry: %v %+v %v", ids(rest.Items), rest, err)
	}
	// Nothing verified past the position: the failure is the answer.
	if _, err := s.DeliveredHistory(t.Context(), pr.Name, "x"); err == nil {
		t.Fatal("invalid cursor accepted")
	}
	h.fail[""] = errors.New("first page lost")
	delete(h.fail, "c2")
	h.pages["c2"] = historyPage{}
	if _, err := s.DeliveredHistory(t.Context(), pr.Name, ""); err == nil {
		t.Fatal("empty partial accepted as a page")
	}
}

// A stalled source cursor — the same cursor returned again — stops the
// global read with an explicit partial instead of spinning, and repeated
// issues across source pages are deduped.
func TestDeliveredHistoryStalledCursorAndDupes(t *testing.T) {
	t.Parallel()
	row := p.Issue{ID: "a1", Title: "delivered today", Body: "goal"}
	s, _, pr := seededDelivered(t, map[string]historyPage{
		"":   {issues: []p.Issue{row}, next: "c2"},
		"c2": {issues: []p.Issue{row}, next: "c2"}, // repeats the row and stalls
	})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	page, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || !page.Partial || !strings.Contains(page.Reason, "游标未推进") {
		t.Fatalf("stalled cursor: %+v", page)
	}
}

// The fallback for hosts without paged history keeps its explicit
// known-scope note and applies the delivered ordering over the list.
func TestDeliveredHistoryFallbackKnownScope(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.issues = []p.Issue{
		{ID: "a3", Title: "older delivery", Body: "goal"},
		{ID: "a1", Title: "newest delivery", Body: "goal"},
		{ID: "a5", Title: "legacy unknown", Body: "goal"},
		{ID: "a4", Title: "closed plain", Body: "goal", Closed: true},
	}
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a3", deliveredT1, time.Time{})
	seedDeliveredDecision(t, pr, "a5", time.Time{}, time.Time{})
	page, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if !page.Partial || !strings.Contains(page.Reason, "历史分页") {
		t.Fatalf("known scope not marked: %+v", page)
	}
	if got := ids(page.Items); strings.Join(got, ",") != "a1,a3,a5" {
		t.Fatalf("fallback order %v", got)
	}
}

// Unreadable decision records and unreadable delivery-time evidence never
// drop verified rows and never claim completeness: the affected issue
// loses its delivered judgment (the page notes the unreadable record) or
// keeps its delivered judgment out of the time order (the page notes the
// unreadable evidence), respectively.
func TestDeliveredHistoryUnreadableEvidenceMarksScope(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{
		{ID: "a1", Title: "delivered today", Body: "goal"},
		{ID: "a3", Title: "decision corrupt", Body: "goal"},
		{ID: "a4", Title: "evidence corrupt", Body: "goal"},
	}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: f.issues}
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a4", time.Time{}, time.Time{}) // legacy, evidence below is corrupt
	// Point issue a3's decision ref at a commit: the ref exists, its
	// object is not a blob, the record cannot be decoded.
	head := gitTest(t, pr.Path, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "update-ref", decisionRef("a3"), head)
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})
	// Corrupt the archive for a4: evidence exists but cannot be read.
	if err := os.MkdirAll(s.iaDir(pr.Name, "a4"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.iaDir(pr.Name, "a4"), issueArchiveFile), []byte("not an archive"), 0600); err != nil {
		t.Fatal(err)
	}

	page, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Items); strings.Join(got, ",") != "a1,a4" {
		t.Fatalf("rows %v (page %+v)", got, page)
	}
	if !page.Partial ||
		!strings.Contains(page.Reason, "1 条决策记录不可读") ||
		!strings.Contains(page.Reason, "1 个已交付工单的交付时间证据不可读") {
		t.Fatalf("scope notes missing: %+v", page)
	}
}

// A delivered-history cursor is bound to the project it was issued for:
// reusing it on another project is an out-of-scope error, never a
// continuation of that project's list or a leak of the first project's
// position.
func TestDeliveredHistoryCursorProjectBound(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	other := p.Project{Name: "beta", Kind: "local", Path: testRepo(t), Base: "main"}
	g := &fixture{issues: []p.Issue{{ID: "z1", Title: "beta delivered", Body: "goal"}}, base: seed.base}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: []p.Issue{{ID: "a1", Title: "demo delivered", Body: "goal"}}, next: "c2"}
	h.fail["c2"] = errors.New("page read lost")
	h.pages["c2"] = historyPage{}
	bg := newHistoryHost(t, g)
	bg.pages[""] = historyPage{issues: []p.Issue{{ID: "z1", Title: "beta delivered", Body: "goal"}}}
	s = rehost(t, root, []p.Project{pr, other}, map[string]p.Host{pr.Name: h, other.Name: bg})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, other, "z1", deliveredT2, time.Time{})

	// The demo source fails on its second page: the partial first page
	// still hands its project-bound keyset cursor.
	demo, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || len(demo.Items) != 1 || demo.NextCursor == "" || !demo.Partial {
		t.Fatalf("demo: %+v %v", demo, err)
	}
	if _, err := s.DeliveredHistory(t.Context(), other.Name, demo.NextCursor); err == nil {
		t.Fatal("cross-project cursor reuse accepted")
	}
	// The owning project still continues once its source recovers.
	delete(h.fail, "c2")
	if _, err := s.DeliveredHistory(t.Context(), pr.Name, demo.NextCursor); err != nil {
		t.Fatalf("own-project continuation rejected: %v", err)
	}
}
