package team

import (
	"errors"
	"testing"
)

// TestWorkerResultRound pins the round-binding rule for worker results: only
// a completed, error-free result of the member's current delegation round is
// integrable, and any worker still active with unintegrable or unintegrated
// work keeps the run outstanding.
func TestWorkerResultRound(t *testing.T) {
	t.Parallel()
	newTeam := func() *team {
		return &team{
			members: map[string]*member{"w": {id: "w", role: "worker", deleg: 2}},
			res:     map[string]*workResult{"w": {id: "w", deleg: 1, summary: "verified"}},
			order:   []string{"w"},
		}
	}

	// A stale result from an earlier round is not integrable and the
	// worker's current round keeps the run outstanding. The old result
	// stays recorded.
	tm := newTeam()
	if got := tm.result("w"); got != nil {
		t.Fatalf("stale round result integrable: %+v", got)
	}
	if !tm.outstanding() {
		t.Fatal("stale round result must leave the run outstanding")
	}
	if r := tm.res["w"]; r == nil || r.summary != "verified" || r.deleg != 1 {
		t.Fatalf("old result lost: %+v", r)
	}

	// A failed result of the current round is not integrable either.
	tm = newTeam()
	tm.res["w"] = &workResult{id: "w", deleg: 2, err: errors.New("boom")}
	if got := tm.result("w"); got != nil {
		t.Fatalf("failed result integrable: %+v", got)
	}
	if tm.outstanding() {
		t.Fatal("a terminal failure alone must not block the healthy subset")
	}
	tm.inbox = map[string][]msg{"w": {{From: "lead", item: "follow/1", Text: "new instruction"}}}
	if !tm.outstanding() {
		t.Fatal("uncovered follow-up was ignored after failure")
	}
	tm.inbox["w"] = []msg{{From: "system", Text: "notice"}}
	if tm.outstanding() {
		t.Fatal("a notification must not block delivery")
	}
	tm.res["w"].err = errUnconfirmedDone
	if !tm.outstanding() {
		t.Fatal("an unconfirmed handoff must be reconciled")
	}

	// A completed current-round result with no commits is integrable and
	// does not keep the run outstanding.
	tm = newTeam()
	tm.res["w"] = &workResult{id: "w", deleg: 2, summary: "done"}
	if got := tm.result("w"); got == nil || got.deleg != 2 {
		t.Fatalf("current-round result not integrable: %+v", got)
	}
	if tm.outstanding() {
		t.Fatal("commit-free completed current round must not be outstanding")
	}

	// Unintegrated commits keep the run outstanding.
	tm = newTeam()
	tm.res["w"] = &workResult{id: "w", deleg: 2, commits: []string{"abc"}}
	if !tm.outstanding() {
		t.Fatal("unintegrated commits must keep the run outstanding")
	}

	// A stopped worker with no result at all is not outstanding.
	tm = newTeam()
	tm.members["w"].stopped = true
	delete(tm.res, "w")
	if tm.outstanding() {
		t.Fatal("stopped worker without a result must not be outstanding")
	}
}
