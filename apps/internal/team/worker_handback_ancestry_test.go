package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// assertProgressGraphValid checks the same Git ancestry contract as the
// Server/Node v2 progress validators, in addition to the protocol schema.
func assertProgressGraphValid(t *testing.T, repo string, meta p.ProgressCommitMeta) {
	t.Helper()
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		t.Fatalf("invalid progress metadata: %v\nmeta: %+v", err, meta)
	}
	check := func(ancestor, descendant, role string) {
		t.Helper()
		ok, err := gitIsAncestor(t.Context(), repo, ancestor, descendant)
		if err != nil || !ok {
			t.Fatalf("%s: %s is not an ancestor of %s (ok=%v err=%v)\nmeta: %+v",
				role, ancestor, descendant, ok, err, meta)
		}
	}
	check(meta.Base, meta.ResumeHead(), "baseline -> resume head")
	if meta.Candidate != "" {
		check(meta.Start, meta.Candidate, "start -> candidate")
	}
	for i, w := range meta.Workers {
		check(w.Start, w.Head, fmt.Sprintf("Worker %d start -> head", i))
		if w.AdoptedBy != "" {
			check(w.Head, w.AdoptedBy, fmt.Sprintf("Worker %d head -> adoption", i))
			check(w.AdoptedBy, meta.Candidate, fmt.Sprintf("Worker %d adoption -> candidate", i))
		}
	}
}

func waitFailureNote(t *testing.T, sink *progressSink, member string, round int) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, txt := range progressEventTexts(t, sink) {
			if strings.HasPrefix(txt, "note: worker "+member+" failed:") &&
				strings.Contains(txt, fmt.Sprintf("round %d)", round)) {
				return txt
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no failure note for %s round %d:\n%s", member, round, strings.Join(progressEventTexts(t, sink), "\n"))
	return ""
}

func workerProgressSnapshot(t *testing.T, tm *team) []p.ProgressWorker {
	t.Helper()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return append([]p.ProgressWorker(nil), tm.progressWorkers...)
}

// A resumed follow-up round whose checkout is reset to the round baseline
// (behind res.start) must fail closed before a done event or progress entry,
// while later integrations and v2 progress saves in the claim stay healthy.
func TestWorkerHandbackRejectsResumedResetPastStart(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	base := f.base
	w := f.dispatchWorker("w",
		fmt.Sprintf(`case $n in 1) echo one > w.txt; git add w.txt && git commit -qm one ;; 2) git reset --hard %s ;; esac`, base),
		[]string{doneLine("first"), doneLine("rewritten past start")})

	res1 := f.tm.workerTurn(ctx, w, base, nil)
	if res1.err != nil {
		t.Fatalf("round 1: %v", res1.err)
	}
	headW := wtHeadSHA(t, w)
	if headW == base {
		t.Fatal("round 1 produced no commit")
	}
	if f.tm.finishWorker(ctx, res1) {
		t.Fatal("round 1 unexpectedly scheduled a follow-up")
	}
	wantW := f.worker("w", 1, base, headW, true)
	saves := progressWaitLatest(t, f.sink, "round 1 handed back", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{wantW})
	})
	for _, s := range saves {
		assertProgressGraphValid(t, f.repo, s.meta)
	}

	if resumed, err := f.tm.deliver(ctx, "lead", "w", "continue after reset"); err != nil || !resumed {
		t.Fatalf("deliver follow-up: resumed=%v err=%v", resumed, err)
	}
	f.waitBackground()

	note := waitFailureNote(t, f.sink, "w", 2)
	if !strings.Contains(note, headW) || !strings.Contains(note, base) {
		t.Fatalf("failure note does not name required start %s and rejected head %s: %s", headW, base, note)
	}
	if strings.Contains(note, "\n") || len(note) > 8<<10 {
		t.Fatalf("failure note is not a bounded single line: %q", note)
	}
	for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
		if e.Agent == "w" && e.Delegation == 2 {
			t.Fatalf("rejected handback logged a done event: %+v", e)
		}
	}
	if got := workerProgressSnapshot(t, f.tm); !workersEqual(got, []p.ProgressWorker{wantW}) {
		t.Fatalf("failed handback polluted progressWorkers: %+v, want %+v", got, []p.ProgressWorker{wantW})
	}
	f.tm.mu.Lock()
	preserved := f.tm.res["w"]
	var preservedDeleg int
	var preservedErr error
	var preservedHead string
	if preserved != nil {
		preservedDeleg, preservedErr, preservedHead = preserved.deleg, preserved.err, preserved.head
	}
	f.tm.mu.Unlock()
	if preserved == nil || preservedDeleg != 1 || preservedErr != nil || preservedHead != headW {
		t.Fatalf("failed handback did not preserve prior valid result: %+v", preserved)
	}

	progressWaitIdle(t, f.sink)
	for _, s := range f.sink.savesSnapshot() {
		assertProgressGraphValid(t, f.repo, s.meta)
	}

	// A subsequent integration and its v2 progress snapshot still succeed.
	h := f.dispatchWorker("h", `echo helper > helper.txt`, []string{doneLine("helper")})
	resH := f.tm.workerTurn(ctx, h, base, nil)
	if resH.err != nil {
		t.Fatalf("helper round: %v", resH.err)
	}
	headH := wtHeadSHA(t, h)
	if f.tm.finishWorker(ctx, resH) {
		t.Fatal("helper round unexpectedly scheduled a follow-up")
	}
	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"h"}}); err != nil || done {
		t.Fatalf("integrate after failed handback: done=%v err=%v", done, err)
	}
	f.tm.mu.Lock()
	cand := f.tm.base
	f.tm.mu.Unlock()
	wantH := f.worker("h", 1, base, headH, true)
	wantH.AdoptedBy = cand
	saves = progressWaitLatest(t, f.sink, "subsequent integration snapshot", func(s progressSave) bool {
		return s.meta.Candidate == cand && workersEqual(s.meta.Workers, []p.ProgressWorker{wantW, wantH})
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, base, base, cand, f.digest, []p.ProgressWorker{wantW, wantH})
	for _, s := range saves {
		assertProgressGraphValid(t, f.repo, s.meta)
	}
}

// Mid-round cv_sync advances the effective baseline without containing the
// round start; resetting to that synced baseline must still fail closed even
// though captureCommits itself succeeds against the effective baseline.
func TestWorkerHandbackRejectsResetToSyncedBaselinePastStart(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	base := f.base
	data := filepath.Join(f.bin, "rounds", "w-sync-fail")
	marker := filepath.Join(data, "marker")
	release := filepath.Join(data, "release")
	rounds := fmt.Sprintf(`1) echo one > w.txt; git add w.txt && git commit -qm one || exit 10
call cv_done '{"summary":"first"}' ;;
2) touch %q
i=0; while [ ! -e %q ] && [ $i -lt 800 ]; do sleep 0.025; i=$((i+1)); done
[ -e %q ] || exit 11
call cv_sync '{}'
git reset --hard HEAD^2 || exit 12
call cv_done '{"summary":"reset to synced baseline"}' ;;`, marker, release, release)
	w := f.addWorker("w", stagedScript(t, f.bin, data, rounds))

	res1 := f.tm.workerTurn(ctx, w, base, nil)
	if res1.err != nil {
		t.Fatalf("round 1: %v", res1.err)
	}
	headW := wtHeadSHA(t, w)
	if headW == base {
		t.Fatal("round 1 produced no commit")
	}
	if f.tm.finishWorker(ctx, res1) {
		t.Fatal("round 1 unexpectedly scheduled a follow-up")
	}
	wantW := f.worker("w", 1, base, headW, true)
	progressWaitLatest(t, f.sink, "round 1 handed back", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{wantW})
	})

	// A pending helper contribution is integrated while round 2 is running,
	// advancing the Lead baseline before cv_sync and a later integration.
	a := f.dispatchWorker("a", `echo a > a.txt`, []string{doneLine("a")})
	resA := f.tm.workerTurn(ctx, a, base, nil)
	if resA.err != nil {
		t.Fatalf("helper a round: %v", resA.err)
	}
	headA := wtHeadSHA(t, a)
	if f.tm.finishWorker(ctx, resA) {
		t.Fatal("helper a round unexpectedly scheduled a follow-up")
	}
	b := f.dispatchWorker("b", `echo b > b.txt`, []string{doneLine("b")})
	resB := f.tm.workerTurn(ctx, b, base, nil)
	if resB.err != nil {
		t.Fatalf("helper b round: %v", resB.err)
	}
	headB := wtHeadSHA(t, b)
	if f.tm.finishWorker(ctx, resB) {
		t.Fatal("helper b round unexpectedly scheduled a follow-up")
	}

	if resumed, err := f.tm.deliver(ctx, "lead", "w", "continue and sync"); err != nil || !resumed {
		t.Fatalf("deliver follow-up: resumed=%v err=%v", resumed, err)
	}
	waitPath(t, marker)

	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"a"}}); err != nil || done {
		t.Fatalf("integrate a: done=%v err=%v", done, err)
	}
	f.tm.mu.Lock()
	candA := f.tm.base
	f.tm.mu.Unlock()
	if err := os.WriteFile(release, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.waitBackground()

	note := waitFailureNote(t, f.sink, "w", 2)
	if !strings.Contains(note, headW) || !strings.Contains(note, candA) {
		t.Fatalf("failure note does not name required start %s and rejected head %s: %s", headW, candA, note)
	}
	for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
		if e.Agent == "w" && e.Delegation == 2 {
			t.Fatalf("rejected synced handback logged a done event: %+v", e)
		}
	}
	wantA := f.worker("a", 1, base, headA, true)
	wantA.AdoptedBy = candA
	wantB := f.worker("b", 1, base, headB, true)
	gotWorkers := workerProgressSnapshot(t, f.tm)
	if !slices.Contains(gotWorkers, wantW) || !slices.Contains(gotWorkers, wantA) || !slices.Contains(gotWorkers, wantB) {
		t.Fatalf("failed synced handback lost prior workers: %+v", gotWorkers)
	}
	for _, w := range gotWorkers {
		if w.Member == "w" && w.Delegation == 2 && (w.HandedBack || w.Head == candA) {
			t.Fatalf("failed synced handback confirmed a progress entry: %+v", w)
		}
	}

	// Even after the failed handback, a later integration and v2 save in the
	// same claim continue to succeed.
	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"b"}}); err != nil || done {
		t.Fatalf("integrate b after failed handback: done=%v err=%v", done, err)
	}
	f.tm.mu.Lock()
	candB := f.tm.base
	f.tm.mu.Unlock()
	wantWorkers := append([]p.ProgressWorker(nil), gotWorkers...)
	for i := range wantWorkers {
		if wantWorkers[i].Member == "b" && wantWorkers[i].Delegation == 1 {
			wantWorkers[i].AdoptedBy = candB
		}
	}
	saves := progressWaitLatest(t, f.sink, "post-failure integration snapshot", func(s progressSave) bool {
		return s.meta.Candidate == candB && workersEqual(s.meta.Workers, wantWorkers)
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, base, base, candB, f.digest, wantWorkers)
	for _, s := range saves {
		assertProgressGraphValid(t, f.repo, s.meta)
	}
}

// cv_assign re-dispatch with unadopted pending.commits starts the checkout at
// the pending result above baseSnap; resetting behind that immutable start
// must fail closed without writing a done event or progress entry.
func TestWorkerHandbackRejectsPendingRedispatchReset(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	base := f.base
	script := fmt.Sprintf(`case $n in 1) echo one > one.txt; git add one.txt && git commit -qm one ;; 2) git reset --hard %s ;; esac`, base)
	w := f.dispatchWorker("w", script, []string{doneLine("first"), doneLine("second")})
	f.bindWorkerModel(w.argv)

	res1 := f.tm.workerTurn(ctx, w, base, nil)
	if res1.err != nil {
		t.Fatalf("round 1: %v", res1.err)
	}
	head1 := wtHeadSHA(t, w)
	if head1 == base {
		t.Fatal("round 1 produced no commit")
	}
	if f.tm.finishWorker(ctx, res1) {
		t.Fatal("round 1 unexpectedly scheduled a follow-up")
	}
	want1 := f.worker("w", 1, base, head1, true)
	progressWaitLatest(t, f.sink, "round 1 handed back", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{want1})
	})

	if err := f.tm.assign(ctx, operation{Action: "assign", assignID: "batch-redispatch",
		Assignments: []assignment{{ID: "w", Task: "continue pending work"}}}); err != nil {
		t.Fatalf("assign pending re-dispatch: %v", err)
	}
	f.waitBackground()

	note := waitFailureNote(t, f.sink, "w", 2)
	if !strings.Contains(note, head1) || !strings.Contains(note, base) {
		t.Fatalf("failure note does not name required start %s and rejected head %s: %s", head1, base, note)
	}
	for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
		if e.Agent == "w" && e.Delegation == 2 {
			t.Fatalf("rejected pending re-dispatch logged a done event: %+v", e)
		}
	}
	if got := workerProgressSnapshot(t, f.tm); !workersEqual(got, []p.ProgressWorker{want1}) {
		t.Fatalf("failed pending re-dispatch polluted progressWorkers: %+v", got)
	}
	f.tm.mu.Lock()
	preserved := f.tm.res["w"]
	var deleg int
	var err error
	var head string
	if preserved != nil {
		deleg, err, head = preserved.deleg, preserved.err, preserved.head
	}
	f.tm.mu.Unlock()
	if preserved == nil || deleg != 1 || err != nil || head != head1 {
		t.Fatalf("failed pending re-dispatch did not preserve prior result: %+v", preserved)
	}
	progressWaitIdle(t, f.sink)
	for _, s := range f.sink.savesSnapshot() {
		assertProgressGraphValid(t, f.repo, s.meta)
	}
}

// An observed round head is an immutable prefix of the round: amending it
// while start ancestry still holds must fail closed without overwriting the
// recorded progress entry.
func TestWorkerHandbackRejectsObservedHeadRewrite(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	base := f.base
	w := f.dispatchWorker("w", `:`, []string{doneLine("rewritten")})
	head1 := wtCommitFile(t, w.wt, "w.txt", "one\n")
	f.tm.observeWorkerTool(ctx, w)
	observed := f.worker("w", 1, base, head1, false)
	progressWaitLatest(t, f.sink, "observed round head", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{observed})
	})

	privateGitTestRun(t, w.wt, "-c", "user.name=w", "-c", "user.email=w@w", "commit", "--amend", "-qm", "rewritten")
	head2 := wtHeadSHA(t, w)
	if head2 == head1 {
		t.Fatal("amended commit kept the same SHA")
	}
	if ok, err := privateGitIsAncestor(ctx, w.wt, head1, head2); err != nil || ok {
		t.Fatalf("rewritten head unexpectedly contains observed head: ok=%v err=%v", ok, err)
	}
	if ok, err := privateGitIsAncestor(ctx, w.wt, base, head2); err != nil || !ok {
		t.Fatalf("rewritten head lost the round start: ok=%v err=%v", ok, err)
	}

	res := f.tm.workerTurn(ctx, w, base, []msg{{From: "lead", Text: "finish"}})
	if res.err == nil {
		t.Fatal("handback after in-round rewrite unexpectedly succeeded")
	}
	errText := res.err.Error()
	if !strings.Contains(errText, head1) || !strings.Contains(errText, head2) {
		t.Fatalf("error does not name observed head %s and rejected head %s: %s", head1, head2, errText)
	}
	if strings.Contains(errText, "\n") || len(errText) > 8<<10 {
		t.Fatalf("error is not a bounded single line: %q", errText)
	}
	f.tm.finishWorker(ctx, res)
	for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
		if e.Agent == "w" {
			t.Fatalf("rejected observed rewrite logged a done event: %+v", e)
		}
	}
	if got := workerProgressSnapshot(t, f.tm); !workersEqual(got, []p.ProgressWorker{observed}) {
		t.Fatalf("rejected observed rewrite overwrote progressWorkers: %+v", got)
	}

	// A subsequent integration in the same claim still saves a valid v2
	// snapshot carrying the unchanged observed entry.
	h := f.dispatchWorker("h", `echo helper > helper.txt`, []string{doneLine("helper")})
	resH := f.tm.workerTurn(ctx, h, base, nil)
	if resH.err != nil {
		t.Fatalf("helper round: %v", resH.err)
	}
	headH := wtHeadSHA(t, h)
	if f.tm.finishWorker(ctx, resH) {
		t.Fatal("helper round unexpectedly scheduled a follow-up")
	}
	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"h"}}); err != nil || done {
		t.Fatalf("integrate after rejected rewrite: done=%v err=%v", done, err)
	}
	f.tm.mu.Lock()
	cand := f.tm.base
	f.tm.mu.Unlock()
	wantH := f.worker("h", 1, base, headH, true)
	wantH.AdoptedBy = cand
	saves := progressWaitLatest(t, f.sink, "progress snapshot after rejected rewrite", func(s progressSave) bool {
		return s.meta.Candidate == cand && workersEqual(s.meta.Workers, []p.ProgressWorker{observed, wantH})
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, base, base, cand, f.digest, []p.ProgressWorker{observed, wantH})
	for _, s := range saves {
		assertProgressGraphValid(t, f.repo, s.meta)
	}
}

// Failure diagnostics for an absent or unrelated start name both revisions,
// preserve a prior valid result, log no done event and leave progress clean.
func TestWorkerHandbackFailureNamesAncestryAndPreservesResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(t *testing.T, f *progressLifecycle) string
	}{
		{name: "start absent from claim repository", start: func(t *testing.T, f *progressLifecycle) string {
			return strings.Repeat("e", 40)
		}},
		{name: "start not an ancestor", start: func(t *testing.T, f *progressLifecycle) string {
			return commitFiles(t, f.repo, f.base, "unrelated history", map[string]string{"other.txt": "other\n"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgressLifecycle(t)
			ctx := t.Context()
			w := f.dispatchWorker("w", `echo work > work.txt`, []string{doneLine("done")})
			start := tc.start(t, f)
			prior := &workResult{id: "w", base: f.base, start: f.base, head: f.base, deleg: 1, summary: "prior valid"}
			f.tm.mu.Lock()
			w.start = start
			f.tm.res["w"] = prior
			f.tm.mu.Unlock()

			res := f.tm.workerTurn(ctx, w, f.base, []msg{{From: "lead", Text: "task"}})
			if res.err == nil {
				t.Fatal("handback with invalid start unexpectedly succeeded")
			}
			if res.head == "" {
				t.Fatal("failed handback did not retain the rejected head for diagnosis")
			}
			errText := res.err.Error()
			if !strings.Contains(errText, start) || !strings.Contains(errText, res.head) {
				t.Fatalf("error does not name required ancestor %s and rejected head %s: %s", start, res.head, errText)
			}
			if strings.Contains(errText, "\n") || len(errText) > 8<<10 {
				t.Fatalf("error is not a bounded single line: %q", errText)
			}
			f.tm.finishWorker(ctx, res)
			for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
				if e.Agent == "w" {
					t.Fatalf("rejected handback logged a done event: %+v", e)
				}
			}
			if got := workerProgressSnapshot(t, f.tm); len(got) != 0 {
				t.Fatalf("rejected handback polluted progressWorkers: %+v", got)
			}
			if len(f.sink.savesSnapshot()) != 0 {
				t.Fatalf("rejected handback queued a progress snapshot: %+v", f.sink.savesSnapshot())
			}
			f.tm.mu.Lock()
			got := f.tm.res["w"]
			f.tm.mu.Unlock()
			if got != prior || got.deleg != 1 || got.err != nil || got.summary != "prior valid" {
				t.Fatalf("failed handback did not preserve prior valid result: %+v", got)
			}
		})
	}
}

// Ordinary pending re-dispatch and mid-round cv_sync baseline merge keep
// passing cv_done and save valid v2 progress snapshots.
func TestWorkerHandbackAllowsPendingRedispatchAndBaselineMerge(t *testing.T) {
	t.Run("pending re-dispatch", func(t *testing.T) {
		f := newProgressLifecycle(t)
		ctx := t.Context()
		base := f.base
		w := f.dispatchWorker("w",
			`case $n in 1) echo one > one.txt; git add one.txt && git commit -qm one ;; 2) echo two > two.txt; git add two.txt && git commit -qm two ;; esac`,
			[]string{doneLine("first"), doneLine("second")})
		f.bindWorkerModel(w.argv)

		res1 := f.tm.workerTurn(ctx, w, base, nil)
		if res1.err != nil {
			t.Fatalf("round 1: %v", res1.err)
		}
		head1 := wtHeadSHA(t, w)
		if f.tm.finishWorker(ctx, res1) {
			t.Fatal("round 1 unexpectedly scheduled a follow-up")
		}
		want1 := f.worker("w", 1, base, head1, true)
		progressWaitLatest(t, f.sink, "round 1 handed back", func(s progressSave) bool {
			return workersEqual(s.meta.Workers, []p.ProgressWorker{want1})
		})

		if err := f.tm.assign(ctx, operation{Action: "assign", assignID: "batch-redispatch-ok",
			Assignments: []assignment{{ID: "w", Task: "continue pending work"}}}); err != nil {
			t.Fatalf("assign pending re-dispatch: %v", err)
		}
		f.waitBackground()
		head2 := wtHeadSHA(t, w)
		if head2 == head1 {
			t.Fatal("round 2 produced no commit")
		}
		done := false
		for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
			if e.Agent == "w" && e.Delegation == 2 {
				done = true
			}
		}
		if !done {
			t.Fatalf("pending re-dispatch did not log a done event:\n%s", strings.Join(progressEventTexts(t, f.sink), "\n"))
		}
		want2 := f.worker("w", 2, head1, head2, true)
		saves := progressWaitLatest(t, f.sink, "pending re-dispatch snapshot", func(s progressSave) bool {
			return workersEqual(s.meta.Workers, []p.ProgressWorker{want1, want2})
		})
		last := saves[len(saves)-1]
		assertProgressMeta(t, last, base, base, "", f.digest, []p.ProgressWorker{want1, want2})
		for _, s := range saves {
			assertProgressGraphValid(t, f.repo, s.meta)
		}
	})

	t.Run("cv_sync baseline merge", func(t *testing.T) {
		f := newProgressLifecycle(t)
		ctx := t.Context()
		base := f.base
		data := filepath.Join(f.bin, "rounds", "w-sync-ok")
		marker := filepath.Join(data, "marker")
		release := filepath.Join(data, "release")
		rounds := fmt.Sprintf(`1) echo one > w.txt; git add w.txt && git commit -qm one || exit 10
call cv_done '{"summary":"first"}' ;;
2) touch %q
i=0; while [ ! -e %q ] && [ $i -lt 800 ]; do sleep 0.025; i=$((i+1)); done
[ -e %q ] || exit 11
call cv_sync '{}'
echo two > two.txt
git add two.txt && git commit -qm two || exit 12
call cv_done '{"summary":"after sync"}' ;;`, marker, release, release)
		w := f.addWorker("w", stagedScript(t, f.bin, data, rounds))

		res1 := f.tm.workerTurn(ctx, w, base, nil)
		if res1.err != nil {
			t.Fatalf("round 1: %v", res1.err)
		}
		headW1 := wtHeadSHA(t, w)
		if headW1 == base {
			t.Fatal("round 1 produced no commit")
		}
		if f.tm.finishWorker(ctx, res1) {
			t.Fatal("round 1 unexpectedly scheduled a follow-up")
		}
		wantW1 := f.worker("w", 1, base, headW1, true)
		progressWaitLatest(t, f.sink, "round 1 handed back", func(s progressSave) bool {
			return workersEqual(s.meta.Workers, []p.ProgressWorker{wantW1})
		})

		a := f.dispatchWorker("a", `echo a > a.txt`, []string{doneLine("a")})
		resA := f.tm.workerTurn(ctx, a, base, nil)
		if resA.err != nil {
			t.Fatalf("helper round: %v", resA.err)
		}
		headA := wtHeadSHA(t, a)
		if f.tm.finishWorker(ctx, resA) {
			t.Fatal("helper round unexpectedly scheduled a follow-up")
		}

		if resumed, err := f.tm.deliver(ctx, "lead", "w", "continue and sync"); err != nil || !resumed {
			t.Fatalf("deliver follow-up: resumed=%v err=%v", resumed, err)
		}
		waitPath(t, marker)
		if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"a"}}); err != nil || done {
			t.Fatalf("integrate a: done=%v err=%v", done, err)
		}
		f.tm.mu.Lock()
		candA := f.tm.base
		f.tm.mu.Unlock()
		if err := os.WriteFile(release, []byte("go\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.waitBackground()

		headW2 := wtHeadSHA(t, w)
		if headW2 == headW1 {
			t.Fatal("round 2 produced no commit after sync")
		}
		done2 := false
		for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
			if e.Agent == "w" && e.Delegation == 2 {
				done2 = true
			}
		}
		if !done2 {
			t.Fatalf("cv_sync follow-up did not log a done event:\n%s", strings.Join(progressEventTexts(t, f.sink), "\n"))
		}
		wantA := f.worker("a", 1, base, headA, true)
		wantA.AdoptedBy = candA
		wantW2 := f.worker("w", 2, headW1, headW2, true)
		saves := progressWaitLatest(t, f.sink, "synced continuation snapshot", func(s progressSave) bool {
			return s.meta.Candidate == candA &&
				workersEqual(s.meta.Workers, []p.ProgressWorker{wantW1, wantA, wantW2})
		})
		last := saves[len(saves)-1]
		assertProgressMeta(t, last, base, base, candA, f.digest, []p.ProgressWorker{wantW1, wantA, wantW2})
		for _, s := range saves {
			assertProgressGraphValid(t, f.repo, s.meta)
		}
	})
}
