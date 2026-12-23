package team

// #803 worker incremental progress sync, black-box lifecycle tests.
//
// Every scenario drives the member through the real behavior surface —
// workerTurn with scripted cv_done rounds, the tool-return observation
// entry point, the send callback, the lifecycle reset points — and
// asserts on the complete snapshots the progress saver received and on
// the diagnostics the sink recorded. No test inspects member.sync or any
// other skeleton-internal field: the saved ProgressCommitMeta (sources,
// base, digest, expect) and the sink notes are the observable contract.
//
// Covered scenarios:
//
//   - cv_done's automatic capture commit syncs even when the Worker never
//     committed itself; discussion/verification-style members never sync;
//     an unchanged HEAD and status after confirmation never resends.
//   - Same-SHA lifecycle states: finish, reclaim continuation (追加续派),
//     adoption with an advanced baseline, and withdrawal of the last item
//     each leave the re-claim state correct even though the clone HEAD is
//     unchanged — a cleared or unchanged diff is a real state, not a skip.
//   - A new commit landing while an upload is in flight: observations
//     coalesce, the saver stays serialized, and the latest reachable head
//     of the consecutive run is what ends up confirmed.
//   - A late success callback after withdrawal or re-dispatch drops and
//     never revives a cleared round.
//   - An upload failure keeps the previous confirmed version and the
//     original task result, reports a bounded redacted phase+cause note,
//     and the next observation still resends (local committed vs server
//     confirmed stay distinct).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// progressLifecycleFixture builds the trusted repository, one live worker
// member with a scripted multi-round model (pre runs on every invocation;
// the turn counter $n selects the round's shell work), a progressSink and
// the team's devProgress wired to it. The member starts a live round on
// base with deleg 1.
func progressLifecycleFixture(t *testing.T, pre string, lines []string) (*team, *member, *progressSink, string) {
	t.Helper()
	parallelSyncTest(t)
	repo, bin, dir := serialFixture(t)
	base := headSHA(t, repo)
	sink := &progressSink{memSink: &memSink{repo: repo}}
	ctx := t.Context()
	job := baseJob(repo)
	job.Base, job.Digest = base, "digest-803"
	tm := &team{
		repo: repo, dir: dir, branch: "clickvibe/progress-803",
		base: base, oldRef: base, job: job, sink: sink,
		progressSaver: sink, progressExpect: "", progressParent: ctx,
		members: map[string]*member{}, res: map[string]*workResult{},
		inbox: map[string][]msg{}, busy: map[string]bool{},
	}
	wt, err := tm.worktree(ctx, base, "w")
	if err != nil {
		t.Fatal(err)
	}
	m := &member{
		id: "w", role: "worker", running: true, wt: wt, start: base, deleg: 1,
		argv: fakeModelIn(t, bin, "worker", pre, lines),
	}
	tm.members[m.id] = m
	tm.progress = newDevProgress(ctx, tm, sink, repo, "")
	t.Cleanup(func() { tm.cleanup(context.Background()) })
	return tm, m, sink, base
}

// progressWaitSaves waits until at least n progress saves reached the
// saver, then returns a snapshot of all of them.
func progressWaitSaves(t *testing.T, sink *progressSink, n int) []progressSave {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if saves := sink.savesSnapshot(); len(saves) >= n {
			return saves
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d progress saves, got %d", n, len(sink.savesSnapshot()))
	return nil
}

// progressWaitNoMoreSaves proves no additional save lands within a short
// bounded window after the last awaited one.
func progressWaitNoMoreSaves(t *testing.T, sink *progressSink, count int) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if len(sink.savesSnapshot()) > count {
			t.Fatalf("unexpected extra progress save: want %d, got %d", count, len(sink.savesSnapshot()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// progressWaitNote waits until some sink event mentions substr, and
// returns every recorded event text.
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

func progressEventTexts(t *testing.T, sink *progressSink) []string {
	t.Helper()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := make([]string, 0, len(sink.events))
	for _, e := range sink.events {
		out = append(out, e.Kind+": "+e.Text)
	}
	return out
}

// wtHeadSHA reads the member clone's full HEAD SHA through git.
func wtHeadSHA(t *testing.T, m *member) string {
	t.Helper()
	head, err := revParse(t.Context(), m.wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// wtCommitFile commits one file in the member clone, the way a Worker's
// own shell would, and returns the new full HEAD.
func wtCommitFile(t *testing.T, m *member, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.wt, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, m.wt, "add", name)
	privateGitTestRun(t, m.wt, "-c", "user.name=w", "-c", "user.email=w@w", "commit", "-qm", "add "+name)
	return wtHeadSHA(t, m)
}

// assertWorkerSnapshot pins the complete per-worker snapshot contract:
// sources carry exactly the observed head, base names the effective round
// baseline, digest binds the claim, and expect is the claim's version.
func assertWorkerSnapshot(t *testing.T, save progressSave, wantBase, wantDigest, wantHead string) {
	t.Helper()
	meta := save.meta
	if meta.Base != wantBase {
		t.Fatalf("snapshot base %q, want round base %q (full meta: %+v)", meta.Base, wantBase, meta)
	}
	if meta.Digest != wantDigest {
		t.Fatalf("snapshot digest %q, want claim digest %q", meta.Digest, wantDigest)
	}
	if len(meta.Sources) != 1 || meta.Sources[0] != wantHead {
		t.Fatalf("snapshot sources %v, want exactly the observed head %s", meta.Sources, wantHead)
	}
}

// TestWorkerProgressSyncsDoneAutoCommit: the Worker never runs git itself;
// cv_done's automatic capture commit must sync after the tool returns, a
// non-worker copy never syncs, and the confirmed same-HEAD state never
// resends.
func TestWorkerProgressSyncsDoneAutoCommit(t *testing.T) {
	tm, m, sink, base := progressLifecycleFixture(t,
		`echo written > auto.txt`,
		[]string{`{"name":"cv_done","arguments":{"summary":"auto commit"}}`})
	ctx := t.Context()

	res := tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("worker turn: %v", res.err)
	}
	if res.summary != "auto commit" {
		t.Fatalf("task summary disturbed: %+v", res)
	}
	if st := privateGitTestRun(t, m.wt, "status", "--porcelain"); st != "" {
		t.Fatalf("cv_done left the worktree dirty, capture commit missing:\n%s", st)
	}
	head := wtHeadSHA(t, m)

	// A discussion-style copy over the same clone must never sync.
	other := &member{id: "d", role: "review", wt: m.wt, start: base, deleg: 1}
	tm.members[other.id] = other

	tm.observeWorkerTool(ctx, m)
	tm.observeWorkerTool(ctx, other)

	saves := progressWaitSaves(t, sink, 1)
	assertWorkerSnapshot(t, saves[0], base, "digest-803", head)
	if saves[0].expect != "" {
		t.Fatalf("snapshot expect %q, want the claim's empty initial version", saves[0].expect)
	}

	// Same HEAD, same cleanliness after confirmation: no resend, and the
	// ineligible member never produced anything.
	tm.observeWorkerTool(ctx, m)
	tm.observeWorkerTool(ctx, other)
	progressWaitNoMoreSaves(t, sink, 1)
}

// TestWorkerProgressSameSHALifecycleStates walks finish → 追加续派 →
// adoption with an advanced baseline → withdrawal of the last item. Every
// round after the first leaves the clone HEAD unchanged, and the saved
// state must still be correct: a re-dispatched round re-syncs at the same
// SHA, the adopted round names the new baseline, and a withdrawn member is
// no longer observed at all.
func TestWorkerProgressSameSHALifecycleStates(t *testing.T) {
	tm, m, sink, base := progressLifecycleFixture(t,
		`case $n in
1) echo one > w.txt; git add w.txt && git commit -qm one ;;
2) : ;;
3) : ;;
esac`,
		[]string{
			`{"name":"cv_done","arguments":{"summary":"first slice"}}`,
			`{"name":"cv_done","arguments":{"summary":"nothing more"}}`,
			`{"name":"cv_done","arguments":{"summary":"follow-up done"}}`,
		})
	ctx := t.Context()
	const digest = "digest-803"

	// Round 1: the Worker commits itself and finishes; the head confirms.
	res := tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("round 1: %v", res.err)
	}
	head := wtHeadSHA(t, m)
	tm.observeWorkerTool(ctx, m)
	assertWorkerSnapshot(t, progressWaitSaves(t, sink, 1)[0], base, digest, head)

	// 追加续派: a new delegation round on the same clone at the same SHA.
	// The state was reset, so the empty diff must sync again even though
	// the head is unchanged.
	m.deleg = 2
	tm.resetWorkerProgress(m)
	res = tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("reclaim continuation: %v", res.err)
	}
	if wtHeadSHA(t, m) != head {
		t.Fatalf("continuation moved the clone HEAD: %s -> %s", head, wtHeadSHA(t, m))
	}
	tm.observeWorkerTool(ctx, m)
	assertWorkerSnapshot(t, progressWaitSaves(t, sink, 2)[1], base, digest, head)

	// Adoption: the Lead integrates the worker's commits and then a
	// teammate's, advancing the integration baseline past the clone HEAD.
	first, err := captureCommits(ctx, tm.repo, m.wt, base, m.id)
	if err != nil || len(first) != 1 {
		t.Fatalf("capture for adoption: %v %v", first, err)
	}
	adopted, err := integrate(ctx, tm.repo, tm.dir, base, first)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	tw, err := tm.worktree(ctx, adopted, "teammate")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tw, "teammate.txt"), []byte("teammate"), 0o600); err != nil {
		t.Fatal(err)
	}
	teammate, err := captureCommits(ctx, tm.repo, tw, adopted, "a")
	if err != nil || len(teammate) != 1 {
		t.Fatalf("teammate capture: %v %v", teammate, err)
	}
	roundBase, err := integrate(ctx, tm.repo, tm.dir, adopted, teammate)
	if err != nil {
		t.Fatalf("teammate integrate: %v", err)
	}
	tm.base = roundBase

	// Follow-up on the adopted baseline, clone HEAD still unchanged: the
	// snapshot must carry the new round base, not the stale one.
	m.deleg = 3
	tm.resetWorkerProgress(m)
	res = tm.workerTurn(ctx, m, roundBase, nil)
	if res.err != nil {
		t.Fatalf("follow-up round: %v", res.err)
	}
	tm.observeWorkerTool(ctx, m)
	assertWorkerSnapshot(t, progressWaitSaves(t, sink, 3)[2], roundBase, digest, head)

	// Withdrawal of the last item: the stopped member is no longer
	// observed, and its state is cleared.
	m.stopped = true
	tm.resetWorkerProgress(m)
	tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, sink, 3)
}

// TestWorkerProgressNewCommitDuringInFlightUpload: the first upload blocks
// mid-flight, a second commit lands, and the observation that runs during
// the in-flight upload must coalesce so the latest reachable head of the
// consecutive run is what ends up saved — through one serialized saver.
func TestWorkerProgressNewCommitDuringInFlightUpload(t *testing.T) {
	tm, m, sink, base := progressLifecycleFixture(t,
		`echo a > f1.txt; git add f1.txt && git commit -qm c1`,
		[]string{`{"name":"cv_done","arguments":{"summary":"slice"}}`})
	ctx := t.Context()

	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	sink.onSave = func(_ context.Context, _ string, _ protocol.ProgressCommitMeta, _ string) error {
		once.Do(func() {
			close(entered)
			<-gate
		})
		return nil
	}

	res := tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("worker turn: %v", res.err)
	}
	head1 := wtHeadSHA(t, m)

	tm.observeWorkerTool(ctx, m)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first save never started")
	}

	// A consecutive commit lands while the upload is still in flight; the
	// tool returned again, so observation runs once more.
	head2 := wtCommitFile(t, m, "f2.txt", "b\n")
	if head2 == head1 {
		t.Fatal("consecutive commit did not advance the clone HEAD")
	}
	tm.observeWorkerTool(ctx, m)

	close(gate)
	deadline := time.Now().Add(10 * time.Second)
	for {
		saves := sink.savesSnapshot()
		if len(saves) > 0 && len(saves[len(saves)-1].meta.Sources) == 1 && saves[len(saves)-1].meta.Sources[0] == head2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("latest reachable head %s never confirmed; saves: %+v", head2, saves)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sink.maxActive != 1 {
		t.Fatalf("progress saves overlapped: maxActive %d, want serial", sink.maxActive)
	}

	// The latest head is confirmed; further unchanged observation is quiet.
	tm.observeWorkerTool(ctx, m)
	progressWaitNoMoreSaves(t, sink, len(sink.savesSnapshot()))
}

// TestWorkerProgressLateCallbackAfterWithdraw: a withdrawn round's late
// success callback must drop, and the re-dispatched round must still sync
// its own new head — a stale confirmation never revives cleared state.
func TestWorkerProgressLateCallbackAfterWithdraw(t *testing.T) {
	tm, m, sink, base := progressLifecycleFixture(t,
		`case $n in
1) echo one > w.txt; git add w.txt && git commit -qm one ;;
2) echo two > w2.txt; git add w2.txt && git commit -qm two ;;
esac`,
		[]string{
			`{"name":"cv_done","arguments":{"summary":"first slice"}}`,
			`{"name":"cv_done","arguments":{"summary":"second slice"}}`,
		})
	ctx := t.Context()
	const digest = "digest-803"

	res := tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("round 1: %v", res.err)
	}
	head1 := wtHeadSHA(t, m)
	tm.observeWorkerTool(ctx, m)
	assertWorkerSnapshot(t, progressWaitSaves(t, sink, 1)[0], base, digest, head1)

	// Withdrawal clears the round; a late callback from that round must be
	// dropped even though it reports success.
	staleDeleg, staleWt := m.deleg, m.wt
	m.stopped = true
	tm.resetWorkerProgress(m)
	tm.confirmWorkerProgress(m, staleDeleg, staleWt, head1, true, nil)

	// The member is re-dispatched (fresh round), commits again, and the
	// new head must sync: nothing was revived into a false confirmation.
	m.stopped = false
	m.deleg = staleDeleg + 1
	res = tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("re-dispatched round: %v", res.err)
	}
	head2 := wtHeadSHA(t, m)
	if head2 == head1 {
		t.Fatal("re-dispatched round produced no new commit")
	}
	tm.observeWorkerTool(ctx, m)
	assertWorkerSnapshot(t, progressWaitSaves(t, sink, 2)[1], base, digest, head2)
}

// TestWorkerProgressUploadFailureKeepsConfirmedAndTaskError: an upload
// failure keeps the previous confirmed version, the next observation still
// resends the locally committed head (local committed vs server confirmed
// stay distinct), a bounded redacted diagnostic names the failure, and the
// worker's own task result is never masked.
func TestWorkerProgressUploadFailureKeepsConfirmedAndTaskError(t *testing.T) {
	tm, m, sink, base := progressLifecycleFixture(t,
		`case $n in
1) echo one > w.txt; git add w.txt && git commit -qm one ;;
2) echo two > w2.txt; git add w2.txt && git commit -qm two ;;
esac`,
		[]string{
			`{"name":"cv_done","arguments":{"summary":"first slice"}}`,
			`{"name":"cv_done","arguments":{"summary":"second slice"}}`,
		})
	ctx := t.Context()
	const digest = "digest-803"
	const secret = "ghp_FailSecret999"

	res := tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("round 1: %v", res.err)
	}
	head1 := wtHeadSHA(t, m)
	tm.observeWorkerTool(ctx, m)
	assertWorkerSnapshot(t, progressWaitSaves(t, sink, 1)[0], base, digest, head1)

	// Every later upload fails the way a remote would.
	sink.onSave = func(_ context.Context, _ string, _ protocol.ProgressCommitMeta, _ string) error {
		return errors.New("pre-receive hook declined: token=" + secret + " rejected push")
	}

	res = tm.workerTurn(ctx, m, base, nil)
	if res.err != nil {
		t.Fatalf("upload failure masked the task result: %v", res.err)
	}
	if res.summary != "second slice" {
		t.Fatalf("task summary disturbed by the upload failure: %+v", res)
	}
	head2 := wtHeadSHA(t, m)

	// The locally committed head is not confirmed: observation resends it.
	tm.observeWorkerTool(ctx, m)
	saves := progressWaitSaves(t, sink, 2)
	assertWorkerSnapshot(t, saves[1], base, digest, head2)

	// A bounded, redacted diagnostic reports the failure phase and cause.
	texts := progressWaitNote(t, sink, "progress")
	var notes []string
	for _, txt := range texts {
		if strings.HasPrefix(txt, "note: ") && strings.Contains(txt, "progress") {
			notes = append(notes, txt)
		}
	}
	if len(notes) == 0 {
		t.Fatalf("no upload-failure diagnostic:\n%s", strings.Join(texts, "\n"))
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
}
