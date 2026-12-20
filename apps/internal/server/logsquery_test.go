package server

import (
	"fmt"
	"slices"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// logsQueryEvents records one issue's mixed history through the archive:
// the current run's events carry the claim-derived marker, one event is
// legacy (no marker), and the clocks are fixed so since and limit have
// exact boundaries.
func logsQueryEvents(t *testing.T, s *Server, claim string) (t0, t1, t2, t3 time.Time) {
	t.Helper()
	session := p.RunSession(claim)
	t0 = time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	t1 = t0.Add(time.Second)
	t2 = t0.Add(2 * time.Second)
	t3 = t0.Add(3 * time.Second)
	log := func(at time.Time, e p.Event) {
		e.Time = at.UTC().Format(time.RFC3339Nano)
		if err := s.Log(t.Context(), claim, e); err != nil {
			t.Fatal(err)
		}
	}
	log(t0, p.Event{ID: "a", Agent: "dev", Role: "worker", Kind: "command", Session: session})
	log(t1, p.Event{ID: "b", Agent: "lead", Role: "lead", Kind: "model_in", Session: session})
	log(t2, p.Event{ID: "c", Agent: "dev", Role: "worker", Kind: "command"}) // legacy: no marker
	log(t3, p.Event{ID: "d", Agent: "review", Role: "reviewer", Kind: "note", Session: session})
	return t0, t1, t2, t3
}

// archived maps one event's submitted ID to the ID the Server files it
// under: every archived event is re-keyed to hash(claim, id).
func archived(claim, id string) string { return hash(claim, id) }

func queryIDs(t *testing.T, got []p.Event, want ...string) {
	t.Helper()
	ids := make([]string, 0, len(got))
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("query returned %v, want %v", ids, want)
	}
}

// TestLogsQueryFilters: the archive read serves the one shared filter —
// exact kind/agent/session matches, since inclusive, limit keeping the
// newest entries in ascending order — while the plain Logs read keeps its
// unfiltered behavior for every existing caller.
func TestLogsQueryFilters(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	t0, _, _, _ := logsQueryEvents(t, s, j.Claim)
	claim := j.Claim

	all, err := s.Logs(t.Context(), pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	queryIDs(t, all, archived(claim, "a"), archived(claim, "b"), archived(claim, "c"), archived(claim, "d")) // plain read unchanged, time-ascending

	project, issue := pr.Name, j.Issue.ID
	q := func(f p.LogQuery) []p.Event {
		f.Project, f.Issue = project, issue
		es, err := s.LogsQuery(t.Context(), f)
		if err != nil {
			t.Fatal(err)
		}
		return es
	}
	allIDs := []string{archived(claim, "a"), archived(claim, "b"), archived(claim, "c"), archived(claim, "d")}
	queryIDs(t, q(p.LogQuery{}), allIDs...)
	queryIDs(t, q(p.LogQuery{Kind: "command"}), allIDs[0], allIDs[2])
	queryIDs(t, q(p.LogQuery{Agent: "dev"}), allIDs[0], allIDs[2])
	queryIDs(t, q(p.LogQuery{Session: p.RunSession(j.Claim)}), allIDs[0], allIDs[1], allIDs[3])
	queryIDs(t, q(p.LogQuery{Since: t0}), allIDs...)                          // boundary inclusive
	queryIDs(t, q(p.LogQuery{Since: t0.Add(time.Nanosecond)}), allIDs[1:]...) // one nanosecond past it
	queryIDs(t, q(p.LogQuery{Limit: 2}), allIDs[2:]...)                       // newest two, ascending
	queryIDs(t, q(p.LogQuery{Limit: 1}), allIDs[3])
	queryIDs(t, q(p.LogQuery{Limit: 0}), allIDs...)                  // zero is unlimited
	queryIDs(t, q(p.LogQuery{Kind: "command", Limit: 1}), allIDs[2]) // combined: newest matching
	queryIDs(t, q(p.LogQuery{Kind: "command", Session: p.RunSession(j.Claim)}), allIDs[0])
	queryIDs(t, q(p.LogQuery{Profile: "unset"})) // no recorded profile matches
}

// TestLogsQueryScopes: the query honors the same project/issue scoping as
// the plain read — an unknown project is an error, a whole-project query
// returns every visible event, and a foreign issue matches nothing.
func TestLogsQueryScopes(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	logsQueryEvents(t, s, j.Claim)

	if _, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "nope", Issue: j.Issue.ID}); err == nil {
		t.Fatal("an unknown project must fail the query")
	}
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: pr.Name})
	if err != nil {
		t.Fatal(err)
	}
	claim := j.Claim
	queryIDs(t, es, archived(claim, "a"), archived(claim, "b"), archived(claim, "c"), archived(claim, "d"))
	es, err = s.LogsQuery(t.Context(), p.LogQuery{Project: pr.Name, Issue: "other-issue"})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 0 {
		t.Fatalf("a foreign issue matches nothing, got %v", es)
	}
}

// TestLogsQueryLimitWindows: a positive limit keeps exactly the newest N
// matching events in ascending order even when the scan crosses several
// window compactions, archived clocks that disagree with filename order
// never reorder the answer, and a limit of zero stays the full ascending
// read every existing caller makes.
func TestLogsQueryLimitWindows(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	claim, session := j.Claim, p.RunSession(j.Claim)
	// Nine matching events whose clocks run opposite to their submission
	// order: the newest-N window must survive shuffled arrival.
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	for i, off := range []int{7, 2, 9, 4, 1, 8, 3, 6, 5} {
		e := p.Event{ID: fmt.Sprintf("e%d", i), Agent: "dev", Role: "worker", Kind: "command", Session: session}
		e.Time = base.Add(time.Duration(off) * time.Second).UTC().Format(time.RFC3339Nano)
		if err := s.Log(t.Context(), claim, e); err != nil {
			t.Fatal(err)
		}
	}
	project, issue := pr.Name, j.Issue.ID
	query := func(limit int) []p.Event {
		es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: project, Issue: issue, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		return es
	}
	at := func(e p.Event) time.Time {
		out, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	wantClocks := func(es []p.Event, offs ...int) {
		t.Helper()
		if len(es) != len(offs) {
			t.Fatalf("got %d events, want %d (%v)", len(es), len(offs), offs)
		}
		prev := time.Time{}
		for i, e := range es {
			gotAt := at(e)
			if !gotAt.After(prev) {
				t.Fatalf("answer must ascend at position %d: %s after %s", i, gotAt, prev)
			}
			prev = gotAt
			want := base.Add(time.Duration(offs[i]) * time.Second)
			if !gotAt.Equal(want) {
				t.Fatalf("position %d: got %s, want %s", i, gotAt, want)
			}
		}
	}
	all := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
	wantClocks(query(0), all...)     // zero is the unlimited read
	wantClocks(query(9), all...)     // a limit equal to the length keeps all
	wantClocks(query(5), all[4:]...) // newest five across one compaction
	wantClocks(query(2), all[7:]...) // newest two across several compactions
	wantClocks(query(1), all[8])
	wantClocks(query(99), all...)                     // a limit over the length keeps all
	plain, err := s.Logs(t.Context(), project, issue) // the convenience read keeps its behavior
	if err != nil {
		t.Fatal(err)
	}
	wantClocks(plain, all...)
}
