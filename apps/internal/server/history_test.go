package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// historyHost wraps the standard fixture with a paged all-states history
// source keyed by cursor, so tests can exercise multi-page continuation,
// project scoping and per-page failures.
type historyHost struct {
	*fixture
	mu    sync.Mutex
	pages map[string]historyPage
	calls int
	fail  map[string]error // cursor -> failure injected for that page
}

type historyPage struct {
	issues []p.Issue
	next   string
}

func (h *historyHost) HistoryIssues(_ context.Context, cursor string) ([]p.Issue, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if err := h.fail[cursor]; err != nil {
		return nil, "", err
	}
	page, ok := h.pages[cursor]
	if !ok {
		return nil, "", fmt.Errorf("unknown cursor %q", cursor)
	}
	return append([]p.Issue(nil), page.issues...), page.next, nil
}

func newHistoryHost(t *testing.T, f *fixture) *historyHost {
	t.Helper()
	return &historyHost{fixture: f, pages: map[string]historyPage{}, fail: map[string]error{}}
}

// rehost rebuilds the test server so the paged history host replaces the
// bare fixture in the project's host slot.
func rehost(t *testing.T, root string, projects []p.Project, hosts map[string]p.Host) *Server {
	t.Helper()
	s, err := New(root, projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	return s
}

// seedDecision persists one local decision record for an issue.
func seedDecision(t *testing.T, pr p.Project, id string, d decision) {
	t.Helper()
	if err := d.save(t.Context(), pr, id); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryPagesOutcomesAndScoping(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	// The host's own state: an open issue (not historical), a closed issue
	// with no local session (closed), and an issue still open on the host
	// that ClickVibe cancelled.
	f.issues = []p.Issue{
		{ID: "1", Title: "still open", Body: "goal"},
		{ID: "2", Title: "closed plain", Body: "goal", Closed: true},
		{ID: "3", Title: "open but cancelled", Body: "goal"},
		{ID: "4", Title: "delivered", Body: "goal", Closed: true},
	}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: []p.Issue{f.issues[1], f.issues[2]}, next: "c2"}
	h.pages["c2"] = historyPage{issues: []p.Issue{f.issues[3], f.issues[0]}}
	seedDecision(t, pr, "3", decision{Hold: "cancelled"})
	seedDecision(t, pr, "4", decision{Hold: "closed", Delivery: &delivery{Issue: "4", PR: p.PR{ID: "pr4", Merged: true}}})
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})

	page, err := s.History(ctx, pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	// Open work without a terminal state stays out, so the open list and
	// the history range can never double-count issue 1.
	if len(page.Items) != 2 || page.Items[0].Outcome != p.OutcomeClosed || page.Items[1].Outcome != p.OutcomeCancelled || page.NextCursor == "" {
		t.Fatalf("page1: %+v", page)
	}
	if page.Items[1].Status != "cancelled" {
		t.Fatalf("cancelled item status: %+v", page.Items[1])
	}
	rest, err := s.History(ctx, pr.Name, page.NextCursor)
	if err != nil || len(rest.Items) != 1 || rest.Items[0].Outcome != p.OutcomeDelivered || rest.NextCursor != "" {
		t.Fatalf("page2: %+v %v", rest, err)
	}
	// Only actual delivery evidence marks delivered: the PR the decision
	// recorded is preserved on the item.
	if rest.Items[0].PR.ID != "pr4" || !rest.Items[0].PR.Merged {
		t.Fatalf("delivered credentials: %+v", rest.Items[0].PR)
	}
	// The known-number detail keeps the same outcome semantics.
	it, err := s.Item(ctx, pr.Name, "4")
	if err != nil || it.Outcome != p.OutcomeDelivered {
		t.Fatalf("detail outcome: %+v %v", it, err)
	}
	// The default open listing is unchanged: three visible issues, the
	// open one without any outcome.
	items, err := s.Items(ctx, pr.Name)
	if err != nil || len(items) != 4 {
		t.Fatalf("default items: %d %v", len(items), err)
	}
	for _, it := range items {
		if it.Issue.ID == "1" && it.Outcome != "" {
			t.Fatalf("open item carries outcome: %+v", it)
		}
	}
	// Unknown projects and unknown cursors stay errors.
	if _, err := s.History(ctx, "nope", ""); err == nil {
		t.Fatal("unknown project accepted")
	}
}

// A pending delivery chain is not delivery evidence: without a merged PR
// the issue reads as not historical even though the host already closed it.
func TestHistoryDeliveredNeedsEvidence(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.issues = []p.Issue{{ID: "9", Title: "pending", Body: "goal"}}
	seedDecision(t, pr, "9", decision{Hold: "approval", Delivery: &delivery{Issue: "9", PR: p.PR{ID: "pr9"}}})
	page, err := s.History(t.Context(), pr.Name, "")
	if err != nil || len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatalf("pending delivery leaked into history: %+v %v", page, err)
	}
}

func TestHistorySameNumberAcrossProjects(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	other := p.Project{Name: "beta", Kind: "local", Path: testRepo(t), Base: "main"}
	g := &fixture{issues: []p.Issue{{ID: "7", Title: "beta closed", Body: "goal", Closed: true}}, base: seed.base}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: []p.Issue{{ID: "7", Title: "demo closed", Closed: true}}}
	bg := newHistoryHost(t, g)
	bg.pages[""] = historyPage{issues: []p.Issue{g.issues[0]}}
	s = rehost(t, root, []p.Project{pr, other}, map[string]p.Host{pr.Name: h, other.Name: bg})
	demo, err := s.History(t.Context(), pr.Name, "")
	if err != nil || len(demo.Items) != 1 || demo.Items[0].Project != "demo" || demo.Items[0].Issue.Title != "demo closed" {
		t.Fatalf("demo history: %+v %v", demo, err)
	}
	beta, err := s.History(t.Context(), other.Name, "")
	if err != nil || len(beta.Items) != 1 || beta.Items[0].Project != "beta" || beta.Items[0].Issue.Title != "beta closed" {
		t.Fatalf("beta history: %+v %v", beta, err)
	}
}

// A failed continuation is an error, never an empty complete listing; the
// caller keeps what it already loaded and retries the same cursor.
func TestHistoryContinuationFailureRetries(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{{ID: "2", Title: "closed", Body: "goal", Closed: true}}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: f.issues, next: "c2"}
	h.pages["c2"] = historyPage{issues: []p.Issue{{ID: "5", Closed: true}}}
	h.fail["c2"] = errors.New("page read lost")
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})
	first, err := s.History(t.Context(), pr.Name, "")
	if err != nil || len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("first page: %+v %v", first, err)
	}
	if _, err := s.History(t.Context(), pr.Name, first.NextCursor); err == nil {
		t.Fatal("failed continuation accepted")
	}
	// A retry of the same cursor can succeed once the source recovers.
	delete(h.fail, "c2")
	again, err := s.History(t.Context(), pr.Name, first.NextCursor)
	if err != nil || len(again.Items) != 1 || again.Items[0].Outcome != p.OutcomeClosed || again.NextCursor != "" {
		t.Fatalf("retry: %+v %v", again, err)
	}
}

// A host without the paging capability falls back to the source's own
// list with an explicit known-scope note, paginated in bounded pages.
func TestRecordHistoryFallbackKnownScope(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	issues := []p.Issue{{ID: "1", Title: "open", Body: "goal"}}
	for n := 0; n < 21; n++ {
		issues = append(issues, p.Issue{ID: fmt.Sprintf("a%02d", n), Title: "closed batch", Body: "goal", Closed: true})
	}
	issues = append(issues, p.Issue{ID: "zz", Title: "cancelled open", Body: "goal"})
	f.issues = issues
	seedDecision(t, pr, "zz", decision{Hold: "cancelled"})
	seedDecision(t, pr, "a00", decision{Hold: "closed", Delivery: &delivery{Issue: "a00", PR: p.PR{ID: "pra00", Merged: true}}})

	page, err := s.History(t.Context(), pr.Name, "")
	if err != nil || !page.Partial || !strings.Contains(page.Reason, "历史分页") {
		t.Fatalf("known scope: %+v %v", page, err)
	}
	// Only the verified terminal issues appear, sorted by ID, in a bounded
	// page; the plain open issue stays out.
	if len(page.Items) != 20 || page.Items[0].Issue.ID != "a00" || page.Items[0].Outcome != p.OutcomeDelivered || page.NextCursor == "" {
		t.Fatalf("fallback page1: %d items %+v", len(page.Items), page)
	}
	rest, err := s.History(t.Context(), pr.Name, page.NextCursor)
	if err != nil || len(rest.Items) != 2 || rest.Items[0].Outcome != p.OutcomeClosed || rest.Items[1].Outcome != p.OutcomeCancelled || rest.NextCursor != "" {
		t.Fatalf("fallback page2: %+v %v", rest, err)
	}
	if _, err := s.History(t.Context(), pr.Name, "broken-cursor"); err == nil {
		t.Fatal("invalid fallback cursor accepted")
	}
}

// Delivered needs the same completed-delivery evidence the archive writes
// (issuearchive terminalDecision): a paused partial delivery and a merged
// PR still awaiting close confirmation never read as delivered, while a
// clean terminal record does. A host-native cancellation counts without a
// local record and wins over a host closure, and cancellation outranks
// delivery ambiguity on the same issue.
func TestHistoryDeliveredNeedsCompletedEvidence(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{
		{ID: "20", Title: "paused partial", Body: "goal", Closed: true},
		{ID: "21", Title: "merged pending close", Body: "goal", Closed: true},
		{ID: "22", Title: "native cancel, open on host", Body: "goal", Cancelled: true},
		{ID: "23", Title: "native cancel, closed on host", Body: "goal", Closed: true, Cancelled: true},
		{ID: "24", Title: "delivered clean", Body: "goal", Closed: true},
	}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: f.issues}
	seedDecision(t, pr, "20", decision{Hold: "paused", Partial: "部分合入，其余已取消",
		Delivery: &delivery{Issue: "20", PR: p.PR{ID: "pr20", Merged: true}}})
	seedDecision(t, pr, "21", decision{Hold: "closed",
		Delivery: &delivery{Issue: "21", PR: p.PR{ID: "pr21", Merged: true}, Pending: "close-confirm"}})
	seedDecision(t, pr, "24", decision{Hold: "closed",
		Delivery: &delivery{Issue: "24", PR: p.PR{ID: "pr24", Merged: true}}})
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})

	page, err := s.History(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]p.HistoryOutcome{
		"20": p.OutcomeClosed,    // partial delivery paused: host closure only
		"21": p.OutcomeClosed,    // merged but close unconfirmed
		"22": p.OutcomeCancelled, // host-native, no local record, host still open
		"23": p.OutcomeCancelled, // host-native beats closure
		"24": p.OutcomeDelivered,
	}
	got := map[string]p.HistoryOutcome{}
	for _, it := range page.Items {
		got[it.Issue.ID] = it.Outcome
	}
	for id, o := range want {
		if got[id] != o {
			t.Fatalf("issue %s: outcome %q, want %q (page %+v)", id, got[id], o, page)
		}
	}
	if len(page.Items) != len(want) {
		t.Fatalf("unexpected items: %+v", page)
	}
	// The partial-delivery credentials stay visible on its item.
	for _, it := range page.Items {
		if it.Issue.ID == "20" && (it.PR.ID != "pr20" || !it.PR.Merged) {
			t.Fatalf("paused partial lost credentials: %+v", it)
		}
	}
}

// One unreadable decision record cannot drop the page's verified items:
// the affected issue keeps its host-evidence outcome, the page marks the
// known scope, and the remaining records read normally.
func TestHistoryUnreadableDecisionMarksScope(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{
		{ID: "30", Title: "closed readable", Body: "goal", Closed: true},
		{ID: "31", Title: "closed, decision corrupt", Body: "goal", Closed: true},
	}
	h := newHistoryHost(t, f)
	h.pages[""] = historyPage{issues: f.issues}
	seedDecision(t, pr, "30", decision{Hold: "closed",
		Delivery: &delivery{Issue: "30", PR: p.PR{ID: "pr30", Merged: true}}})
	// Point issue 31's decision ref at a commit: the ref exists, but its
	// object is not a blob, so the record cannot be decoded.
	head := gitTest(t, pr.Path, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "update-ref", decisionRef("31"), head)
	s = rehost(t, root, []p.Project{pr}, map[string]p.Host{pr.Name: h})

	page, err := s.History(t.Context(), pr.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("corrupt record dropped the page: %+v", page)
	}
	outcomes := map[string]p.HistoryOutcome{}
	for _, it := range page.Items {
		outcomes[it.Issue.ID] = it.Outcome
	}
	if outcomes["30"] != p.OutcomeDelivered || outcomes["31"] != p.OutcomeClosed {
		t.Fatalf("outcomes: %+v", page)
	}
	if !page.Partial || !strings.Contains(page.Reason, "1 条决策记录不可读") {
		t.Fatalf("known scope not marked: partial=%v reason=%q", page.Partial, page.Reason)
	}
}
