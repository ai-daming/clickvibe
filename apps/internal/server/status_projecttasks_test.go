package server

// Issue #982 acceptance: the opt-in per-project task summary of the Runner
// 与 Team overview. Running counts distinct project+issue pairs from the
// same visible active Team snapshot; available reuses the existing issue
// available semantics; a failed availability read is scoped, redacted and
// recoverable; plain /api/status keeps the old envelope.

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// tasksServer builds a three-project overview server with seeded issues.
// Projects sort demo < gamma < zeta, matching s.Projects() order.
func tasksServer(t *testing.T, issues func(ids ...string) []p.Issue) (*Server, *fakeClock, http.Handler, *fixture, *fixture, *fixture) {
	t.Helper()
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	gamma := p.Project{Name: "gamma", Kind: "local", Path: testRepo(t), Base: "main"}
	zeta := p.Project{Name: "zeta", Kind: "local", Path: testRepo(t), Base: "main"}
	fd := &fixture{issues: issues("d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9", "d10", "d11", "d12", "d13", "d14", "d15", "d16", "dq", "da", "dw"), base: seed.base}
	fg := &fixture{issues: issues("z1"), base: seed.base}
	fz := &fixture{issues: issues("z1", "z2", "z3", "z4", "z5", "z6", "z7"), base: seed.base}
	s, err := New(t.TempDir(), []p.Project{demo, gamma, zeta}, map[string]p.Host{"demo": fd, "gamma": fg, "zeta": fz}, true)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now
	return s, clock, s.Handler("private", "admin", "pass", &deskProbe{}), fd, fg, fz
}

// addLease injects one live active Team on a project+issue, as a claim or a
// heartbeat would; duplicate and expired claims are part of the counting
// contract, so the injection stays explicit.
func addLease(s *Server, clock *fakeClock, claim, project, issue string, until time.Time) {
	s.leases.Lock()
	defer s.leases.Unlock()
	s.active[claim] = &lease{
		Job:       p.Job{Claim: claim, Project: p.Project{Name: project}, Issue: p.Issue{ID: issue}},
		ClaimedAt: clock.Now(),
		Until:     until,
	}
}

func tasksGet(h http.Handler, query string) (*httptest.ResponseRecorder, statusView) {
	r := httptest.NewRequest("GET", "/api/status"+query, nil)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		return w, statusView{}
	}
	var v statusView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		return w, statusView{}
	}
	return w, v
}

func assertTasksRow(t *testing.T, v statusView, project string, running, available int) {
	t.Helper()
	for _, row := range derefTasks(v.ProjectTasks) {
		if row.Project == project {
			if row.Running != running || row.Available == nil || *row.Available != available {
				t.Fatalf("project %s = running %d available %+v, want %d/%d", project, row.Running, row.Available, running, available)
			}
			if row.AvailableError != nil {
				t.Fatalf("project %s must not carry an error on a healthy read: %s", project, *row.AvailableError)
			}
			return
		}
	}
	t.Fatalf("no project_tasks row for %s: %+v", project, derefTasks(v.ProjectTasks))
}

func derefTasks(pt *[]projectTaskSummaryView) []projectTaskSummaryView {
	if pt == nil {
		return nil
	}
	return *pt
}

// TestStatusProjectTasksExampleCounts pins the counting rules with the
// Issue's three-project shape: 甲(demo) 4 running + 12 available, 乙(zeta)
// 2 + 5, 丙(gamma) 1 + 0, summed 7 and 17 — including a cross-Runner
// duplicate claim of one issue (counted once), the same issue number
// claimed in two projects (counted separately), an expired lease
// (absent), held and waiting issues (excluded from available), and a
// true zero staying an explicit zero on the wire. Then one demo issue
// moves from available to running: demo reads 5 and 11, sums 8 and 16.
func TestStatusProjectTasksExampleCounts(t *testing.T) {
	t.Parallel()
	s, clock, h, _, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	// demo: the excluded states ride on persisted decisions for listed
	// issues; the wait is armed and unexpired so it reads as blocked.
	now := clock.Now()
	for _, d := range []decision{
		{Seq: 1, Hold: "queue", Lane: &laneSlot{Stage: laneWait, Issue: "dq"}},
		{Seq: 2, Hold: "approval"},
		{Seq: 3, Wait: &extWait{Kind: "checks", Fault: false, Count: 1, First: now, Next: now.Add(time.Hour), Reason: "CI 检查中"}},
	} {
		id := "dq"
		switch d.Seq {
		case 2:
			id = "da"
		case 3:
			id = "dw"
		}
		if err := d.save(t.Context(), s.projects["demo"], id); err != nil {
			t.Fatal(err)
		}
	}
	live := clock.Now().Add(time.Minute)
	for _, l := range []struct{ claim, project, issue string }{
		{"c1", "demo", "d1"}, {"c2", "demo", "d2"}, {"c3", "demo", "d3"}, {"c4", "demo", "d4"},
		{"c5", "zeta", "z1"}, {"c6", "zeta", "z2"},
		{"c8", "gamma", "z1"}, // same number as zeta's z1: a separate issue
		{"c9", "demo", "d1"},  // cross-Runner duplicate of c1: counted once
		{"c10", "zeta", "z3"}, // expired below: absent
	} {
		until := live
		if l.claim == "c10" {
			until = clock.Now().Add(-time.Second)
		}
		addLease(s, clock, l.claim, l.project, l.issue, until)
	}

	w, v := tasksGet(h, "?project_tasks=1")
	body := w.Body.String()
	if v.ProjectTasks == nil {
		t.Fatalf("opt-in must carry project_tasks: %s", body)
	}
	assertTasksRow(t, v, "demo", 4, 12)
	assertTasksRow(t, v, "gamma", 1, 0)
	assertTasksRow(t, v, "zeta", 2, 5)
	var runningSum, availableSum int
	for _, row := range derefTasks(v.ProjectTasks) {
		runningSum += row.Running
		if row.Available != nil {
			availableSum += *row.Available
		}
	}
	if runningSum != 7 || availableSum != 17 {
		t.Fatalf("sums must be 7 running and 17 available, got %d and %d", runningSum, availableSum)
	}
	if len(v.Teams) != 8 {
		t.Fatalf("the live teams must still show: %d", len(v.Teams))
	}
	if !strings.Contains(body, `"project":"gamma","running":1,"available":0`) {
		t.Fatalf("a true zero must stay an explicit zero on the wire: %s", body)
	}

	// One demo issue moves from available to running: 5 and 11, sums 8/16.
	addLease(s, clock, "c11", "demo", "d5", live)
	w, v = tasksGet(h, "?project_tasks=1")
	body = w.Body.String()
	assertTasksRow(t, v, "demo", 5, 11)
	assertTasksRow(t, v, "zeta", 2, 5)
	runningSum, availableSum = 0, 0
	for _, row := range derefTasks(v.ProjectTasks) {
		runningSum += row.Running
		if row.Available != nil {
			availableSum += *row.Available
		}
	}
	if runningSum != 8 || availableSum != 16 {
		t.Fatalf("after the transition sums must be 8 and 16, got %d and %d", runningSum, availableSum)
	}

	// Plain /api/status keeps the old envelope byte-for-byte: no
	// project_tasks key at all.
	w, v = tasksGet(h, "")
	body = w.Body.String()
	if w.Code != 200 || v.ProjectTasks != nil || strings.Contains(body, "project_tasks") {
		t.Fatalf("plain status must omit project_tasks entirely: %d %s", w.Code, body)
	}
}

// TestStatusProjectTasksRealClaimTransition drives the numeric transition
// through the real claim entry point: before the claim the issue is
// available; after Claim the same project reads running 1, available 0.
func TestStatusProjectTasksRealClaimTransition(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 1)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if j.Issue.ID != "opaque" {
		t.Fatalf("the seeded issue must be claimed: %+v", j.Issue)
	}
	head := seed.head
	if j.Base != seed.base {
		head = gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "candidate")
	}
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, head)
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 1, 0)
}

// failListHost wraps the fixture with an injectable List failure so the
// availability read can fail and recover on demand.
type failListHost struct {
	*fixture
	fail atomic.Bool
}

func (h *failListHost) List(ctx context.Context) ([]p.Issue, error) {
	if h.fail.Load() {
		return nil, errors.New("list lost: ghp_readfailedsecret")
	}
	return h.fixture.List(ctx)
}

// TestStatusProjectTasksFailureScopedAndRecovering pins the failure path:
// one project's failed availability read omits its count, carries a
// bounded, redacted diagnostic, never presents an unknown count as 0,
// leaves the other project's counts untouched — and recovers to current
// numbers once the read works again.
func TestStatusProjectTasksFailureScopedAndRecovering(t *testing.T) {
	t.Parallel()
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	bad := p.Project{Name: "bad", Kind: "local", Path: testRepo(t), Base: "main"}
	fd := &fixture{issues: []p.Issue{{ID: "d1", Title: "work", Body: "goal"}, {ID: "d2", Title: "work", Body: "goal"}}, base: seed.base}
	fb := &failListHost{fixture: &fixture{issues: []p.Issue{{ID: "b1", Title: "work", Body: "goal"}}, base: seed.base}}
	s, err := New(t.TempDir(), []p.Project{bad, demo}, map[string]p.Host{"bad": fb, "demo": fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	// The healthy read first: both projects count.
	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 2)
	assertTasksRow(t, v, "bad", 0, 1)

	fb.fail.Store(true)
	w, v := tasksGet(h, "?project_tasks=1")
	if v.ProjectTasks == nil {
		t.Fatalf("opt-in must carry project_tasks: %s", w.Body.String())
	}
	var badRow, demoRow *projectTaskSummaryView
	for i, row := range derefTasks(v.ProjectTasks) {
		switch row.Project {
		case "bad":
			badRow = &derefTasks(v.ProjectTasks)[i]
		case "demo":
			demoRow = &derefTasks(v.ProjectTasks)[i]
		}
	}
	if badRow == nil || demoRow == nil {
		t.Fatalf("every configured project keeps a row: %+v", v.ProjectTasks)
	}
	if badRow.Available != nil || badRow.AvailableError == nil {
		t.Fatalf("a failed read must omit the count and carry a diagnostic: %+v", badRow)
	}
	if demoRow.Available == nil || *demoRow.Available != 2 || demoRow.AvailableError != nil {
		t.Fatalf("the failure must stay scoped to one project: %+v", demoRow)
	}
	if !strings.Contains(*badRow.AvailableError, "[redacted]") || strings.Contains(*badRow.AvailableError, "\n") ||
		len([]rune(*badRow.AvailableError)) > 401 {
		t.Fatalf("the diagnostic must be one bounded redacted line: %q", *badRow.AvailableError)
	}
	if strings.Contains(w.Body.String(), "ghp_readfailedsecret") {
		t.Fatalf("the raw cause must never reach the wire: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"project":"bad","running":0,"available":`) {
		t.Fatalf("an unknown count must not display as a number: %s", w.Body.String())
	}

	fb.fail.Store(false)
	w, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "bad", 0, 1)
	assertTasksRow(t, v, "demo", 0, 2)
	if strings.Contains(w.Body.String(), "available_error") {
		t.Fatalf("a recovered read must drop the diagnostic: %s", w.Body.String())
	}
}

// hookListHost wraps the fixture so one deterministic lease mutation can
// run during the overview's slow host read, standing in for a concurrent
// Runner claim or release/expiry at a fixed point in the read.
type hookListHost struct {
	*fixture
	once   atomic.Bool
	during func()
}

func (h *hookListHost) List(ctx context.Context) ([]p.Issue, error) {
	issues, err := h.fixture.List(ctx)
	if err == nil && h.once.CompareAndSwap(false, true) && h.during != nil {
		h.during()
	}
	return issues, err
}

// repeatListHost returns every issue twice, standing in for a host whose
// List can repeat one identity; the queued count must still count it once.
type repeatListHost struct {
	*fixture
}

func (h *repeatListHost) List(ctx context.Context) ([]p.Issue, error) {
	issues, err := h.fixture.List(ctx)
	return append(issues, issues...), err
}

// TestStatusProjectTasksClaimDuringRead claims an issue mid-read, at the
// fixed point where the host List runs before the single lease snapshot is
// captured. The issue must land in exactly one column: running 1 and one
// fewer available, visible as an active Team — never both, never neither —
// and the next refresh without a concurrent mutation stays stable.
func TestStatusProjectTasksClaimDuringRead(t *testing.T) {
	t.Parallel()
	s, clock, h, fd, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	hooked := &hookListHost{fixture: fd, during: func() {
		addLease(s, clock, "cmid", "demo", "d1", clock.Now().Add(time.Minute))
	}}
	s.hosts["demo"] = hooked
	live := clock.Now().Add(time.Minute)
	// A second project keeps a running Team so the totals prove scoping.
	addLease(s, clock, "cz", "zeta", "z2", live)

	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 1, 18)
	assertTasksRow(t, v, "gamma", 0, 1)
	assertTasksRow(t, v, "zeta", 1, 6)
	if len(v.Teams) != 2 {
		t.Fatalf("the mid-read claim must be visible as a Team: %+v", v.Teams)
	}
	// The next refresh, with no further concurrent mutation, is stable.
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 1, 18)
	assertTasksRow(t, v, "zeta", 1, 6)
	if len(v.Teams) != 2 {
		t.Fatalf("the teams must stay stable on refresh: %+v", v.Teams)
	}
}

// TestStatusProjectTasksReleaseDuringRead expires and releases leases
// mid-read. An expiry during the read drops the issue from the Team list
// and the running count and returns it to available on the same refresh;
// a release inside its window keeps the existing release-transition
// visibility — the Team stays, running stays — while the issue still does
// not reappear as available.
func TestStatusProjectTasksReleaseDuringRead(t *testing.T) {
	t.Parallel()
	s, clock, h, fd, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	live := clock.Now().Add(time.Minute)
	addLease(s, clock, "cexp", "demo", "d1", live)
	addLease(s, clock, "crel", "demo", "d2", live)
	hooked := &hookListHost{fixture: fd, during: func() {
		s.leases.Lock()
		s.active["cexp"].Until = clock.Now().Add(-time.Second) // expiry mid-read
		s.active["crel"].Released = true                       // released inside its window
		s.leases.Unlock()
	}}
	s.hosts["demo"] = hooked

	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 1, 18)
	if len(v.Teams) != 1 || v.Teams[0].Issue != "d2" {
		t.Fatalf("the expired lease must leave the Teams while the released lease keeps the existing release-transition visibility: %+v", v.Teams)
	}
	// Next refresh, without further mutation: stable.
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 1, 18)
	if len(v.Teams) != 1 || v.Teams[0].Issue != "d2" {
		t.Fatalf("the release transition must stay stable on refresh: %+v", v.Teams)
	}
}

// TestStatusProjectTasksListRepeatDedupe pins the dedupe rule: a host List
// that repeats one issue identity counts it once in the queued column.
func TestStatusProjectTasksListRepeatDedupe(t *testing.T) {
	t.Parallel()
	s, _, h, fd, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	s.hosts["demo"] = &repeatListHost{fixture: fd}
	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 19)
	assertTasksRow(t, v, "gamma", 0, 1)
	assertTasksRow(t, v, "zeta", 0, 7)
}

// blockerHost adds a native Blockers read on top of the fixture, standing
// in for a platform host that reports open blockers itself.
type blockerHost struct {
	*fixture
	open map[string][]string
	fail atomic.Bool
}

func (h *blockerHost) Blockers(_ context.Context, id string) ([]string, error) {
	if h.fail.Load() {
		return nil, errors.New("blockers lost: ghp_blockfailed")
	}
	return h.open[id], nil
}

// pickBlockerHost narrows the native read failure to one chosen issue, so
// the two-source determinism can be observed per issue: the other issues'
// native reads stay healthy and decidable while the chosen one fails.
type pickBlockerHost struct {
	*blockerHost
	failID string
}

func (h *pickBlockerHost) Blockers(ctx context.Context, id string) ([]string, error) {
	if h.fail.Load() && (h.failID == "" || h.failID == id) {
		return nil, errors.New("blockers lost: ghp_blockfailed")
	}
	return h.open[id], nil
}

// depGetFailHost fails Get for one chosen dependency identity so the
// eligibility read can genuinely fail and recover on demand.
type depGetFailHost struct {
	*fixture
	failID string
	fail   atomic.Bool
}

func (h *depGetFailHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if h.fail.Load() && id == h.failID {
		return p.Issue{}, errors.New("dep lost: ghp_depfailed")
	}
	return h.fixture.Get(ctx, id)
}

// TestStatusProjectTasksDependencyConfirmedOpen pins the #982 non-goal
// before any claim: a declared dependency on a confirmed open issue is
// already waiting on it, so it never counts as 排队待领取 — and once the
// prerequisite closes the same issue counts again. Claim and Items are
// untouched; the queued column reuses Claim's own read-only checks.
func TestStatusProjectTasksDependencyConfirmedOpen(t *testing.T) {
	t.Parallel()
	_, _, h, fd, fg, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	// d1 declares a cross-project dependency on gamma's z1 so the closed
	// prerequisite below is discriminating: demo's count moves by exactly
	// d1, gamma's by exactly g1.
	fd.mu.Lock()
	for i := range fd.issues {
		if fd.issues[i].ID == "d1" {
			fd.issues[i].Dependencies = []string{"gamma#z1"}
		}
	}
	fd.mu.Unlock()

	// g1 is listed open: d1 waits on it and drops out of the queued column.
	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 18)
	assertTasksRow(t, v, "gamma", 0, 1)

	// The prerequisite closes: d1 is claimable and counts again (+1),
	// while the closed z1 leaves gamma's queued count (−1).
	fg.mu.Lock()
	for i := range fg.issues {
		if fg.issues[i].ID == "z1" {
			fg.issues[i].Closed = true
		}
	}
	fg.mu.Unlock()
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 19)
	assertTasksRow(t, v, "gamma", 0, 0)
}

// TestStatusProjectTasksNativeBlocker pins the native side of the same
// rule: a host-reported open blocker excludes the issue from the queued
// count, while a genuinely unreadable blocker read makes the project's
// available count unknown (omitted, bounded redacted diagnostic, no fake
// zero) and recovers to the current number once the read works.
func TestStatusProjectTasksNativeBlocker(t *testing.T) {
	t.Parallel()
	s, _, h, fd, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	fb := &blockerHost{fixture: fd, open: map[string][]string{"d3": {"#d4"}}}
	s.hosts["demo"] = fb

	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 18)
	assertTasksRow(t, v, "gamma", 0, 1)

	// The native blocker read itself fails: unknown, not zero, scoped.
	fb.fail.Store(true)
	w, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "gamma", 0, 1)
	var demoRow *projectTaskSummaryView
	for i, row := range derefTasks(v.ProjectTasks) {
		if row.Project == "demo" {
			demoRow = &derefTasks(v.ProjectTasks)[i]
		}
	}
	if demoRow == nil || demoRow.Available != nil || demoRow.AvailableError == nil {
		t.Fatalf("an unreadable eligibility must omit the count with a diagnostic: %+v", demoRow)
	}
	if !strings.Contains(*demoRow.AvailableError, "[redacted]") || strings.Contains(*demoRow.AvailableError, "\n") {
		t.Fatalf("the diagnostic must be one bounded redacted line: %q", *demoRow.AvailableError)
	}
	if strings.Contains(w.Body.String(), "ghp_blockfailed") {
		t.Fatalf("the raw cause must never reach the wire: %s", w.Body.String())
	}

	// Recovery shows the current number again.
	fb.fail.Store(false)
	w, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 18)
	if strings.Contains(w.Body.String(), "available_error") {
		t.Fatalf("a recovered read must drop the diagnostic")
	}
}

// TestStatusProjectTasksDependencyReadFailureRecovers pins the failure
// path of the eligibility reuse: a declared dependency whose Get read
// fails leaves the project's queued count genuinely unknown — omitted
// with the bounded diagnostic, other projects untouched — and the count
// returns with its confirmed value once the read recovers.
func TestStatusProjectTasksDependencyReadFailureRecovers(t *testing.T) {
	t.Parallel()
	s, _, h, fd, fgamma, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	// A same-project open dependency is already confirmed by the list
	// facts (no Get), so the genuinely unreadable read must be a
	// cross-project one: d1 depends on gamma's z1, whose Get fails.
	fd.mu.Lock()
	for i := range fd.issues {
		if fd.issues[i].ID == "d1" {
			fd.issues[i].Dependencies = []string{"gamma#z1"}
		}
	}
	fd.mu.Unlock()
	fz := &depGetFailHost{fixture: fgamma, failID: "z1"}
	s.hosts["gamma"] = fz

	fz.fail.Store(true)
	w, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "zeta", 0, 7)
	var demoRow *projectTaskSummaryView
	for i, row := range derefTasks(v.ProjectTasks) {
		if row.Project == "demo" {
			demoRow = &derefTasks(v.ProjectTasks)[i]
		}
	}
	if demoRow == nil || demoRow.Available != nil || demoRow.AvailableError == nil {
		t.Fatalf("an unreadable dependency must omit the count with a diagnostic: %+v", demoRow)
	}
	if strings.Contains(w.Body.String(), "ghp_depfailed") {
		t.Fatalf("the raw cause must never reach the wire: %s", w.Body.String())
	}

	fz.fail.Store(false)
	w, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 18)
	assertTasksRow(t, v, "gamma", 0, 1)
	if strings.Contains(w.Body.String(), "available_error") {
		t.Fatalf("a recovered read must drop the diagnostic")
	}
}

// TestStatusProjectTasksExpiryDuringList advances the fake clock during
// the overview's slow host List, past a live lease's Until — the Until
// itself stays untouched. The lease must be expired at the lease snapshot
// (taken at the snapshot instant, not at a pre-read clock): it leaves the
// Teams and the running count and the issue returns to available on the
// same refresh.
func TestStatusProjectTasksExpiryDuringList(t *testing.T) {
	t.Parallel()
	s, clock, h, fd, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	until := clock.Now().Add(30 * time.Second)
	addLease(s, clock, "cexp", "demo", "d1", until)
	s.hosts["demo"] = &hookListHost{fixture: fd, during: func() {
		clock.Add(time.Minute) // the lease naturally expires mid-read; Until unchanged
	}}

	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 19)
	if len(v.Teams) != 0 {
		t.Fatalf("a lease expired during the read must not stay visible: %+v", v.Teams)
	}
	// The next refresh without further mutation is stable.
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 19)
	if len(v.Teams) != 0 {
		t.Fatalf("the expiry must stay stable on refresh: %+v", v.Teams)
	}
}

// TestStatusProjectTasksDependencyActual pins the convergence of the two
// mechanisms rather than a second resolver: a declared dependency on a
// confirmed open issue is excluded by the read-only eligibility reuse
// before any claim, and once a claim attempt arms the blocked wait note
// the same existing projection reads blocked too — both agree on the same
// number, no double counting, no change to Claim or Items semantics.
func TestStatusProjectTasksDependencyActual(t *testing.T) {
	t.Parallel()
	s, _, h, fd, _, _ := tasksServer(t, func(ids ...string) []p.Issue {
		out := make([]p.Issue, 0, len(ids))
		for _, id := range ids {
			out = append(out, p.Issue{ID: id, Title: "work", Body: "goal"})
		}
		return out
	})
	// d1 declares a dependency on d2; d2 is listed open, so the confirmed
	// dependency already excludes d1 before any claim evaluated it.
	fd.mu.Lock()
	for i := range fd.issues {
		if fd.issues[i].ID == "d1" {
			fd.issues[i].Dependencies = []string{"#d2"}
		}
	}
	fd.mu.Unlock()

	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 18)

	// The smallest real evaluation: Claim's own dependency check arms the
	// wait note via setBlockedWait; simulate the note a rejected claim
	// leaves behind, using the existing helper (no second resolver). The
	// armed wait reads blocked through the same projection: still 18.
	s.setBlockedWait(s.projects["demo"], "d1", "等待依赖 demo#d2", []string{"demo#d2"})
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 18)
}

type statusPagerHost struct {
	*fixture
	mu         sync.Mutex
	listCalls  int
	seenSince  time.Time
	seenPrior  []string
	seenCtxDL  time.Time
	openErr    error
	onOpen     func(ctx context.Context)
}

func (h *statusPagerHost) List(ctx context.Context) ([]p.Issue, error) {
	h.mu.Lock()
	h.listCalls++
	h.mu.Unlock()
	return h.fixture.List(ctx)
}

func (h *statusPagerHost) OpenIssues(ctx context.Context, since time.Time, prior []string) iter.Seq2[[]p.Issue, error] {
	return func(yield func([]p.Issue, error) bool) {
		if h.onOpen != nil {
			h.onOpen(ctx)
		}
		h.mu.Lock()
		h.seenSince = since
		h.seenPrior = slices.Clone(prior)
		if dl, ok := ctx.Deadline(); ok {
			h.seenCtxDL = dl
		}
		err := h.openErr
		h.mu.Unlock()
		if err != nil {
			yield(nil, err)
			return
		}
		h.fixture.mu.Lock()
		all := slices.Clone(h.fixture.issues)
		h.fixture.mu.Unlock()
		priorSet := make(map[string]bool, len(prior))
		for _, id := range prior {
			priorSet[id] = true
		}
		var page []p.Issue
		for _, iss := range all {
			if since.IsZero() || iss.CreatedAt.After(since) || priorSet[iss.ID] {
				page = append(page, iss)
			}
		}
		yield(page, nil)
	}
}

// TestStatusProjectTasksUsesEnrolledPagerAndPrior verifies that
// prefetchAvailability reuses Claim's OpenIssues(since, prior) path for
// IssuePager hosts instead of falling back to an unfiltered List(), and
// scopes OpenIssues failures to the affected project.
func TestStatusProjectTasksUsesEnrolledPagerAndPrior(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	enrolledAt := base.Add(24 * time.Hour)

	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	other := p.Project{Name: "other", Kind: "local", Path: testRepo(t), Base: "main"}
	fd := &statusPagerHost{
		fixture: &fixture{
			issues: []p.Issue{
				{ID: "old-ignored", Title: "legacy", Body: "goal", CreatedAt: base},
				{ID: "old-prior", Title: "prior", Body: "goal", CreatedAt: base.Add(time.Hour)},
				{ID: "new-open", Title: "new", Body: "goal", CreatedAt: enrolledAt.Add(time.Hour)},
			},
			base: seed.base,
		},
	}
	fo := &statusPagerHost{
		fixture: &fixture{
			issues: []p.Issue{{ID: "o1", Title: "other", Body: "goal", CreatedAt: enrolledAt.Add(time.Hour)}},
			base:   seed.base,
		},
	}

	root := t.TempDir()
	s, err := New(root, []p.Project{demo, other}, map[string]p.Host{"demo": fd, "other": fo}, true)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now

	// Write enrollment markers and a tracked Prior decision for old-prior.
	if err := s.atomicWrite(filepath.Join(root, "enrolled-"+hash(demo.Name, demo.Path, demo.Repo)), enrollment{At: enrolledAt}); err != nil {
		t.Fatal(err)
	}
	if err := s.atomicWrite(filepath.Join(root, "enrolled-"+hash(other.Name, other.Path, other.Repo)), enrollment{At: enrolledAt}); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := (&decision{Seq: 1, Prior: &priorIssue{ID: "old-prior", CreatedAt: base.Add(time.Hour)}}).save(context.Background(), demo, "old-prior"); err != nil {
		t.Fatal(err)
	}

	h := s.Handler("private", "admin", "pass", &deskProbe{})
	_, v := tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "demo", 0, 2) // old-prior + new-open; old-ignored filtered by since
	assertTasksRow(t, v, "other", 0, 1)

	fd.mu.Lock()
	if fd.listCalls != 0 {
		t.Fatalf("expected OpenIssues pager instead of List, got %d List calls", fd.listCalls)
	}
	if !fd.seenSince.Equal(enrolledAt) {
		t.Fatalf("expected since=%v, got %v", enrolledAt, fd.seenSince)
	}
	if !slices.Equal(fd.seenPrior, []string{"old-prior"}) {
		t.Fatalf("expected prior=[old-prior], got %v", fd.seenPrior)
	}
	// Verify project_tasks=1 gets the extended remote-read timeout budget.
	remaining := time.Until(fd.seenCtxDL)
	fd.mu.Unlock()
	if remaining <= statusScanTimeout {
		t.Fatalf("project_tasks=1 deadline remaining %v must exceed statusScanTimeout %v", remaining, statusScanTimeout)
	}

	// Failure path: OpenIssues error is scoped to the failing project and does
	// not break sibling projects.
	fd.mu.Lock()
	fd.openErr = context.DeadlineExceeded
	fd.mu.Unlock()
	_, v = tasksGet(h, "?project_tasks=1")
	assertTasksRow(t, v, "other", 0, 1)
	for _, row := range derefTasks(v.ProjectTasks) {
		if row.Project == "demo" {
			if row.Available != nil || row.AvailableError == nil || !strings.Contains(*row.AvailableError, "待领取统计读取失败") {
				t.Fatalf("expected scoped available_error on demo, got %+v", row)
			}
		}
	}
}

// TestStatusProjectTasksPrefetchParallel verifies that per-project availability
// reads execute concurrently rather than serially: two projects rendezvous
// inside OpenIssues and would deadlock if executed sequentially.
func TestStatusProjectTasksPrefetchParallel(t *testing.T) {
	t.Parallel()
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	zeta := p.Project{Name: "zeta", Kind: "local", Path: testRepo(t), Base: "main"}
	demoStarted := make(chan struct{})
	zetaStarted := make(chan struct{})
	fd := &statusPagerHost{
		fixture: &fixture{issues: []p.Issue{{ID: "d1", Title: "work", Body: "goal"}}, base: seed.base},
		onOpen: func(ctx context.Context) {
			close(demoStarted)
			select {
			case <-zetaStarted:
			case <-ctx.Done():
			}
		},
	}
	fz := &statusPagerHost{
		fixture: &fixture{issues: []p.Issue{{ID: "z1", Title: "work", Body: "goal"}, {ID: "z2", Title: "work", Body: "goal"}}, base: seed.base},
		onOpen: func(ctx context.Context) {
			close(zetaStarted)
			select {
			case <-demoStarted:
			case <-ctx.Done():
			}
		},
	}
	s, err := New(t.TempDir(), []p.Project{demo, zeta}, map[string]p.Host{"demo": fd, "zeta": fz}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r := httptest.NewRequest("GET", "/api/status?project_tasks=1", nil).WithContext(reqCtx)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var v statusView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	assertTasksRow(t, v, "demo", 0, 1)
	assertTasksRow(t, v, "zeta", 0, 2)
}
