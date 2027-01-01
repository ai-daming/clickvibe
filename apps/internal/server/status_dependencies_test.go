package server

// Issue #1188 acceptance: the per-project waiting_dependencies count of
// the opt-in project_tasks row. One five-issue dependency chain reads
// running 1 / available 0 / waiting 4 both before any claim attempt and
// once rejected-claim wait records exist; native blockers, declared
// dependencies and cross-project prerequisites all count, deduplicated,
// into the waiting issue's own project; closed prerequisites release the
// wait; every non-dependency wait cause stays out; a failed source read
// leaves only the genuinely undecidable count unknown with a bounded,
// redacted reason and recovers; plain /api/status keeps the old envelope.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// lastBody re-fetches the opt-in overview and returns the raw wire body.
func lastBody(t *testing.T, h http.Handler) string {
	r := httptest.NewRequest("GET", "/api/status?project_tasks=1", nil)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// depsServer builds a two-project overview server (demo < gamma) with the
// given issue lists, so dependency scenarios stay small and countable.
func depsServer(t *testing.T, demoIssues, gammaIssues []p.Issue) (*Server, *fixture, *fixture, http.Handler, *fakeClock) {
	t.Helper()
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	gamma := p.Project{Name: "gamma", Kind: "local", Path: testRepo(t), Base: "main"}
	fd := &fixture{issues: demoIssues, base: seed.base}
	fg := &fixture{issues: gammaIssues, base: seed.base}
	s, err := New(t.TempDir(), []p.Project{demo, gamma}, map[string]p.Host{"demo": fd, "gamma": fg}, true)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now
	return s, fd, fg, s.Handler("private", "admin", "pass", &deskProbe{}), clock
}

func plainIssue(id string) p.Issue {
	return p.Issue{ID: id, Title: "work " + id, Body: "goal"}
}

// rowOf returns one project's project_tasks row.
func rowOf(t *testing.T, v statusView, project string) projectTaskSummaryView {
	t.Helper()
	for _, row := range derefTasks(v.ProjectTasks) {
		if row.Project == project {
			return row
		}
	}
	t.Fatalf("no project_tasks row for %s: %+v", project, derefTasks(v.ProjectTasks))
	return projectTaskSummaryView{}
}

// assertDepsRow pins running / available / waiting for one project and
// refuses an error diagnostic on a healthy read.
func assertDepsRow(t *testing.T, v statusView, project string, running, available, waiting int) {
	t.Helper()
	row := rowOf(t, v, project)
	if row.Running != running || row.Available == nil || *row.Available != available {
		t.Fatalf("project %s = running %d available %+v, want %d/%d", project, row.Running, row.Available, running, available)
	}
	if row.WaitingDependencies == nil || *row.WaitingDependencies != waiting {
		t.Fatalf("project %s waiting_dependencies %+v, want %d", project, row.WaitingDependencies, waiting)
	}
	if row.WaitingDependenciesError != nil {
		t.Fatalf("project %s must not carry a waiting_dependencies_error on a healthy read: %s", project, *row.WaitingDependenciesError)
	}
}

// TestStatusProjectTasksDependencyChain pins the Issue's headline shape:
// five sequentially dependent open issues, the first running, the other
// four only waiting on their prerequisite — 1 / 0 / 4. The count works
// both before any claim attempt and once rejected-claim wait records
// exist, and a wait record alone is never a current fact: when the
// prerequisite closes the recorded waiter is released, and a record on an
// issue whose prerequisites are all closed never counts.
func TestStatusProjectTasksDependencyChain(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("d1"), plainIssue("d2"), plainIssue("d3"), plainIssue("d4"), plainIssue("d5")}
	s, fd, _, h, clock := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	fd.mu.Lock()
	for _, pair := range [][2]string{{"d2", "d1"}, {"d3", "d2"}, {"d4", "d3"}, {"d5", "d4"}} {
		for i := range fd.issues {
			if fd.issues[i].ID == pair[0] {
				fd.issues[i].Dependencies = []string{"#" + pair[1]}
			}
		}
	}
	fd.mu.Unlock()

	// The first issue of the chain is executing; nothing is claimable.
	live := clock.Now().Add(time.Minute)
	addLease(s, clock, "c1", "demo", "d1", live)

	// Before any claim attempt: 1 / 0 / 4, gamma untouched.
	_, v := tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 1, 0, 4)
	assertDepsRow(t, v, "gamma", 0, 1, 0)

	// A rejected claim leaves wait records behind; the same shape counts,
	// because the records are re-confirmed against current facts.
	pr := s.projects["demo"]
	for _, id := range []string{"d2", "d3", "d4", "d5"} {
		s.setBlockedWait(pr, id, "等待依赖 demo#d1", []string{"demo#d1"})
	}
	_, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 1, 0, 4)

	// A record is not a fact: a note on an issue with no open prerequisite
	// must not count it as waiting on dependencies.
	s.setBlockedWait(pr, "d1", "等待依赖 demo#zz", []string{"demo#zz"})
	_, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 1, 0, 4)

	// The prerequisite closes: d2's stale record says waiting, but the
	// current facts say otherwise — the waiting count drops to the still-
	// confirmed d3..d5. The stale note keeps d2's existing display blocked
	// (records clear only on the next claim attempt), so available stays 0.
	fd.mu.Lock()
	for i := range fd.issues {
		if fd.issues[i].ID == "d1" {
			fd.issues[i].Closed = true
		}
	}
	fd.mu.Unlock()
	_, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 1, 0, 3)
	body := lastBody(t, h)
	if strings.Contains(body, `"waiting_dependencies_error"`) {
		t.Fatalf("a healthy read must not carry waiting_dependencies_error: %s", body)
	}

	// The whole chain resolves: no open prerequisite is left, so nothing
	// counts as waiting on dependencies — an explicit 0 stays on the wire.
	fd.mu.Lock()
	for i := range fd.issues {
		if fd.issues[i].ID == "d2" || fd.issues[i].ID == "d3" || fd.issues[i].ID == "d4" {
			fd.issues[i].Closed = true
		}
	}
	fd.mu.Unlock()
	_, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 1, 0, 0)
	if !strings.Contains(lastBody(t, h), `"waiting_dependencies":0`) {
		t.Fatalf("no dependency wait must stay an explicit zero on the wire: %s", lastBody(t, h))
	}
}

// TestStatusProjectTasksDependencySourcesAndDedupe pins the two sources
// and the dedupe rule: a GitHub-native open blocker and a declared
// dependency each count the issue once, a cross-project prerequisite
// counts into the waiting issue's own project, and every duplicate shape
// (native repeated, native + declared, declared + body line) collapses to
// one count per issue.
func TestStatusProjectTasksDependencySourcesAndDedupe(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("d1"), plainIssue("d2"), plainIssue("d3"), plainIssue("d4"), plainIssue("d5")}
	_, fd, fg, h, _ := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	fd.mu.Lock()
	for i := range fd.issues {
		switch fd.issues[i].ID {
		case "d1": // native blocker only
			fd.issues[i].OpenBlockers = []string{"#d2"}
		case "d2": // the native-blocked prerequisite itself: no dependency
		case "d3": // cross-project declared dependency
			fd.issues[i].Dependencies = []string{"gamma#z1"}
		case "d4": // every duplicate shape naming one prerequisite
			fd.issues[i].OpenBlockers = []string{"#d5", "demo#d5"}
			fd.issues[i].Dependencies = []string{"#d5"}
			fd.issues[i].Body = "goal\nDepends-on: #d5\nDepends-on: demo#d5\n"
		}
	}
	fd.mu.Unlock()
	_ = fg

	_, v := tasksGet(h, "?project_tasks=1")
	// d1, d3 and d4 wait — three issues, not six references. The
	// cross-project waiter counts in demo, its own project; gamma's row is
	// untouched with an explicit waiting 0.
	assertDepsRow(t, v, "demo", 0, 2, 3)
	assertDepsRow(t, v, "gamma", 0, 1, 0)

	// The cross-project prerequisite closes: exactly d3 is released.
	fg.mu.Lock()
	for i := range fg.issues {
		if fg.issues[i].ID == "z1" {
			fg.issues[i].Closed = true
		}
	}
	fg.mu.Unlock()
	_, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 3, 2)
	assertDepsRow(t, v, "gamma", 0, 0, 0)
}

// TestStatusProjectTasksDependencyExclusions pins the non-dependency wait
// causes: closed, running, queue re-verification, paused, approval,
// needs-input, a genuine hosted-CI wait and an admission interception
// (draft label) never count, even when the issue also declares an open
// dependency; an issue with no dependency wait stays an explicit 0.
func TestStatusProjectTasksDependencyExclusions(t *testing.T) {
	t.Parallel()
	issues := make([]p.Issue, 0, 9)
	for _, id := range []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9"} {
		issues = append(issues, plainIssue(id))
	}
	s, fd, _, h, clock := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	fd.mu.Lock()
	for i := range fd.issues {
		if fd.issues[i].ID == "d9" {
			continue // d9 is the open prerequisite itself, not a waiter
		}
		fd.issues[i].Dependencies = []string{"#d9"} // every waiter is genuinely blocked
		switch fd.issues[i].ID {
		case "d1":
			fd.issues[i].Closed = true // closed with an open dependency
		case "d6":
			fd.issues[i].Labels = []string{"draft"} // admission interception
		}
	}
	fd.mu.Unlock()

	// d2 runs: a live claim on a dependency-blocked issue stays running.
	addLease(s, clock, "c1", "demo", "d2", clock.Now().Add(time.Minute))

	// Persisted hold and wait states for d3..d8, mirroring the real records.
	now := clock.Now()
	for _, d := range []decision{
		{Seq: 3, Hold: "paused"},
		{Seq: 4, Hold: "approval"},
		{Seq: 5, Wait: &extWait{Kind: "checks", Fault: false, Count: 1, First: now, Next: now.Add(time.Hour), Reason: "CI 检查中"}},
		{Seq: 7, Hold: "queue", Lane: &laneSlot{Stage: laneWait, Issue: "d7"}},
		{Seq: 8, Hold: "needs_input"},
	} {
		id := "d9"
		switch d.Seq {
		case 3:
			id = "d3"
		case 4:
			id = "d4"
		case 5:
			id = "d5"
		case 7:
			id = "d7"
		case 8:
			id = "d8"
		}
		if err := d.save(t.Context(), s.projects["demo"], id); err != nil {
			t.Fatal(err)
		}
	}

	_, v := tasksGet(h, "?project_tasks=1")
	// Only d9 itself is claimable; nothing waits on dependencies: d1 is
	// closed, d2 runs, d3..d8 wait on other causes — none miscounted.
	assertDepsRow(t, v, "demo", 1, 1, 0)
	assertDepsRow(t, v, "gamma", 0, 1, 0)
}

// TestStatusProjectTasksDependencyFailureDeterministic pins the two-source
// determinism: when the native blocker read fails but a declared
// dependency still confirms an open prerequisite, the issue determinately
// counts as waiting (no waiting_dependencies_error), while the available
// count keeps its existing unknown-on-read-failure semantics; when the
// failing read has no other confirming source, the waiting count is
// unknown with a bounded redacted diagnostic and recovers.
func TestStatusProjectTasksDependencyFailureDeterministic(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("d1"), plainIssue("d2"), plainIssue("d3")}
	s, fd, _, h, _ := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	fb := &pickBlockerHost{blockerHost: &blockerHost{fixture: fd, open: map[string][]string{}}, failID: "d1"}
	s.hosts["demo"] = fb
	fd.mu.Lock()
	fd.issues[0].Dependencies = []string{"#d2"} // d2 open: confirmed without the failed source
	fd.mu.Unlock()

	// The native blocker read fails for d1 only: the declared dependency
	// still confirms the wait, so the waiting count stays determinate
	// while available degrades exactly as before (#982).
	fb.fail.Store(true)
	w, v := tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "gamma", 0, 1, 0)
	row := rowOf(t, v, "demo")
	if row.WaitingDependencies == nil || *row.WaitingDependencies != 1 || row.WaitingDependenciesError != nil {
		t.Fatalf("a confirmed dependency wait must count despite the failed native source: %+v", row)
	}
	if row.Available != nil || row.AvailableError == nil {
		t.Fatalf("the available count keeps its unknown-on-failure semantics: %+v", row)
	}

	// No confirming source any more: the waiting count is genuinely
	// undecidable — omitted, with a bounded redacted one-line diagnostic,
	// the raw cause never on the wire, gamma untouched.
	fd.mu.Lock()
	fd.issues[0].Dependencies = nil
	fd.mu.Unlock()
	w, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "gamma", 0, 1, 0)
	row = rowOf(t, v, "demo")
	if row.WaitingDependencies != nil || row.WaitingDependenciesError == nil {
		t.Fatalf("an undecidable wait count must be omitted with a diagnostic: %+v", row)
	}
	if !strings.Contains(*row.WaitingDependenciesError, "等待依赖统计读取失败") ||
		!strings.Contains(*row.WaitingDependenciesError, "[redacted]") ||
		strings.Contains(*row.WaitingDependenciesError, "\n") {
		t.Fatalf("the diagnostic must be one bounded redacted line: %q", *row.WaitingDependenciesError)
	}
	if strings.Contains(w.Body.String(), "ghp_blockfailed") {
		t.Fatalf("the raw cause must never reach the wire: %s", w.Body.String())
	}

	// Recovery: the accurate values come back, the diagnostics drop.
	fb.fail.Store(false)
	w, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 3, 0)
	assertDepsRow(t, v, "gamma", 0, 1, 0)
	if strings.Contains(w.Body.String(), "waiting_dependencies_error") || strings.Contains(w.Body.String(), "available_error") {
		t.Fatalf("a recovered read must drop every diagnostic: %s", w.Body.String())
	}
}

// TestStatusProjectTasksDependencyCrossProjectReadFailure pins the same
// failure discipline on the declared-dependency source: a cross-project
// Get that fails leaves the waiting count unknown with a redacted
// diagnostic, scoped to the waiting project, and recovers.
func TestStatusProjectTasksDependencyCrossProjectReadFailure(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("d1")}
	s, fd, fg, h, _ := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	fz := &depGetFailHost{fixture: fg, failID: "z1"}
	s.hosts["gamma"] = fz
	fd.mu.Lock()
	fd.issues[0].Dependencies = []string{"gamma#z1"}
	fd.mu.Unlock()

	fz.fail.Store(true)
	w, v := tasksGet(h, "?project_tasks=1")
	row := rowOf(t, v, "demo")
	if row.WaitingDependencies != nil || row.WaitingDependenciesError == nil {
		t.Fatalf("an unreadable cross-project dependency must omit the count with a diagnostic: %+v", row)
	}
	if strings.Contains(w.Body.String(), "ghp_depfailed") {
		t.Fatalf("the raw cause must never reach the wire: %s", w.Body.String())
	}

	fz.fail.Store(false)
	_, v = tasksGet(h, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 0, 1)
	assertDepsRow(t, v, "gamma", 0, 1, 0)
}

// TestStatusProjectTasksPlainStatusNoDependencyFields pins the contract:
// plain /api/status carries neither the new fields nor the project_tasks
// key, and the opt-in rows keep every existing field.
func TestStatusProjectTasksPlainStatusNoDependencyFields(t *testing.T) {
	t.Parallel()
	_, _, _, h, _ := depsServer(t, []p.Issue{plainIssue("d1")}, []p.Issue{plainIssue("z1")})

	w, v := tasksGet(h, "")
	body := w.Body.String()
	if v.ProjectTasks != nil || strings.Contains(body, "project_tasks") || strings.Contains(body, "waiting_dependencies") {
		t.Fatalf("plain status must omit project_tasks and waiting_dependencies entirely: %s", body)
	}

	w, v = tasksGet(h, "?project_tasks=1")
	body = w.Body.String()
	if !strings.Contains(body, `"waiting_dependencies":0`) || !strings.Contains(body, `"available":`) {
		t.Fatalf("opt-in rows must keep available and carry the explicit waiting count: %s", body)
	}
	var raw struct {
		ProjectTasks []map[string]any `json:"project_tasks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, row := range raw.ProjectTasks {
		for _, key := range []string{"project", "running", "available", "waiting_dependencies"} {
			if _, ok := row[key]; !ok {
				t.Fatalf("opt-in row missing %q: %+v", key, row)
			}
		}
	}
}
