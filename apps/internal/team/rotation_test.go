package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// leadModelIn returns the Lead's n-th model input (1-based) as recorded in
// the execution log.
func leadModelIn(sink *memSink, n int) (string, bool) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	k := 0
	for _, e := range sink.events {
		if e.Agent == "lead" && e.Kind == "model_in" {
			k++
			if k == n {
				return e.Text, true
			}
		}
	}
	return "", false
}

func modelInOf(sink *memSink, agent string, n int) (string, bool) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	k := 0
	for _, e := range sink.events {
		if e.Agent == agent && e.Kind == "model_in" {
			k++
			if k == n {
				return e.Text, true
			}
		}
	}
	return "", false
}

// TestContextRotatesWhenPromptExceedsBound: with the rotation threshold
// crossed, the Lead's next sessions start clean — the stale chat history
// lines are gone, the rotation note explains it — while every persisted
// fact (issue, spec, adopted result versions) is rebuilt around it, and the
// run keeps delivering right through the rotation.
func TestContextRotatesWhenPromptExceedsBound(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/rotate-size"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}],"spec":"the plan"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	reviewer := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"first round flawed","findings":[{"severity":"blocker","title":"the flaw","detail":"d"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"verified the candidate","findings":[{"id":"F1","severity":"blocker","title":"the flaw","status":"resolved","basis":"reworked and re-verified"}]}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, RotateContextKB: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("the run must deliver right through the rotated sessions, got %q (%s)", res.Status, res.Summary)
	}
	if !sink.hasEvent("context_rotation", "context rotated") {
		t.Fatal("missing context rotation marker")
	}
	// The second Lead session starts rotated.
	if got, ok := leadModelIn(sink, 2); !ok || !strings.Contains(got, "Context rotated") {
		t.Fatalf("the second Lead session must start rotated: ok=%v", ok)
	}
	if got, _ := leadModelIn(sink, 2); strings.Contains(got, "Completed the tool request") {
		t.Fatal("rotated session must not carry earlier chat lines")
	}
	// The persisted facts are rebuilt: spec, issue, and — after the worker's
	// result was integrated — the delivered member result version.
	if got, _ := leadModelIn(sink, 2); !strings.Contains(got, "Spec: the plan") || !strings.Contains(got, "add feature") {
		t.Fatal("the rotated session must still rebuild the persisted facts (spec, issue)")
	}
	third, ok := leadModelIn(sink, 3)
	if !ok {
		t.Fatal("the Lead must run a third session (the review round)")
	}
	if !strings.Contains(third, "Context rotated") {
		t.Fatal("the third session must start rotated too")
	}
	if !strings.Contains(third, "# Integrated work") || !strings.Contains(third, "commits") {
		t.Fatalf("the rotated Lead must still see the delivered member result versions: %s", third)
	}
	if got, ok := leadModelIn(sink, 1); !ok || strings.Contains(got, "Context rotated") {
		t.Fatalf("the first session must not claim rotation: ok=%v", ok)
	}
	// Identity and version facts stay program-bound on delivery.
	if res.Review.Member != "review" || res.Review.Round == 0 || res.Head == "" {
		t.Fatalf("delivery identity and versions must stay bound: %+v", res.Review)
	}
}

// serialFixture is parallelFixture without its own t.Parallel: the
// whole-input test needs two sequential runs (measure, then rotate) inside
// one parallel top-level test.
func serialFixture(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := (&team{dir: dir}).buildCache()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.MkdirTemp(root, "cv-serial-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(bin) })
	return initRepoIn(t, t.TempDir()), bin, dir
}

// TestRotationThresholdCoversWholeInput: the rotation decision sees the
// whole round input — history AND the tail (inbox, candidate diff) — not
// just the part composed before the history. The bound sits above one
// round's full size, so only the next round's inbox tail can cross it; the
// inbox itself is still delivered inside the rotated session.
func TestRotationThresholdCoversWholeInput(t *testing.T) {
	t.Parallel()
	script := func(t *testing.T, bin string) (lead, worker []string) {
		_ = t
		// The worker's reply carries a message far larger than the bound's
		// rounding slack: only when the tail is counted does the Lead's next
		// session rotate.
		big := strings.Repeat("这是评审者发来的一段冗长说明。", 200) // > 8KB
		lead = fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
			`{"name":"cv_talk","arguments":{"to":"dev","message":"how is it going?"}}`,
			`{"name":"cv_needs_input","arguments":{"summary":"stopping here"}}`,
		})
		worker = fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"did it"}}`,
			`{"name":"cv_talk","arguments":{"to":"lead","message":"` + big + `"}}`,
		})
		return lead, worker
	}
	run := func(t *testing.T, rotateKB int) (*memSink, error) {
		repo, bin, dir := serialFixture(t)
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/rotate-whole-input"
		lead, worker := script(t, bin)
		sink := &memSink{repo: repo}
		models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30, RotateContextKB: rotateKB}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := Run(ctx, j, models, dir, sink)
		return sink, err
	}
	// Phase 1: no rotation (the safe default) — measure the Lead's third
	// input, the last one before the reply round lands in its inbox.
	var bound int
	func() {
		sink1, err := run(t, 0)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the run must stop at the sink's designed cancel after the question: %v", err)
		}
		third, ok := leadModelIn(sink1, 3)
		if !ok {
			t.Fatal("the Lead must run a third session before the reply arrives")
		}
		fourth1, ok := leadModelIn(sink1, 4)
		if !ok {
			t.Fatal("the Lead must run a fourth session over the worker's reply")
		}
		if strings.Contains(fourth1, "Context rotated") {
			t.Fatal("phase 1 must not rotate at the safe default bound")
		}
		// The bound = the third input rounded up to whole KBs, plus 2 KB of
		// headroom for the next round's own growth. The next round's history
		// grows by one line (far below the headroom), so only the inbox tail
		// can cross the bound.
		bound = (len(third) + 2*1024 + 1023) / 1024
	}()
	func() {
		sink2, err := run(t, bound)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the run must stop at the sink's designed cancel after the question: %v", err)
		}
		fourth, ok := leadModelIn(sink2, 4)
		if !ok {
			t.Fatal("the Lead must run a fourth session over the worker's reply")
		}
		if !strings.Contains(fourth, "Context rotated") {
			t.Fatalf("the whole-input threshold must rotate the session over the large inbox tail: %s", fourth[:min(400, len(fourth))])
		}
		if !strings.Contains(fourth, "这是评审者发来的一段冗长说明。") {
			t.Fatal("the inbox itself must still be delivered inside the rotated session")
		}
		if strings.Contains(fourth, "Completed the tool request") {
			t.Fatal("the rotated session must not carry earlier chat lines")
		}
	}()
}

// TestLeadContextResetsOnDesignReset: recording a design reset gives every
// member a clean next session — earlier chat lines are dropped, the reset
// note explains the fresh start, and the recorded reset itself is present
// as review history, so the Lead reorganizes from facts, not memory.
func TestLeadContextResetsOnDesignReset(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/rotate-reset"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_talk","arguments":{"to":"review","message":"keeping this round in history"}}`,
		`{"name":"cv_reset","arguments":{"summary":"systematic rework needed","findings":[{"severity":"reset","title":"retry rule broken"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"waiting for direction"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, TimeoutSeconds: 30}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := Run(ctx, j, models, dir, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the run must stop at the sink's designed cancel after the question: %v", err)
	}
	if got, ok := leadModelIn(sink, 2); !ok || !strings.Contains(got, "Completed the tool request") {
		t.Fatalf("the pre-reset session carries its history: ok=%v", ok)
	}
	if got, ok := leadModelIn(sink, 3); !ok || !strings.Contains(got, "Design reset recorded") {
		t.Fatalf("the session after a design reset must start clean with the reset note: ok=%v", ok)
	}
	if got, _ := leadModelIn(sink, 3); strings.Contains(got, "Completed the tool request") {
		t.Fatal("the session after a design reset must not carry earlier chat lines")
	}
	if got, _ := leadModelIn(sink, 3); !strings.Contains(got, "retry rule broken") {
		t.Fatal("the reset stays present as recorded history the Lead organizes around")
	}
}

// TestResetRotatesActiveWorkers: a worker still active across a design
// reset continues its next round from the reset note — not from stale chat
// memory — and identity, task and delivered versions stay in the prompt.
func TestResetRotatesActiveWorkers(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/rotate-worker"
	// File-signal barrier: the final needs_input turn must not cancel the
	// worker's post-reset reply round before that round has started, which
	// is racy when the second talk queues behind a still-finishing first
	// reply. The worker creates a marker at the start of its post-reset reply
	// round; the Lead waits boundedly for that marker before asking the
	// question, so the assertion never relies on an unbounded sleep.
	marker := filepath.Join(bin, "post-reset-reply.started")
	leadPre := fmt.Sprintf(`if [ "$n" = 5 ]; then i=0; while [ ! -e %q ] && [ $i -lt 600 ]; do sleep 0.02; i=$((i+1)); done; test -e %q || exit 18; fi`, marker, marker)
	workerPre := fmt.Sprintf(`echo x > f.txt
if [ "$n" = 3 ]; then : > %q || exit 18; fi`, marker)
	lead := fakeModelIn(t, bin, "lead", leadPre, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_talk","arguments":{"to":"dev","message":"how is it going?"}}`,
		`{"name":"cv_reset","arguments":{"summary":"systematic rework needed","findings":[{"severity":"reset","title":"retry rule broken"}]}}`,
		`{"name":"cv_talk","arguments":{"to":"dev","message":"continue on the rework"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"waiting for direction"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", workerPre, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_talk","arguments":{"to":"lead","message":"first reply, done with the feature"}}`,
		`{"name":"cv_talk","arguments":{"to":"lead","message":"second reply, on the rework now"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := Run(ctx, j, models, dir, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the run must stop at the sink's designed cancel after the question: %v", err)
	}
	if got := countEvents(sink, "context_rotation", "design reset"); got != 2 {
		t.Fatalf("design reset must rotate each of the two members exactly once, got %d", got)
	}
	// The worker must run exactly its initial execution, the pre-reset reply
	// and the post-reset reply: no coalesced or extra round can satisfy both
	// sides of the reset boundary.
	if got := modelTurns(sink, "dev"); got != 3 {
		t.Fatalf("the worker must run exactly three rounds (initial, pre-reset reply, post-reset reply), got %d", got)
	}
	// The worker's first reply round still carries its earlier chat line and
	// predates the reset note.
	first, ok := modelInOf(sink, "dev", 2)
	if !ok || !strings.Contains(first, "Completed the tool request") {
		t.Fatalf("the pre-reset reply round carries the session history: ok=%v", ok)
	}
	if strings.Contains(first, "Design reset recorded") {
		t.Fatal("the pre-reset reply round must precede the design reset")
	}
	// The reply round after the reset starts from the reset note: no stale
	// chat memory, identity and task intact.
	second, ok := modelInOf(sink, "dev", 3)
	if !ok || !strings.Contains(second, "Design reset recorded") {
		t.Fatalf("the post-reset reply round must start clean with the reset note: ok=%v", ok)
	}
	if strings.Contains(second, "Completed the tool request") || strings.Contains(second, "first reply") {
		t.Fatal("the post-reset round must not carry the earlier chat lines")
	}
	if !strings.Contains(second, "Agent: dev") {
		t.Fatal("identity continues unchanged across the reset rotation")
	}
	if !strings.Contains(second, "continue on the rework") {
		t.Fatal("the post-reset round must carry the current rework instruction")
	}
}

// TestRememberCurrentDropsStaleGeneration: a call that was still finishing
// when a rotation landed never writes its output into the fresh session.
func TestRememberCurrentDropsStaleGeneration(t *testing.T) {
	tr := &team{sink: &memSink{}, session: "unit"}
	m := &member{id: "dev", role: "worker", hist: []string{"old line"}}
	gen := m.histGen
	// A rotation lands while the call is finishing.
	tr.rotateContext(context.Background(), m, "rotated: fresh session")
	tr.rememberCurrent(m, gen, "stale output of the finishing call")
	tr.mu.Lock()
	if len(m.hist) != 1 || m.hist[0] != "rotated: fresh session" {
		t.Fatalf("the stale output must be dropped, got %v", m.hist)
	}
	tr.mu.Unlock()
	// The current generation still records.
	tr.rememberCurrent(m, m.histGen, "current output")
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(m.hist) != 2 || !strings.HasPrefix(m.hist[1], "current output") {
		t.Fatalf("the current generation must record, got %v", m.hist)
	}
}
