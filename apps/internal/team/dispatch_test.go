package team

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func jsonRaw(s string) json.RawMessage { return json.RawMessage(s) }

// TestAssignReceiptReplay pins the cv_assign receipt contract: the accepted
// handoff binds the pre-allocated request event ID, the receipt states the
// dispatch is only recorded, a replayed request returns the same receipt
// without a second dispatch, another request number in the same session is
// refused, and a fresh session reusing the number dispatches again.
func TestAssignReceiptReplay(t *testing.T) {
	tm, sink, _ := journalTeam(t)
	lead := &member{id: "lead", role: "lead"}
	s := newSession(t.Context(), tm, lead, false)
	args := jsonRaw(`{"assignments":[{"id":"w1","task":"x"}]}`)

	r := s.call("42", "cv_assign", args)
	if r.IsError {
		t.Fatalf("cv_assign failed: %v", r.Content[0]["text"])
	}
	text := r.Content[0]["text"]
	if s.next.assignID == "" || !strings.Contains(text, s.next.assignID) {
		t.Fatalf("receipt %q must carry the assigned request ID %q", text, s.next.assignID)
	}
	if !strings.Contains(text, "not dispatched") {
		t.Fatalf("receipt %q must state the item is not dispatched yet", text)
	}

	r2 := s.call("42", "cv_assign", args)
	if got := r2.Content[0]["text"]; r2.IsError || got != text {
		t.Fatalf("replay must return the identical receipt, got %q vs %q", got, text)
	}
	calls := eventsOfKind(t, sink, "tool_call")
	if len(calls) != 1 || calls[0].ID != s.next.assignID {
		t.Fatalf("want one tool_call bound to %q, got %d events", s.next.assignID, len(calls))
	}

	if r3 := s.call("43", "cv_assign", args); !r3.IsError {
		t.Fatalf("a different request number in the same session must be refused")
	}

	s2 := newSession(t.Context(), tm, lead, false)
	r4 := s2.call("42", "cv_assign", args)
	if r4.IsError {
		t.Fatalf("cross-session same-number request failed: %v", r4.Content[0]["text"])
	}
	if s2.next.assignID == "" || s2.next.assignID == s.next.assignID {
		t.Fatalf("cross-session request must bind its own event ID, got %q", s2.next.assignID)
	}
}

// TestAssignBatchItems pins per-item accounting in t.assign: every rejection
// names its item and the original reason, the busy member's new item is
// queued in its inbox for a follow-up round instead of being dispatched, and
// the older done is reported under its own old item.
func TestAssignBatchItems(t *testing.T) {
	tm, sink, _ := journalTeam(t)
	tm.members["w1"] = &member{id: "w1", role: "worker", deleg: 2, item: "old/1", stop: func() {}}
	tm.busy = map[string]bool{"w1": true}
	tm.active = 1
	tm.res = map[string]*workResult{}
	err := tm.assign(t.Context(), operation{Action: "assign", assignID: "new", Assignments: []assignment{
		{ID: "bad!", Task: "x"}, {ID: "w1", Task: "new"}, {ID: "w2", Task: "x"}, {ID: "w2", Task: "x"}, {ID: "api", Task: "x"},
	}})
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	// Same-executor follow-up: finishWorker consumes the queued Lead input,
	// keeps w1 busy at one active round and moves it to round 3 on item new/2.
	if !tm.finishWorker(t.Context(), &workResult{id: "w1", deleg: 2, item: "old/1", summary: "ok"}) {
		t.Fatalf("finishWorker must keep w1 running for the queued item")
	}
	if !tm.busy["w1"] || tm.active != 1 {
		t.Fatalf("w1 must stay busy with one active round, busy=%v active=%d", tm.busy["w1"], tm.active)
	}
	if tm.members["w1"].deleg != 3 || tm.members["w1"].item != "new/2" {
		t.Fatalf("w1 must advance to round 3 on item new/2, got deleg=%d item=%q", tm.members["w1"].deleg, tm.members["w1"].item)
	}
	if len(tm.inbox["w1"]) != 1 || tm.inbox["w1"][0].item != "new/2" {
		t.Fatalf("w1 inbox must keep the queued item new/2, got %+v", tm.inbox["w1"])
	}

	var join []string
	for _, e := range eventsOfKind(t, sink, "note") {
		join = append(join, e.Text)
	}
	all := strings.Join(join, "\n")
	for _, want := range []string{
		"item new/1: rejected worker id \"bad!\": reserved or unsafe",
		"item new/2 queued for w1 (active round 2); pending confirmation",
		"item new/3: rejected worker id \"w2\": duplicate within batch",
		"item new/4: rejected worker id \"w2\": duplicate within batch",
		"worker api failed: worktree", "(item new/5, round 1)",
		"worker w1 done: ok", "(item old/1, round 2)",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing note %q, got:\n%s", want, all)
		}
	}
}

// TestDispatchWorkerStarted runs one real assignment end to end: the worker
// start record carries the request event ID as its batch item, and the
// Lead's next prompt names the worker's item, round and done result.
func TestDispatchWorkerStarted(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do it"}]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"verified"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", "", []string{
		`{"name":"cv_done","arguments":{"summary":"ok"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{"true"})
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/dispatch-started"
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if _, err := Run(ctx, job, models, dir, sink); err != nil {
		t.Fatalf("run failed: %v\n%s", err, eventTail(t, sink, 40))
	}

	var item string
	assigns, starts := eventsOfKind(t, sink, "assign"), eventsOfKind(t, sink, "worker_started")
	if len(assigns) != 1 || assigns[0].To != "w1" || assigns[0].Delegation != 1 {
		t.Fatalf("want one assign event to w1 at delegation 1, got %+v", assigns)
	}
	calls := eventsOfKind(t, sink, "tool_call")
	for _, e := range calls {
		if e.To == "cv_assign" {
			item = e.ID + "/1"
		}
	}
	if len(starts) != 1 || starts[0].Agent != "w1" || starts[0].Delegation != 1 || starts[0].Text != item {
		t.Fatalf("want one worker_started for w1 at item %q, got %+v", item, starts)
	}
	in := readMemberInput(t, lead[0]+".lines.in-2.md")
	if !strings.Contains(in, item) || !strings.Contains(in, "round 1") || !strings.Contains(in, "done") {
		t.Fatalf("lead input must name item %q, round and done result:\n%s", item, in)
	}
}
