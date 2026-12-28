package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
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
func seededDelivered(t *testing.T, pages map[string]historyPage) (*Server, *historyHost, p.Project, string) {
	t.Helper()
	s, f, pr, root := setup(t, false)
	h := newHistoryHost(t, f)
	h.pages = pages
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})
	return s, h, pr, root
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
	s, _, pr, root := seededDelivered(t, map[string]historyPage{
		"": {issues: []p.Issue{
			{ID: "a4", Title: "closed plain", Body: "goal", Closed: true},
			{ID: "a6", Labels: []string{"clickvibe:ignore"}, Title: "ignored newest", Body: "goal", Closed: true},
			{ID: "a2", Title: "delivered yesterday", Body: "goal"},
			{ID: "a1", Title: "delivered today", Body: "goal", CreatedAt: time.Now().Add(time.Hour)},
		}, next: "c2"},
		"c2": {issues: []p.Issue{
			{ID: "a3", Title: "delivered two days ago", Body: "goal", CreatedAt: deliveredT1},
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
	// The project's enrollment boundary sits between a3's creation and a1's.
	writeMarker(t, s, root, pr, deliveredT2)

	page, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	got := ids(page.Items)
	want := []string{"a1", "a2", "a3", "a5"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v (page %+v)", got, want, page)
	}
	// #974: the enrollment boundary is a display annotation, never a row
	// filter — a delivered record created after the boundary (a1) reads
	// false, one from before it (a3) true.
	if page.Items[0].PreEnrollment {
		t.Fatalf("post-enrollment record marked historical: %+v", page.Items[0].Issue)
	}
	if !page.Items[2].PreEnrollment {
		t.Fatalf("pre-enrollment annotation missing: %+v", page.Items[2].Issue)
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
	s, _, pr, _ := seededDelivered(t, map[string]historyPage{"": {issues: issues}})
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

// A first source page that fails mid-way keeps the verified rows already
// collected as known history, marks the known scope with a locatable
// bounded cause and refresh-to-recover guidance, and issues no advancing
// continuation — only a complete read pages on. A continuation failure is
// the error alone: the caller keeps its rows and exact cursor, and the
// retry over the recovered source returns every missed and later row in
// order — including rows that already existed on the failed source page
// and sort before any keyset the partial scan could have produced.
func TestDeliveredHistoryPartialSourceRecovers(t *testing.T) {
	t.Parallel()
	// Twenty fillers delivered between a1 (today) and a2 (yesterday) fill
	// the first output page, so the keyset continuation is real.
	issues := []p.Issue{{ID: "a1", Title: "delivered today", Body: "goal"}}
	for n := 1; n <= 20; n++ {
		issues = append(issues, p.Issue{ID: fmt.Sprintf("f%02d", n), Title: "filler", Body: "goal"})
	}
	issues = append(issues, p.Issue{ID: "a2", Title: "delivered yesterday", Body: "goal"})
	s, h, pr, _ := seededDelivered(t, map[string]historyPage{
		"":   {issues: issues, next: "c2"},
		"c2": {issues: []p.Issue{{ID: "a3", Title: "delivered earlier", Body: "goal"}}},
	})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	for n := 1; n <= 20; n++ {
		seedDeliveredDecision(t, pr, fmt.Sprintf("f%02d", n), deliveredT3.Add(-time.Duration(n)*time.Hour), time.Time{})
	}
	seedDeliveredDecision(t, pr, "a2", deliveredT2, time.Time{})
	seedDeliveredDecision(t, pr, "a3", deliveredT1, time.Time{})

	// A complete first page: a1 plus the nineteen newest fillers, and the
	// keyset continuation after the last displayed row.
	page1, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || len(page1.Items) != deliveredHistoryPage || page1.NextCursor == "" || page1.Partial {
		t.Fatalf("page1: %d items %+v %v", len(page1.Items), page1, err)
	}
	want1 := []string{"a1"}
	for n := 1; n <= 19; n++ {
		want1 = append(want1, fmt.Sprintf("f%02d", n))
	}
	if strings.Join(ids(page1.Items), ",") != strings.Join(want1, ",") {
		t.Fatalf("page1 order %v", ids(page1.Items))
	}

	// While the source's second page is down, rows that already existed
	// sort after the displayed keyset: a2c delivered between a2 and the
	// cursor's oldest filler, a2b between a2c and a3. The failed
	// continuation returns the error alone even though a full scan would
	// have had rows to show — a partial scan could have missed a2c, so no
	// keyset it produces is safe to advance to. The caller keeps page1's
	// cursor unchanged.
	h.pages["c2"] = historyPage{issues: []p.Issue{
		{ID: "a3", Title: "delivered earlier", Body: "goal"},
		{ID: "a2b", Title: "delivered after a2c", Body: "goal"},
		{ID: "a2c", Title: "delivered after a2", Body: "goal"},
	}}
	seedDeliveredDecision(t, pr, "a2b", deliveredT1.Add(time.Hour), time.Time{})
	seedDeliveredDecision(t, pr, "a2c", deliveredT2.Add(-time.Hour), time.Time{})
	h.fail["c2"] = errors.New("page read lost")
	_, err = s.DeliveredHistory(t.Context(), pr.Name, page1.NextCursor)
	if err == nil || !strings.Contains(err.Error(), "page read lost") {
		t.Fatalf("continuation failure must surface the cause, got %v", err)
	}

	// The retry on the same cursor re-reads the whole view: every missed
	// and later row comes back in delivered order — the remaining filler, a2,
	// a2c, a2b, a3 — with no duplicate of the displayed rows.
	delete(h.fail, "c2")
	rest, err := s.DeliveredHistory(t.Context(), pr.Name, page1.NextCursor)
	if err != nil || strings.Join(ids(rest.Items), ",") != "f20,a2,a2c,a2b,a3" || rest.Partial {
		t.Fatalf("retry: %v %+v %v", ids(rest.Items), rest, err)
	}

	// A first-page failure with verified rows keeps them visible as known
	// history, marks the scope, guides a refresh, and hands out no
	// advancing continuation from the partial scan.
	h.fail["c2"] = errors.New("page read lost")
	partial, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(partial.Items) != deliveredHistoryPage || !partial.Partial || partial.NextCursor != "" {
		t.Fatalf("partial first page: %d items %+v", len(partial.Items), partial)
	}
	if !strings.Contains(partial.Reason, "读取中断") || !strings.Contains(partial.Reason, "page read lost") || !strings.Contains(partial.Reason, "刷新") {
		t.Fatalf("partial cause not locatable: %+v", partial)
	}
	// Nothing verified on the first page: the failure is the answer.
	h.pages[""], h.pages["c2"] = historyPage{}, historyPage{}
	h.fail[""] = errors.New("first page lost")
	delete(h.fail, "c2")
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
	s, _, pr, _ := seededDelivered(t, map[string]historyPage{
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
// position. A partial first page issues no cursor at all — only a
// complete read pages on.
func TestDeliveredHistoryCursorProjectBound(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	other := p.Project{Name: "beta", Kind: "local", Path: testRepo(t), Base: "main"}
	g := &fixture{issues: []p.Issue{{ID: "z1", Title: "beta delivered", Body: "goal"}}, base: seed.base}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: []p.Issue{{ID: "a1", Title: "demo delivered", Body: "goal"}}, next: "c2"}
	h.pages["c2"] = historyPage{issues: []p.Issue{{ID: "a2", Title: "demo delivered later", Body: "goal"}}}
	bg := newHistoryHost(t, g)
	bg.pages[""] = historyPage{issues: []p.Issue{{ID: "z1", Title: "beta delivered", Body: "goal"}}}
	s = rehost(t, root, []p.Project{pr, other}, map[string]p.Host{pr.Name: h, other.Name: bg})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a2", deliveredT2, time.Time{})
	seedDeliveredDecision(t, other, "z1", deliveredT2, time.Time{})

	// The keyset cursor the complete demo read would issue after a1.
	demoCursor := encodeDeliveredCursor(pr.Name, deliveredRow{i: p.Issue{ID: "a1"}, known: true, at: deliveredT3})
	if _, err := s.DeliveredHistory(t.Context(), other.Name, demoCursor); err == nil {
		t.Fatal("cross-project cursor reuse accepted")
	}
	// The owning project still continues.
	if page, err := s.DeliveredHistory(t.Context(), pr.Name, demoCursor); err != nil || strings.Join(ids(page.Items), ",") != "a2" {
		t.Fatalf("own-project continuation: %v %+v", err, page)
	}
	// A partial first page issues no continuation at all.
	h.fail["c2"] = errors.New("page read lost")
	partial, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || !partial.Partial || partial.NextCursor != "" {
		t.Fatalf("partial first page must carry no cursor: %+v %v", partial, err)
	}
}

// A cancelled read is a failed read, never a partial success: even with
// verified rows already collected, a context cancelled mid-scan returns
// the cancellation — the caller retries from the same position instead of
// being handed a page that merely looks complete.
func TestDeliveredHistoryCancelledReadIsError(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: []p.Issue{{ID: "a1", Title: "delivered today", Body: "goal"}}, next: "c2"}
	h.pages["c2"] = historyPage{issues: []p.Issue{{ID: "a2", Title: "delivered yesterday", Body: "goal"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: &cancelAfterFirstPage{historyHost: h, cancel: cancel}})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a2", deliveredT2, time.Time{})
	if _, err := s.DeliveredHistory(ctx, pr.Name, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan must surface the cancellation, got %v", err)
	}
}

// cancelAfterFirstPage cancels the request's context right after the
// first source page returns, so the global read stops mid-scan with rows
// already collected.
type cancelAfterFirstPage struct {
	*historyHost
	cancel context.CancelFunc
}

func (c *cancelAfterFirstPage) HistoryIssues(ctx context.Context, cursor string) ([]p.Issue, string, error) {
	issues, next, err := c.historyHost.HistoryIssues(ctx, cursor)
	if cursor == "" && err == nil {
		c.cancel()
	}
	return issues, next, err
}

// gateRecoversFixture builds the shared shape of the completeness-gate
// regressions: a1 delivered today, twenty fillers f01…f20 delivered hour
// by hour down to yesterday afternoon, a hidden-relevant gap row with its
// true key between f18 and f19, then a2 (yesterday) and a3 (two days ago)
// on the source's second page — so a complete first page fills exactly
// and a real keyset continuation exists.
func gateRecoversFixture(t *testing.T) (*Server, *historyHost, p.Project, string, time.Time) {
	t.Helper()
	gap := deliveredT3.Add(-18*time.Hour - 30*time.Minute) // between f18 and f19
	issues := []p.Issue{{ID: "a1", Title: "delivered today", Body: "goal"}}
	for n := 1; n <= 20; n++ {
		issues = append(issues, p.Issue{ID: fmt.Sprintf("f%02d", n), Title: "filler", Body: "goal"})
	}
	issues = append(issues, p.Issue{ID: "gap", Title: "late-repairable row", Body: "goal"})
	s, h, pr, root := seededDelivered(t, map[string]historyPage{
		"":   {issues: issues, next: "c2"},
		"c2": {issues: []p.Issue{{ID: "a2", Title: "delivered yesterday", Body: "goal"}, {ID: "a3", Title: "delivered earlier", Body: "goal"}}},
	})
	seedDeliveredDecision(t, pr, "a1", deliveredT3, time.Time{})
	for n := 1; n <= 20; n++ {
		seedDeliveredDecision(t, pr, fmt.Sprintf("f%02d", n), deliveredT3.Add(-time.Duration(n)*time.Hour), time.Time{})
	}
	seedDeliveredDecision(t, pr, "a2", deliveredT2, time.Time{})
	return s, h, pr, root, gap
}

// wantGatePage1 is the complete first page over the gate fixture: a1
// leading, the nineteen newest fillers, then the gap row in its true
// position (a1,f01…f18,gap) — twenty rows, a real continuation after it.
func wantGatePage1(gapBehindF19 bool) string {
	want := []string{"a1"}
	for n := 1; n <= 18; n++ {
		want = append(want, fmt.Sprintf("f%02d", n))
	}
	if gapBehindF19 {
		want = append(want, "f19")
	} else {
		want = append(want, "gap")
	}
	return strings.Join(want, ",")
}

// An unreadable decision record must not let a continuation advance past
// a row whose true delivered judgment would sort ahead of the new keyset:
// the first page with a corrupt decision is marked partial and issues no
// cursor; the repaired retry on the same (empty) cursor shows the row in
// its true position; and a corrupt decision on a continuation is the
// error alone, the exact retry cursor preserved, the repaired retry
// appending the full remainder in order.
func TestDeliveredHistoryUnreadableDecisionGateRecovers(t *testing.T) {
	t.Parallel()
	s, _, pr, _, gap := gateRecoversFixture(t)
	seedDeliveredDecision(t, pr, "a3", deliveredT1, time.Time{})
	seedDeliveredDecision(t, pr, "gap", gap, time.Time{})
	// Corrupt gap's decision: the ref exists but its object is not a blob,
	// so the record cannot be decoded. (Repoint by deleting and recreating
	// the ref: some git builds refuse a bare update of an existing ref.)
	head := gitTest(t, pr.Path, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "update-ref", "-d", decisionRef("gap"))
	gitTest(t, pr.Path, "update-ref", decisionRef("gap"), head)

	// First page: gap loses its delivered judgment, the page is marked
	// partial with the counted note, and no continuation is issued — the
	// buggy behavior would have advanced a cursor past f19 while gap's
	// true key sorts ahead of it, permanently skipping the row.
	page1, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || len(page1.Items) != deliveredHistoryPage || !page1.Partial || page1.NextCursor != "" {
		t.Fatalf("partial first page: %d items %+v %v", len(page1.Items), page1, err)
	}
	if got := strings.Join(ids(page1.Items), ","); got != wantGatePage1(true) {
		t.Fatalf("partial page order %v", got)
	}
	if !strings.Contains(page1.Reason, "1 条决策记录不可读") {
		t.Fatalf("decision note missing: %+v", page1)
	}

	// Repair: the retry on the same empty cursor re-reads the whole view
	// and now shows gap in its true delivered position, complete. (The
	// ref must be deleted first: save writes create-only against an empty
	// old revision.)
	gitTest(t, pr.Path, "update-ref", "-d", decisionRef("gap"))
	seedDecision(t, pr, "gap", completedDecision("gap", "head-gap", 1, gap))
	full1, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || full1.Partial || full1.NextCursor == "" || strings.Join(ids(full1.Items), ",") != wantGatePage1(false) {
		t.Fatalf("repaired first page: %+v %v", full1, err)
	}

	// On the continuation, a newly corrupt decision (a3) is the error
	// alone even though f20 and a2 are fully readable — appending them
	// would advance the keyset past nothing, but the read is incomplete.
	head2 := gitTest(t, pr.Path, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "update-ref", "-d", decisionRef("a3"))
	gitTest(t, pr.Path, "update-ref", decisionRef("a3"), head2)
	_, err = s.DeliveredHistory(t.Context(), pr.Name, full1.NextCursor)
	if err == nil || !strings.Contains(err.Error(), "续页记录不完整") || !strings.Contains(err.Error(), "1 条决策记录不可读") {
		t.Fatalf("continuation gate error: %v", err)
	}

	// Repair: the retry on the exact same cursor appends the whole
	// remainder in delivered order.
	gitTest(t, pr.Path, "update-ref", "-d", decisionRef("a3"))
	seedDecision(t, pr, "a3", completedDecision("a3", "head-a3", 1, deliveredT1))
	rest, err := s.DeliveredHistory(t.Context(), pr.Name, full1.NextCursor)
	if err != nil || rest.Partial || rest.NextCursor != "" || strings.Join(ids(rest.Items), ",") != "f19,f20,a2,a3" {
		t.Fatalf("repaired continuation: %+v %v", rest, err)
	}
}

// The same completeness gate covers unreadable delivery-time evidence:
// the identified row stays in the view as a kept partial record on the
// first page, but an incomplete read never advances the continuation, so
// a repaired row whose true completion time sorts ahead of any keyset the
// partial read could produce comes back on the retry instead of being
// skipped for good.
func TestDeliveredHistoryUnreadableEvidenceGateRecovers(t *testing.T) {
	t.Parallel()
	s, _, pr, _, gap := gateRecoversFixture(t)
	// gap is a legacy record: no atomic time, the completion audit event
	// carries its true completion time; a3 likewise, on the second page.
	seedDeliveredDecision(t, pr, "gap", time.Time{}, gap)
	writeCompletionEvent(t, s, pr, "gap", "head-gap", 1, gap)
	seedDeliveredDecision(t, pr, "a3", time.Time{}, deliveredT1)
	writeCompletionEvent(t, s, pr, "a3", "head-a3", 1, deliveredT1)
	// Corrupt gap's evidence: its completion event file is undecodable,
	// with no archive to settle the fact instead.
	junk := filepath.Join(s.logdir(pr.Name, "gap"), "evt-gap.json")
	if err := os.WriteFile(junk, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}

	page1, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || len(page1.Items) != deliveredHistoryPage || !page1.Partial || page1.NextCursor != "" {
		t.Fatalf("partial first page: %d items %+v %v", len(page1.Items), page1, err)
	}
	// The identified record is retained: gap keeps its delivered row in
	// the unknown-position group — beyond this page's window — while the
	// verified fillers still fill the page.
	if got := strings.Join(ids(page1.Items), ","); got != wantGatePage1(true) {
		t.Fatalf("partial page order %v", got)
	}
	if !strings.Contains(page1.Reason, "1 个已交付工单的交付时间证据不可读") {
		t.Fatalf("evidence note missing: %+v", page1)
	}

	// Repair: the same authored event is written back; the retry on the
	// same empty cursor shows gap at its true time, ahead of f19, and the
	// complete read hands a continuation.
	writeCompletionEvent(t, s, pr, "gap", "head-gap", 1, gap)
	full1, err := s.DeliveredHistory(t.Context(), pr.Name, "")
	if err != nil || full1.Partial || full1.NextCursor == "" || strings.Join(ids(full1.Items), ",") != wantGatePage1(false) {
		t.Fatalf("repaired first page: %+v %v", full1, err)
	}

	// A corrupt continuation-side evidence record (a3) is the error alone.
	junk3 := filepath.Join(s.logdir(pr.Name, "a3"), "evt-a3.json")
	if err := os.WriteFile(junk3, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = s.DeliveredHistory(t.Context(), pr.Name, full1.NextCursor)
	if err == nil || !strings.Contains(err.Error(), "续页记录不完整") || !strings.Contains(err.Error(), "1 个交付时间证据不可读") {
		t.Fatalf("continuation gate error: %v", err)
	}

	// Repair: the exact retry cursor appends the whole remainder in order.
	writeCompletionEvent(t, s, pr, "a3", "head-a3", 1, deliveredT1)
	rest, err := s.DeliveredHistory(t.Context(), pr.Name, full1.NextCursor)
	if err != nil || rest.Partial || rest.NextCursor != "" || strings.Join(ids(rest.Items), ",") != "f19,f20,a2,a3" {
		t.Fatalf("repaired continuation: %+v %v", rest, err)
	}
}

// The production Connector+Server stack serves the delivered view over
// HTTP: the real Server (its desk behind a fake history host, clearly a
// test fixture — `historyHost`, no network) is mounted under the console
// Basic auth and the connector routes outcome=delivered to the global
// delivered ordering, preserving order, partial marking and keyset
// continuation end to end.
func TestDeliveredHistoryHTTPFixture(t *testing.T) {
	t.Parallel()
	// a2 delivered today, a3 yesterday, nineteen fillers in between, then
	// a1 two days ago and a4 earliest — the first output page fills.
	issues1 := []p.Issue{
		{ID: "a2", Title: "delivered today", Body: "goal"},
		{ID: "a3", Title: "delivered yesterday", Body: "goal"},
	}
	for n := 1; n <= 19; n++ {
		issues1 = append(issues1, p.Issue{ID: fmt.Sprintf("f%02d", n), Title: "filler", Body: "goal"})
	}
	s, _, pr, _ := seededDelivered(t, map[string]historyPage{
		"": {issues: issues1, next: "c2"},
		"c2": {issues: []p.Issue{
			{ID: "a1", Title: "delivered two days ago", Body: "goal"},
			{ID: "a4", Title: "delivered first", Body: "goal"},
		}},
	})
	seedDeliveredDecision(t, pr, "a2", deliveredT3, time.Time{})
	seedDeliveredDecision(t, pr, "a3", deliveredT2, time.Time{})
	for n := 1; n <= 19; n++ {
		seedDeliveredDecision(t, pr, fmt.Sprintf("f%02d", n), deliveredT2.Add(-time.Duration(n)*time.Minute), time.Time{})
	}
	seedDeliveredDecision(t, pr, "a1", deliveredT1, time.Time{})
	seedDeliveredDecision(t, pr, "a4", deliveredT1.Add(-time.Hour), time.Time{})
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	s.EnableConsoleLogin()
	srv := httptest.NewServer(s.Handler("exec-secret", "admin", "pw", ui))
	t.Cleanup(srv.Close)
	get := func(path string) (int, []byte) {
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("admin", "pw")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, b
	}
	// No credentials never reach the history route.
	req, _ := http.NewRequest("GET", srv.URL+"/api/items/history?project=demo&outcome=delivered", nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status %d", res.StatusCode)
	}

	code, body := get("/api/items/history?project=demo&outcome=delivered")
	if code != http.StatusOK {
		t.Fatalf("first page: status %d body %s", code, body)
	}
	var page1 p.HistoryPage
	if err := json.Unmarshal(body, &page1); err != nil {
		t.Fatal(err)
	}
	want1 := []string{"a2", "a3"}
	for n := 1; n <= 18; n++ {
		want1 = append(want1, fmt.Sprintf("f%02d", n))
	}
	if got := strings.Join(ids(page1.Items), ","); got != strings.Join(want1, ",") {
		t.Fatalf("HTTP order %v", ids(page1.Items))
	}
	if page1.NextCursor == "" {
		t.Fatalf("first HTTP page carries no continuation: %s", body)
	}
	code, body = get("/api/items/history?project=demo&outcome=delivered&cursor=" + url.QueryEscape(page1.NextCursor))
	if code != http.StatusOK {
		t.Fatalf("second page: status %d body %s", code, body)
	}
	var page2 p.HistoryPage
	if err := json.Unmarshal(body, &page2); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ids(page2.Items), ","); got != "f19,a1,a4" || page2.NextCursor != "" || page2.Partial {
		t.Fatalf("HTTP continuation: %s", body)
	}
}
