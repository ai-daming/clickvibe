package server

// Issue #1188 determinism follow-up acceptance, served and fetched through
// a real local HTTP server (httptest.NewServer, real net/http requests with
// basic auth) instead of in-process Recorder calls. Three properties are
// pinned here:
//
//   - one projection, one read: per refresh every candidate's native
//     blocker read happens once and every dependency reference's Get once,
//     reused by both columns — never the two independent traversals that
//     re-read the same candidate — with no caching between refreshes, and
//     a fact that changes between refreshes re-reads once and moves both
//     columns.
//   - fail-then-open on the declared-dependency source: a failed Get on an
//     earlier reference no longer masks a later reference's confirmed open
//     prerequisite into a false unknown; available keeps its existing
//     unknown-on-read-failure semantics, and Claim's own strict resolution
//     is untouched.
//   - a plain recorded note without dependency references (displayItemFor's
//     blocked branch covers notes with no waitingFor too) is candidacy
//     only: with no confirmed open prerequisite it counts in neither
//     column; with one it counts as waiting.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// httpStatusServer serves the overview behind a real local HTTP server.
func httpStatusServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(s.Handler("private", "admin", "pass", &deskProbe{}))
	t.Cleanup(ts.Close)
	return ts
}

// httpStatusGet performs a real authenticated GET against the served
// overview and decodes the response body.
func httpStatusGet(t *testing.T, ts *httptest.Server, query string) ([]byte, statusView) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/status"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "pass")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status%s: HTTP %d: %s", query, resp.StatusCode, body)
	}
	var v statusView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	return body, v
}

// countReadHost counts every native blocker read and every dependency Get
// the overview performs, per issue identity, so the single-pass projection
// can be pinned to exactly one read per fact per refresh.
type countReadHost struct {
	*blockerHost
	mu       sync.Mutex
	blockers map[string]int
	gets     map[string]int
}

func newCountReadHost(base *blockerHost) *countReadHost {
	return &countReadHost{blockerHost: base, blockers: map[string]int{}, gets: map[string]int{}}
}

func (h *countReadHost) Blockers(ctx context.Context, id string) ([]string, error) {
	h.mu.Lock()
	h.blockers[id]++
	h.mu.Unlock()
	return h.blockerHost.Blockers(ctx, id)
}

func (h *countReadHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.mu.Lock()
	h.gets[id]++
	h.mu.Unlock()
	return h.fixture.Get(ctx, id)
}

func (h *countReadHost) counts() (map[string]int, map[string]int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := make(map[string]int, len(h.blockers))
	for k, v := range h.blockers {
		b[k] = v
	}
	g := make(map[string]int, len(h.gets))
	for k, v := range h.gets {
		g[k] = v
	}
	return b, g
}

// TestStatusProjectTasksSingleReadPerRefresh pins the single-pass
// projection: per refresh each candidate's native blocker read happens
// exactly once and each dependency reference's Get exactly once, whichever
// column consumes the fact; nothing is cached between refreshes; and a
// fact that changes between refreshes (a native blocker released, a
// prerequisite closed) is re-read once and moves both columns.
func TestStatusProjectTasksSingleReadPerRefresh(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("a1"), plainIssue("a2"), plainIssue("a3"), plainIssue("a4"), plainIssue("a9")}
	s, fd, fg, _, _ := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	base := &blockerHost{fixture: fd, open: map[string][]string{"a1": {"#a9"}}}
	ch := newCountReadHost(base)
	s.hosts["demo"] = ch
	cg := newCountReadHost(&blockerHost{fixture: fg, open: map[string][]string{}})
	s.hosts["gamma"] = cg
	fd.mu.Lock()
	for i := range fd.issues {
		switch fd.issues[i].ID {
		case "a2":
			fd.issues[i].Dependencies = []string{"gamma#z1"}
		case "a3": // the note's references alone are history; the declared fact confirms
			fd.issues[i].Dependencies = []string{"#a9"}
		}
	}
	fd.mu.Unlock()
	// a3 carries a recorded dependency wait; a9 is the open prerequisite
	// itself, never a candidate.
	s.setBlockedWait(s.projects["demo"], "a3", "等待依赖 demo#a9", []string{"demo#a9"})
	ts := httpStatusServer(t, s)

	// a1 waits on its native blocker, a2 on the cross-project dependency,
	// a3 on its confirmed prerequisite; only a4 is claimable.
	_, v := httpStatusGet(t, ts, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 2, 3) // a4 and the open prerequisite a9 are claimable
	assertDepsRow(t, v, "gamma", 0, 1, 0)
	b, _ := ch.counts()
	_, g := cg.counts()
	for _, id := range []string{"a1", "a2", "a3", "a4"} {
		if b[id] != 1 {
			t.Fatalf("refresh 1: candidate %s must be native-read exactly once, got %d (%+v)", id, b[id], b)
		}
	}
	if b["a9"] != 1 {
		t.Fatalf("refresh 1: the claimable a9 is itself an available candidate read once, native reads %+v", b)
	}
	if g["z1"] != 1 {
		t.Fatalf("refresh 1: dependency z1 must be read exactly once, got %d (%+v)", g["z1"], g)
	}
	if cgBlockers, _ := cg.counts(); cgBlockers["z1"] != 1 {
		t.Fatalf("refresh 1: gamma's claimable z1 read once natively, got %+v", cgBlockers)
	}

	// The second refresh re-reads every live fact — no caching — still
	// exactly once per fact, and both columns read the same numbers.
	_, v = httpStatusGet(t, ts, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 2, 3)
	b, _ = ch.counts()
	_, g = cg.counts()
	for _, id := range []string{"a1", "a2", "a3", "a4"} {
		if b[id] != 2 {
			t.Fatalf("refresh 2: candidate %s must be native-read exactly once per refresh, got %d (%+v)", id, b[id], b)
		}
	}
	if g["z1"] != 2 {
		t.Fatalf("refresh 2: dependency z1 must be read exactly once per refresh, got %d (%+v)", g["z1"], g)
	}

	// Facts change between refreshes: a1's native blocker is released and
	// gamma's z1 closes. The next refresh re-reads the changed facts once
	// and both columns move together: a1 and a2 become claimable, a3 keeps
	// waiting on a9.
	base.open["a1"] = nil
	fg.mu.Lock()
	for i := range fg.issues {
		if fg.issues[i].ID == "z1" {
			fg.issues[i].Closed = true
		}
	}
	fg.mu.Unlock()
	_, v = httpStatusGet(t, ts, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 4, 1) // a1, a2, a4 and a9 claimable; a3 keeps waiting
	assertDepsRow(t, v, "gamma", 0, 0, 0)
	b, _ = ch.counts()
	_, g = cg.counts()
	if b["a1"] != 3 {
		t.Fatalf("refresh 3: a1 must be native-read once per refresh, got %d (%+v)", b["a1"], b)
	}
	if g["z1"] != 3 {
		t.Fatalf("refresh 3: z1 must be re-read after the change, got %d (%+v)", g["z1"], g)
	}
}

// TestStatusProjectTasksDependencyFailThenOpen pins the fail-then-open
// resolution on the read-only overview side: a dependency Get that fails on
// an earlier reference no longer masks a later reference's confirmed open
// prerequisite into a false unknown — the wait is decided by the
// confirmation, the waiting column stays determinate and available keeps
// its existing unknown-on-read-failure semantics. When the confirming
// prerequisite closes, no source confirms any more and the waiting column
// is genuinely unknown; recovery restores the accurate numbers. Claim's
// own strict resolution refuses exactly as before.
func TestStatusProjectTasksDependencyFailThenOpen(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("d1")}
	s, fd, fg, _, _ := depsServer(t, issues, []p.Issue{plainIssue("z1"), plainIssue("z2")})
	fz := &depGetFailHost{fixture: fg, failID: "z1"}
	s.hosts["gamma"] = fz
	fd.mu.Lock()
	fd.issues[0].Dependencies = []string{"gamma#z1", "gamma#z2"} // the failing Get comes first
	fd.mu.Unlock()
	ts := httpStatusServer(t, s)

	// z1's read fails, but z2 confirms the open prerequisite: the wait is
	// decided, the failed source cannot mask it.
	fz.fail.Store(true)
	w, v := httpStatusGet(t, ts, "?project_tasks=1")
	row := rowOf(t, v, "demo")
	if row.WaitingDependencies == nil || *row.WaitingDependencies != 1 || row.WaitingDependenciesError != nil {
		t.Fatalf("a later confirmed prerequisite must decide the wait despite the earlier failed Get: %+v", row)
	}
	if row.Available != nil || row.AvailableError == nil {
		t.Fatalf("available keeps its unknown-on-read-failure semantics: %+v", row)
	}
	assertDepsRow(t, v, "gamma", 0, 2, 0) // gamma's own row is unaffected by demo's read

	// The confirming prerequisite closes: no source confirms any more, so
	// the waiting column is genuinely unknown — omitted with one bounded
	// redacted diagnostic line, the raw cause never on the wire.
	fg.mu.Lock()
	for i := range fg.issues {
		if fg.issues[i].ID == "z2" {
			fg.issues[i].Closed = true
		}
	}
	fg.mu.Unlock()
	w, v = httpStatusGet(t, ts, "?project_tasks=1")
	row = rowOf(t, v, "demo")
	if row.WaitingDependencies != nil || row.WaitingDependenciesError == nil {
		t.Fatalf("with no confirming source the wait must be unknown with a diagnostic: %+v", row)
	}
	if !strings.Contains(*row.WaitingDependenciesError, "等待依赖统计读取失败") ||
		!strings.Contains(*row.WaitingDependenciesError, "[redacted]") ||
		strings.Contains(*row.WaitingDependenciesError, "\n") {
		t.Fatalf("the diagnostic must be one bounded redacted line: %q", *row.WaitingDependenciesError)
	}
	if strings.Contains(string(w), "ghp_depfailed") {
		t.Fatalf("the raw cause must never reach the wire: %s", w)
	}

	// Recovery: the failed read heals and the still-open z1 decides the
	// wait again — accurate numbers, no diagnostics anywhere.
	fz.fail.Store(false)
	w, v = httpStatusGet(t, ts, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 0, 1)
	assertDepsRow(t, v, "gamma", 0, 1, 0)
	if strings.Contains(string(w), "waiting_dependencies_error") || strings.Contains(string(w), "available_error") {
		t.Fatalf("a recovered read must drop every diagnostic: %s", w)
	}

	// Claim keeps its own strict resolution: the same unreadable first
	// reference still refuses a claim attempt exactly as before — the
	// read-only tolerance never relaxed the claim-side check.
	fz.fail.Store(true)
	if err := s.eligible(t.Context(), s.projects["demo"], fd.issues[0]); err == nil || !strings.Contains(err.Error(), "gamma#z1") {
		t.Fatalf("claim-side eligibility must keep the strict dependency refusal, got %v", err)
	}
}

// TestStatusProjectTasksPlainNoteIsCandidateNotVerdict clarifies the
// displayItemFor blocked shape the counting reuses: a recorded note without
// dependency references (no waitingFor) renders blocked too, so it enters
// the waiting candidacy — but candidacy is never the verdict. With no open
// prerequisite the confirmed reads count it in neither column; with a
// confirmed open prerequisite the confirmed fact counts it as waiting.
func TestStatusProjectTasksPlainNoteIsCandidateNotVerdict(t *testing.T) {
	t.Parallel()
	issues := []p.Issue{plainIssue("n1"), plainIssue("n2")}
	s, fd, _, _, _ := depsServer(t, issues, []p.Issue{plainIssue("z1")})
	// A plain wait note carries no waitingFor references (setWait, not
	// setBlockedWait): the display reads blocked without naming a wait.
	s.setWait("demo", "n1", "环境等待恢复，暂不领取")
	ts := httpStatusServer(t, s)

	_, v := httpStatusGet(t, ts, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 1, 0) // only n2 is claimable; the noted n1 counts nowhere
	assertDepsRow(t, v, "gamma", 0, 1, 0)

	// The same noted issue now declares an open prerequisite: the
	// confirmation decides, the note only made it a candidate.
	fd.mu.Lock()
	fd.issues[0].Dependencies = []string{"#n2"}
	fd.mu.Unlock()
	_, v = httpStatusGet(t, ts, "?project_tasks=1")
	assertDepsRow(t, v, "demo", 0, 1, 1)
}
