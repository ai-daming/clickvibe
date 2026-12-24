package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func waitForTeam(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func workerCommit(t *testing.T, wt, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	syncTestRun(t, wt, "add", name)
	syncTestRun(t, wt, "-c", "user.name=w", "-c", "user.email=w@w", "-c", "commit.gpgsign=false", "commit", "-qm", msg)
	return syncTestRun(t, wt, "rev-parse", "HEAD")
}

func observeTeamFixture(t *testing.T) (*team, *member, string, string, *progressSink) {
	t.Helper()
	tm, m, repo, base := syncBaselineFixture(t)
	sink := &progressSink{memSink: &memSink{repo: repo}}
	tm.sink = sink.memSink
	job := baseJob(repo)
	job.Base = base
	job.Digest = strings.Repeat("d", 64)
	job.ProgressFormat = p.ProgressFormatV2
	tm.job = job
	tm.session = p.RunSession("observe-claim")
	tm.progressSaver = sink
	tm.progressParent = context.Background()
	tm.progressStart = base
	tm.busy = map[string]bool{m.id: true}
	tm.res = map[string]*workResult{}
	tm.inbox = map[string][]msg{}
	m.deleg = 1
	m.sync = workerSyncState{}
	t.Cleanup(func() { tm.finishProgress(true) })
	return tm, m, repo, base, sink
}

func TestObserveWorkerToolSyncsLatestCommittedHeadOnly(t *testing.T) {
	tm, m, repo, base, sink := observeTeamFixture(t)
	one := workerCommit(t, m.wt, "one.txt", "one\n", "first")
	two := workerCommit(t, m.wt, "two.txt", "two\n", "second")
	// An uncommitted edit must never enter the snapshot or its commit.
	if err := os.WriteFile(filepath.Join(m.wt, "dirty.txt"), []byte("secret wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tm.observeWorkerTool(t.Context(), m)
	waitForTeam(t, "first worker progress save", func() bool { return len(sink.savesSnapshot()) >= 1 })
	saves := sink.savesSnapshot()
	if len(saves) != 1 {
		t.Fatalf("one observation after two commits must send one latest snapshot, got %d: %+v", len(saves), saves)
	}
	meta := saves[0].meta
	if meta.Start != base || meta.Base != base || meta.Candidate != "" || meta.Digest != tm.job.Digest || len(meta.Sources) != 0 {
		t.Fatalf("snapshot metadata = %+v", meta)
	}
	if len(meta.Workers) != 1 {
		t.Fatalf("snapshot Workers = %+v", meta.Workers)
	}
	w := meta.Workers[0]
	if w.Session != tm.session || w.Member != m.id || w.Delegation != 1 || w.Start != base || w.Head != two || w.HandedBack || w.AdoptedBy != "" {
		t.Fatalf("Worker entry = %+v, want latest head %s from %s", w, two, base)
	}
	if ok, err := gitIsAncestor(t.Context(), repo, one, two); err != nil || !ok {
		t.Fatalf("trusted repo lacks imported history one->two: %v %v", ok, err)
	}
	if err := privateGitTestRunErr(t, repo, "cat-file", "-e", two+":dirty.txt"); err == nil {
		t.Fatal("uncommitted edit entered the saved commit")
	}
	waitForTeam(t, "confirmed head", func() bool {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		return m.sync.head == two
	})
	// Unchanged HEAD/status is a cheap no-op.
	tm.observeWorkerTool(t.Context(), m)
	time.Sleep(80 * time.Millisecond)
	if got := len(sink.savesSnapshot()); got != 1 {
		t.Fatalf("unchanged checkout re-uploaded: saves=%d", got)
	}

	// Non-worker copies, stopped members and unassigned members are never observed.
	other := workerCommit(t, m.wt, "three.txt", "three\n", "third")
	checks := []*member{
		{id: "lead", role: "lead", wt: m.wt, start: base, deleg: 1},
		{id: "review", role: "reviewer", wt: m.wt, start: base, deleg: 1},
		{id: "stopped", role: "worker", wt: m.wt, start: base, deleg: 1, stopped: true},
		{id: "unassigned", role: "worker", wt: m.wt, start: base},
		{id: "noclone", role: "worker", start: base, deleg: 1},
	}
	for _, c := range checks {
		tm.members[c.id] = c
		tm.observeWorkerTool(t.Context(), c)
	}
	time.Sleep(60 * time.Millisecond)
	if got := len(sink.savesSnapshot()); got != 1 {
		t.Fatalf("ineligible member synced HEAD %s: saves=%d", short(other), got)
	}
}

func TestObserveWorkerToolKeepsNewHeadWhileEarlierSaveInflight(t *testing.T) {
	tm, m, _, base, sink := observeTeamFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var hookMu sync.Mutex
	blocked := false
	sink.onSave = func(ctx context.Context, _ string, meta p.ProgressCommitMeta, _ string) error {
		hookMu.Lock()
		if !blocked {
			blocked = true
			hookMu.Unlock()
			once.Do(func() { close(entered) })
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		}
		hookMu.Unlock()
		return nil
	}
	one := workerCommit(t, m.wt, "one.txt", "1\n", "one")
	tm.observeWorkerTool(t.Context(), m)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first save never entered")
	}
	// A newer commit arrives while the first snapshot is still uploading.
	two := workerCommit(t, m.wt, "two.txt", "2\n", "two")
	tm.observeWorkerTool(t.Context(), m)
	close(release)
	waitForTeam(t, "two serial saves", func() bool { return len(sink.savesSnapshot()) >= 2 })
	saves := sink.savesSnapshot()
	if len(saves) != 2 {
		t.Fatalf("want two serial snapshots, got %d: %+v", len(saves), saves)
	}
	if saves[0].meta.Workers[0].Head != one || saves[1].meta.Workers[0].Head != two {
		t.Fatalf("heads lost while in flight: %s then %s, want %s then %s",
			short(saves[0].meta.Workers[0].Head), short(saves[1].meta.Workers[0].Head), short(one), short(two))
	}
	if sink.maxConcurrent() != 1 {
		t.Fatalf("saves overlapped: max concurrency %d", sink.maxConcurrent())
	}
	waitForTeam(t, "confirmed latest head", func() bool {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		return m.sync.head == two
	})
	if saves[1].meta.Start != base {
		t.Fatalf("later snapshot start = %s, want %s", saves[1].meta.Start, base)
	}
}

func TestObserveWorkerToolUploadFailureKeepsConfirmedAndRetries(t *testing.T) {
	tm, m, _, base, sink := observeTeamFixture(t)
	one := workerCommit(t, m.wt, "one.txt", "1\n", "one")
	tm.observeWorkerTool(t.Context(), m)
	waitForTeam(t, "confirmed first head", func() bool {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		return m.sync.head == one
	})
	const secret = "ghp_WorkerProgressSecret123"
	two := workerCommit(t, m.wt, "two.txt", "2\n", "two")
	var failMu sync.Mutex
	failNext := true
	sink.onSave = func(ctx context.Context, _ string, _ p.ProgressCommitMeta, _ string) error {
		failMu.Lock()
		fail := failNext
		failNext = false
		failMu.Unlock()
		if fail {
			return fmt.Errorf("upload failed Authorization: Bearer %s", secret)
		}
		return nil
	}
	tm.observeWorkerTool(t.Context(), m)
	waitForTeam(t, "failed save attempt", func() bool {
		return sink.hasEvent("note", "development progress save failed")
	})
	tm.mu.Lock()
	confirmed := m.sync.head
	seenValid := m.sync.seenValid
	tm.mu.Unlock()
	if confirmed != one || seenValid {
		t.Fatalf("failed upload boundary: confirmed=%s seenValid=%v, want %s/false", short(confirmed), seenValid, short(one))
	}
	var failureNote string
	sink.mu.Lock()
	for _, ev := range sink.events {
		if ev.Kind == "note" && strings.Contains(ev.Text, "development progress save failed") {
			failureNote = ev.Text
		}
	}
	sink.mu.Unlock()
	if failureNote == "" || strings.Contains(failureNote, secret) || !strings.Contains(failureNote, "[redacted]") ||
		!strings.Contains(failureNote, "upload:") {
		t.Fatalf("failure diagnostic lost phase/redaction: %q", failureNote)
	}
	// The next observation of the same committed head retries and advances.
	before := len(sink.savesSnapshot())
	tm.observeWorkerTool(t.Context(), m)
	waitForTeam(t, "retry confirmed", func() bool {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		return m.sync.head == two
	})
	saves := sink.savesSnapshot()
	if len(saves) <= before {
		t.Fatalf("failed upload was not retried on the next observation: saves=%d", len(saves))
	}
	last := saves[len(saves)-1].meta
	if len(last.Workers) != 1 || last.Workers[0].Head != two || last.Workers[0].Start != base {
		t.Fatalf("retried snapshot = %+v", last)
	}
}

func TestObserveWorkerToolLateCallbackAfterRedispatchDoesNotRevive(t *testing.T) {
	tm, m, _, _, sink := observeTeamFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sink.onSave = func(ctx context.Context, _ string, _ p.ProgressCommitMeta, _ string) error {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	old := workerCommit(t, m.wt, "old.txt", "old\n", "old round")
	tm.observeWorkerTool(t.Context(), m)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("save never entered")
	}
	// The member moves to a new delegation round while the old callback is
	// still in flight; the old confirmation must not revive its head.
	tm.mu.Lock()
	m.deleg = 2
	m.sync = workerSyncState{}
	tm.progressWorkers = nil
	tm.mu.Unlock()
	close(release)
	waitForTeam(t, "old save finished", func() bool { return len(sink.savesSnapshot()) >= 1 })
	time.Sleep(80 * time.Millisecond)
	tm.mu.Lock()
	head, seen := m.sync.head, m.sync.seenValid
	tm.mu.Unlock()
	if head != "" || seen {
		t.Fatalf("stale callback revived old round: head=%q seen=%v (old=%s)", head, seen, short(old))
	}
}

func TestProgressRequestReplacesInflightSnapshotWithConfirmedState(t *testing.T) {
	tm, m, _, base, sink := observeTeamFixture(t)
	emptyKey := p.ProgressCommitMessage(p.ProgressCommitMeta{
		Start: base, Base: base, Digest: tm.job.Digest, Workers: []p.ProgressWorker{},
	})
	// First confirmed snapshot A (empty Workers).
	tm.queueV2Progress(t.Context())
	waitForTeam(t, "confirmed empty snapshot", func() bool { return len(sink.savesSnapshot()) >= 1 })
	if got := p.ProgressCommitMessage(sink.savesSnapshot()[0].meta); got != emptyKey {
		t.Fatalf("first snapshot = %q, want %q", got, emptyKey)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	sink.onSave = func(ctx context.Context, _ string, _ p.ProgressCommitMeta, _ string) error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// B: a worker head is in flight.
	head := workerCommit(t, m.wt, "b.txt", "b\n", "b")
	source := p.WorkerSource{Session: tm.session, Member: m.id, Delegation: m.deleg}
	tm.mu.Lock()
	_, full := tm.upsertProgressWorkerLocked(source, base, head, false)
	tm.mu.Unlock()
	if full {
		t.Fatal("worker entry did not fit")
	}
	tm.queueV2Progress(t.Context())
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("B save never entered")
	}
	// Withdrawal returns to A while B is still uploading; request must not
	// skip merely because A equals lastSavedKey.
	tm.mu.Lock()
	m.stopped = true
	m.sync = workerSyncState{}
	tm.removeProgressWorkersLocked([]p.WorkerSource{source})
	tm.mu.Unlock()
	tm.queueV2Progress(t.Context())
	close(release)
	waitForTeam(t, "cleared snapshot after B", func() bool { return len(sink.savesSnapshot()) >= 3 })
	saves := sink.savesSnapshot()
	if len(saves) != 3 {
		t.Fatalf("want A, B, A saves, got %d: %+v", len(saves), saves)
	}
	if got := p.ProgressCommitMessage(saves[1].meta); got == emptyKey {
		t.Fatalf("middle snapshot did not carry B: %+v", saves[1].meta)
	}
	if got := p.ProgressCommitMessage(saves[2].meta); got != emptyKey || len(saves[2].meta.Workers) != 0 {
		t.Fatalf("withdrawal did not clear the last Worker: %+v (key %q want %q)", saves[2].meta, got, emptyKey)
	}
	if sink.maxConcurrent() != 1 {
		t.Fatalf("saves overlapped: %d", sink.maxConcurrent())
	}
}

func TestWorkerProgressFinishAdoptAndWithdrawLifecycle(t *testing.T) {
	parallelUnlessStandin(t)
	t.Run("finish and adoption", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base, job.Branch = base, "clickvibe/worker-finish"
		job.Digest = strings.Repeat("d", 64)
		job.ProgressFormat = p.ProgressFormatV2
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_review","arguments":{"summary":"review it"}}`,
		})
		worker := fakeModelIn(t, bin, "dev", "echo saved > feature.txt", []string{
			`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
		})
		reviewer := fakeModelIn(t, bin, "review", `test -f feature.txt || exit 17`, []string{
			`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		})
		sink := &progressSink{memSink: &memSink{repo: repo}}
		res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
		if err != nil || res.Status != "ready" {
			t.Fatalf("Run: %v %+v", err, res)
		}
		saves := sink.savesSnapshot()
		if len(saves) == 0 {
			t.Fatal("no progress snapshot saved")
		}
		var handback, final *p.ProgressCommitMeta
		for i := range saves {
			meta := saves[i].meta
			if meta.Candidate == "" && len(meta.Workers) == 1 && meta.Workers[0].HandedBack {
				handback = &meta
			}
			if meta.Candidate == res.Head && len(meta.Workers) == 1 && meta.Workers[0].AdoptedBy == res.Head {
				final = &meta
			}
		}
		if handback == nil {
			t.Fatalf("cv_done handback snapshot missing: %+v", saves)
		}
		if final == nil {
			t.Fatalf("adopted candidate snapshot missing: %+v", saves)
		}
		w := final.Workers[0]
		if w.Session != p.RunSession(job.Claim) || w.Member != "dev" || w.Delegation != 1 ||
			w.Start != base || w.Head != res.Head || !w.HandedBack || w.AdoptedBy != res.Head {
			t.Fatalf("final Worker provenance = %+v", w)
		}
		if final.Start != base || final.Base != base || len(final.Sources) != 0 {
			t.Fatalf("final snapshot metadata = %+v", final)
		}
	})

	t.Run("withdraw clears last worker after confirmation", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base, job.Branch = base, "clickvibe/worker-withdraw"
		job.Digest = strings.Repeat("d", 64)
		job.ProgressFormat = p.ProgressFormatV2
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_wait","arguments":{}}`,
			`{"name":"cv_stop","arguments":{"to":"dev","summary":"withdraw it"}}`,
			`{"name":"cv_no_changes","arguments":{"summary":"withdrawn"}}`,
		})
		worker := fakeModelIn(t, bin, "dev", "echo temp > temp.txt", []string{
			`{"name":"cv_done","arguments":{"summary":"done"}}`,
		})
		reviewer := fakeModelIn(t, bin, "review", "", nil)
		sink := &progressSink{memSink: &memSink{repo: repo}}
		res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
		if err != nil || res.Status != "no_changes" {
			t.Fatalf("Run: %v %+v", err, res)
		}
		saves := sink.savesSnapshot()
		if len(saves) < 2 {
			t.Fatalf("want handback then cleared snapshot, got %+v", saves)
		}
		hadWorker := false
		for _, s := range saves {
			if len(s.meta.Workers) == 1 && s.meta.Workers[0].HandedBack && s.meta.Workers[0].Member == "dev" {
				hadWorker = true
			}
		}
		if !hadWorker {
			t.Fatalf("handback snapshot missing before withdrawal: %+v", saves)
		}
		last := saves[len(saves)-1].meta
		if len(last.Workers) != 0 || last.Candidate != "" || last.Start != base || last.Base != base || last.Digest != job.Digest {
			t.Fatalf("withdrawal did not save the cleared last Worker: %+v", last)
		}
		if !sink.hasEvent("stop", "withdraw it") {
			t.Fatal("stop event missing")
		}
	})

	t.Run("adoption then withdrawal clears worker keeping candidate", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base, job.Branch = base, "clickvibe/worker-adopt-stop"
		job.Digest = strings.Repeat("d", 64)
		job.ProgressFormat = p.ProgressFormatV2
		lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 4 ]; then echo 'stop turn done' >&2; exit 1; fi`, []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_wait","arguments":{}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
			`{"name":"cv_stop","arguments":{"to":"dev","summary":"stop after adopt"}}`,
		})
		worker := fakeModelIn(t, bin, "dev", "echo final > final.txt", []string{
			`{"name":"cv_done","arguments":{"summary":"done"}}`,
		})
		reviewer := fakeModelIn(t, bin, "review", "", nil)
		sink := &progressSink{memSink: &memSink{repo: repo}}
		_, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "stop turn done") {
			t.Fatalf("Run: %v", err)
		}
		saves := sink.savesSnapshot()
		if len(saves) < 2 {
			t.Fatalf("want adopted then cleared snapshot, got %+v", saves)
		}
		adopted := false
		for _, s := range saves {
			if s.meta.Candidate != "" && len(s.meta.Workers) == 1 && s.meta.Workers[0].AdoptedBy == s.meta.Candidate {
				adopted = true
			}
		}
		if !adopted {
			t.Fatalf("adopted candidate snapshot missing: %+v", saves)
		}
		last := saves[len(saves)-1].meta
		if last.Candidate == "" || len(last.Workers) != 0 {
			t.Fatalf("stop after adoption must clear the last Worker while keeping candidate: last=%+v saves=%d events=%v", last, len(saves), sink.kinds())
		}
		if err := p.ProgressCommitMetaValid(last); err != nil {
			t.Fatalf("cleared snapshot invalid: %v", err)
		}
	})
}

var _ = errors.New

func TestRestoredCandidateKeepsAdoptionAndEmptyCandidateStaysValid(t *testing.T) {
	t.Run("restored candidate", func(t *testing.T) {
		tm, _, repo, base, sink := observeTeamFixture(t)
		cand := commitFiles(t, repo, base, "integrated candidate", map[string]string{"candidate.txt": "c\n"})
		next := commitFiles(t, repo, cand, "continued worker", map[string]string{"next.txt": "n\n"})
		source := p.WorkerSource{Session: tm.session, Member: "dev", Delegation: 1}
		worker := p.ProgressWorker{
			Session: source.Session, Member: source.Member, Delegation: source.Delegation,
			Start: base, Head: cand, HandedBack: true, AdoptedBy: cand,
		}
		continued := p.ProgressWorker{
			Session: tm.session, Member: "dev2", Delegation: 1,
			Start: cand, Head: next,
		}
		tm.mu.Lock()
		tm.progressInitial = p.ProgressCommitMeta{
			Start: cand, Base: base, Candidate: cand, Digest: tm.job.Digest,
			Workers: []p.ProgressWorker{worker},
		}
		tm.progressStart = cand
		tm.base = cand
		tm.progressWorkers = []p.ProgressWorker{worker, continued}
		tm.mu.Unlock()
		tm.queueV2Progress(t.Context())
		waitForTeam(t, "restored candidate save", func() bool { return len(sink.savesSnapshot()) >= 1 })
		meta := sink.savesSnapshot()[0].meta
		if meta.Start != cand || meta.Candidate != cand || meta.Base != base || len(meta.Workers) != 2 {
			t.Fatalf("restored candidate snapshot lost its candidate: %+v", meta)
		}
		if meta.Workers[0].AdoptedBy != cand || !meta.Workers[0].HandedBack {
			t.Fatalf("restored adopted Worker lost provenance: %+v", meta.Workers[0])
		}
		if meta.Workers[1].Head != next || meta.Workers[1].Start != cand {
			t.Fatalf("continued Worker lost its entry: %+v", meta.Workers[1])
		}
		if err := p.ProgressCommitMetaValid(meta); err != nil {
			t.Fatalf("restored candidate snapshot invalid: %v", err)
		}
	})
	t.Run("commit free adoption without candidate", func(t *testing.T) {
		tm, _, _, base, _ := observeTeamFixture(t)
		source := p.WorkerSource{Session: tm.session, Member: "dev", Delegation: 1}
		tm.mu.Lock()
		tm.progressInitial = p.ProgressCommitMeta{
			Start: base, Base: base, Digest: tm.job.Digest,
			Workers: []p.ProgressWorker{{
				Session: source.Session, Member: source.Member, Delegation: source.Delegation,
				Start: base, Head: base, HandedBack: true, AdoptedBy: base,
			}},
		}
		tm.progressStart = base
		tm.base = base
		tm.progressWorkers = append([]p.ProgressWorker(nil), tm.progressInitial.Workers...)
		meta, ok := tm.buildV2MetaLocked()
		tm.mu.Unlock()
		if !ok || meta.Candidate != "" || len(meta.Workers) != 1 || meta.Workers[0].AdoptedBy != "" {
			t.Fatalf("empty candidate kept an illegal adoption: %+v", meta)
		}
		if err := p.ProgressCommitMetaValid(meta); err != nil {
			t.Fatalf("cleared snapshot invalid: %v", err)
		}
	})
}
