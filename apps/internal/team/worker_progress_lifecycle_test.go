package team

// #803 worker incremental progress sync, lifecycle tests.
//
// Every scenario uses the real lifecycle surface: workerTurn/finishWorker for
// a completed delegation (including cv_done's automatic capture commit),
// deliver/finishWorker for a follow-up round, assign for a new dispatch,
// integrateResults for adoption and stopWorker for withdrawal. Tool-return
// observations go through observeWorkerTool. Assertions read only the saved
// v2 ProgressCommitMeta snapshots (Start/Base/Candidate/Digest/Workers,
// always without v1 Sources) and the diagnostics recorded by the sink;
// no test reads or mutates member.sync or calls the wave-1 reset/confirm
// placeholders.
//
// Covered states:
//   - cv_done's automatic capture commit syncs as handed back; an unchanged
//     confirmed HEAD/status never resends; non-dispatched copies never sync.
//   - Same-HEAD finish and follow-up continuation update the Worker table
//     (new delegation source, HandedBack, retained old source).
//   - integrateResults keeps the adopted Worker (AdoptedBy) and all
//     remaining pending Workers under the new Candidate; withdrawing the
//     remaining and then the adopted last Worker sends an empty Workers list
//     while preserving the Candidate.
//   - Withdrawing the last Worker sends an empty Workers list both before a
//     blocked in-flight confirmation completes and after confirmation.
//   - A late success callback after withdrawal cannot revive the stopped
//     round when the same member ID is dispatched again through assign.
//   - Consecutive commits during an in-flight upload coalesce to the latest
//     reachable head through one serialized saver.
//   - An upload failure preserves the previous confirmed version and the
//     Worker task's original failure, logs a bounded redacted phase+cause,
//     and the next observation resends the locally committed head.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// progressLifecycle is a realistic v2 claim fixture: real dispatch metadata
// (48-hex claim, derived RunSession, issue digest, negotiated v2 format), a
// trusted project repository, a Lead checkout and the claim's serial
// progress saver. Workers start in the dispatched state and then move only
// through real lifecycle entries.
type progressLifecycle struct {
	t       *testing.T
	tm      *team
	sink    *progressSink
	repo    string
	bin     string
	dir     string
	base    string
	branch  string
	session string
	digest  string
}

func newProgressLifecycle(t *testing.T) *progressLifecycle {
	t.Helper()
	parallelSyncTest(t)
	repo, bin, dir := serialFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/progress-803"
	job.Claim = strings.Repeat("ab", 24)
	job.Digest = p.Digest(job.Issue)
	job.ProgressFormat = p.ProgressFormatV2
	sink := &progressSink{memSink: &memSink{repo: repo}}
	ctx := t.Context()
	wctx, cancel := context.WithCancel(ctx)
	tm := &team{
		repo: repo, dir: dir, branch: job.Branch,
		base: base, oldRef: base, job: job, sink: sink,
		session:         p.RunSession(job.Claim),
		progressSaver:   sink,
		progressParent:  ctx,
		progressStart:   base,
		models:          p.Models{TimeoutSeconds: 30},
		wctx:            wctx,
		cancel:          cancel,
		wake:            make(chan struct{}, 1),
		members:         map[string]*member{},
		res:             map[string]*workResult{},
		inbox:           map[string][]msg{},
		busy:            map[string]bool{},
		order:           []string{},
		skills:          map[string][]skill{},
		specs:           map[string]boundWorker{},
		rspecs:          map[string]boundWorker{},
		progressInitial: p.ProgressCommitMeta{},
	}
	leadWT, err := tm.worktree(ctx, base, "lead")
	if err != nil {
		t.Fatal(err)
	}
	tm.members["lead"] = &member{id: "lead", role: "lead", wt: leadWT, start: base}
	t.Cleanup(func() {
		cancel()
		tm.cleanup(context.Background())
	})
	return &progressLifecycle{
		t: t, tm: tm, sink: sink, repo: repo, bin: bin, dir: dir,
		base: base, branch: job.Branch,
		session: tm.session, digest: job.Digest,
	}
}

// addWorker registers one dispatched Worker member on its own private clone
// with the same identity fields assign creates before running a round.
func (f *progressLifecycle) addWorker(id string, argv []string) *member {
	f.t.Helper()
	wt, err := f.tm.worktree(f.t.Context(), f.tm.base, id)
	if err != nil {
		f.t.Fatal(err)
	}
	_, stop := context.WithCancel(f.t.Context())
	m := &member{
		id: id, role: "worker", running: true, wt: wt, start: f.tm.base,
		deleg: 1, item: "item/" + id, task: "task for " + id, argv: argv, stop: stop,
	}
	f.tm.mu.Lock()
	f.tm.members[id] = m
	f.tm.order = append(f.tm.order, id)
	f.tm.busy[id] = true
	f.tm.active++
	f.tm.mu.Unlock()
	f.t.Cleanup(stop)
	return m
}

func (f *progressLifecycle) dispatchWorker(id, pre string, lines []string) *member {
	f.t.Helper()
	return f.addWorker(id, fakeModelIn(f.t, f.bin, id, pre, lines))
}

func (f *progressLifecycle) bindWorkerModel(argv []string) {
	f.t.Helper()
	f.tm.models = p.Models{Worker: argv, TimeoutSeconds: 30}
	binds, err := bindRoles(f.tm.models, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.tm.binds = binds
}

func doneLine(summary string) string {
	return `{"name":"cv_done","arguments":{"summary":"` + summary + `"}}`
}

func (f *progressLifecycle) waitBackground() {
	f.t.Helper()
	done := make(chan struct{})
	go func() {
		f.tm.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		f.t.Fatal("background worker round did not finish")
	}
}

// waitWorkerIdle waits until the resumed pure-reply round fully finished:
// the worker_answer event is recorded and the member released its slot.
func (f *progressLifecycle) waitWorkerIdle(m *member) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		answered := false
		for _, e := range eventsOfKind(f.t, f.sink.memSink, "worker_answer") {
			if e.Agent == m.id && e.To == "lead" {
				answered = true
			}
		}
		f.tm.mu.Lock()
		idle := answered && !f.tm.busy[m.id] && !m.running
		f.tm.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatal("pure reply round did not finish")
}

func waitPath(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func assertContinuationAssign(t *testing.T, sink *progressSink, member string, delegation int, task string) {
	t.Helper()
	for _, e := range eventsOfKind(t, sink.memSink, "assign") {
		if e.To != member || e.Delegation != delegation {
			continue
		}
		if e.Agent != "lead" || e.Role != "lead" {
			t.Fatalf("continuation assign %+v is not a Lead assignment", e)
		}
		if e.WorkerSource != nil {
			t.Fatalf("current-session continuation assign %+v must not carry a recovered WorkerSource", e)
		}
		if task != "" && !strings.Contains(e.Text, task) {
			t.Fatalf("continuation assign text %q lost task %q", e.Text, task)
		}
		return
	}
	t.Fatalf("no continuation assign for %s delegation %d: %+v", member, delegation, eventsOfKind(t, sink.memSink, "assign"))
}

func assertStopNamesSource(t *testing.T, sink *progressSink, source p.WorkerSource) {
	t.Helper()
	events := eventsOfKind(t, sink.memSink, "stop")
	for _, e := range events {
		if e.WorkerSource != nil && *e.WorkerSource == source {
			return
		}
		if e.To == source.Member && e.Delegation == source.Delegation {
			return
		}
	}
	t.Fatalf("stop events do not name withdrawn source %+v: %+v", source, events)
}

func wtHeadSHA(t *testing.T, m *member) string {
	t.Helper()
	head, err := revParse(t.Context(), m.wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func wtStatus(t *testing.T, wt string) string {
	t.Helper()
	return privateGitTestRun(t, wt, "status", "--porcelain")
}

func wtCommitFile(t *testing.T, wt, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, wt, "add", name)
	privateGitTestRun(t, wt, "-c", "user.name=w", "-c", "user.email=w@w", "commit", "-qm", "add "+name)
	head, err := revParse(t.Context(), wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// ---- progress saver observation helpers ----

// progressWaitIdle waits until no SaveProgress call is active and the save
// count has stayed unchanged briefly, so confirmation callbacks have run.
func progressWaitIdle(t *testing.T, sink *progressSink) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	last, stable := -1, 0
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		active, n := sink.active, len(sink.saves)
		sink.mu.Unlock()
		if active == 0 && n == last {
			stable++
			if stable >= 3 {
				return
			}
		} else {
			last, stable = n, 0
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("progress saver did not become idle")
}

// progressWait waits until ok accepts the recorded saves, then waits for the
// saver to become idle and re-checks the settled snapshot.
func progressWait(t *testing.T, sink *progressSink, desc string, ok func([]progressSave) bool) []progressSave {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		saves := sink.savesSnapshot()
		if ok(saves) {
			progressWaitIdle(t, sink)
			saves = sink.savesSnapshot()
			if ok(saves) {
				return saves
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	saves := sink.savesSnapshot()
	var last p.ProgressCommitMeta
	if len(saves) > 0 {
		last = saves[len(saves)-1].meta
	}
	t.Fatalf("timed out waiting for %s; %d saves, last meta: %+v", desc, len(saves), last)
	return nil
}

// progressWaitLatest waits until the latest recorded save satisfies pred.
func progressWaitLatest(t *testing.T, sink *progressSink, desc string, pred func(progressSave) bool) []progressSave {
	t.Helper()
	return progressWait(t, sink, desc, func(saves []progressSave) bool {
		return len(saves) > 0 && pred(saves[len(saves)-1])
	})
}

// progressWaitNoMoreSaves proves no additional save lands within a short
// bounded window after the last awaited one.
func progressWaitNoMoreSaves(t *testing.T, sink *progressSink, count int) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if n := len(sink.savesSnapshot()); n > count {
			t.Fatalf("unexpected extra progress save: want %d, got %d", count, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func progressEventTexts(t *testing.T, sink *progressSink) []string {
	t.Helper()
	sink.memSink.mu.Lock()
	defer sink.memSink.mu.Unlock()
	out := make([]string, 0, len(sink.events))
	for _, e := range sink.events {
		out = append(out, e.Kind+": "+e.Text)
	}
	return out
}

// progressWaitNote waits until some sink event mentions substr, and returns
// every recorded event text.
func progressWaitNote(t *testing.T, sink *progressSink, substr string) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		texts := progressEventTexts(t, sink)
		for _, txt := range texts {
			if strings.Contains(txt, substr) {
				return texts
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no diagnostic mentioning %q:\n%s", substr, strings.Join(progressEventTexts(t, sink), "\n"))
	return nil
}

// ---- snapshot assertions ----

func workersEqual(got, want []p.ProgressWorker) bool {
	if len(got) != len(want) {
		return false
	}
	remaining := append([]p.ProgressWorker(nil), got...)
	for _, w := range want {
		i := slices.Index(remaining, w)
		if i < 0 {
			return false
		}
		remaining = append(remaining[:i], remaining[i+1:]...)
	}
	return len(remaining) == 0
}

func hasWorkerHead(meta p.ProgressCommitMeta, member string, delegation int, head string) bool {
	for _, w := range meta.Workers {
		if w.Member == member && w.Delegation == delegation && w.Head == head {
			return true
		}
	}
	return false
}

// assertProgressMeta pins the complete valid v2 worker snapshot contract:
// always v2 with no v1 Sources, exact Start/Base/Candidate/Digest and
// Workers entries.
func assertProgressMeta(t *testing.T, save progressSave, wantStart, wantBase, wantCandidate, wantDigest string, wantWorkers []p.ProgressWorker) {
	t.Helper()
	meta := save.meta
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		t.Fatalf("invalid progress metadata: %v\nmeta: %+v", err, meta)
	}
	if meta.Digest != wantDigest {
		t.Fatalf("snapshot digest %q, want %q", meta.Digest, wantDigest)
	}
	if meta.Start != wantStart {
		t.Fatalf("snapshot start %q, want %q (meta: %+v)", meta.Start, wantStart, meta)
	}
	if meta.Base != wantBase {
		t.Fatalf("snapshot base %q, want %q (meta: %+v)", meta.Base, wantBase, meta)
	}
	if meta.Candidate != wantCandidate {
		t.Fatalf("snapshot candidate %q, want %q (meta: %+v)", meta.Candidate, wantCandidate, meta)
	}
	if meta.Target != "" {
		t.Fatalf("snapshot target %q, want empty (meta: %+v)", meta.Target, meta)
	}
	if len(meta.Sources) != 0 {
		t.Fatalf("v2 snapshot carries v1 sources %v, want Workers only", meta.Sources)
	}
	if !workersEqual(meta.Workers, wantWorkers) {
		t.Fatalf("snapshot workers:\n got: %+v\nwant: %+v", meta.Workers, wantWorkers)
	}
	if save.expect != "" {
		t.Fatalf("snapshot expect %q, want the claim's empty initial version", save.expect)
	}
}

func (f *progressLifecycle) worker(id string, deleg int, start, head string, handedBack bool) p.ProgressWorker {
	return p.ProgressWorker{
		Session: f.session, Member: id, Delegation: deleg,
		Start: start, Head: head, HandedBack: handedBack,
	}
}

// ---- tests ----

// TestWorkerProgressSyncsDoneAutoCommit: the Worker never commits itself,
// cv_done's automatic capture commit syncs as handed back, a non-worker copy
// never syncs, and the confirmed same-HEAD state never resends.
func TestWorkerProgressSyncsDoneAutoCommit(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	m := f.dispatchWorker("w", `echo written > auto.txt`, []string{doneLine("auto commit")})

	res := f.tm.workerTurn(ctx, m, f.base, nil)
	if res.err != nil {
		t.Fatalf("worker turn: %v", res.err)
	}
	if res.summary != "auto commit" {
		t.Fatalf("task summary disturbed: %+v", res)
	}
	if st := wtStatus(t, m.wt); st != "" {
		t.Fatalf("cv_done left the worktree dirty, capture commit missing:\n%s", st)
	}
	head := wtHeadSHA(t, m)
	if head == f.base {
		t.Fatal("cv_done did not create the automatic capture commit")
	}
	if f.tm.finishWorker(ctx, res) {
		t.Fatal("finishWorker unexpectedly scheduled a follow-up round")
	}

	want := f.worker("w", 1, f.base, head, true)
	saves := progressWaitLatest(t, f.sink, "handed-back auto commit snapshot", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{want})
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, f.base, f.base, "", f.digest, []p.ProgressWorker{want})
	if last.repo != f.repo {
		t.Fatalf("snapshot saved to repo %q, want %q", last.repo, f.repo)
	}
	count := len(saves)

	// A non-dispatched verification/discussion copy over its own clone with
	// a real commit must never enter the Worker snapshot.
	otherWT, err := f.tm.worktree(ctx, f.base, "other")
	if err != nil {
		t.Fatal(err)
	}
	otherHead := wtCommitFile(t, otherWT, "discussion.txt", "experiment\n")
	other := &member{id: "other", role: "reviewer", wt: otherWT, start: f.base, deleg: 1}
	f.tm.observeWorkerTool(ctx, other)
	// Same confirmed HEAD and cleanliness: observing the Worker again is a
	// no-op, not a resend.
	f.tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, f.sink, count)
	for _, s := range f.sink.savesSnapshot() {
		for _, w := range s.meta.Workers {
			if w.Member == "other" || w.Head == otherHead {
				t.Fatalf("non-worker copy entered progress: %+v", s.meta)
			}
		}
	}
}

// TestWorkerProgressSameSHAFinishAndContinuation: round 1 finishes at a new
// commit, then a real follow-up continuation reopens the same clone. With the
// clone HEAD unchanged, the new delegation source must still sync and the old
// source must be retained.
func TestWorkerProgressSameSHAFinishAndContinuation(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	m := f.dispatchWorker("w",
		`case $n in 1) echo one > w.txt; git add w.txt && git commit -qm one ;; esac`,
		[]string{doneLine("first slice"), doneLine("nothing more")})

	res := f.tm.workerTurn(ctx, m, f.base, nil)
	if res.err != nil {
		t.Fatalf("round 1: %v", res.err)
	}
	head := wtHeadSHA(t, m)
	if head == f.base {
		t.Fatal("round 1 produced no commit")
	}
	if f.tm.finishWorker(ctx, res) {
		t.Fatal("round 1 unexpectedly kept the slot for a queued follow-up")
	}
	first := f.worker("w", 1, f.base, head, true)
	saves := progressWaitLatest(t, f.sink, "round 1 handed back", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{first})
	before := len(saves)

	// deliver() resumes the delivered Worker checkout through the real
	// follow-up path; its next round runs on the same clone and has no new
	// commit, so the clone HEAD stays exactly the same.
	resumed, err := f.tm.deliver(ctx, "lead", "w", "please continue")
	if err != nil {
		t.Fatalf("follow-up deliver: %v", err)
	}
	if !resumed {
		t.Fatal("deliver did not resume the delivered Worker")
	}
	second := f.worker("w", 2, head, head, true)
	saves = progressWaitLatest(t, f.sink, "same-SHA continuation snapshot", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first, second})
	})
	if len(saves) <= before {
		t.Fatalf("continuation did not trigger a new snapshot: before %d, after %d", before, len(saves))
	}
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{first, second})
	if got := wtHeadSHA(t, m); got != head {
		t.Fatalf("continuation moved the clone HEAD: %s -> %s", head, got)
	}
	assertContinuationAssign(t, f.sink, "w", 2, "please continue")

	count := len(saves)
	f.tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, f.sink, count)
}

// TestWorkerProgressAdoptionCandidateAndRemainingWorkers: integrating A keeps
// A in the Worker table with AdoptedBy, preserves the remaining pending
// Worker B, and withdrawing B then the adopted A clears the table while the
// integrated Candidate stays saved.
func TestWorkerProgressAdoptionCandidateAndRemainingWorkers(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	a := f.dispatchWorker("a", `echo a > a.txt`, []string{doneLine("A slice")})
	b := f.dispatchWorker("b", `:`, []string{doneLine("unused")})

	resA := f.tm.workerTurn(ctx, a, f.base, nil)
	if resA.err != nil {
		t.Fatalf("worker A turn: %v", resA.err)
	}
	headA := wtHeadSHA(t, a)
	if f.tm.finishWorker(ctx, resA) {
		t.Fatal("finishWorker(A) unexpectedly scheduled a follow-up")
	}
	wantA := f.worker("a", 1, f.base, headA, true)
	saves := progressWaitLatest(t, f.sink, "A handed back", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{wantA})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{wantA})

	// B is a dispatched Worker whose committed work has been observed but
	// not handed back yet.
	headB := wtCommitFile(t, b.wt, "b.txt", "b\n")
	f.tm.observeWorkerTool(ctx, b)
	wantB := f.worker("b", 1, f.base, headB, false)
	saves = progressWaitLatest(t, f.sink, "A handed back + B pending", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{wantA, wantB})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{wantA, wantB})
	beforeAdopt := len(saves)

	// Real integration adopts A on the current target.
	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"a"}}); err != nil {
		t.Fatalf("integrateResults: %v", err)
	} else if done {
		t.Fatal("integration unexpectedly finished the issue")
	}
	f.tm.mu.Lock()
	cand := f.tm.base
	f.tm.mu.Unlock()
	if cand == "" || cand == f.base {
		t.Fatalf("adoption produced no new candidate: %q", cand)
	}
	adoptedA := wantA
	adoptedA.AdoptedBy = cand
	saves = progressWaitLatest(t, f.sink, "adopted candidate + remaining B", func(s progressSave) bool {
		return s.meta.Candidate == cand && workersEqual(s.meta.Workers, []p.ProgressWorker{adoptedA, wantB})
	})
	if len(saves) <= beforeAdopt {
		t.Fatalf("adoption did not save a new snapshot: before %d, after %d", beforeAdopt, len(saves))
	}
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, cand, f.digest, []p.ProgressWorker{adoptedA, wantB})
	beforeStopB := len(saves)

	// Withdrawing pending B leaves the adopted A and the candidate.
	f.tm.stopWorker(ctx, operation{Action: "stop", To: "b", Summary: "withdraw pending B"})
	saves = progressWaitLatest(t, f.sink, "stop B leaves adopted A", func(s progressSave) bool {
		return s.meta.Candidate == cand && workersEqual(s.meta.Workers, []p.ProgressWorker{adoptedA})
	})
	if len(saves) <= beforeStopB {
		t.Fatalf("stopping B did not save a new snapshot: before %d, after %d", beforeStopB, len(saves))
	}
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, cand, f.digest, []p.ProgressWorker{adoptedA})
	beforeStopA := len(saves)

	// Withdrawing the adopted last Worker still sends the empty Workers
	// list; the already integrated Candidate remains preserved.
	f.tm.stopWorker(ctx, operation{Action: "stop", To: "a", Summary: "withdraw adopted A"})
	saves = progressWaitLatest(t, f.sink, "stop adopted last worker sends empty workers", func(s progressSave) bool {
		return s.meta.Candidate == cand && len(s.meta.Workers) == 0
	})
	if len(saves) <= beforeStopA {
		t.Fatalf("stopping A did not save an empty Workers snapshot: before %d, after %d", beforeStopA, len(saves))
	}
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, cand, f.digest, nil)
}

// TestWorkerProgressWithdrawInFlightSendsEmptyWorkers: stopping the only
// Worker while its first save is still in flight cancels the late
// confirmation and still syncs the empty Workers list.
func TestWorkerProgressWithdrawInFlightSendsEmptyWorkers(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	m := f.dispatchWorker("w", `:`, []string{doneLine("unused")})
	head := wtCommitFile(t, m.wt, "old.txt", "old\n")

	entered := make(chan struct{})
	gate := make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()
	f.sink.onSave = func(context.Context, string, p.ProgressCommitMeta, string) error {
		blockOnce.Do(func() {
			close(entered)
			<-gate
		})
		return nil
	}

	f.tm.observeWorkerTool(ctx, m)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first worker progress save never started")
	}

	stopped := make(chan struct{})
	go func() {
		f.tm.stopWorker(ctx, operation{Action: "stop", To: "w", Summary: "withdraw in-flight worker"})
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stopWorker blocked on the in-flight progress save")
	}
	release()

	saves := progressWaitLatest(t, f.sink, "empty Workers after in-flight withdrawal", func(s progressSave) bool {
		return len(s.meta.Workers) == 0
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, f.base, f.base, "", f.digest, nil)
	if len(saves) < 2 {
		t.Fatalf("expected the stale in-flight save plus the empty snapshot, got %d", len(saves))
	}
	if f.sink.maxConcurrent() != 1 {
		t.Fatalf("progress saves overlapped: maxActive %d, want 1", f.sink.maxConcurrent())
	}
	foundStale := false
	for _, s := range saves[:len(saves)-1] {
		if hasWorkerHead(s.meta, "w", 1, head) {
			foundStale = true
		}
	}
	if !foundStale {
		t.Fatalf("in-flight save never carried the pre-withdrawal Worker head %s: %+v", head, saves)
	}

	count := len(saves)
	f.tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, f.sink, count)
}

// TestWorkerProgressWithdrawConfirmedSendsEmptyWorkers: a confirmed
// handed-back last Worker still produces an empty Workers snapshot on
// withdrawal, and the stopped member never resends afterwards.
func TestWorkerProgressWithdrawConfirmedSendsEmptyWorkers(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	m := f.dispatchWorker("w", `echo one > w.txt; git add w.txt && git commit -qm one`, []string{doneLine("slice")})

	res := f.tm.workerTurn(ctx, m, f.base, nil)
	if res.err != nil {
		t.Fatalf("worker turn: %v", res.err)
	}
	head := wtHeadSHA(t, m)
	if f.tm.finishWorker(ctx, res) {
		t.Fatal("finishWorker unexpectedly scheduled a follow-up")
	}
	want := f.worker("w", 1, f.base, head, true)
	saves := progressWaitLatest(t, f.sink, "confirmed handed-back snapshot", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{want})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{want})
	before := len(saves)

	f.tm.stopWorker(ctx, operation{Action: "stop", To: "w", Summary: "withdraw confirmed worker"})
	saves = progressWaitLatest(t, f.sink, "empty Workers after confirmed withdrawal", func(s progressSave) bool {
		return len(s.meta.Workers) == 0
	})
	if len(saves) <= before {
		t.Fatalf("withdrawal did not save a new empty snapshot: before %d, after %d", before, len(saves))
	}
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, nil)

	count := len(saves)
	f.tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, f.sink, count)
}

// TestWorkerProgressLateCallbackAfterWithdrawAndRedispatch: an old round's
// late success callback cannot revive its cleared Worker entry after the same
// member ID is dispatched again through assign.
func TestWorkerProgressLateCallbackAfterWithdrawAndRedispatch(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	workerArgv := fakeModelIn(t, f.bin, "w-redispatch",
		`echo fresh > fresh.txt; git add fresh.txt && git commit -qm fresh`,
		[]string{doneLine("re-dispatched")})
	f.bindWorkerModel(workerArgv)
	old := f.addWorker("w", workerArgv)
	oldHead := wtCommitFile(t, old.wt, "old.txt", "old\n")

	entered := make(chan struct{})
	gate := make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()
	f.sink.onSave = func(context.Context, string, p.ProgressCommitMeta, string) error {
		blockOnce.Do(func() {
			close(entered)
			<-gate
		})
		return nil
	}

	f.tm.observeWorkerTool(ctx, old)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("old round progress save never started")
	}

	f.tm.stopWorker(ctx, operation{Action: "stop", To: "w", Summary: "withdraw old round"})
	// The production worker goroutine ends its cancelled round through
	// finishWorker, releasing the busy slot before the member is revived.
	f.tm.finishWorker(ctx, &workResult{id: "w", deleg: 1, base: f.base, err: context.Canceled})

	if err := f.tm.assign(ctx, operation{
		Action: "assign", assignID: "batch-redispatch",
		Assignments: []assignment{{ID: "w", Task: "fresh dispatch after withdrawal"}},
	}); err != nil {
		t.Fatalf("re-dispatch assign: %v", err)
	}
	// The new round runs while the old save is still blocked; wait for its
	// real finishWorker note before releasing the stale callback.
	progressWaitNote(t, f.sink, "worker w done: re-dispatched")
	newM := f.tm.members["w"]
	newHead := wtHeadSHA(t, newM)
	if newHead == oldHead {
		t.Fatal("re-dispatched round produced no new commit")
	}
	release()

	want := f.worker("w", 2, f.base, newHead, true)
	saves := progressWaitLatest(t, f.sink, "re-dispatched round replaces cleared worker", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{want})
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, f.base, f.base, "", f.digest, []p.ProgressWorker{want})
	for _, s := range saves[1:] {
		if hasWorkerHead(s.meta, "w", 1, oldHead) {
			t.Fatalf("late callback revived the withdrawn round %s: %+v", oldHead, s.meta)
		}
	}

	count := len(saves)
	f.tm.observeWorkerTool(ctx, newM)
	progressWaitNoMoreSaves(t, f.sink, count)
}

// TestWorkerProgressNewCommitDuringInFlightUpload: while the first upload is
// blocked, two more consecutive commits land and one observation collapses
// them to the latest reachable head through a single serialized saver.
func TestWorkerProgressNewCommitDuringInFlightUpload(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	m := f.dispatchWorker("w", `:`, []string{doneLine("unused")})
	head1 := wtCommitFile(t, m.wt, "f1.txt", "a\n")

	entered := make(chan struct{})
	gate := make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()
	f.sink.onSave = func(context.Context, string, p.ProgressCommitMeta, string) error {
		blockOnce.Do(func() {
			close(entered)
			<-gate
		})
		return nil
	}

	f.tm.observeWorkerTool(ctx, m)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first progress save never started")
	}

	// Two consecutive commits while the first upload is in flight; the later
	// observation must collapse them to head3, never uploading head2.
	head2 := wtCommitFile(t, m.wt, "f2.txt", "b\n")
	head3 := wtCommitFile(t, m.wt, "f3.txt", "c\n")
	if head1 == head2 || head2 == head3 {
		t.Fatalf("commits did not advance: %s %s %s", head1, head2, head3)
	}
	f.tm.observeWorkerTool(ctx, m)
	release()

	want := f.worker("w", 1, f.base, head3, false)
	saves := progressWaitLatest(t, f.sink, "latest reachable head after in-flight upload", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{want})
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, f.base, f.base, "", f.digest, []p.ProgressWorker{want})
	if f.sink.maxConcurrent() != 1 {
		t.Fatalf("progress saves overlapped: maxActive %d, want serial", f.sink.maxConcurrent())
	}
	for _, s := range saves {
		if hasWorkerHead(s.meta, "w", 1, head2) {
			t.Fatalf("intermediate reachable head %s was uploaded instead of collapsing to %s: %+v", head2, head3, s.meta)
		}
	}

	count := len(saves)
	f.tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, f.sink, count)
}

func waitProgressSavesStable(t *testing.T, sink *progressSink) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	stable := 0
	last := -1
	for time.Now().Before(deadline) {
		if n := len(sink.savesSnapshot()); n == last {
			stable++
		} else {
			stable, last = 0, n
		}
		if stable >= 20 { // 400ms without a new save
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestWorkerProgressPureReplyKeepsValidHandback: a pure reply on a resumed
// round starts as a normal assign for that round, and the worker's answer
// message matches it; the original valid handback stays the snapshot's only
// Worker item, with no new snapshot item for the reply round, and remains
// integrable.
func TestWorkerProgressPureReplyKeepsValidHandback(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	m := f.dispatchWorker("w",
		`case $n in 1) echo one > w.txt; git add w.txt && git commit -qm one ;; esac`,
		[]string{doneLine("first slice"), `{"name":"cv_talk","arguments":{"to":"lead","message":"status reply"}}`})

	res := f.tm.workerTurn(ctx, m, f.base, nil)
	if res.err != nil {
		t.Fatalf("round 1: %v", res.err)
	}
	head := wtHeadSHA(t, m)
	if f.tm.finishWorker(ctx, res) {
		t.Fatal("finishWorker round 1 unexpectedly scheduled a follow-up")
	}
	first := f.worker("w", 1, f.base, head, true)
	saves := progressWaitLatest(t, f.sink, "round 1 valid handback", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{first})
	beforeSaves := len(saves)

	if resumed, err := f.tm.deliver(ctx, "lead", "w", "please answer status"); err != nil || !resumed {
		t.Fatalf("deliver pure reply: resumed=%v err=%v", resumed, err)
	}
	f.waitWorkerIdle(m)

	// The reply round starts as a normal assign: exactly one for delegation 2.
	var assigns []p.Event
	for _, e := range eventsOfKind(t, f.sink.memSink, "assign") {
		if e.To == "w" && e.Delegation == 2 {
			assigns = append(assigns, e)
		}
	}
	if len(assigns) != 1 {
		t.Fatalf("reply round assign for w delegation 2: want exactly one, got %d: %+v", len(assigns), assigns)
	}
	if assigns[0].Agent != "lead" || assigns[0].Role != "lead" {
		t.Fatalf("reply round assign %+v is not a Lead assignment", assigns[0])
	}
	if assigns[0].WorkerSource != nil {
		t.Fatalf("current-session reply assign %+v must not carry a recovered WorkerSource", assigns[0])
	}
	if !strings.Contains(assigns[0].Text, "please answer status") {
		t.Fatalf("reply assign text %q lost task %q", assigns[0].Text, "please answer status")
	}
	// The worker's answer is one structured worker_answer event for that
	// round, alongside the delivered message text.
	var answers []p.Event
	for _, e := range eventsOfKind(t, f.sink.memSink, "worker_answer") {
		if e.Agent == "w" && e.To == "lead" {
			answers = append(answers, e)
		}
	}
	if len(answers) != 1 {
		t.Fatalf("worker_answer for the reply round: want exactly one, got %d: %+v", len(answers), answers)
	}
	if answers[0].Role != "worker" || answers[0].Delegation != 2 {
		t.Fatalf("worker_answer %+v does not match the reply round", answers[0])
	}
	if !slices.ContainsFunc(progressEventTexts(t, f.sink), func(txt string) bool {
		return strings.HasPrefix(txt, "message: ") && strings.Contains(txt, "status reply")
	}) {
		t.Fatalf("worker pure reply message was not delivered:\n%s", strings.Join(progressEventTexts(t, f.sink), "\n"))
	}
	for _, e := range eventsOfKind(t, f.sink.memSink, "done") {
		if e.Agent == "w" && e.Delegation >= 2 {
			t.Fatalf("pure reply recorded a new done handback: %+v", e)
		}
	}
	// The reply must not add a snapshot item: every save after the round —
	// and the final snapshot — still carries exactly the original handback.
	waitProgressSavesStable(t, f.sink)
	saves = f.sink.savesSnapshot()
	if len(saves) == 0 || len(saves) < beforeSaves {
		t.Fatalf("progress saves lost: before %d, after %d", beforeSaves, len(saves))
	}
	for _, s := range saves[beforeSaves:] {
		if !workersEqual(s.meta.Workers, []p.ProgressWorker{first}) {
			t.Fatalf("pure reply changed the Worker snapshot: %+v", s.meta)
		}
	}
	last := saves[len(saves)-1]
	if !workersEqual(last.meta.Workers, []p.ProgressWorker{first}) {
		t.Fatalf("final snapshot lost the original handback: %+v", last.meta)
	}

	// The original handback is still integrable after the pure reply.
	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"w"}}); err != nil {
		t.Fatalf("integrate original handback after pure reply: %v", err)
	} else if done {
		t.Fatal("integration unexpectedly finished the issue")
	}
	f.tm.mu.Lock()
	cand := f.tm.base
	f.tm.mu.Unlock()
	if cand == "" || cand == f.base {
		t.Fatalf("adoption produced no new candidate: %q", cand)
	}
	adopted := first
	adopted.AdoptedBy = cand
	saves = progressWaitLatest(t, f.sink, "original handback adopted after pure reply", func(s progressSave) bool {
		return s.meta.Candidate == cand && workersEqual(s.meta.Workers, []p.ProgressWorker{adopted})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, cand, f.digest, []p.ProgressWorker{adopted})
}

// TestWorkerProgressStopContinuationWithdrawsPriorResult: stopping the current
// continuation round removes both the unadopted previous handback and the
// continuation source, syncing the empty Workers list.
func TestWorkerProgressStopContinuationWithdrawsPriorResult(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	marker := filepath.Join(f.bin, "continuation.marker")
	release := filepath.Join(f.bin, "continuation.release")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("cleanup\n"), 0o644) })
	pre := fmt.Sprintf(`case $n in
1) echo one > w.txt; git add w.txt && git commit -qm one ;;
2) echo two > w2.txt; git add w2.txt && git commit -qm two; touch %q
   i=0; while [ ! -e %q ] && [ $i -lt 600 ]; do sleep 0.025; i=$((i+1)); done
   [ -e %q ] || exit 9 ;;
esac`, marker, release, release)
	m := f.dispatchWorker("w", pre, []string{doneLine("first slice"), doneLine("second slice")})

	res := f.tm.workerTurn(ctx, m, f.base, nil)
	if res.err != nil {
		t.Fatalf("round 1: %v", res.err)
	}
	head1 := wtHeadSHA(t, m)
	if f.tm.finishWorker(ctx, res) {
		t.Fatal("finishWorker round 1 unexpectedly scheduled a follow-up")
	}
	first := f.worker("w", 1, f.base, head1, true)
	saves := progressWaitLatest(t, f.sink, "round 1 confirmed", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{first})

	if resumed, err := f.tm.deliver(ctx, "lead", "w", "continue with second slice"); err != nil || !resumed {
		t.Fatalf("deliver continuation: resumed=%v err=%v", resumed, err)
	}
	waitPath(t, marker)
	head2 := wtHeadSHA(t, m)
	if head2 == head1 {
		t.Fatal("continuation round produced no new commit")
	}
	second := f.worker("w", 2, head1, head2, false)
	f.tm.observeWorkerTool(ctx, m)
	saves = progressWaitLatest(t, f.sink, "continuation pending snapshot with retained prior", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first, second})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{first, second})
	assertContinuationAssign(t, f.sink, "w", 2, "continue with second slice")
	before := len(saves)

	f.tm.stopWorker(ctx, operation{Action: "stop", To: "w", Summary: "withdraw continuation round"})
	f.waitBackground()
	saves = progressWaitLatest(t, f.sink, "stop continuation clears prior and current workers", func(s progressSave) bool {
		return len(s.meta.Workers) == 0
	})
	if len(saves) <= before {
		t.Fatalf("stop continuation did not save an empty Workers snapshot: before %d, after %d", before, len(saves))
	}
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, nil)
	assertStopNamesSource(t, f.sink, p.WorkerSource{Session: f.session, Member: "w", Delegation: 1})
	assertStopNamesSource(t, f.sink, p.WorkerSource{Session: f.session, Member: "w", Delegation: 2})

	count := len(saves)
	if _, done, err := f.tm.integrateResults(ctx, operation{Action: "integrate", Integrate: []string{"w"}}); err != nil || done {
		t.Fatalf("withdrawn continuation must not be integrable: done=%v err=%v", done, err)
	}
	if !f.sink.hasEvent("note", "cannot integrate w") {
		t.Fatalf("withdrawn continuation was not refused for integration:\n%s", strings.Join(progressEventTexts(t, f.sink), "\n"))
	}
	f.tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, f.sink, count)
}

// TestWorkerProgressUploadFailureKeepsConfirmedAndTaskError: a failed upload
// keeps the earlier confirmed version, preserves the Worker task's original
// failure, reports a bounded redacted phase+cause diagnostic, and the next
// observation resends the locally committed head.
func TestWorkerProgressUploadFailureKeepsConfirmedAndTaskError(t *testing.T) {
	f := newProgressLifecycle(t)
	ctx := t.Context()
	const secret = "ghp_FailSecret999"
	marker := filepath.Join(f.bin, "failure.marker")
	release := filepath.Join(f.bin, "failure.release")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("cleanup\n"), 0o644) })
	pre := fmt.Sprintf(`case $n in
1) echo one > w.txt; git add w.txt && git commit -qm one ;;
2) echo two > w2.txt; git add w2.txt && git commit -qm two; touch %q
   i=0; while [ ! -e %q ] && [ $i -lt 600 ]; do sleep 0.025; i=$((i+1)); done
   [ -e %q ] || exit 9
   echo TASKERR >&2; exit 7 ;;
esac`, marker, release, release)
	m := f.dispatchWorker("w", pre, []string{doneLine("first slice"), doneLine("second slice")})

	res1 := f.tm.workerTurn(ctx, m, f.base, nil)
	if res1.err != nil {
		t.Fatalf("round 1: %v", res1.err)
	}
	head1 := wtHeadSHA(t, m)
	if f.tm.finishWorker(ctx, res1) {
		t.Fatal("finishWorker round 1 unexpectedly scheduled a follow-up")
	}
	first := f.worker("w", 1, f.base, head1, true)
	saves := progressWaitLatest(t, f.sink, "round 1 confirmed", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first})
	})
	assertProgressMeta(t, saves[len(saves)-1], f.base, f.base, "", f.digest, []p.ProgressWorker{first})

	var failUpload atomic.Bool
	failUpload.Store(true)
	f.sink.onSave = func(_ context.Context, _ string, _ p.ProgressCommitMeta, _ string) error {
		if !failUpload.Load() {
			return nil
		}
		return errors.New("pre-receive hook declined: token=" + secret + " rejected push")
	}

	// Deliver a second round on the same clone. It commits head2, then waits
	// before failing the Worker task so the committed head can be observed
	// through the real running-round entry while the upload fails.
	if resumed, err := f.tm.deliver(ctx, "lead", "w", "second slice"); err != nil || !resumed {
		t.Fatalf("deliver second round: resumed=%v err=%v", resumed, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second round did not commit and reach the marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	head2 := wtHeadSHA(t, m)
	if head2 == head1 {
		t.Fatal("failed second round produced no committed head")
	}
	wantSecond := f.worker("w", 2, head1, head2, false)

	// Observe the locally committed head while the round is active under
	// the failing saver.
	f.tm.observeWorkerTool(ctx, m)
	saves = progressWaitLatest(t, f.sink, "failed upload attempt for head2", func(s progressSave) bool {
		return workersEqual(s.meta.Workers, []p.ProgressWorker{first, wantSecond})
	})
	failedAttempts := 0
	for _, s := range saves {
		if workersEqual(s.meta.Workers, []p.ProgressWorker{first, wantSecond}) {
			failedAttempts++
		}
	}
	if failedAttempts == 0 {
		t.Fatal("no upload attempt for the locally committed head2")
	}

	// A bounded, redacted phase+cause diagnostic reports the upload failure.
	texts := progressWaitNote(t, f.sink, "pre-receive")
	var notes []string
	for _, txt := range texts {
		if strings.HasPrefix(txt, "note: ") && strings.Contains(txt, "progress") && strings.Contains(txt, "pre-receive") {
			notes = append(notes, txt)
		}
	}
	if len(notes) == 0 {
		t.Fatalf("no worker progress upload-failure diagnostic:\n%s", strings.Join(texts, "\n"))
	}
	for _, txt := range notes {
		if strings.Contains(txt, secret) {
			t.Fatalf("diagnostic leaked the secret: %s", txt)
		}
		if strings.Contains(txt, "\n") || len(txt) > 8<<10 {
			t.Fatalf("diagnostic is not a bounded single line: %s", txt)
		}
		if !strings.Contains(txt, "pre-receive") {
			t.Fatalf("diagnostic lost the failure cause: %s", txt)
		}
	}

	// Local committed and server confirmed stay distinct: after the saver
	// recovers, the next observation while the round is still active
	// resends the same head2 snapshot.
	beforeResend := len(f.sink.savesSnapshot())
	failUpload.Store(false)
	f.tm.observeWorkerTool(ctx, m)
	saves = progressWait(t, f.sink, "resend after recovered upload", func(ss []progressSave) bool {
		if len(ss) <= beforeResend {
			return false
		}
		last := ss[len(ss)-1]
		return workersEqual(last.meta.Workers, []p.ProgressWorker{first, wantSecond})
	})
	last := saves[len(saves)-1]
	assertProgressMeta(t, last, f.base, f.base, "", f.digest, []p.ProgressWorker{first, wantSecond})
	resendSaves := 0
	for _, s := range saves {
		if workersEqual(s.meta.Workers, []p.ProgressWorker{first, wantSecond}) {
			resendSaves++
		}
	}
	if resendSaves <= failedAttempts {
		t.Fatalf("recovered observation did not resend head2: attempts %d -> %d", failedAttempts, resendSaves)
	}

	// Let the Worker task fail with its own error; the upload failure and
	// its diagnostic never mask the original task failure.
	if err := os.WriteFile(release, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	texts = progressWaitNote(t, f.sink, "worker w failed:")
	if !slices.ContainsFunc(texts, func(txt string) bool {
		return strings.HasPrefix(txt, "note: worker w failed:") && strings.Contains(txt, "TASKERR")
	}) {
		t.Fatalf("upload failure masked the original task error:\n%s", strings.Join(texts, "\n"))
	}
	for _, txt := range progressEventTexts(t, f.sink) {
		if strings.HasPrefix(txt, "note: worker w failed:") && strings.Contains(txt, secret) {
			t.Fatalf("task failure diagnostic leaked the upload secret: %s", txt)
		}
	}
}
