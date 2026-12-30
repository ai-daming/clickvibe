package team

// The read-only sandbox verification behind candidate publication (#1108).
// A sandbox process that dies transiently — the host killed bwrap, or the
// attempt hit its bound — is not a candidate change: the check retries in
// place under the shared bounded short backoff, a recovery lets
// finishApproval continue normally, an exhausted window returns a typed
// transient error carrying the real sandbox cause into the existing
// auto-wait path, and a real dirty worktree or moved HEAD is never retried
// and never misreported.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyStub installs a privateGitVerify stub that counts every call and
// delegates to the real sandbox boundary after serving `fails` transient
// kill failures (or, with alwaysFail, failing every call). It returns a
// restore function.
func verifyStub(t *testing.T, fails int, alwaysFail bool) (calls *int, restore func()) {
	t.Helper()
	orig := privateGitVerify
	n := 0
	privateGitVerify = func(ctx context.Context, wt, stdin string, args ...string) (string, error) {
		n++
		if alwaysFail || n <= fails {
			return "", errors.New("bwrap: signal: killed")
		}
		return orig(ctx, wt, stdin, args...)
	}
	return &n, func() { privateGitVerify = orig }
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

// A transient sandbox kill recovers inside the bounded window: the retry
// happens in place through the same private sandbox boundary and the check
// passes without reporting any candidate change.
func TestVerifyCandidateRecoversAfterTransientSandboxKill(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	wt := repo // a clean pinned checkout is enough for the read-only check
	calls, restore := verifyStub(t, 1, false)
	defer restore()
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	if err := tm.verifyCandidate(context.Background(), wt, base); err != nil {
		t.Fatalf("one transient sandbox kill inside the window must recover in place: %v", err)
	}
	// One failed status, then the recovered attempt's status and HEAD reads.
	if *calls != 3 {
		t.Fatalf("one retry after the first transient failure = 3 sandbox reads, got %d", *calls)
	}
}

// A real dirty worktree or a moved HEAD is a candidate change: it is
// returned typed, never retried, and never carries the transient marker.
func TestVerifyCandidateRealChangeIsNeverRetried(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	calls, restore := verifyStub(t, 0, false)
	defer restore()
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)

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

// An exhausted retry window under a persistently failing sandbox returns a
// typed transient error preserving the real sandbox cause — never the
// candidate-change wording.
func TestVerifyCandidateExhaustedTransientIsTypedTransient(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	calls, restore := verifyStub(t, 0, true)
	defer restore()
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
	err := tm.verifyCandidate(context.Background(), repo, base)
	if err == nil {
		t.Fatal("a persistently failing sandbox must fail verification")
	}
	if !protocol.IsTransient(err) {
		t.Fatalf("an exhausted transient window must return a typed transient error, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "bwrap: signal: killed") {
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
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	calls, restore := verifyStub(t, 0, true)
	defer restore()
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)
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
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	privateGitTestRun(t, repo, "commit", "--allow-empty", "-qm", "the candidate")
	cand := headSHA(t, repo)
	sink := &memSink{repo: repo}
	tm := fastRetryTeam(sink, repo, t.TempDir(), "clickvibe/task", base)
	privateGitTestRun(t, repo, "update-ref", "refs/heads/clickvibe/task", cand)
	tm.oldRef = cand
	calls, restore := verifyStub(t, 1, false)
	defer restore()

	res, done, err := tm.finishApproval(context.Background(), repo, cand, protocol.Review{Message: "ok"}, true)
	if err != nil {
		t.Fatalf("a recovered transient sandbox failure must not fail the approval: %v", err)
	}
	if !done || res.Status != "ready" || res.Head != cand {
		t.Fatalf("the approval must continue to publication, got done=%v res=%+v", done, res)
	}
	// One failed status, then the recovered attempt's status and HEAD reads.
	if *calls != 3 {
		t.Fatalf("one retry after the first transient failure = 3 sandbox reads, got %d", *calls)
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
// auto-wait signal with the real sandbox cause and unwinds to the wait —
// it never hard-fails with the candidate-change wording.
func TestFinishApprovalExhaustedTransientEntersAutoWait(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	_, restore := verifyStub(t, 0, true)
	defer restore()
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)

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
	if !strings.Contains(err.Error(), "bwrap: signal: killed") {
		t.Fatalf("the real sandbox cause must survive: %v", err)
	}
	if tm.extWait == nil {
		t.Fatal("the auto-wait signal must be recorded for the run's wait exit")
	}
	parent := context.Background()
	res, stop, werr := tm.extWaitStop(parent)
	if werr != nil || !stop {
		t.Fatalf("the recorded signal must stop the run into the auto-wait: stop=%v err=%v", stop, werr)
	}
	if res.Status != "wait" {
		t.Fatalf("the wait exit must return a wait result, got %+v", res)
	}
	if !strings.Contains(res.Summary, "bwrap: signal: killed") || strings.Contains(res.Summary, "candidate changed") {
		t.Fatalf("the wait summary must carry the real sandbox cause: %s", res.Summary)
	}
}

// finishApproval with a real candidate change keeps the hard failure and
// its exact diagnostic, with no auto-wait signal fired.
func TestFinishApprovalRealChangeStillHardFails(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Verify Test")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "verify@example.org")
	base := headSHA(t, repo)
	privateGitTestRun(t, repo, "commit", "--allow-empty", "-qm", "the candidate")
	cand := headSHA(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("edited during review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, restore := verifyStub(t, 0, false)
	defer restore()
	tm := fastRetryTeam(&memSink{repo: repo}, repo, t.TempDir(), "clickvibe/task", base)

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

