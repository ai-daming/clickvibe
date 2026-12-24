package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Progress tests run controlled fake models through the Team entry point.
// The fixture itself is isolated and does not call t.Parallel so a parent
// test can mark itself parallel and run its subtests serially without
// nested parallel slots; direct callers mark themselves parallel.
func progressTeamFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	useSandboxStandinIfNestedDenied(t)
	return serialFixture(t)
}

// commitFiles creates a commit on parent with the given files through a
// temporary index, leaving the source repo's checkout untouched.
func commitFiles(t *testing.T, repo, parent, msg string, files map[string]string) string {
	t.Helper()
	idx := filepath.Join(t.TempDir(), "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+idx)
	run := func(extraEnv []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	identity := []string{
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}
	run(identity, "read-tree", parent)
	for name, content := range files {
		cmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
		cmd.Env = env
		cmd.Stdin = strings.NewReader(content)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hash-object %s: %v %s", name, err, out)
		}
		blob := strings.TrimSpace(string(out))
		run(identity, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
	}
	tree := run(identity, "write-tree")
	cmd := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit-tree", tree, "-p", parent, "-m", msg)
	cmd.Env = append(os.Environ(), identity...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("commit-tree: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// progressSave is one recorded SaveProgress call.
type progressSave struct {
	repo   string
	meta   p.ProgressCommitMeta
	expect string
}

// progressSink implements the raw Sink plus the optional ProgressSaver seam.
type progressSink struct {
	*memSink
	mu          sync.Mutex
	saves       []progressSave
	loadCalls   int
	loadMeta    p.ProgressCommitMeta
	loadVersion string
	loadErr     error
	onSave      func(context.Context, string, p.ProgressCommitMeta, string) error
	onLoad      func(context.Context, string) (p.ProgressCommitMeta, string, error)
	active      int
	maxActive   int
}

func (s *progressSink) SaveProgress(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
	s.mu.Lock()
	s.saves = append(s.saves, progressSave{repo: repo, meta: meta, expect: expect})
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	hook := s.onSave
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()
	if hook != nil {
		return hook(ctx, repo, meta, expect)
	}
	return nil
}

func (s *progressSink) LoadProgress(ctx context.Context, repo string) (p.ProgressCommitMeta, string, error) {
	s.mu.Lock()
	s.loadCalls++
	hook := s.onLoad
	meta, version, err := s.loadMeta, s.loadVersion, s.loadErr
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, repo)
	}
	return meta, version, err
}

func (s *progressSink) savesSnapshot() []progressSave {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]progressSave(nil), s.saves...)
}

func (s *progressSink) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadCalls
}

func (s *progressSink) maxConcurrent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxActive
}

func progressRefFor(t *testing.T, id string) string {
	t.Helper()
	ref, err := p.ProgressRef(id)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestProgressSavedOnExplicitIntegrateBeforeExitFailure(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base = base
	job.Digest = "digest-explicit"
	job.Branch = "clickvibe/progress-explicit"
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 3 ]; then echo 'original lead failure' >&2; exit 1; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo saved > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	sink := &progressSink{memSink: &memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}
	res, err := Run(t.Context(), job, models, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "original lead failure") {
		t.Fatalf("original failure must survive the progress save: %v %+v", err, res)
	}
	saves := sink.savesSnapshot()
	if len(saves) != 1 {
		t.Fatalf("one integration must save once, got %d: %+v", len(saves), saves)
	}
	save := saves[0]
	if save.repo != repo || save.expect != "" {
		t.Fatalf("save repo/expect = %q/%q, want %q/empty", save.repo, save.expect, repo)
	}
	if save.meta.Base != base || save.meta.Target != "" || save.meta.Digest != job.Digest {
		t.Fatalf("progress metadata = %+v, want base %s, empty target, digest %s", save.meta, base, job.Digest)
	}
	if save.meta.Candidate == "" || save.meta.Candidate == base || len(save.meta.Sources) != 1 {
		t.Fatalf("progress candidate/sources = %+v", save.meta)
	}
	if save.meta.Sources[0] != save.meta.Candidate {
		t.Fatalf("worker contribution source = %v, want the worker head %s", save.meta.Sources, save.meta.Candidate)
	}
	if ok, err := gitIsAncestor(t.Context(), repo, save.meta.Sources[0], save.meta.Candidate); err != nil || !ok {
		t.Fatalf("source must be an ancestor of the candidate: %v %v", ok, err)
	}
	if got := privateGitTestRun(t, repo, "show", save.meta.Candidate+":feature.txt"); !strings.Contains(got, "saved") {
		t.Fatalf("saved candidate lacks the integrated feature: %q", got)
	}
	if got := privateGitTestRun(t, repo, "for-each-ref", "refs/heads/"+job.Branch); got != "" {
		t.Fatalf("progress saved the formal task branch: %s", got)
	}
}

func TestProgressSavedBeforeChecksAndReviewerAsync(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	marker := filepath.Join(bin, "save-progress.marker")
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sink := &progressSink{memSink: &memSink{repo: repo}}
	checkWait := fmt.Sprintf(`i=0; while [ ! -f %q ] && [ $i -lt 150 ]; do sleep 0.02; i=$((i+1)); done; test -f %q`, marker, marker)
	sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
		once.Do(func() { close(entered) })
		if err := os.WriteFile(marker, []byte("started\n"), 0o644); err != nil {
			return err
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "digest-before-checks"
	job.Branch = "clickvibe/progress-before"
	job.Project.Checks = [][]string{{"sh", "-c", checkWait}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review it"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo async > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", fmt.Sprintf(`i=0; while [ ! -f %q ] && [ $i -lt 250 ]; do sleep 0.02; i=$((i+1)); done; test -f %q || exit 17`, marker, marker), []string{
		`{"name":"cv_approve","arguments":{"summary":"reviewed while save in flight"}}`,
	})
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	type outcome struct {
		res p.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := Run(t.Context(), job, models, dir, sink)
		done <- outcome{res, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("progress save never started")
	}
	// Reviewer must run while the save is still blocked: the save is async.
	reviewerInput := reviewer[0] + ".lines.in-1.md"
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(reviewerInput); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reviewer did not start while the async progress save was in flight")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	var out outcome
	select {
	case out = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish after the save was released")
	}
	if out.err != nil || out.res.Status != "ready" {
		t.Fatalf("Run: %v %+v", out.err, out.res)
	}
	saves := sink.savesSnapshot()
	if len(saves) != 1 {
		t.Fatalf("want one progress save before review, got %d: %+v", len(saves), saves)
	}
	if saves[0].meta.Candidate != out.res.Head || saves[0].meta.Base != base || len(saves[0].meta.Sources) != 1 {
		t.Fatalf("saved progress = %+v, result head %s", saves[0].meta, out.res.Head)
	}
}

func TestProgressSavesAreSerialAndKeepLatest(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var once sync.Once
	sink := &progressSink{memSink: &memSink{repo: repo}}
	sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
		first := false
		once.Do(func() {
			first = true
			close(firstEntered)
		})
		if first {
			select {
			case <-releaseFirst:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "digest-serial"
	job.Branch = "clickvibe/progress-serial"
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 6 ]; then echo 'end serial run' >&2; exit 1; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add a"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["w1"]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w2","task":"add b"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["w2"]}}`,
	})
	// Use a single worker command that behaves the same for both member IDs.
	worker := fakeModelIn(t, bin, "worker", `
id=$(sed -n '1s/^Agent: //p' "$d.in-$n.md")
case "$id" in
  w1) echo a > a.txt ;;
  w2) echo b > b.txt ;;
  *) exit 9 ;;
esac`, []string{
		`{"name":"cv_done","arguments":{"summary":"done-1"}}`,
		`{"name":"cv_done","arguments":{"summary":"done-2"}}`,
	})
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}
	type outcome struct {
		res p.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := Run(t.Context(), job, models, dir, sink)
		done <- outcome{res, err}
	}()
	select {
	case <-firstEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("first progress save never started")
	}
	// Wait until both integrations were logged as candidates while the first
	// save is still blocked; the second save must queue behind it.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if len(eventsOfKind(t, sink.memSink, "candidate")) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second integration did not happen while the first save was in flight")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case out := <-done:
		t.Fatalf("run returned before the first save was released: %+v %v", out.res, out.err)
	default:
	}
	close(releaseFirst)
	var out outcome
	select {
	case out = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish after releasing the first save")
	}
	if out.err == nil || !strings.Contains(out.err.Error(), "end serial run") {
		t.Fatalf("Run: %v %+v", out.err, out.res)
	}
	saves := sink.savesSnapshot()
	if len(saves) != 2 {
		t.Fatalf("want exactly two serial saves, got %d: %+v", len(saves), saves)
	}
	if sink.maxConcurrent() != 1 {
		t.Fatalf("progress saves overlapped: max concurrency %d", sink.maxConcurrent())
	}
	first, second := saves[0], saves[1]
	if first.meta.Candidate == second.meta.Candidate {
		t.Fatalf("second save did not carry the newer candidate: %+v", saves)
	}
	if len(first.meta.Sources) != 1 || len(second.meta.Sources) != 2 {
		t.Fatalf("sources must accumulate across serial saves: %+v / %+v", first.meta.Sources, second.meta.Sources)
	}
	for _, src := range second.meta.Sources {
		if ok, err := gitIsAncestor(t.Context(), repo, src, second.meta.Candidate); err != nil || !ok {
			t.Fatalf("source %s is not an ancestor of the latest candidate: %v %v", src, ok, err)
		}
	}
	if got := privateGitTestRun(t, repo, "show", second.meta.Candidate+":b.txt"); !strings.Contains(got, "b") {
		t.Fatalf("latest saved candidate lacks second contribution: %q", got)
	}
}

func TestResumeFromProgressFirstDevelopmentHead(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	savedCandidate := commitFiles(t, repo, base, "saved candidate", map[string]string{"feature.txt": "saved\n"})
	target := commitFiles(t, repo, base, "target advance", map[string]string{"target.txt": "advanced\n"})
	privateGitTestRun(t, repo, "update-ref", "refs/heads/main", target)
	initialVersion := strings.Repeat("a", 40)
	loadedVersion := strings.Repeat("b", 40)
	loadedMeta := p.ProgressCommitMeta{
		Candidate: savedCandidate, Base: base, Digest: "digest-old", Sources: []string{savedCandidate},
	}
	sink := &progressSink{
		memSink:     &memSink{repo: repo},
		loadMeta:    loadedMeta,
		loadVersion: loadedVersion,
	}
	job := baseJob(repo)
	job.Base = target
	job.Digest = "digest-current"
	job.Branch = "clickvibe/resume-first"
	job.Progress = &p.JobProgress{
		Ref: progressRefFor(t, job.Issue.ID), Candidate: target, Base: base,
		Digest: "digest-old", Sources: []string{savedCandidate}, Version: initialVersion,
	}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 1 ]; then test -f feature.txt && test -f target.txt || exit 9; fi`, []string{
		`{"name":"cv_review","arguments":{"summary":"review the resumed candidate"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f feature.txt && test -f target.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"resumed work approved"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, res)
	}
	if sink.loadCount() != 1 {
		t.Fatalf("LoadProgress calls = %d, want 1", sink.loadCount())
	}
	if invocations(t, bin, "lead") != 1 {
		t.Fatal("resume must start the Lead on the real loaded candidate")
	}
	for _, file := range []string{"feature.txt", "target.txt"} {
		if got := privateGitTestRun(t, repo, "show", res.Head+":"+file); got == "" {
			t.Fatalf("resumed candidate lacks %s: %s", file, res.Head)
		}
	}
	saves := sink.savesSnapshot()
	if len(saves) != 1 {
		t.Fatalf("want one progress save from the resumed review, got %d: %+v", len(saves), saves)
	}
	save := saves[0]
	if save.expect != initialVersion {
		t.Fatalf("SaveProgress expect = %q, want the claim's initial version %q (never the loaded one)", save.expect, initialVersion)
	}
	if save.meta.Base != target || save.meta.Target != "" || save.meta.Digest != job.Digest {
		t.Fatalf("resumed save metadata = %+v, want base %s, empty target, digest %s", save.meta, target, job.Digest)
	}
	if save.meta.Candidate != res.Head || len(save.meta.Sources) != 1 || save.meta.Sources[0] != savedCandidate {
		t.Fatalf("resumed save must keep the original source: %+v", save.meta)
	}
}

func TestResumeFromProgressPreservesFormalHeadHistoryAndHandoff(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	formalHead := commitFiles(t, repo, base, "formal PR head", map[string]string{"formal.txt": "formal\n"})
	savedCandidate := commitFiles(t, repo, formalHead, "saved progress", map[string]string{"feature.txt": "saved\n"})
	target := commitFiles(t, repo, base, "advanced target", map[string]string{"target.txt": "target\n"})
	privateGitTestRun(t, repo, "update-ref", "refs/heads/main", target)
	branch := "clickvibe/resume-formal"
	privateGitTestRun(t, repo, "update-ref", "refs/heads/"+branch, formalHead)
	initialVersion := strings.Repeat("c", 40)
	job := baseJob(repo)
	job.Base = target
	job.Head = formalHead
	job.Branch = branch
	job.Digest = "digest-current"
	job.ResumeEvidence = "stale approval evidence"
	job.Rounds = []p.Review{{
		Round: 1, Decision: "approve", Reviewer: "review", Head: formalHead, Base: base,
		Digest: "digest-current", Message: "old approval", Evidence: job.ResumeEvidence,
	}}
	job.Handoff = &p.Handoff{
		Reason: "prior delivery handoff", Digest: "digest-current", Head: formalHead, Base: base,
		Decision: "approve", Message: "old message", Summary: "old summary",
	}
	job.Progress = &p.JobProgress{
		Ref: progressRefFor(t, job.Issue.ID), Candidate: savedCandidate, Base: base,
		Digest: "digest-old", Sources: []string{savedCandidate}, Version: initialVersion,
	}
	loadedMeta := p.ProgressCommitMeta{Candidate: savedCandidate, Base: base, Digest: "digest-old", Sources: []string{savedCandidate}}
	var branchDuringSave []string
	sink := &progressSink{memSink: &memSink{repo: repo}, loadMeta: loadedMeta, loadVersion: strings.Repeat("d", 40)}
	sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/"+branch).Output()
		sink.mu.Lock()
		if err != nil {
			branchDuringSave = append(branchDuringSave, "error:"+err.Error())
		} else {
			branchDuringSave = append(branchDuringSave, strings.TrimSpace(string(out)))
		}
		sink.mu.Unlock()
		return nil
	}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 1 ]; then
test -f feature.txt && test -f target.txt && test -f formal.txt || exit 9
grep -q 'prior delivery handoff' "$d.in-1.md" || exit 10
fi`, []string{
		`{"name":"cv_review","arguments":{"summary":"fresh review of resumed work"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f feature.txt && test -f target.txt && test -f formal.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"fresh approval for resumed candidate"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, res)
	}
	if sink.loadCount() != 1 || invocations(t, bin, "lead") != 1 || invocations(t, bin, "review") != 1 {
		t.Fatalf("resume must load once and run a fresh review, not carry the old approval: loads=%d lead=%d review=%d",
			sink.loadCount(), invocations(t, bin, "lead"), invocations(t, bin, "review"))
	}
	if res.Review.Message != "fresh approval for resumed candidate" || res.Review.Round != 2 {
		t.Fatalf("delivery must use the new round after preserved history: %+v", res.Review)
	}
	input := readMemberInput(t, lead[0]+".lines.in-1.md")
	for _, want := range []string{
		"Last saved formal candidate: " + formalHead,
		"Loaded development progress: " + savedCandidate + " on baseline " + base + " at issue version digest-old",
		"Current integrated candidate: " + res.Head,
		"Target baseline: " + target,
		"Current issue version: " + job.Digest,
		"Team could not use it to resume delivery",
		"old approval",
	} {
		if !strings.Contains(input, want) {
			t.Errorf("Lead input missing %q", want)
		}
	}
	for _, sha := range []string{formalHead, savedCandidate, target} {
		if ok, err := gitIsAncestor(t.Context(), repo, sha, res.Head); err != nil || !ok {
			t.Fatalf("resumed result must preserve %s: %v %v", sha, ok, err)
		}
	}
	if got := privateGitTestRun(t, repo, "rev-parse", "refs/heads/"+branch); got != res.Head {
		t.Fatalf("formal branch must publish only the final candidate: %s, want %s", got, res.Head)
	}
	saves := sink.savesSnapshot()
	if len(saves) != 1 {
		t.Fatalf("want one progress save, got %d", len(saves))
	}
	if saves[0].expect != initialVersion {
		t.Fatalf("expect = %q, want initial claim version %q", saves[0].expect, initialVersion)
	}
	if saves[0].meta.Candidate != res.Head || saves[0].meta.Base != target || saves[0].meta.Target != "" {
		t.Fatalf("saved progress = %+v, want candidate %s base %s", saves[0].meta, res.Head, target)
	}
	sink.mu.Lock()
	refs := append([]string(nil), branchDuringSave...)
	sink.mu.Unlock()
	if len(refs) == 0 || refs[0] != formalHead {
		t.Fatalf("progress save must leave the formal task branch untouched until delivery: %v", refs)
	}
}

func TestResumeStartupConflictKeepsCandidateForWorker(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	savedCandidate := commitFiles(t, repo, base, "saved candidate", map[string]string{
		"base.txt": "candidate\n", "feature.txt": "kept\n",
	})
	target := commitFiles(t, repo, base, "upstream target", map[string]string{"base.txt": "upstream\n"})
	privateGitTestRun(t, repo, "update-ref", "refs/heads/main", target)
	job := baseJob(repo)
	job.Base = target
	job.Digest = "digest-conflict"
	job.Branch = "clickvibe/progress-conflict"
	job.Progress = &p.JobProgress{
		Ref: progressRefFor(t, job.Issue.ID), Candidate: savedCandidate, Base: base,
		Digest: "digest-old", Sources: []string{savedCandidate}, Version: strings.Repeat("e", 40),
	}
	sink := &progressSink{
		memSink: &memSink{repo: repo},
		loadMeta: p.ProgressCommitMeta{
			Candidate: savedCandidate, Base: base, Digest: "digest-old", Sources: []string{savedCandidate},
		},
		loadVersion: strings.Repeat("f", 40),
	}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 1 ]; then grep -q '^candidate$' base.txt || exit 9; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"resolve target conflict"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"summary":"resolved and ready"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", fmt.Sprintf(`
grep -q '^candidate$' base.txt || exit 8
git -c user.name=t -c user.email=t@t merge --no-commit --no-ff %s >/dev/null 2>&1 || test -n "$(git ls-files -u)" || exit 10
echo "candidate and upstream" > base.txt
git add base.txt`, target), []string{
		`{"name":"cv_done","arguments":{"summary":"resolved conflict"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `grep -q 'candidate and upstream' base.txt && test -f feature.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"both sides kept"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, res)
	}
	if !sink.hasEvent("note", "conflict") {
		t.Fatalf("startup conflict must be reported to the Lead: %v", sink.kinds())
	}
	for _, sha := range []string{savedCandidate, target} {
		if ok, err := gitIsAncestor(t.Context(), repo, sha, res.Head); err != nil || !ok {
			t.Fatalf("resolved candidate must preserve %s: %v %v", sha, ok, err)
		}
	}
	if got := privateGitTestRun(t, repo, "show", res.Head+":base.txt"); strings.TrimSpace(got) != "candidate and upstream" {
		t.Fatalf("worker resolution content = %q", got)
	}
	saves := sink.savesSnapshot()
	if len(saves) == 0 {
		t.Fatal("resolved progress was never saved")
	}
	last := saves[len(saves)-1]
	if last.meta.Base != target || last.meta.Candidate != res.Head || last.meta.Target != "" {
		t.Fatalf("saved resolved progress = %+v", last.meta)
	}
	if !strings.Contains(strings.Join(last.meta.Sources, " "), savedCandidate) || len(last.meta.Sources) < 2 {
		t.Fatalf("saved sources lost the original contribution: %v", last.meta.Sources)
	}
	for _, src := range last.meta.Sources {
		if ok, err := gitIsAncestor(t.Context(), repo, src, last.meta.Candidate); err != nil || !ok {
			t.Fatalf("source %s is not an ancestor of the resolved candidate: %v %v", src, ok, err)
		}
	}
}

func TestProgressLoadFailureRefusesWithoutOverwrite(t *testing.T) {
	parallelUnlessStandin(t)
	const secret = "ghp_ProgressLoadSecret123"
	t.Run("load error", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-load-error"
		job.Progress = &p.JobProgress{
			Ref: progressRefFor(t, job.Issue.ID), Candidate: base, Base: base,
			Digest: "digest", Version: strings.Repeat("1", 40),
		}
		sink := &progressSink{memSink: &memSink{repo: repo}}
		sink.onLoad = func(ctx context.Context, repo string) (p.ProgressCommitMeta, string, error) {
			return p.ProgressCommitMeta{}, "", fmt.Errorf("read progress ref token=%s: %w", secret, p.ErrProgressAbsent)
		}
		lead := fakeModelIn(t, bin, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"should not run"}}`})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		if err == nil {
			t.Fatalf("load failure must fail the run, got %+v", res)
		}
		if !errors.Is(err, p.ErrProgressAbsent) {
			t.Fatalf("load failure must preserve the cause chain: %v", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "progress load") || strings.Contains(msg, secret) || !strings.Contains(msg, "[redacted]") || strings.ContainsAny(msg, "\n\r") {
			t.Fatalf("load failure diagnostic = %q", msg)
		}
		if sink.loadCount() != 1 || len(sink.savesSnapshot()) != 0 {
			t.Fatalf("load=%d saves=%d", sink.loadCount(), len(sink.savesSnapshot()))
		}
		if invocations(t, bin, "lead") != 0 {
			t.Fatal("no model may run after a progress load failure")
		}
		if !sink.hasEvent("failure", "progress load failed") || sink.hasEvent("failure", secret) {
			t.Fatalf("load failure event missing or leaked: %v", sink.kinds())
		}
		if res.Head != "" {
			t.Fatalf("failed load must not fabricate a head: %+v", res)
		}
	})
	t.Run("missing candidate", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-load-missing"
		job.Progress = &p.JobProgress{
			Ref: progressRefFor(t, job.Issue.ID), Candidate: base, Base: base,
			Digest: "digest", Version: strings.Repeat("1", 40),
		}
		sink := &progressSink{
			memSink: &memSink{repo: repo},
			loadMeta: p.ProgressCommitMeta{
				Candidate: strings.Repeat("9", 40), Base: base, Digest: "digest", Sources: []string{strings.Repeat("9", 40)},
			},
		}
		lead := fakeModelIn(t, bin, "lead", "", nil)
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "progress load failed") {
			t.Fatalf("missing candidate must fail startup: %v %+v", err, res)
		}
		if len(sink.savesSnapshot()) != 0 || invocations(t, bin, "lead") != 0 {
			t.Fatalf("missing candidate must not overwrite progress or start a model: saves=%d lead=%d",
				len(sink.savesSnapshot()), invocations(t, bin, "lead"))
		}
	})
	t.Run("sink lacks progress saver", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-load-nosaver"
		job.Progress = &p.JobProgress{
			Ref: progressRefFor(t, job.Issue.ID), Candidate: base, Base: base,
			Digest: "digest", Version: strings.Repeat("1", 40),
		}
		lead := fakeModelIn(t, bin, "lead", "", nil)
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
		if err == nil || !strings.Contains(err.Error(), "progress load failed") {
			t.Fatalf("a known progress block without a saver must fail, not fall back: %v %+v", err, res)
		}
		if invocations(t, bin, "lead") != 0 {
			t.Fatal("a model must not start when saved progress cannot be loaded")
		}
	})
}

func TestProgressSaveFailurePreservesOriginalCauseAndRedacts(t *testing.T) {
	parallelUnlessStandin(t)
	const secret = "ghp_ProgressSaveSecret456"
	t.Run("after integration failure", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Digest = "digest-save-fail"
		job.Branch = "clickvibe/progress-save-fail"
		sink := &progressSink{memSink: &memSink{repo: repo}}
		sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
			return fmt.Errorf("upload failed: Authorization: Bearer %s", secret)
		}
		lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 3 ]; then echo 'original lead failure' >&2; exit 1; fi`, []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_wait","arguments":{}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
		})
		worker := fakeModelIn(t, bin, "dev", `echo x > feature.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
		})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "original lead failure") {
			t.Fatalf("original failure must remain authoritative: %v %+v", err, res)
		}
		saves := sink.savesSnapshot()
		if len(saves) != 1 {
			t.Fatalf("want one attempted save, got %d", len(saves))
		}
		var notes []string
		sink.mu.Lock()
		for _, ev := range sink.events {
			if ev.Kind == "note" {
				notes = append(notes, ev.Text)
			}
		}
		sink.mu.Unlock()
		joined := strings.Join(notes, "\n")
		if !strings.Contains(joined, "development progress save failed") || !strings.Contains(joined, "[redacted]") {
			t.Fatalf("save failure must log a redacted diagnostic: %v", notes)
		}
		if strings.Contains(joined, secret) || strings.Contains(joined, "progress saved") {
			t.Fatalf("save failure must neither leak nor claim success: %v", notes)
		}
		if res.Head != "" {
			t.Fatalf("save failure must not fabricate a head: %+v", res)
		}
	})
	t.Run("reviewer interruption", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Digest = "digest-save-fail-review"
		job.Branch = "clickvibe/progress-save-review"
		sink := &progressSink{memSink: &memSink{repo: repo}}
		sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
			return fmt.Errorf("network timeout token=%s", secret)
		}
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_review","arguments":{"summary":"review"}}`,
		})
		worker := fakeModelIn(t, bin, "dev", `echo y > feature.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
		})
		reviewer := fakeModelIn(t, bin, "review", `echo '503 service unavailable' >&2; exit 1`, nil)
		res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
		if err != nil {
			t.Fatalf("a transient reviewer failure converts to wait, got %v", err)
		}
		if res.Status != "wait" || !strings.Contains(res.Summary, "503") {
			t.Fatalf("original reviewer interruption must be preserved: %+v", res)
		}
		if len(sink.savesSnapshot()) != 1 {
			t.Fatalf("want one attempted save before reviewer, got %d", len(sink.savesSnapshot()))
		}
		if strings.Contains(res.Summary, secret) {
			t.Fatalf("result leaked the save credential: %q", res.Summary)
		}
		if !sink.hasEvent("note", "development progress save failed") || sink.hasEvent("note", secret) || sink.hasEvent("note", "progress saved") {
			t.Fatalf("save failure note must be redacted and never claim success: %v", sink.kinds())
		}
	})
}

func TestProgressEmptyAndFormalHeadRefreshDoNotSave(t *testing.T) {
	parallelUnlessStandin(t)
	t.Run("empty no_changes run", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-empty"
		sink := &progressSink{memSink: &memSink{repo: repo}}
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
		})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		if err != nil || res.Status != "no_changes" {
			t.Fatalf("Run: %v %+v", err, res)
		}
		if len(sink.savesSnapshot()) != 0 || sink.hasEvent("note", "progress save") {
			t.Fatalf("empty run must not save or claim progress: saves=%d events=%v", len(sink.savesSnapshot()), sink.kinds())
		}
	})
	t.Run("existing formal head refresh only", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		formalHead := commitFiles(t, repo, base, "formal head", map[string]string{"formal.txt": "f\n"})
		target := commitFiles(t, repo, base, "advanced target", map[string]string{"target.txt": "t\n"})
		privateGitTestRun(t, repo, "update-ref", "refs/heads/main", target)
		branch := "clickvibe/progress-formal-refresh"
		privateGitTestRun(t, repo, "update-ref", "refs/heads/"+branch, formalHead)
		job := baseJob(repo)
		job.Base = target
		job.Head = formalHead
		job.Branch = branch
		sink := &progressSink{memSink: &memSink{repo: repo}}
		lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 1 ]; then echo 'refresh done' >&2; exit 1; fi`, []string{
			`{"name":"cv_integrate","arguments":{"integrate":[]}}`,
		})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "refresh done") {
			t.Fatalf("Run: %v %+v", err, res)
		}
		if len(sink.savesSnapshot()) != 0 {
			t.Fatalf("refreshing an existing formal head without contributions must not create progress: %+v", sink.savesSnapshot())
		}
		if got := privateGitTestRun(t, repo, "rev-parse", "refs/heads/"+branch); got != formalHead {
			t.Fatalf("refresh must leave the formal branch untouched: %s, want %s", got, formalHead)
		}
	})
}

func TestProgressFinalizeBoundsAndRevocation(t *testing.T) {
	oldTimeout, oldGrace := progressFinalizeTimeout, progressCancelGrace
	t.Cleanup(func() {
		progressFinalizeTimeout, progressCancelGrace = oldTimeout, oldGrace
	})
	t.Run("valid claim waits for initiated save", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-finalize-wait"
		job.Digest = "digest-finalize-wait"
		saveDone := make(chan struct{})
		sink := &progressSink{memSink: &memSink{repo: repo}}
		sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
			time.Sleep(150 * time.Millisecond)
			close(saveDone)
			return nil
		}
		lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 3 ]; then echo 'interrupted' >&2; exit 1; fi`, []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_wait","arguments":{}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
		})
		worker := fakeModelIn(t, bin, "dev", `echo x > feature.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"done"}}`,
		})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("Run: %v %+v", err, res)
		}
		select {
		case <-saveDone:
		default:
			t.Fatalf("valid claim must finalize the initiated save before returning: saves=%d events=%v", len(sink.savesSnapshot()), sink.kinds())
		}
		if !sink.hasEvent("note", "development progress saved") {
			t.Fatalf("confirmed save must be reported after completion: %v", sink.kinds())
		}
	})
	t.Run("finalization is bounded", func(t *testing.T) {
		progressFinalizeTimeout = 150 * time.Millisecond
		progressCancelGrace = 150 * time.Millisecond
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-finalize-timeout"
		job.Digest = "digest-finalize-timeout"
		saveEntered := make(chan time.Time, 1)
		canceled := make(chan struct{})
		sink := &progressSink{memSink: &memSink{repo: repo}}
		sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
			saveEntered <- time.Now()
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		}
		lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 3 ]; then echo 'original finalization failure' >&2; exit 1; fi`, []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_wait","arguments":{}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
		})
		worker := fakeModelIn(t, bin, "dev", `echo x > feature.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"done"}}`,
		})
		// Measure the finalization window through Run's synchronous return,
		// starting from a timestamp recorded inside onSave so setup and fake
		// agent work are excluded without racing cleanup.
		res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
		var ts time.Time
		select {
		case ts = <-saveEntered:
		default:
			t.Fatalf("progress save never started: saves=%d leadEvents=%v", len(sink.savesSnapshot()), sink.kinds())
		}
		elapsed := time.Since(ts)
		if err == nil || !strings.Contains(err.Error(), "original finalization failure") {
			t.Fatalf("original cause must survive finalization timeout: %v %+v", err, res)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("finalization was not bounded: %v", elapsed)
		}
		// At Run return the timed-out save must already be cancelled, and the
		// original failure plus the bounded diagnostic must survive.
		select {
		case <-canceled:
		default:
			t.Fatal("timed-out save was not cancelled")
		}
		if !sink.hasEvent("note", "finalization timed out") || sink.hasEvent("note", "progress saved") {
			t.Fatalf("timed-out finalization must log bounded diagnostic without claiming saved: %v", sink.kinds())
		}
		// Real finalization entry: a genuine newDevProgress with a blocking
		// save. Boundedness is timed on the finishProgress call itself — from
		// just before invoking it until it returns — so waiting done before
		// the cancellation cannot dilute the bound. This test uses a 150ms
		// finalization timeout and a 150ms cancellation grace. The 5s check
		// is an elapsed-time ceiling for the entry point.
		tt := &team{session: "finalize-bounds", sink: sink}
		mp := newDevProgress(t.Context(), tt, sink, repo, "expect")
		defer mp.cancel()
		tt.progress = mp
		entered := make(chan struct{})
		uncancelled := make(chan struct{})
		once := new(sync.Once)
		cancelOnce := new(sync.Once)
		sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(uncancelled) })
			return ctx.Err()
		}
		mp.request(p.ProgressCommitMeta{})
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("progress save never started")
		}
		start := time.Now()
		tt.finishProgress(true)
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("finalization was not bounded: %v", elapsed)
		}
		select {
		case <-uncancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed-out save was not cancelled by the real finalization entry")
		}
	})
	t.Run("revoked claim cancels pending save", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := baseJob(repo)
		job.Base = base
		job.Branch = "clickvibe/progress-finalize-revoke"
		job.Digest = "digest-finalize-revoke"
		entered := make(chan struct{})
		canceled := make(chan struct{})
		var once sync.Once
		sink := &progressSink{memSink: &memSink{repo: repo}}
		sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		}
		lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 4 ]; then sleep 30; fi`, []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
			`{"name":"cv_wait","arguments":{}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
		})
		worker := fakeModelIn(t, bin, "dev", `echo x > feature.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"done"}}`,
		})
		ctx, cancel := context.WithCancel(t.Context())
		type outcome struct {
			res p.Result
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
			done <- outcome{res, err}
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("progress save never started: saves=%d leadEvents=%v", len(sink.savesSnapshot()), sink.kinds())
		}
		cancel()
		var out outcome
		select {
		case out = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("revoked claim must not wait for a pending save beyond the grant")
		}
		if out.err == nil {
			t.Fatalf("revoked run must return its cancellation: %+v", out.res)
		}
		select {
		case <-canceled:
		default:
			t.Fatal("revoked claim must cancel the in-flight save")
		}
		if sink.hasEvent("note", "progress saved") || sink.hasEvent("note", "finalization timed out") {
			t.Fatalf("revoked claim must neither report saved nor time out: %v", sink.kinds())
		}
	})
}

func TestResumeAfterInterruptedChecksContinuesFromSavedCandidate(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	branch := "clickvibe/progress-roundtrip"
	digest := "digest-roundtrip"
	ref := progressRefFor(t, "I-1")
	// A fake Server-side progress store: successful saves advance a version.
	var storeMu sync.Mutex
	var storedMeta *p.ProgressCommitMeta
	storeVersion := ""
	sink := &progressSink{memSink: &memSink{repo: repo}}
	sink.onSave = func(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
		storeMu.Lock()
		defer storeMu.Unlock()
		storeVersion = strings.Repeat("7", 39) + fmt.Sprintf("%x", len(meta.Sources))
		copyMeta := meta
		copyMeta.Sources = append([]string(nil), meta.Sources...)
		storedMeta = &copyMeta
		return nil
	}
	sink.onLoad = func(ctx context.Context, repo string) (p.ProgressCommitMeta, string, error) {
		storeMu.Lock()
		defer storeMu.Unlock()
		if storedMeta == nil {
			return p.ProgressCommitMeta{}, "", p.ErrProgressAbsent
		}
		copyMeta := *storedMeta
		copyMeta.Sources = append([]string(nil), storedMeta.Sources...)
		return copyMeta, storeVersion, nil
	}
	job := baseJob(repo)
	job.Base = base
	job.Digest = digest
	job.Branch = branch
	job.Project.Checks = [][]string{{"sh", "-c", "echo checks broken >&2; exit 1"}}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" -gt 2 ]; then echo 'interrupted after review start' >&2; exit 1; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo persisted > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"implemented feature"}}`,
	})
	firstReviewer := fakeModelIn(t, bin, "review-first", `exit 41`, nil)
	if _, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: firstReviewer, TimeoutSeconds: 30}, dir, sink); err == nil {
		t.Fatal("first run should end with its original interruption")
	}
	storeMu.Lock()
	if storedMeta == nil {
		storeMu.Unlock()
		t.Fatal("integration before the check failure was not saved")
	}
	firstSaved := *storedMeta
	firstSaved.Sources = append([]string(nil), storedMeta.Sources...)
	firstVersion := storeVersion
	storeMu.Unlock()
	if !sink.hasEvent("check", "failed") {
		t.Fatalf("the first run must have failed checks before interruption: %v", sink.kinds())
	}

	// The next claim receives the saved progress pointer and resumes from
	// the real saved candidate without re-implementing the work.
	resumeJob := baseJob(repo)
	resumeJob.Base = base
	resumeJob.Digest = digest
	resumeJob.Branch = branch
	resumeJob.Head = ""
	resumeJob.Progress = &p.JobProgress{
		Ref: ref, Candidate: firstSaved.Candidate, Base: firstSaved.Base, Digest: digest,
		Sources: firstSaved.Sources, Version: firstVersion,
	}
	resumeSink := &progressSink{
		memSink:     &memSink{repo: repo},
		loadMeta:    firstSaved,
		loadVersion: firstVersion,
		onLoad: func(ctx context.Context, repo string) (p.ProgressCommitMeta, string, error) {
			return sink.LoadProgress(ctx, repo)
		},
		onSave: sink.onSave,
	}
	resumeLead := fakeModelIn(t, bin, "lead2", `if [ "$n" = 1 ]; then test -f feature.txt || exit 9; fi`, []string{
		`{"name":"cv_review","arguments":{"summary":"review resumed work"}}`,
	})
	unusedWorker := fakeModelIn(t, bin, "unused", `exit 31`, nil)
	resumeReviewer := fakeModelIn(t, bin, "review2", `test -f feature.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"resumed feature approved"}}`,
	})
	res, err := Run(t.Context(), resumeJob, p.Models{Lead: resumeLead, Worker: unusedWorker, Reviewer: resumeReviewer, TimeoutSeconds: 30}, dir, resumeSink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("resumed Run: %v %+v", err, res)
	}
	if got := privateGitTestRun(t, repo, "show", res.Head+":feature.txt"); !strings.Contains(got, "persisted") {
		t.Fatalf("resumed candidate lost the saved feature: %q", got)
	}
	if ok, err := gitIsAncestor(t.Context(), repo, firstSaved.Candidate, res.Head); err != nil || !ok {
		t.Fatalf("resumed result must continue from the saved candidate: %v %v", ok, err)
	}
	if invocations(t, bin, "unused") != 0 {
		t.Fatal("resumed run must not re-run a worker over already saved work")
	}
	rsaves := resumeSink.savesSnapshot()
	if len(rsaves) != 1 || rsaves[0].expect != firstVersion {
		t.Fatalf("resumed save expect/calls = %+v, want expect %q", rsaves, firstVersion)
	}
	if rsaves[0].meta.Candidate != res.Head || rsaves[0].meta.Base != base ||
		len(rsaves[0].meta.Sources) != 1 || rsaves[0].meta.Sources[0] != firstSaved.Sources[0] {
		t.Fatalf("resumed save metadata = %+v", rsaves[0].meta)
	}
}

// adoptFailSink fails only the adopt event write, so the run ends exactly
// where an event-write failure used to drop an integrated candidate.
type adoptFailSink struct {
	*progressSink
}

func (s *adoptFailSink) Log(ctx context.Context, ev p.Event) error {
	if ev.Kind == "adopt" {
		return errors.New("adopt event unavailable")
	}
	return s.progressSink.Log(ctx, ev)
}

// TestProgressSavedBeforeAdoptLogFailure: the progress request is queued
// when the candidate and adopted set become consistent, before the adopt
// and candidate event writes, so a failed event write cannot drop the
// integrated candidate's progress and still names its own failure.
func TestProgressSavedBeforeAdoptLogFailure(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base = base
	job.Digest = "digest-adopt-fail"
	job.Branch = "clickvibe/progress-adopt-fail"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo kept > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	inner := &progressSink{memSink: &memSink{repo: repo}}
	sink := &adoptFailSink{progressSink: inner}
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "adopt event unavailable") {
		t.Fatalf("the adopt log failure must end the run with its own cause: %v %+v", err, res)
	}
	if inner.hasEvent("candidate", "") {
		t.Fatalf("the run must end at the adopt write; candidate event recorded: %v", inner.kinds())
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(inner.savesSnapshot()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the integrated candidate's progress was dropped by the adopt log failure: %v", inner.kinds())
		}
		time.Sleep(10 * time.Millisecond)
	}
	save := inner.savesSnapshot()[0]
	if save.meta.Base != base || save.meta.Candidate == "" || save.meta.Candidate == base || len(save.meta.Sources) != 1 {
		t.Fatalf("saved progress metadata = %+v, want base %s and the worker candidate", save.meta, base)
	}
}

// TestProgressSavedOnObjectReviewWithAdoptedCode: an object review that also
// integrates code takes the same early progress save before its early
// return, so the adopted candidate is saved even though no checks or
// candidate review run.
func TestProgressSavedOnObjectReviewWithAdoptedCode(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base = base
	job.Digest = "digest-object"
	job.Branch = "clickvibe/progress-object"
	lead := fakeModelIn(t, bin, "lead", `printf '%s\n' "the design" > "$CV_ARTIFACT_DIR/design.md"`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"integrate":["dev"],"object":"design.md","summary":"review the design and the code"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"design and code reviewed"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo object > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"the design holds","object":"design.md"}}`,
	})
	sink := &progressSink{memSink: &memSink{repo: repo}}
	sink.memSink.artifactRoot = t.TempDir()
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v %+v", err, res)
	}
	if res.Status == "ready" {
		t.Fatalf("an object review never publishes: %+v", res)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(sink.savesSnapshot()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the object review path dropped the integrated candidate's progress")
		}
		time.Sleep(10 * time.Millisecond)
	}
	save := sink.savesSnapshot()[0]
	if save.meta.Base != base || save.meta.Candidate == "" || save.meta.Candidate == base || len(save.meta.Sources) != 1 {
		t.Fatalf("saved progress metadata = %+v, want base %s and the worker candidate", save.meta, base)
	}
	if got := privateGitTestRun(t, repo, "for-each-ref", "refs/heads/"+job.Branch); got != "" {
		t.Fatalf("progress must not touch the formal task branch: %s", got)
	}
}

// TestProgressSavesTreeEqualCandidateWithAdoptedSources: a candidate that
// revokes an earlier adopted contribution can land on the same tree as its
// integration target while still being the newest integrated candidate.
// The save decision never consults a net diff — cand != target with real
// adopted sources qualifies, so a resumed claim continues from the newest
// candidate instead of reviving the revoked contribution.
func TestProgressSavesTreeEqualCandidateWithAdoptedSources(t *testing.T) {
	parallelUnlessStandin(t)
	repo, _, _ := progressTeamFixture(t)
	base := headSHA(t, repo)
	target := commitFiles(t, repo, base, "add feature", map[string]string{"feature.txt": "v1\n"})
	// A second integration revokes the feature: same tree as the target,
	// a different commit.
	cand := commitFiles(t, repo, base, "revoke feature", map[string]string{"feature.txt": "v1\n"})
	tm := &team{
		job:            p.Job{Digest: "digest-tree-equal"},
		dir:            t.TempDir(),
		repo:           repo,
		inbox:          map[string][]msg{},
		sink:           &memSink{repo: repo},
		progressParent: context.Background(),
		progressSaver:  &progressSink{memSink: &memSink{repo: repo}},
		adopted:        []workResult{{id: "dev", commits: []string{cand}, adopted: true}},
	}
	tm.recordProgressCandidate(context.Background(), cand, target)
	sink := tm.progressSaver.(*progressSink)
	deadline := time.Now().Add(5 * time.Second)
	for len(sink.savesSnapshot()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a tree-equal newest candidate with adopted sources must still be saved")
		}
		time.Sleep(10 * time.Millisecond)
	}
	save := sink.savesSnapshot()[0]
	if save.meta.Candidate != cand || save.meta.Base != target {
		t.Fatalf("saved progress = %+v, want candidate %s on target %s", save.meta, cand, target)
	}
}

func TestParallelProgressResumeStartsAtCodeAndKeepsPendingSources(t *testing.T) {
	parallelUnlessStandin(t)
	for _, mode := range []string{"first", "formal advance", "formal and saved diverge", "unresolved conflict", "no changes"} {
		t.Run(mode, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			base := headSHA(t, repo)
			start := commitFiles(t, repo, base, "real start", map[string]string{"start.txt": "start\n"})
			if mode == "no changes" {
				start = base
			}
			pending := commitFiles(t, repo, start, "unintegrated", map[string]string{"pending.txt": "pending\n"})
			job := baseJob(repo)
			job.Branch, job.Base, job.Digest = "clickvibe/parallel-resume", base, strings.Repeat("e", 64)
			if mode != "first" && mode != "no changes" {
				parent := start
				files := map[string]string{"formal.txt": "formal\n"}
				if mode == "formal and saved diverge" || mode == "unresolved conflict" {
					parent = base
				}
				if mode == "unresolved conflict" {
					files["start.txt"] = "formal version\n"
				}
				job.Head = commitFiles(t, repo, parent, "formal advance", files)
				privateGitTestRun(t, repo, "update-ref", "refs/heads/"+job.Branch, job.Head)
			}
			version := strings.Repeat("b", 40)
			meta := p.ProgressCommitMeta{Start: start, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{
				{Session: strings.Repeat("a", 32), Member: "old-worker", Delegation: 1, Start: start, Head: pending},
			}}
			job.ProgressFormat = p.ProgressFormatV2
			job.Progress = &p.JobProgress{Ref: progressRefFor(t, job.Issue.ID), Version: version, Start: start, Base: base, Digest: job.Digest}
			sink := &progressSink{memSink: &memSink{repo: repo}, loadMeta: meta, loadVersion: version}
			script := "test -f start.txt && test ! -e pending.txt || exit 17"
			if job.Head != "" {
				script += "\ngit merge-base --is-ancestor " + job.Head + " HEAD || exit 19"
			}
			turns := []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
				`{"name":"cv_wait","arguments":{}}`,
				`{"name":"cv_stop","arguments":{"to":"old-worker","summary":"withdraw unintegrated draft"}}`,
				`{"name":"cv_review","arguments":{"summary":"review"}}`,
			}
			if mode == "no changes" {
				script = "test ! -e pending.txt || exit 17"
				turns = []string{
					`{"name":"cv_stop","arguments":{"to":"old-worker","summary":"withdraw unintegrated draft"}}`,
					`{"name":"cv_no_changes","arguments":{"summary":"nothing new"}}`,
				}
			}
			lead := fakeModelIn(t, bin, "lead", script, turns)
			worker := fakeModelIn(t, bin, "dev", "echo x > feature.txt", []string{
				`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
			})
			reviewer := fakeModelIn(t, bin, "review", "test ! -e pending.txt && test -f feature.txt || exit 18", []string{
				`{"name":"cv_approve","arguments":{"summary":"approved"}}`,
			})
			res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
			saves := sink.savesSnapshot()
			if mode == "no changes" {
				// The explicit stop clears the only pending source; that
				// withdrawal itself is the real state change to save.
				if err != nil || res.Status != "no_changes" || len(saves) != 1 {
					t.Fatalf("empty run must save only the cleared snapshot: result %+v, err %v, saves %+v", res, err, saves)
				}
				cleared := saves[0].meta
				if cleared.Candidate != "" || len(cleared.Workers) != 0 || cleared.Start != base ||
					cleared.Base != base || cleared.Digest != job.Digest || !sink.hasEvent("stop", "withdraw unintegrated draft") {
					t.Fatalf("withdrawal did not clear the last pending source: %+v", cleared)
				}
				return
			}
			if err != nil || res.Status != "ready" {
				t.Fatalf("Run = %+v %v", res, err)
			}
			if mode == "unresolved conflict" {
				contains, ancestryErr := gitIsAncestor(t.Context(), repo, job.Head, res.Head)
				if ancestryErr != nil || !contains || len(saves) != 0 || !sink.hasEvent("note", "conflict") {
					t.Fatalf("unresolved conflict must retain saved progress and formal ancestry: %+v, %v, saves %+v", res, ancestryErr, saves)
				}
				return
			}
			oldSource := meta.Workers[0].Source()
			devSource := p.WorkerSource{Session: p.RunSession(job.Claim), Member: "dev", Delegation: 1}
			findWorker := func(m p.ProgressCommitMeta, source p.WorkerSource) (p.ProgressWorker, bool) {
				i := slices.IndexFunc(m.Workers, func(w p.ProgressWorker) bool { return w.Source() == source })
				if i < 0 {
					return p.ProgressWorker{}, false
				}
				return m.Workers[i], true
			}
			// Before the withdrawal the pending recovered source and the new
			// Worker's confirmed handback are both present in one snapshot.
			beforeStop := -1
			for i, save := range saves {
				oldW, hasOld := findWorker(save.meta, oldSource)
				devW, hasDev := findWorker(save.meta, devSource)
				if hasOld && oldW == meta.Workers[0] && hasDev && devW.HandedBack {
					beforeStop = i
					break
				}
			}
			if beforeStop < 0 {
				t.Fatalf("no snapshot retained the pending recovered source together with the new handback: %+v", saves)
			}
			// Withdrawal clears the recovered source; no later snapshot may
			// resurrect it. The final adopted snapshot carries the candidate
			// and the live Worker contribution on the actual recovered start.
			clearedAt := -1
			for i := beforeStop + 1; i < len(saves); i++ {
				if _, hasOld := findWorker(saves[i].meta, oldSource); hasOld {
					t.Fatalf("snapshot after withdrawal resurrected %+v: %+v", oldSource, saves[i].meta)
				}
				if clearedAt < 0 && saves[i].meta.Candidate == "" {
					clearedAt = i
				}
			}
			if clearedAt < 0 {
				t.Fatalf("withdrawal did not save a cleared snapshot before adoption: %+v", saves)
			}
			cleared := saves[clearedAt].meta
			if len(cleared.Workers) != 1 {
				t.Fatalf("cleared snapshot keeps only the live Worker: %+v", cleared)
			}
			if w, ok := findWorker(cleared, devSource); !ok || !w.HandedBack || w.AdoptedBy != "" {
				t.Fatalf("cleared snapshot lost the live handback: %+v", cleared)
			}
			final := saves[len(saves)-1].meta
			if final.Candidate != res.Head || final.Start == "" {
				t.Fatalf("final resave lost the adopted candidate or actual start: %+v", final)
			}
			if _, hasOld := findWorker(final, oldSource); hasOld {
				t.Fatalf("final snapshot resurrected the withdrawn source: %+v", final)
			}
			w, ok := findWorker(final, devSource)
			if !ok || !w.HandedBack || w.AdoptedBy != res.Head || w.Head != res.Head {
				t.Fatalf("final snapshot lost the adopted Worker provenance: %+v", final)
			}
			if ok, err := gitIsAncestor(t.Context(), repo, start, final.Start); err != nil || !ok {
				t.Fatalf("saved start excludes recovered code %s: %v", start, err)
			}
		})
	}
}
