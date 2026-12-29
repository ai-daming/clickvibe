package team

// Failure-path tests for the ordinary claim's task-scoped EnvMissing
// producer (#1024, Runner wave): a proved pre-start missing-tool fact at a
// formal project check pauses the lease as a task wait with confirmed
// progress head only when the worktree proves it, and every unproved,
// cache-scoped or cancelled case keeps the ordinary failure path.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"runtime"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func taskGapJob(t *testing.T, repo, base string) protocol.Job {
	t.Helper()
	return protocol.Job{
		Base:   base,
		Branch: "clickvibe/tk",
		Claim:  "tk-claim",
		Project: protocol.Project{
			Name: "p", Base: "main",
			Checks: [][]string{{"node", "--version"}},
		},
	}
}

func provedNodeGap(index int, argv []string) *checkMissingError {
	return &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Node, Version: "99.99.99", Stage: execprep.StageReleaseEntry, Command: "node",
		Err: errors.New("provisioned release has no executable node"),
	}, index: index, argv: argv}
}

// A proved gap whose progress save the Server confirmed reports the
// task-scoped gap with the server-confirmed handoff head and the exact
// check binding. The head comes from the save receipt, never from the
// worktree.
func TestTaskEnvMissingConfirmedHead(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s",
		dir: t.TempDir(), progressParent: context.Background()}
	sink := &progressSink{memSink: &memSink{}}
	tw.sink, tw.sink, tw.progressSaver = sink, sink, sink
	tw.progressMu.Lock()
	p := tw.ensureProgressLocked()
	tw.progressMu.Unlock()
	meta := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	p.request(meta)
	tw.finishProgress(true)
	cm := provedNodeGap(2, []string{"node", "--version"})
	res, ok := tw.taskEnvMissingResult(context.Background(), cm)
	if !ok {
		t.Fatal("a proved gap with a confirmed save must produce the task report")
	}
	m := res.EnvMissing
	if m == nil || !m.Valid() {
		t.Fatalf("the task report must be valid: %+v", m)
	}
	if m.Scope != protocol.EnvScopeTask || m.Base != base || m.Head != head {
		t.Fatalf("binding mismatch: scope=%q base=%q head=%q", m.Scope, m.Base, m.Head)
	}
	if m.CheckIndex != 2 || m.ArgvDigest != protocol.EnvMissingArgvDigest([]string{"node", "--version"}) {
		t.Fatalf("check binding mismatch: index=%d digest=%q", m.CheckIndex, m.ArgvDigest)
	}
	if m.Stage != protocol.EnvStageReleaseEntry || m.Tool != "node" {
		t.Fatalf("gap identity mismatch: stage=%q tool=%q", m.Stage, m.Tool)
	}
	if m.CandidateBase != "" || m.Synth != "" || m.SynthTree != "" {
		t.Fatalf("queue-only fields must stay absent: %+v", m)
	}
	if res.Status != "wait" || res.Wait != nil || !strings.Contains(res.Evidence, "progress confirmed by the server at") {
		t.Fatalf("unexpected result: status=%q wait=%v evidence=%q", res.Status, res.Wait, res.Evidence)
	}
}

// A receipt that never came back confirms nothing: the report still
// carries the proved gap, but Head stays empty and never claims a
// lossless recovery — and the actual local scene is spooled into the
// claim's journal root so the Node's deletion chain keeps and hands it
// off instead of only reading an evidence line.
func TestTaskEnvMissingUnconfirmedHeadKeepsScene(t *testing.T) {
	claimDir := t.TempDir()
	repo := initRepoIn(t, claimDir)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	wtRoot := filepath.Join(claimDir, "wt")
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	member := "w-lead-1"
	mwt := filepath.Join(wtRoot, member)
	gitOut2(t, repo, "worktree", "add", "--detach", mwt, head)
	if err := os.WriteFile(filepath.Join(mwt, "unsaved.txt"), []byte("scene\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s",
		dir: claimDir, progressParent: context.Background()}
	sink := &progressSink{memSink: &memSink{}}
	sink.onSave = func(context.Context, string, protocol.ProgressCommitMeta, string) error {
		return errors.New("receipt lost")
	}
	tw.sink, tw.progressSaver = sink, sink
	tw.progressMu.Lock()
	p := tw.ensureProgressLocked()
	tw.progressMu.Unlock()
	meta := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	p.request(meta)
	tw.finishProgress(true)
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok {
		t.Fatal("a proved gap must still be reported when progress is unconfirmed")
	}
	if res.EnvMissing.Head != "" {
		t.Fatalf("an unconfirmed head must never travel: %q", res.EnvMissing.Head)
	}
	if !strings.Contains(res.Evidence, "progress not confirmed") {
		t.Fatalf("the report must say the progress is unconfirmed: %q", res.Evidence)
	}
	tw.preserveUnconfirmedScene()
	entries, err := os.ReadDir(filepath.Join(claimDir, protocol.JournalRoot))
	if err != nil || len(entries) == 0 {
		t.Fatalf("the unconfirmed scene must be spooled into the journal root: entries=%v err=%v", entries, err)
	}
	found := false
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(claimDir, protocol.JournalRoot, e.Name(), protocol.JournalMetaName)); err == nil {
			found = true
		}
	}
	if !found {
		t.Fatalf("the preserved scene must carry its journal meta: %v", entries)
	}
}

// A receipt lost in transit is reconciled: the bounded re-send finds the
// snapshot already confirmed on the Server (an idempotent compare-and-
// swap write), and the head travels as confirmed.
func TestTaskEnvMissingReconcilesLostReceipt(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s",
		dir: t.TempDir(), progressParent: context.Background()}
	sink := &progressSink{memSink: &memSink{}}
	meta := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	calls := 0
	sink.onSave = func(context.Context, string, protocol.ProgressCommitMeta, string) error {
		calls++
		if calls == 1 {
			return errors.New("receipt lost in transit")
		}
		// The retry landed; the Server's ref now names the snapshot.
		sink.loadMeta, sink.loadVersion = meta, "v2"
		return nil
	}
	tw.sink, tw.progressSaver = sink, sink
	tw.progressMu.Lock()
	p := tw.ensureProgressLocked()
	tw.progressMu.Unlock()
	p.request(meta)
	tw.finishProgress(true)
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok || res.EnvMissing.Head != head {
		t.Fatalf("the reconciled receipt must confirm the head: ok=%v head=%q", ok, res.EnvMissing.Head)
	}
}

// The lease's own head needs no receipt: a run that never requested a
// new snapshot hands off exactly the head the Server already holds.
func TestTaskEnvMissingCarriesLeaseHead(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	j.Head = head
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s"}
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok || res.EnvMissing.Head != head {
		t.Fatalf("the lease head must travel without a new save: ok=%v head=%q", ok, res.EnvMissing.Head)
	}
}

// An unproved refusal (generic acquisition failure) keeps the ordinary
// failure path: no task report is produced.
func TestTaskEnvMissingRefusedForGenericStage(t *testing.T) {
	tw := &team{job: taskGapJob(t, t.TempDir(), ""), session: "s"}
	cm := &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Go, Version: "1.22.0", Stage: execprep.StageProvision, Command: "go",
		Err: errors.New("download failed"),
	}, index: 0, argv: []string{"go", "version"}}
	if _, ok := tw.taskEnvMissingResult(context.Background(), cm); ok {
		t.Fatal("a generic provision gap must never produce a task report")
	}
}

// The task scope carries no cache report: its positive proof belongs to
// the queue scope alone, per the settlement binding.
func TestTaskEnvMissingRefusedForCacheStage(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	tw := &team{job: taskGapJob(t, repo, base), repo: repo, session: "s"}
	cm := &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Go, Stage: execprep.StageCache, Command: "go",
		Err: errors.New("no managed tool cache is configured"),
	}, index: 0, argv: []string{"go", "build", "./..."}}
	if _, ok := tw.taskEnvMissingResult(context.Background(), cm); ok {
		t.Fatal("the task scope must never carry a cache report")
	}
}

// A cancelled run is an interruption, never an environment fact.
func TestTaskEnvMissingRefusedOnCancellation(t *testing.T) {
	tw := &team{job: taskGapJob(t, t.TempDir(), ""), session: "s"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := tw.taskEnvMissingResult(ctx, provedNodeGap(0, []string{"node", "--version"})); ok {
		t.Fatal("a cancellation must never produce a task report")
	}
}

// The platform isolation tool's own absence is a proved pre-start
// isolation fact (#1024); the probe reports it without starting anything.
func TestSandboxToolUsable(t *testing.T) {
	if err := SandboxToolUsable(); err != nil {
		t.Fatalf("a healthy platform isolation must pass: %v", err)
	}
	old := fsboxToolPath
	fsboxToolPath = filepath.Join(t.TempDir(), "missing-sandbox-tool")
	t.Cleanup(func() { fsboxToolPath = old })
	if err := SandboxToolUsable(); err == nil {
		t.Fatal("an unusable isolation tool must fail the probe")
	}
}

// The real run entry proves the whole chain: a formal review check whose
// shared preparation provably lacks the tool entry short-circuits the
// repair loop, and Run's exit path carries the task-scoped wait with the
// lease's own head (no new snapshot was requested, so the Server already
// holds it).
func TestRunTaskEnvMissingWaitsAtReviewCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	// The stub seams below replace package-level functions that every Run
	// path reads during check preparation and requirement derivation, so
	// this test stays in the serial phase and must not overlap parallel runs.
	repo, bin, dir := serialFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"implement"}],"spec":"feature"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", "echo hello > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"ok"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/envwait"
	job.Digest = "digest-envwait"
	job.Project.Checks = [][]string{{"node", "check.js"}}
	// The run carries the managed shared tool cache through its context,
	// exactly as the Runner's Execute does: only a configured, validated
	// cache lets preparation reach acquisition.
	cacheRoot := ensureToolsLayout(t, filepath.Join(t.TempDir(), "tools"))
	runCtx := gocache.WithCache(t.Context(), cacheRoot)
	// Pin the family so preparation must acquire, and let acquisition ship
	// a release without the requested executable: the typed release-entry
	// refusal proves the tool is currently absent.
	stubCheckRequirement(t, func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		return func(tool toolenv.Tool, actual string) (execprep.Constraint, bool) {
			if tool == toolenv.Node && entry.Index == 0 {
				return execprep.Constraint{Version: "26.9.9", Exact: true}, true
			}
			return execprep.Constraint{}, false
		}, nil
	})
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		dir := toolenv.HostDir(layout.Path, spec)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Errorf("fixture release: %v", err)
			return nil, err
		}
		if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
			t.Errorf("fixture manifest: %v", err)
			return nil, err
		}
		return &provision.Installation{Dir: dir}, nil
	})
	res, err := Run(runCtx, job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "wait" || res.EnvMissing == nil {
		t.Fatalf("a proved missing-tool check must pause the lease, got status=%q envmissing=%+v", res.Status, res.EnvMissing)
	}
	m := res.EnvMissing
	if !m.Valid() || m.Scope != protocol.EnvScopeTask || m.Stage != protocol.EnvStageReleaseEntry || m.Tool != "node" {
		t.Fatalf("binding mismatch: %+v", m)
	}
	if m.Head != "" || m.Base != base {
		t.Fatalf("head/base mismatch: base=%q head=%q", m.Base, m.Head)
	}
	if m.CheckIndex != 0 || m.ArgvDigest != protocol.EnvMissingArgvDigest([]string{"node", "check.js"}) {
		t.Fatalf("check binding mismatch: index=%d digest=%q", m.CheckIndex, m.ArgvDigest)
	}
	// The reviewer never ran: the environment wait stopped the review.
	if len(sink.reviewRounds) != 0 {
		t.Fatalf("a missing-tool wait must not run a review round: %v", sink.reviewRounds)
	}
}

// A read-back that fails (timeout, transport) proves nothing about the
// ref: the reconciler must never treat "unknown" as "different" and
// never re-send the snapshot on it. The head stays empty and the scene
// is preserved.
func TestTaskEnvMissingUnknownReadNeverRewrites(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s",
		dir: t.TempDir(), progressParent: context.Background()}
	sink := &progressSink{memSink: &memSink{}}
	calls := 0
	sink.onSave = func(context.Context, string, protocol.ProgressCommitMeta, string) error {
		calls++
		return errors.New("receipt lost in transit")
	}
	sink.onLoad = func(context.Context, string) (protocol.ProgressCommitMeta, string, error) {
		return protocol.ProgressCommitMeta{}, "", errors.New("git channel timed out")
	}
	tw.sink, tw.progressSaver = sink, sink
	tw.progressMu.Lock()
	p := tw.ensureProgressLocked()
	tw.progressMu.Unlock()
	meta := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	p.request(meta)
	tw.finishProgress(true)
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok || res.EnvMissing.Head != "" {
		t.Fatalf("an unknown read-back must keep the head empty: ok=%v head=%q", ok, res.EnvMissing.Head)
	}
	if calls != 1 {
		t.Fatalf("an unknown read-back must never re-send the snapshot: saves=%d", calls)
	}
	if !strings.Contains(res.Evidence, "progress not confirmed") {
		t.Fatalf("the report must keep the unconfirmed wording: %q", res.Evidence)
	}
}

// A ref snapshot that shares candidate, digest and resume head but
// differs in sources (or workers) is a different snapshot: a partial
// match can never confirm the attempted one, and a re-send that still
// reads back different keeps the head empty.
func TestTaskEnvMissingPartialMatchRefNeverConfirms(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s",
		dir: t.TempDir(), progressParent: context.Background()}
	sink := &progressSink{memSink: &memSink{}}
	divergent := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1",
		Sources: []string{base, head}} // same candidate/digest, wider sources
	sink.onLoad = func(context.Context, string) (protocol.ProgressCommitMeta, string, error) {
		return divergent, "v-other", nil
	}
	sink.onSave = func(context.Context, string, protocol.ProgressCommitMeta, string) error {
		return errors.New("receipt lost in transit")
	}
	tw.sink, tw.progressSaver = sink, sink
	tw.progressMu.Lock()
	p := tw.ensureProgressLocked()
	tw.progressMu.Unlock()
	meta := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	p.request(meta)
	tw.finishProgress(true)
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok || res.EnvMissing.Head != "" {
		t.Fatalf("a partial-match ref must never confirm the head: ok=%v head=%q", ok, res.EnvMissing.Head)
	}
}

// A newer snapshot still pending or a timed-out finalization keeps the
// older attempted snapshot from speaking for the ref: the conservative
// path keeps the scene and the head stays empty.
func TestTaskEnvMissingNewerPendingKeepsScene(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s",
		dir: t.TempDir(), progressParent: context.Background()}
	sink := &progressSink{memSink: &memSink{}}
	confirmed := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	sink.onLoad = func(context.Context, string) (protocol.ProgressCommitMeta, string, error) {
		return confirmed, "v2", nil
	}
	sink.onSave = func(context.Context, string, protocol.ProgressCommitMeta, string) error {
		return errors.New("receipt lost in transit")
	}
	tw.sink, tw.progressSaver = sink, sink
	tw.progressMu.Lock()
	p := tw.ensureProgressLocked()
	tw.progressMu.Unlock()
	meta := protocol.ProgressCommitMeta{Candidate: head, Base: base, Digest: "d1", Sources: []string{base}}
	p.mu.Lock()
	p.lastAttempt = meta
	newer := meta
	newer.Digest = "d2"
	p.pending = &newer // a newer snapshot is queued behind the failed attempt
	p.mu.Unlock()
	tw.finishProgress(true)
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok || res.EnvMissing.Head != "" {
		t.Fatalf("a queued newer snapshot must keep the head empty: ok=%v head=%q", ok, res.EnvMissing.Head)
	}
}
