package team

// The read-only sandbox verification behind candidate publication (#1108).
// Faults are injected through the production command wrapper: the test
// boundary rewrites the launch and the real sandboxCommand, privateGit and
// classification layers run untouched, so every verdict below rests on the
// same process evidence production sees. A sandbox process killed by a
// signal, or an attempt that actually hits its deadline, is a trusted
// transient fact and retries in place under the shared bounded short
// backoff; a recovery lets finishApproval continue normally, an exhausted
// window returns a typed transient error carrying the real sandbox cause
// into the existing auto-wait path, and a real dirty worktree, a moved
// HEAD, a refused launch or git's own nonzero exit is a permanent fact
// that is never retried and never misreported.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sandboxStub builds a team sandbox boundary that counts every launch and
// delegates to the real sandboxCommand, optionally rewriting the argv or
// the directory first — the fault injection sits at the launch boundary,
// never at the classification layer.
type sandboxStub func(n int, argv []string, dir string) ([]string, string, error)

func stubBoundary(stub sandboxStub) (isolatedCommand, *int) {
	n := 0
	build := func(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
		n++
		var err error
		argv, dir, err = stub(n, argv, dir)
		if err != nil {
			return nil, nil, err
		}
		return sandboxCommand(ctx, argv, dir, writable, env, duplex)
	}
	return build, &n
}

// killSandbox serves `fails` real sandbox kills (a shell process that dies
// to SIGTERM through the production launch) before delegating unchanged;
// alwaysFail keeps killing every launch.
func killSandbox(fails int, alwaysFail bool) sandboxStub {
	return func(n int, argv []string, dir string) ([]string, string, error) {
		if alwaysFail || n <= fails {
			argv = []string{"/bin/sh", "-c", "kill -TERM $$"}
		}
		return argv, dir, nil
	}
}

// refuseLaunch refuses the sandbox launch itself, the way a deterministic
// host configuration refusal does: no process ever starts.
func refuseLaunch() sandboxStub {
	return func(n int, argv []string, dir string) ([]string, string, error) {
		return nil, "", errors.New("sandbox launch refused: no such file or directory")
	}
}

// gitExit keeps the real sandbox but runs git in a plain directory that is
// not a repository, so git itself exits with its own nonzero status.
func gitExit(plain string) sandboxStub {
	return func(n int, argv []string, dir string) ([]string, string, error) {
		return argv, plain, nil
	}
}

// hangSandbox replaces the read with a real process that outlives any
// short attempt bound, so the attempt's own deadline actually fires.
func hangSandbox() sandboxStub {
	return func(n int, argv []string, dir string) ([]string, string, error) {
		return []string{"/bin/sh", "-c", "sleep 30"}, dir, nil
	}
}

func fastRetryTeam(s protocol.Sink, repo, dir, branch, base string) *team {
	return &team{
		sink: s, repo: repo, dir: dir, branch: branch, base: base, oldRef: base,
		session: "verify-test",
		job:     protocol.Job{Base: base},
		commentRetryBackoff: func(int) time.Duration {
			return time.Millisecond
		},
	}
}

func verifyRepo(t *testing.T) (repo, base string) {
	t.Helper()
	repo = initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	return repo, headSHA(t, repo)
}

// A transient sandbox kill recovers inside the bounded window: the retry
// happens in place through the same private sandbox boundary and the check
// passes without reporting any candidate change.
func TestVerifyCandidateRecoversAfterTransientSandboxKill(t *testing.T) {
	repo, base := verifyRepo(t)
	wt := repo // a clean pinned checkout is enough for the read-only check
	build, calls := stubBoundary(killSandbox(1, false))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build
	if err := tm.verifyCandidate(context.Background(), wt, base); err != nil {
		t.Fatalf("one transient sandbox kill inside the window must recover in place: %v", err)
	}
	// One killed status, then the recovered attempt's status and HEAD reads.
	if *calls != 3 {
		t.Fatalf("one retry after the first transient failure = 3 sandbox launches, got %d", *calls)
	}
}

// An attempt whose own deadline actually fires — a real hung read under a
// short bound — is a trusted transient, not a candidate change.
func TestVerifyCandidateAttemptDeadlineIsTransient(t *testing.T) {
	repo, base := verifyRepo(t)
	build, calls := stubBoundary(hangSandbox())
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build
	err := verifyCandidateWith(build, 80*time.Millisecond, context.Background(), tm, repo, base)
	if err == nil {
		t.Fatal("a hung attempt must fail its attempt bound")
	}
	if !protocol.IsTransient(err) {
		t.Fatalf("a real attempt timeout is trusted transient evidence, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "candidate sandbox verify") || !strings.Contains(err.Error(), "signal") {
		t.Fatalf("the real process cause must be preserved: %v", err)
	}
	if attempts, _, _ := tm.readRetryPolicy(); *calls != attempts+1 {
		t.Fatalf("bounded attempts = %d, got %d", attempts+1, *calls)
	}
}

// A real dirty worktree or a moved HEAD is a candidate change: it is
// returned typed, never retried, and never carries the transient marker.
func TestVerifyCandidateRealChangeIsNeverRetried(t *testing.T) {
	repo, base := verifyRepo(t)
	build, calls := stubBoundary(killSandbox(0, false))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build

	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("pending work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := tm.verifyCandidate(context.Background(), repo, base)
	if err == nil {
		t.Fatal("a dirty worktree must fail verification")
	}
	var real *candidateChangedError
	if !errors.As(err, &real) {
		t.Fatalf("a dirty worktree must be a typed candidate change, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "worktree dirty") {
		t.Fatalf("the dirty diagnostic must be preserved: %v", err)
	}
	if protocol.IsTransient(err) {
		t.Fatal("a candidate change must never be transient")
	}
	if *calls != 1 {
		t.Fatalf("a candidate change is never retried = 1 attempt, got %d", *calls)
	}

	// A moved HEAD fails the same way: typed, immediate, non-transient.
	os.Remove(filepath.Join(repo, "dirty.txt"))
	privateGitTestRun(t, repo, "checkout", "--detach", "--quiet", base)
	privateGitTestRun(t, repo, "commit", "--allow-empty", "-qm", "advance past the candidate")
	moved := headSHA(t, repo)
	*calls = 0
	err = tm.verifyCandidate(context.Background(), repo, base)
	if err == nil || !strings.Contains(err.Error(), "head moved") {
		t.Fatalf("a moved HEAD must fail with its diagnostic, got %v", err)
	}
	var movedReal *candidateChangedError
	if !errors.As(err, &movedReal) {
		t.Fatalf("a moved HEAD must be a typed candidate change: %v", err)
	}
	if protocol.IsTransient(err) {
		t.Fatal("a moved HEAD must never be transient")
	}
	// The moved-HEAD attempt reads status and HEAD once, then stops.
	if *calls != 2 {
		t.Fatalf("a moved HEAD is never retried = 2 sandbox reads, got %d", *calls)
	}
	_ = moved
}

// Git's own nonzero exit — a real git refusal, not a dead process — is a
// permanent failure: it is returned with its real cause, never wrapped as
// transient, and never retried.
func TestVerifyCandidateGitExitIsPermanent(t *testing.T) {
	repo, base := verifyRepo(t)
	build, calls := stubBoundary(gitExit(t.TempDir()))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build
	err := tm.verifyCandidate(context.Background(), repo, base)
	if err == nil {
		t.Fatal("git exiting nonzero must fail verification")
	}
	if protocol.IsTransient(err) {
		t.Fatalf("git's own exit status is permanent evidence, got %T: %v", err, err)
	}
	var real *candidateChangedError
	if errors.As(err, &real) {
		t.Fatalf("a git refusal is not a candidate fact: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("a permanent git failure is never retried = 1 attempt, got %d", *calls)
	}
}

// A refused sandbox launch — no process, no exit status — is a permanent
// failure of the phase, returned immediately with its real cause.
func TestVerifyCandidateRefusedLaunchIsPermanent(t *testing.T) {
	repo, base := verifyRepo(t)
	build, calls := stubBoundary(refuseLaunch())
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build
	err := tm.verifyCandidate(context.Background(), repo, base)
	if err == nil {
		t.Fatal("a refused launch must fail verification")
	}
	if protocol.IsTransient(err) {
		t.Fatalf("a launch refusal never waits: %v", err)
	}
	if !strings.Contains(err.Error(), "sandbox launch refused") {
		t.Fatalf("the real launch cause must be preserved: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("a permanent launch refusal is never retried = 1 attempt, got %d", *calls)
	}
}

// An exhausted retry window under a persistently killed sandbox returns a
// typed transient error preserving the real sandbox cause — never the
// candidate-change wording.
func TestVerifyCandidateExhaustedTransientIsTypedTransient(t *testing.T) {
	repo, base := verifyRepo(t)
	build, calls := stubBoundary(killSandbox(0, true))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build
	err := tm.verifyCandidate(context.Background(), repo, base)
	if err == nil {
		t.Fatal("a persistently killed sandbox must fail verification")
	}
	if !protocol.IsTransient(err) {
		t.Fatalf("an exhausted transient window must return a typed transient error, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "exit status 143") {
		t.Fatalf("the real sandbox cause must be preserved: %v", err)
	}
	if strings.Contains(err.Error(), "candidate changed") || strings.Contains(err.Error(), "dirty") {
		t.Fatalf("a sandbox outage must never read as a candidate change: %v", err)
	}
	if attempts, _, _ := tm.readRetryPolicy(); *calls != attempts+1 {
		t.Fatalf("bounded attempts = %d, got %d", attempts+1, *calls)
	}
}

// A parent cancellation cuts the retries at once: a cancelled context
// returns the cancellation, not a fabricated transient verdict.
func TestVerifyCandidateRespondsToParentCancellation(t *testing.T) {
	repo, base := verifyRepo(t)
	build, calls := stubBoundary(killSandbox(0, true))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := tm.verifyCandidate(ctx, repo, base)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled parent must end the check at once, got %v", err)
	}
	if *calls != 0 {
		t.Fatalf("a cancelled parent must not start any attempt, got %d", *calls)
	}
}

// finishApproval with a transient-then-recovered sandbox continues the
// normal approval flow — the recovered check passes and the flow proceeds
// past the candidate gate without any failure or auto-wait signal.
func TestFinishApprovalContinuesAfterRecoveredTransient(t *testing.T) {
	repo, base := verifyRepo(t)
	privateGitTestRun(t, repo, "commit", "--allow-empty", "-qm", "the candidate")
	cand := headSHA(t, repo)
	sink := &memSink{repo: repo}
	tm := fastRetryTeam(sink, repo, t.TempDir(), "clickvibe/task", base)
	privateGitTestRun(t, repo, "update-ref", "refs/heads/clickvibe/task", cand)
	tm.oldRef = cand
	build, calls := stubBoundary(killSandbox(1, false))
	tm.verifyBoundary = build

	res, done, err := tm.finishApproval(context.Background(), repo, cand, protocol.Review{Message: "ok"}, true)
	if err != nil {
		t.Fatalf("a recovered transient sandbox failure must not fail the approval: %v", err)
	}
	if !done || res.Status != "ready" || res.Head != cand {
		t.Fatalf("the approval must continue to publication, got done=%v res=%+v", done, res)
	}
	// One killed status, then the recovered attempt's status and HEAD reads.
	if *calls != 3 {
		t.Fatalf("one retry after the first transient failure = 3 sandbox launches, got %d", *calls)
	}
	if tm.extWait != nil {
		t.Fatal("a recovered transient must never fire the auto-wait signal")
	}
	if headSHA(t, repo) != cand || privateGitTestRefs(t, repo) == "" {
		t.Fatal("the repository must stay intact after publication")
	}
	if branch := strings.TrimSpace(privateGitTestRun(t, repo, "rev-parse", "refs/heads/clickvibe/task")); branch != cand {
		t.Fatalf("the branch must be published at the candidate: %s != %s", branch, cand)
	}
}

// finishApproval with an exhausted transient sandbox records the typed
// read-class auto-wait signal with the real sandbox cause and unwinds to
// the wait — it never hard-fails with the candidate-change wording, and
// the recorded signal is a project-state read, not a model-service
// failure.
func TestFinishApprovalExhaustedTransientEntersAutoWait(t *testing.T) {
	repo, base := verifyRepo(t)
	build, _ := stubBoundary(killSandbox(0, true))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build

	_, done, err := tm.finishApproval(context.Background(), repo, base, protocol.Review{Message: "ok"}, true)
	if err == nil || !protocol.IsTransient(err) {
		t.Fatalf("an exhausted transient window must unwind typed transient, got %v", err)
	}
	if done {
		t.Fatal("the run must not publish through a failed verification")
	}
	if strings.Contains(err.Error(), "candidate changed during review") {
		t.Fatalf("the approval must not misreport a sandbox outage as a candidate change: %v", err)
	}
	if !strings.Contains(err.Error(), "exit status 143") {
		t.Fatalf("the real sandbox cause must survive: %v", err)
	}
	if tm.extWait == nil || !tm.extWait.read {
		t.Fatal("the auto-wait signal must be recorded as a project-state read, not a model-service failure")
	}
	parent := context.Background()
	res, stop, werr := tm.extWaitStop(parent)
	if werr != nil || !stop {
		t.Fatalf("the recorded signal must stop the run into the auto-wait: stop=%v err=%v", stop, werr)
	}
	if res.Status != "wait" {
		t.Fatalf("the wait exit must return a wait result, got %+v", res)
	}
	if res.Wait == nil || res.Wait.Stage != protocol.WaitStageProjectStateRead {
		t.Fatalf("the wait result must carry the project-state read stage, got %+v", res.Wait)
	}
	if !strings.Contains(res.Summary, "exit status 143") || strings.Contains(res.Summary, "candidate changed") {
		t.Fatalf("the wait summary must carry the real sandbox cause: %s", res.Summary)
	}
}

// finishApproval with a real candidate change keeps the hard failure and
// its exact diagnostic, with no auto-wait signal fired.
func TestFinishApprovalRealChangeStillHardFails(t *testing.T) {
	repo, base := verifyRepo(t)
	privateGitTestRun(t, repo, "commit", "--allow-empty", "-qm", "the candidate")
	cand := headSHA(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("edited during review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	build, _ := stubBoundary(killSandbox(0, false))
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build

	_, done, err := tm.finishApproval(context.Background(), repo, cand, protocol.Review{Message: "ok"}, true)
	if err == nil || done {
		t.Fatalf("a real candidate change must hard-fail the approval, got done=%v err=%v", done, err)
	}
	if protocol.IsTransient(err) {
		t.Fatal("a real candidate change must never enter the auto-wait path")
	}
	if !strings.Contains(err.Error(), "candidate changed during review") || !strings.Contains(err.Error(), "worktree dirty") {
		t.Fatalf("the candidate-change diagnostic must be preserved: %v", err)
	}
	if tm.extWait != nil {
		t.Fatal("a real candidate change must never fire the auto-wait signal")
	}
	if err := privateGitTestRunErr(t, repo, "rev-parse", "--verify", "--quiet", "refs/heads/clickvibe/task^{commit}"); err == nil {
		t.Fatal("nothing may publish through a changed candidate")
	}
}

// finishApproval with a permanent sandbox or git failure keeps an explicit
// phase failure — it is neither a candidate change nor an auto-wait.
func TestFinishApprovalPermanentVerifyFailureHardFailsWithPhase(t *testing.T) {
	repo, base := verifyRepo(t)
	privateGitTestRun(t, repo, "commit", "--allow-empty", "-qm", "the candidate")
	cand := headSHA(t, repo)
	build, calls := stubBoundary(refuseLaunch())
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	tm.verifyBoundary = build

	_, done, err := tm.finishApproval(context.Background(), repo, cand, protocol.Review{Message: "ok"}, true)
	if err == nil || done {
		t.Fatalf("a permanent verify failure must hard-fail the approval, got done=%v err=%v", done, err)
	}
	if protocol.IsTransient(err) {
		t.Fatal("a permanent failure must never enter the auto-wait path")
	}
	if !strings.Contains(err.Error(), "team review phase") || !strings.Contains(err.Error(), "candidate verify failed") {
		t.Fatalf("the permanent failure must carry its explicit phase: %v", err)
	}
	if !strings.Contains(err.Error(), "sandbox launch refused") {
		t.Fatalf("the real cause must survive the phase failure: %v", err)
	}
	if tm.extWait != nil {
		t.Fatal("a permanent failure must never fire the auto-wait signal")
	}
	if *calls != 1 {
		t.Fatalf("a permanent failure is never retried = 1 attempt, got %d", *calls)
	}
	if err := privateGitTestRunErr(t, repo, "rev-parse", "--verify", "--quiet", "refs/heads/clickvibe/task^{commit}"); err == nil {
		t.Fatal("nothing may publish through a failed verification")
	}
}
