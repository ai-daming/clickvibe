package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// fixtureDate keeps every fixture commit at a fixed epoch so merged heads
// are deterministic across independent Prepare calls.
const fixtureDate = "@1700000000 +0000"

// sh runs one git command in dir with a fixed identity and date, failing
// the test on any error.
func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=fixture",
		"GIT_AUTHOR_EMAIL=fixture@test",
		"GIT_COMMITTER_NAME=fixture",
		"GIT_COMMITTER_EMAIL=fixture@test",
		"GIT_AUTHOR_DATE="+fixtureDate,
		"GIT_COMMITTER_DATE="+fixtureDate,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newFixture creates a bare dev.git plus a seed clone with one dev commit,
// and returns the mergequeue root, bare remote path and seed clone path.
func newFixture(t *testing.T) (mq *Git, remote, seed string) {
	t.Helper()
	base := t.TempDir()
	remote = filepath.Join(base, "dev.git")
	sh(t, base, "init", "--bare", "-b", "dev", "dev.git")
	seed = filepath.Join(base, "seed")
	sh(t, base, "clone", "-q", remote, "seed")
	os.WriteFile(filepath.Join(seed, "base.txt"), []byte("base\n"), 0o644)
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "seed")
	sh(t, seed, "push", "-q", "origin", "dev")
	mq = &Git{Root: filepath.Join(base, "mqroot")}
	if err := os.MkdirAll(mq.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	return mq, remote, seed
}

// pushChange creates an independent branch from origin/dev adding one new
// file, pushes it as a fully qualified refs/heads ref, and returns its tip.
func pushChange(t *testing.T, seed, ref, file string) string {
	t.Helper()
	sh(t, seed, "checkout", "-q", "-B", ref, "origin/dev")
	if err := os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "add "+file)
	sh(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+ref)
	return sh(t, seed, "rev-parse", ref)
}

func TestPreparePublishIndependentPrefix(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	headB := pushChange(t, seed, "task-b", "b.txt")

	// Independent candidates over the same base share an exact prefix.
	candA, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare A: %v", err)
	}
	defer candA.Close()
	candA2, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("re-prepare A: %v", err)
	}
	defer candA2.Close()
	if candA.Head != candA2.Head {
		t.Fatalf("deterministic merge expected, got %s vs %s", candA.Head, candA2.Head)
	}

	candB, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{
		{Ref: "refs/heads/task-a", Head: headA},
		{Ref: "refs/heads/task-b", Head: headB},
	})
	if err != nil {
		t.Fatalf("prepare A+B: %v", err)
	}
	defer candB.Close()
	// candA.Head is asserted to be the exact ancestor of the A+B head.
	sh(t, candB.Dir, "merge-base", "--is-ancestor", candA.Head, candB.Head)
	if tip := sh(t, candB.Dir, "rev-parse", candB.Head+"^1"); tip != candA.Head {
		t.Fatalf("first parent of A+B head = %s, want merge prefix %s", tip, candA.Head)
	}
	if !isMergeCommit(t, candB.Dir, candB.Head) {
		t.Fatal("A+B head must be a no-ff merge commit")
	}

	// Ordinary CAS push of A, then B with its base reset to the just
	// published verified prefix.
	if err := mq.Publish(t.Context(), remote, "dev", candA); err != nil {
		t.Fatalf("publish A: %v", err)
	}
	candB.Base = candA.Head
	if err := mq.Publish(t.Context(), remote, "dev", candB); err != nil {
		t.Fatalf("publish A+B: %v", err)
	}
	if tip := sh(t, seed, "ls-remote", remote, "refs/heads/dev"); !strings.HasPrefix(tip, candB.Head) {
		t.Fatalf("remote dev tip = %q, want %s", tip, candB.Head)
	}

	// Republished identical tip is a safe no-op.
	if err := mq.Publish(t.Context(), remote, "dev", candB); err != nil {
		t.Fatalf("republish: %v", err)
	}
}

func isMergeCommit(t *testing.T, dir, sha string) bool {
	t.Helper()
	parents := strings.Fields(sh(t, dir, "rev-list", "--parents", "-n", "1", sha))
	return len(parents) == 3
}

func TestVerifyDiagnosesChangedAndDeleted(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	headB := pushChange(t, seed, "task-b", "b.txt")
	changes := []GitChange{
		{Ref: "refs/heads/task-a", Head: headA},
		{Ref: "refs/heads/task-b", Head: headB},
	}
	if err := mq.Verify(t.Context(), remote, changes); err != nil {
		t.Fatalf("verify unchanged refs: %v", err)
	}

	// Move task-a: Verify reports index 0 with the actual tip.
	sh(t, seed, "checkout", "-q", "task-a")
	os.WriteFile(filepath.Join(seed, "a.txt"), []byte("moved\n"), 0o644)
	sh(t, seed, "commit", "-qam", "move a")
	sh(t, seed, "push", "-q", "origin", "task-a")
	err := mq.Verify(t.Context(), remote, changes)
	var moved *ChangeMovedError
	if !errors.As(err, &moved) || moved.Index != 0 || moved.Actual == "" || moved.Actual == headA {
		t.Fatalf("changed ref: got %v, want ChangeMovedError{0, actual set}", err)
	}

	// Restore task-a so the next mismatch is the deletion at index 1.
	sh(t, seed, "push", "-q", "-f", "origin", headA+":refs/heads/task-a")

	// Delete task-b: Verify reports index 1 with an empty actual tip.
	sh(t, seed, "push", "-q", "origin", ":refs/heads/task-b")
	err = mq.Verify(t.Context(), remote, changes)
	if !errors.As(err, &moved) || moved.Index != 1 || moved.Actual != "" {
		t.Fatalf("deleted ref: got %v, want ChangeMovedError{1, empty actual}", err)
	}
	if !errors.Is(err, ErrChangeMoved) {
		t.Fatalf("ChangeMovedError must match ErrChangeMoved: %v", err)
	}
}

func TestPublishBaseMovedByExternalWriter(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()

	// External writer moves dev between prepare and publish.
	sh(t, seed, "checkout", "-q", "dev")
	os.WriteFile(filepath.Join(seed, "race.txt"), []byte("race\n"), 0o644)
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "race")
	sh(t, seed, "push", "-q", "origin", "dev")
	externalTip := sh(t, seed, "rev-parse", "dev")

	err = mq.Publish(t.Context(), remote, "dev", cand)
	if !errors.Is(err, ErrBaseMoved) {
		t.Fatalf("publish after external move: got %v, want ErrBaseMoved", err)
	}
	if tip := sh(t, seed, "rev-parse", "dev"); tip != externalTip {
		t.Fatalf("external tip not preserved: %s", tip)
	}
}

func TestPrepareConflictIndexed(t *testing.T) {
	mq, remote, seed := newFixture(t)
	base := sh(t, seed, "rev-parse", "dev")
	// Two branches editing the same file.
	for _, ref := range []string{"task-c1", "task-c2"} {
		sh(t, seed, "checkout", "-q", "-B", ref, "dev")
		os.WriteFile(filepath.Join(seed, "conflict.txt"), []byte(ref+"\n"), 0o644)
		sh(t, seed, "add", ".")
		sh(t, seed, "commit", "-qm", "edit "+ref)
		sh(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+ref)
	}
	_, err := mq.Prepare(t.Context(), remote, "dev", base, []GitChange{
		{Ref: "refs/heads/task-c1", Head: sh(t, seed, "rev-parse", "task-c1")},
		{Ref: "refs/heads/task-c2", Head: sh(t, seed, "rev-parse", "task-c2")},
	})
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Index != 1 || !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("conflicting changes: got %v, want ConflictError{1} matching ErrMergeConflict", err)
	}
	if conflict.Detail == "" || strings.ContainsAny(conflict.Detail, "\n") {
		t.Fatalf("conflict detail must be a non-empty single line, got %q", conflict.Detail)
	}
}

func TestInspectFreshInstance(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()
	if err := mq.Publish(t.Context(), remote, "dev", cand); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// Later external commits on dev; a fresh Git instance must still find
	// the candidate under the newer tip. The seed must first catch up with
	// the merge the publisher pushed.
	sh(t, seed, "fetch", "-q", "origin")
	sh(t, seed, "checkout", "-q", "-B", "dev", "origin/dev")
	os.WriteFile(filepath.Join(seed, "later.txt"), []byte("later\n"), 0o644)
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "later")
	sh(t, seed, "push", "-q", "origin", "dev")
	laterTip := sh(t, seed, "rev-parse", "dev")

	fresh := &Git{Root: mq.Root}
	tip, contains, err := fresh.Inspect(t.Context(), remote, "dev", cand.Head)
	if err != nil {
		t.Fatalf("inspect merged candidate: %v", err)
	}
	if !contains || tip != laterTip {
		t.Fatalf("inspect merged: got tip=%s contains=%v, want tip=%s contains=true", tip, contains, laterTip)
	}

	// An absent candidate reports false without fetching it: task-z was
	// never merged into dev.
	tipZ := pushChange(t, seed, "task-z", "z.txt")
	_, contains, err = fresh.Inspect(t.Context(), remote, "dev", tipZ)
	if err != nil {
		t.Fatalf("inspect unmerged candidate: %v", err)
	}
	if contains {
		t.Fatal("unmerged candidate must report contains=false")
	}

	// Tip-only inspection.
	tip, contains, err = fresh.Inspect(t.Context(), remote, "dev", "")
	if err != nil || contains || tip != laterTip {
		t.Fatalf("tip-only inspect: tip=%s contains=%v err=%v", tip, contains, err)
	}
}

func TestCheckTrackedStateAndDiagnostics(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()

	// Success and untracked build output.
	if err := mq.Check(t.Context(), cand, "true"); err != nil {
		t.Fatalf("valid check: %v", err)
	}
	if err := mq.Check(t.Context(), cand, "echo building > build.log"); err != nil {
		t.Fatalf("untracked artifact: %v", err)
	}

	// Tracked mutation fails with ErrCheckFailed.
	err = mq.Check(t.Context(), cand, "echo tampered >> a.txt")
	if !errors.Is(err, ErrCheckFailed) || !strings.Contains(err.Error(), "modified tracked state") {
		t.Fatalf("tracked mutation: got %v, want ErrCheckFailed", err)
	}

	// HEAD mutation fails.
	err = mq.Check(t.Context(), cand, "git commit -qam x")
	if !errors.Is(err, ErrCheckFailed) || !strings.Contains(err.Error(), "mutated HEAD") {
		t.Fatalf("HEAD mutation: got %v, want ErrCheckFailed", err)
	}

	// Failed command diagnostics are single-line, bounded and redacted.
	err = mq.Check(t.Context(), cand, `echo "boom https://user:secret@host/internal" >&2; exit 3`)
	if !errors.Is(err, ErrCheckFailed) {
		t.Fatalf("failing check: got %v, want ErrCheckFailed", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "secret") || strings.ContainsAny(msg, "\n") || len(msg) > 600 {
		t.Fatalf("diagnostic must be redacted single-line bounded, got %q", msg)
	}
	if !strings.Contains(msg, "boom") {
		t.Fatalf("diagnostic must keep actionable cause, got %q", msg)
	}

	// Cancellation propagates as a context error, not ErrCheckFailed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = mq.Check(ctx, cand, "sleep 5")
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCheckFailed) {
		t.Fatalf("canceled check: got %v, want context.Canceled without ErrCheckFailed", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = mq.Check(ctx, cand, "sleep 30 & wait")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("check with child process did not stop at its deadline: %v after %s", err, time.Since(start))
	}
}

func TestCheckFailureAfterVerboseOutput(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()

	// Verbose successful-looking output on both streams, well past the
	// check buffer capacity (two lines of 16 and 15 bytes per iteration,
	// so the loop emits over twice that capacity), then the real
	// actionable failure, a generic FAIL marker and trailing chatter. The
	// actionable cause must survive into the check error even when it is
	// buried under a wall of success output.
	prologue := fmt.Sprintf(`
i=0
while [ "$i" -lt %d ]; do
	printf 'ok build %%06d\n' "$i"
	printf 'ok test %%06d\n' "$i" >&2
	i=$((i+1))
done
`, checkOutputLimit/16+100)
	script := prologue + `
echo "error: link failed: unresolved symbol mergequeue.Check" >&2
echo "--- FAIL: unknown"
echo "teardown: coverage data written"
exit 3
`
	err = mq.Check(t.Context(), cand, script)
	if !errors.Is(err, ErrCheckFailed) {
		t.Fatalf("failing check after verbose output: got %v, want ErrCheckFailed", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "link failed") {
		t.Fatalf("diagnostic must keep the actionable cause after verbose output, got %q", msg)
	}

	err = mq.Check(t.Context(), cand, prologue+`
printf '%s\n' '--- FAIL: TestExample (0.00s)' '    example_test.go:42: got 0, want 1' 'FAIL'
printf 'FAIL\texample.test/pkg\t0.010s\n'
exit 1
`)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("wrong failure kind: %v", err)
	}
	if !strings.Contains(failure.tail, "TestExample") || !strings.Contains(failure.tail, "got 0, want 1") {
		t.Fatal("captured tail lost the failing case or its assertion")
	}
	if !strings.Contains(failure.summary, "got 0, want 1") {
		t.Fatalf("summary lost the assertion: %q", failure.summary)
	}
}

func TestCheckCompilerCauseAfterVerboseOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  map[string]string
		cause  string
		rollup string
	}{
		{
			name: "undefined symbol",
			files: map[string]string{
				"go.mod":    "module broken.test/pkg\n\ngo 1.22\n",
				"broken.go": "package broken\n\nvar _ = missingSymbol\n",
			},
			cause:  "broken.go:3:9: undefined: missingSymbol",
			rollup: "FAIL broken.test/pkg [build failed]",
		},
		{
			name: "missing import",
			files: map[string]string{
				"go.mod":     "module broken.test/pkg\n\ngo 1.22\n",
				"missing.go": "package broken\n\nimport _ \"example.invalid/missing\"\n",
			},
			cause:  "missing.go:3:8: no required module provides package example.invalid/missing; to add it:",
			rollup: "FAIL broken.test/pkg [setup failed]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mq, remote, seed := newFixture(t)
			head := pushChange(t, seed, "task-a", "a.txt")
			cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: head}})
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			defer cand.Close()
			for name, contents := range tc.files {
				if err := os.WriteFile(filepath.Join(cand.Dir, name), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// Each success line is 16 bytes, so the prologue exceeds the capture capacity.
			err = mq.Check(t.Context(), cand, fmt.Sprintf(`
i=0
while [ "$i" -lt %d ]; do
	printf 'ok build %%06d\n' "$i"
	i=$((i+1))
done
GOWORK=off GOFLAGS= GOPROXY=off GOTOOLCHAIN=local go test ./...
`, checkOutputLimit/16+100))
			var failure *checkFailure
			if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
				t.Fatalf("integration check misclassified: %v", err)
			}
			if !strings.Contains(failure.tail, tc.cause) || !strings.Contains(failure.tail, tc.rollup) {
				t.Fatal("captured tail lost the compiler diagnostic or build rollup")
			}
			if strings.Contains(failure.tail, "ok build 000000") || len(failure.tail) > checkOutputLimit {
				t.Fatalf("prologue not clipped: tail has %d bytes", len(failure.tail))
			}
			if strings.TrimPrefix(failure.summary, "./") != tc.cause {
				t.Fatalf("summary = %q, want compiler cause %q", failure.summary, tc.cause)
			}
		})
	}
}

func TestCheckEarlyStderrCauseSurvivesTailOverflow(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()

	// An early stderr diagnosis, then success-looking chatter on both
	// streams well past the tail capacity. The actionable early cause must
	// still surface in the summary even though the tail kept only chatter.
	script := fmt.Sprintf(`
printf '%%s\n' 'stage gate: expected sample dataset' >&2
for i in $(seq 600); do
	printf 'ok build %%06d\n' "$i"
	printf 'verbose teardown filler padding lines\n' >&2
done
exit 9
`)
	err = mq.Check(t.Context(), cand, script)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("integration check misclassified: %v", err)
	}
	if want := ErrCheckFailed.Error() + ": stage gate: expected sample dataset"; err.Error() != want {
		t.Fatalf("summary = %q, want the early actionable cause %q", err.Error(), want)
	}
	if strings.Contains(failure.summary, "verbose teardown") || strings.Contains(failure.summary, "ok build") {
		t.Fatalf("summary kept chatter instead of the early cause: %q", failure.summary)
	}
	if len(failure.tail) > checkOutputLimit {
		t.Fatalf("stored tail = %d bytes, want at most %d", len(failure.tail), checkOutputLimit)
	}
}

func TestPublishUnknownNoRetry(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()

	// Decline every push via a pre-receive hook that logs exactly one
	// attempt per push and emits a credential-like cause.
	counter := filepath.Join(filepath.Dir(seed), "push-attempts")
	hook := "#!/bin/sh\necho \"declined https://user:secret@host/internal\"\necho x >> " + counter + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}

	err = mq.Publish(t.Context(), remote, "dev", cand)
	if !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("declined push: got %v, want ErrPublishUnknown", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "secret") || strings.ContainsAny(msg, "\n") {
		t.Fatalf("publish diagnostic must be redacted single-line, got %q", msg)
	}
	attempts, rerr := os.ReadFile(counter)
	if rerr != nil || strings.Count(strings.TrimSpace(string(attempts)), "x") != 1 {
		t.Fatalf("push attempts = %q (err %v), want exactly one attempted write", attempts, rerr)
	}

	// The remote is untouched; reconciliation via Inspect is possible.
	tip, contains, ierr := mq.Inspect(t.Context(), remote, "dev", cand.Head)
	if ierr != nil || contains || tip == cand.Head {
		t.Fatalf("inspect after declined push: tip=%s contains=%v err=%v", tip, contains, ierr)
	}
}

func TestPrepareFailsOnBaseMovedAndCleansUp(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	expected := sh(t, seed, "rev-parse", "dev")
	sh(t, seed, "checkout", "-q", "dev")
	os.WriteFile(filepath.Join(seed, "moved.txt"), []byte("moved\n"), 0o644)
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "moved")
	sh(t, seed, "push", "-q", "origin", "dev")

	cand, err := mq.Prepare(t.Context(), remote, "dev", expected, []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if !errors.Is(err, ErrBaseMoved) {
		t.Fatalf("prepare with stale base: got %v, want ErrBaseMoved", err)
	}
	if cand != nil {
		t.Fatal("failed prepare must not return a candidate")
	}
	entries, rerr := os.ReadDir(mq.Root)
	if rerr != nil || len(entries) != 0 {
		t.Fatalf("failed prepare must clean its temp repo, left %v (err %v)", entries, rerr)
	}
}

func TestPublishWriteDeadlineUncertain(t *testing.T) {
	mq, remote, seed := newFixture(t)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()

	// A write budget that expires mid-push reports uncertainty; the
	// reconciler decides via Inspect. The remote write is never rerun.
	ctx, cancel := context.WithTimeout(t.Context(), 1*time.Nanosecond)
	defer cancel()
	err = mq.Publish(ctx, remote, "dev", cand)
	if err == nil {
		t.Skip("push completed within the expiry budget; nothing to classify")
	}
	if !errors.Is(err, ErrPublishUnknown) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired publish: got %v, want ErrPublishUnknown or DeadlineExceeded", err)
	}
}

func TestPublishDeletedTargetStopsBeforePush(t *testing.T) {
	git, remote, seed := newFixture(t)
	head := pushChange(t, seed, "task", "change.txt")
	candidate, err := git.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task", Head: head}})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	sh(t, remote, "update-ref", "-d", "refs/heads/dev")

	err = git.Publish(t.Context(), remote, "dev", candidate)
	if err == nil || !strings.Contains(err.Error(), "target branch \"dev\" is missing") || errors.Is(err, ErrBaseMoved) {
		t.Fatalf("publish did not stop on the missing preflight target: %v", err)
	}
	tip, _, err := git.Inspect(t.Context(), remote, "dev", "")
	if err != nil || tip != "" {
		t.Fatalf("deleted destination was recreated: %q, %v", tip, err)
	}
}

func TestGitQueueFailureDiagnostics(t *testing.T) {
	shim := t.TempDir()
	t.Setenv("PATH", shim)
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(`#!/bin/sh
case "$*" in
*check-ref-format*) exit 0 ;;
cat-file*) echo 'object store inaccessible' >&2 ;;
*) printf 'remote rejected\nrequest\n' ;;
esac
exit 128
`), 0700); err != nil {
		t.Fatal(err)
	}
	g := Git{}
	ctx := t.Context()
	c := &Candidate{Dir: shim, remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	tests := []struct {
		name, want string
		run        func(*testing.T) error
	}{
		{"stdout", "remote rejected request", func(*testing.T) error {
			return g.Verify(ctx, "origin", []GitChange{{Ref: "refs/heads/test", Head: c.Head}})
		}},
		{"cat-file", "object store inaccessible", func(*testing.T) error {
			_, err := g.commitPresent(ctx, shim, c.Head)
			return err
		}},
		{"silent check", "command exited with status 23", func(*testing.T) error {
			return g.Check(ctx, c, "exit 23")
		}},
		{"check start", "no such file or directory", func(*testing.T) error {
			missing := *c
			missing.Dir = filepath.Join(shim, "missing")
			return g.Check(ctx, &missing, "true")
		}},
		{"git start", "executable file not found", func(t *testing.T) error {
			t.Setenv("PATH", t.TempDir())
			_, err := (Git{Root: t.TempDir()}).newTempRepo(ctx)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run(t)
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.ContainsAny(err.Error(), "\r\n") {
				t.Fatalf("expected single-line cause %q, got %v", tt.want, err)
			}
			if (tt.name == "silent check" || tt.name == "check start") && !errors.Is(err, ErrCheckFailed) {
				t.Fatalf("Check lost failure sentinel: %v", err)
			}
		})
	}
}

func TestGitQueueCommandCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	g := Git{}
	c := &Candidate{Dir: t.TempDir(), remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	_, catErr := g.commitPresent(ctx, c.Dir, c.Head)
	_, _, refErr := g.Inspect(ctx, c.remote, c.branch, c.Head)
	checkErr := g.Check(ctx, c, "true")
	for _, err := range []error{catErr, refErr, checkErr} {
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCheckFailed) {
			t.Errorf("expected a canceled operation, got %v", err)
		}
	}
}

func TestGitQueueProxyEnvironment(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	t.Setenv("PATH", shim+":"+os.Getenv("PATH"))
	t.Setenv("REAL_GIT", git)
	t.Setenv("NO_PROXY", "upper.invalid,localhost")
	t.Setenv("no_proxy", "lower.invalid,upper.invalid")
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, "http://"+key+".invalid")
	}
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES", "GIT_TERMINAL_PROMPT", "GIT_ASKPASS", "GIT_EDITOR", "LC_ALL"} {
		t.Setenv(key, "ambient")
	}
	const assertEnv = `
for key in HTTP_PROXY http_proxy HTTPS_PROXY https_proxy ALL_PROXY all_proxy; do
    eval "actual=\${$key}"
    test "$actual" = "${EXPECTED_PROXY:-http://$key.invalid}" || exit 41
done
for key in GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_COMMON_DIR GIT_NAMESPACE GIT_CEILING_DIRECTORIES; do
    eval "present=\${$key+x}"
    test -z "$present" || exit 42
done
test "$GIT_TERMINAL_PROMPT:$GIT_ASKPASS:$GIT_EDITOR:$LC_ALL" = '0::::C' || exit 43
if test -n "$EXPECTED_PROXY"; then
    for entry in 127.0.0.1 localhost ::1 upper.invalid lower.invalid configured.invalid; do
        case ",$NO_PROXY," in *,"$entry",*) ;; *) exit 44 ;; esac
    done
    test "$NO_PROXY" = "$no_proxy" || exit 44
else
    test "$NO_PROXY" = upper.invalid,localhost &&
    test "$no_proxy" = lower.invalid,upper.invalid || exit 45
fi
`
	script := "#!/bin/sh\n" + assertEnv + `
printf '%s\n' "$*" >> "$GIT_QUEUE_TEST_CALLS"
if test "$1" = cat-file; then
    echo missing-object missing
    exit 0
fi
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		proxy config.Proxy
	}{
		{name: "inherited"},
		{name: "configured", proxy: config.Proxy{URL: "socks5h://configured.invalid:1080", NoProxy: []string{"configured.invalid", "lower.invalid"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("EXPECTED_PROXY", tc.proxy.URL)
			calls := filepath.Join(t.TempDir(), "git-calls")
			t.Setenv("GIT_QUEUE_TEST_CALLS", calls)
			g := Git{Root: t.TempDir(), Proxy: tc.proxy}
			dir, err := g.newTempRepo(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			if _, err := g.git(ctx, dir, "commit", "--allow-empty", "-m", "base"); err != nil {
				t.Fatal(err)
			}
			head, err := g.git(ctx, dir, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			c := &Candidate{Dir: dir, remote: "origin", branch: "refs/heads/dev", Head: strings.TrimSpace(head)}
			if _, err := g.validateBranchContext(ctx, "dev"); err != nil {
				t.Fatal(err)
			}
			if err := g.validateChange(ctx, GitChange{Ref: "refs/heads/source", Head: c.Head}, 0); err != nil {
				t.Fatal(err)
			}
			if present, err := g.commitPresent(ctx, dir, c.Head); present || err != nil {
				t.Fatalf("cat-file: present=%t err=%v", present, err)
			}
			if err := g.Check(ctx, c, assertEnv); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"check-ref-format --allow-onelevel refs/heads/dev", "check-ref-format refs/heads/source", "cat-file --batch-check", "status --porcelain --untracked-files=no"} {
				if !strings.Contains(string(got), want) {
					t.Errorf("shim did not see %s", want)
				}
			}
		})
	}
}

func TestGitQueueProxyFailureRedaction(t *testing.T) {
	proxy := config.Proxy{URL: "socks5h://synthetic-user@proxy.invalid:1080"}
	t.Setenv("GIT_QUEUE_TEST_OUTPUT", "token=\"synthetic-api-token\"\n"+proxy.URL+"\nhttps://synthetic-pair:synthetic-password@other.invalid\tdetail: "+strings.Repeat("x", 300))
	shim := t.TempDir()
	t.Setenv("PATH", shim)
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte("#!/bin/sh\nprintf '%s\\n' \"$GIT_QUEUE_TEST_OUTPUT\" >&2\nexit 128\n"), 0700); err != nil {
		t.Fatal(err)
	}
	g := Git{Proxy: proxy}
	ctx := t.Context()
	c := &Candidate{Dir: shim, remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	_, _, gitErr := g.Inspect(ctx, "origin", "dev", c.Head)
	_, catErr := g.commitPresent(ctx, shim, c.Head)
	checkErr := g.Check(ctx, c, `printf '%s\n' "$GIT_QUEUE_TEST_OUTPUT"; exit 17`)
	for name, result := range map[string]struct {
		err   error
		phase string
	}{
		"git":      {gitErr, "validate target branch: git check-ref-format"},
		"cat-file": {catErr, "check candidate presence: git cat-file"},
		"check":    {checkErr, "check failed"},
	} {
		t.Run(name, func(t *testing.T) {
			if result.err == nil {
				t.Fatal("expected failure")
			}
			got := result.err.Error()
			for _, secret := range []string{"synthetic-user", "synthetic-pair", "synthetic-password", "synthetic-api-token"} {
				if strings.Contains(got, secret) {
					t.Error("diagnostic exposed a synthetic secret")
				}
			}
			if len(got) > 350 || strings.ContainsAny(got, "\r\n\t") || !strings.Contains(got, result.phase) ||
				!strings.Contains(got, "other.invalid") || !strings.Contains(got, "...") {
				t.Errorf("diagnostic lost bounded operation context or safe output (len=%d, phase=%t, proxy=%t, other=%t, truncated=%t)",
					len(got), strings.Contains(got, result.phase), strings.Contains(got, "proxy.invalid"), strings.Contains(got, "other.invalid"), strings.Contains(got, "..."))
			}
			if name != "check" && (!strings.Contains(got, "proxy.invalid") || !strings.HasSuffix(got, "...")) {
				t.Errorf("git diagnostic lost the full redacted output: %q", got)
			}
		})
	}
	if !errors.Is(checkErr, ErrCheckFailed) {
		t.Fatalf("Check lost failure sentinel: %v", checkErr)
	}

	// Put the username's delimiter past the final diagnostic truncation
	// point. Its host still fits when userinfo is removed first.
	t.Setenv("GIT_QUEUE_TEST_OUTPUT", "socks5h://"+strings.Repeat("synthetic-long-", 40)+"@proxy.invalid\nretry hint")
	err := g.Check(ctx, c, `printf '%s' "$GIT_QUEUE_TEST_OUTPUT"; exit 18`)
	var longFailure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &longFailure) ||
		strings.Contains(err.Error(), "synthetic-long-") ||
		!strings.Contains(longFailure.tail, "proxy.invalid") ||
		!strings.Contains(longFailure.tail, "retry hint") ||
		strings.Contains(longFailure.tail, "synthetic-long-") {
		t.Fatal("Check diagnostic must redact the whole username before truncating")
	}

	// A bounded capture with no complete record can end inside userinfo.
	// The diagnostic still carries the real exit status.
	t.Setenv("GIT_QUEUE_TEST_OUTPUT", "socks5h://"+strings.Repeat("synthetic-overflow-", checkOutputLimit/10)+"@proxy.invalid")
	err = g.Check(ctx, c, `printf '%s' "$GIT_QUEUE_TEST_OUTPUT"; exit 19`)
	if !errors.Is(err, ErrCheckFailed) || strings.Contains(err.Error(), "synthetic-overflow-") ||
		!strings.Contains(err.Error(), "command exited with status 19 (no usable output)") {
		t.Fatal("oversized Check output must retain its real exit status without partial raw output")
	}
}

func TestCheckClassifiesRecognizableProxyFailures(t *testing.T) {
	// A generic curl (28) "Connection timed out after N milliseconds" is
	// intentionally NOT proxy evidence even with a configured proxy: curl
	// 8.18 emits the identical record for a bypassed direct TLS stall, a
	// direct blackhole connect, and a hung proxy CONNECT, and the check
	// runner cannot observe which route the child took. Only route-
	// attributed diagnostics pause the queue; ambiguous timeouts take the
	// recoverable repair route.
	t.Setenv("https_proxy", "")
	const tunnel = "fatal: unable to access 'https://dependency.invalid/': CONNECT tunnel failed, response 407"
	const curlConnectTimeout = "curl: (28) Connection timed out after 500 milliseconds"
	const curlViaRefusal = "curl: (7) Failed to connect to dependency.invalid port 443 via PROXY.INVALID after 0 ms: Could not connect to server"
	const gitViaRefusal = "fatal: unable to access 'https://dependency.invalid/': " +
		"Failed to connect to dependency.invalid port 443 via PROXY.INVALID after 0 ms: Could not connect to server"
	const progress = "ordinary check progress\n"
	noisy := strings.Repeat(progress, checkOutputLimit/len(progress)+1)
	httpProxy := config.Proxy{URL: "http://fixture-user:fixture-password@proxy.invalid:3128"}
	socksProxy := config.Proxy{URL: "socks5h://fixture-user:fixture-password@proxy.invalid:1080"}
	c := &Candidate{Dir: t.TempDir(), remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	for _, tc := range []struct {
		name         string
		output       string
		proxyURL     string
		socks        bool
		disabled     bool
		unterminated bool
		want         error
		wantDetail   string
	}{
		// Recognized proxy diagnostics classify as errCheckProxy and keep
		// their actionable detail plus the real exit status.
		{name: "Git CONNECT authentication", output: tunnel, want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 407"},
		{name: "older libcurl authentication", output: "curl: (56) Received HTTP code 407 from proxy after CONNECT", want: errCheckProxy,
			wantDetail: "Received HTTP code 407 from proxy after CONNECT"},
		{name: "proxy name resolution", output: "curl: (5) Could not resolve proxy: proxy.invalid", want: errCheckProxy,
			wantDetail: "Could not resolve proxy: proxy.invalid"},
		{name: "proxy connection refused", output: "curl: (7) Failed to connect to proxy.invalid port 3128 after 0 ms: Could not connect to server", want: errCheckProxy,
			wantDetail: "Failed to connect to proxy.invalid port 3128 after 0 ms: Could not connect to server"},
		{name: "proxy connection refused with the plain refused record", output: "curl: (7) Failed to connect to proxy.invalid port 3128 after 0 ms: Connection refused", want: errCheckProxy,
			wantDetail: "Failed to connect to proxy.invalid port 3128 after 0 ms: Connection refused"},
		{name: "curl via proxy host with a different origin port", output: curlViaRefusal, want: errCheckProxy,
			wantDetail: "dependency.invalid port 443 via PROXY.INVALID"},
		{name: "curl via IPv6 proxy host", output: strings.Replace(curlViaRefusal, "PROXY.INVALID", "[::1]", 1),
			proxyURL: "http://[::1]:3128", want: errCheckProxy, wantDetail: "via [::1]"},
		{name: "Git via refusal wraps the same curl detail", output: gitViaRefusal, want: errCheckProxy,
			wantDetail: "dependency.invalid port 443 via PROXY.INVALID"},
		{name: "Git via IPv6 proxy host", output: strings.Replace(gitViaRefusal, "PROXY.INVALID", "[::1]", 1),
			proxyURL: "http://[::1]:3128", want: errCheckProxy, wantDetail: "via [::1]"},
		{name: "Git via refusal at EOF", output: gitViaRefusal, unterminated: true, want: errCheckProxy,
			wantDetail: "dependency.invalid port 443 via PROXY.INVALID"},
		{name: "proxy connection timeout", output: "fatal: unable to access 'https://dependency.invalid/': Failed to connect to proxy.invalid port 3128 after 100 ms: Timeout was reached", want: errCheckProxy,
			wantDetail: "Failed to connect to proxy.invalid port 3128 after 100 ms: Timeout was reached"},
		{name: "proxy tunnel timeout", output: "curl: (28) Proxy CONNECT aborted due to timeout", want: errCheckProxy,
			wantDetail: "Proxy CONNECT aborted due to timeout"},
		{name: "curl CONNECT gateway timeout", output: "curl: (7) CONNECT tunnel failed, response 504", want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 504"},
		{name: "older curl CONNECT gateway timeout exit code", output: "curl: (56) CONNECT tunnel failed, response 504", want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 504"},
		{name: "Git CONNECT gateway timeout", output: "fatal: unable to access 'https://dependency.invalid/': CONNECT tunnel failed, response 502", want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 502"},
		{name: "older libcurl gateway timeout", output: "curl: (56) Received HTTP code 503 from proxy after CONNECT", want: errCheckProxy,
			wantDetail: "Received HTTP code 503 from proxy after CONNECT"},
		{name: "ambiguous curl connect timeout without route evidence", output: curlConnectTimeout, want: ErrCheckFailed},
		{name: "ambiguous curl connect timeout after noisy output at EOF", output: noisy + curlConnectTimeout,
			unterminated: true, want: ErrCheckFailed},
		{name: "SOCKS5 rejection", output: "curl: (7) User was rejected by the SOCKS5 server (1 1).", socks: true, want: errCheckProxy,
			wantDetail: "User was rejected by the SOCKS5 server (1 1)."},
		{name: "diagnostic after ordinary lines", output: noisy + tunnel, want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 407"},
		{name: "SOCKS5 rejection after ordinary lines", output: noisy + "curl: (97) User was rejected by the SOCKS5 server (1 2).", socks: true, want: errCheckProxy,
			wantDetail: "User was rejected by the SOCKS5 server (1 2)."},
		{name: "complete diagnostic before oversized noise", output: tunnel + "\n" + strings.Repeat("x", checkOutputLimit), want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 407"},
		// Anything else stays an ordinary check failure.
		{name: "application HTTP 407", output: "curl: (22) The requested URL returned error: 407", want: ErrCheckFailed},
		{name: "application gateway timeout", output: "curl: (22) The requested URL returned error: 504", want: ErrCheckFailed},
		{name: "proxy CONNECT response not recoverable by waiting", output: "curl: (7) CONNECT tunnel failed, response 404", want: ErrCheckFailed},
		{name: "proxy CONNECT redirect not recoverable by waiting", output: "curl: (7) CONNECT tunnel failed, response 302", want: ErrCheckFailed},
		{name: "proxy CONNECT auth failure with unexpected code", output: "curl: (7) Received HTTP code 401 from proxy after CONNECT", want: ErrCheckFailed},
		{name: "plain application message", output: "application test expected CONNECT tunnel failed, response 407", want: ErrCheckFailed},
		{name: "generic timeout", output: "Connection timed out after 500 milliseconds", want: ErrCheckFailed},
		{name: "curl timeout without a connection phase", output: "curl: (28) Timeout was reached", want: ErrCheckFailed},
		{name: "operation timeout after connection", output: "curl: (28) Operation timed out after 500 milliseconds with 0 bytes received", want: ErrCheckFailed},
		{name: "connection timeout with unrelated curl code", output: strings.Replace(curlConnectTimeout, "(28)", "(56)", 1), want: ErrCheckFailed},
		{name: "Git timeout without a proxy endpoint", output: "fatal: unable to access 'https://dependency.invalid/': Connection timed out after 500 milliseconds", want: ErrCheckFailed},
		{name: "connection timeout with a prefix", output: "test log: " + curlConnectTimeout, want: ErrCheckFailed},
		{name: "connection timeout with a suffix", output: curlConnectTimeout + " during transfer", want: ErrCheckFailed},
		{name: "curl connection timeout without configured proxy", output: curlConnectTimeout, disabled: true, want: ErrCheckFailed},
		{name: "curl direct origin refusal", output: strings.Replace(curlViaRefusal, " via PROXY.INVALID", "", 1), want: ErrCheckFailed},
		{name: "curl nonmatching via host with origin at proxy endpoint",
			output: "curl: (7) Failed to connect to proxy.invalid port 3128 via other.invalid after 0 ms: Could not connect to server", want: ErrCheckFailed},
		{name: "curl via hostname suffix", output: strings.Replace(curlViaRefusal, "PROXY.INVALID", "proxy.invalid.example", 1), want: ErrCheckFailed},
		{name: "curl via hostname with unexpected brackets", output: strings.Replace(curlViaRefusal, "PROXY.INVALID", "[proxy.invalid]", 1), want: ErrCheckFailed},
		{name: "curl via route without configured proxy", output: curlViaRefusal, disabled: true, want: ErrCheckFailed},
		{name: "curl via refusal with unrelated code", output: strings.Replace(curlViaRefusal, "(7)", "(56)", 1), want: ErrCheckFailed},
		{name: "embedded curl via refusal", output: "check output: " + curlViaRefusal, want: ErrCheckFailed},
		{name: "curl via refusal with suffix", output: curlViaRefusal + " during a test", want: ErrCheckFailed},
		{name: "Git nonmatching via host with origin at proxy endpoint",
			output: "fatal: unable to access 'https://dependency.invalid/': Failed to connect to proxy.invalid port 3128 via other.invalid after 0 ms: Could not connect to server", want: ErrCheckFailed},
		{name: "Git direct origin refusal", output: strings.Replace(gitViaRefusal, " via PROXY.INVALID", "", 1), want: ErrCheckFailed},
		{name: "Git via hostname suffix", output: strings.Replace(gitViaRefusal, "PROXY.INVALID", "proxy.invalid.example", 1), want: ErrCheckFailed},
		{name: "Git via hostname with unexpected brackets", output: strings.Replace(gitViaRefusal, "PROXY.INVALID", "[proxy.invalid]", 1), want: ErrCheckFailed},
		{name: "Git via route without configured proxy", output: gitViaRefusal, disabled: true, want: ErrCheckFailed},
		{name: "Git via refusal with suffix", output: gitViaRefusal + " during a test", want: ErrCheckFailed},
		{name: "embedded Git via refusal", output: "check output: " + gitViaRefusal, want: ErrCheckFailed},
		{name: "Git via refusal without the quoted fatal framing",
			output: "fatal: unable to access https://dependency.invalid/: Failed to connect to dependency.invalid port 443 via PROXY.INVALID after 0 ms: Could not connect to server", want: ErrCheckFailed},
		{name: "Git via refusal fragments across records", output: "fatal: unable to access 'https://dependency.invalid/': Failed to connect\nto dependency.invalid port 443 via PROXY.INVALID after 0 ms: Could not connect to server\n", want: ErrCheckFailed},
		{name: "different host", output: "curl: (7) Failed to connect to dependency.invalid port 3128 after 0 ms: Could not connect to server", want: ErrCheckFailed},
		{name: "different port", output: "curl: (7) Failed to connect to proxy.invalid port 8080 after 0 ms: Could not connect to server", want: ErrCheckFailed},
		{name: "TLS reset naming the proxy", output: "curl: (35) OpenSSL SSL_connect: Connection reset in connection to proxy.invalid port 3128", want: ErrCheckFailed},
		{name: "SOCKS5 rejection without SOCKS proxy", output: "curl: (7) User was rejected by the SOCKS5 server (1 1).", want: ErrCheckFailed},
		{name: "oversized ordinary record", output: strings.Repeat("x", checkOutputLimit+1), want: ErrCheckFailed},
		{name: "oversized record starting with diagnostic", output: tunnel + strings.Repeat(" ", checkOutputLimit-len(tunnel)) + "excess", want: ErrCheckFailed},
		{name: "diagnostic fragments across records", output: "fatal: unable to access 'https://dependency.invalid/': CONNECT\ntunnel failed, response 407\ncurl: (7) Failed to connect to proxy.invalid port 3128 after 0 ms:\nCould not connect to server\n", want: ErrCheckFailed},
		{name: "bounded diagnostic at EOF", output: tunnel, unterminated: true, want: errCheckProxy,
			wantDetail: "CONNECT tunnel failed, response 407"},
		{name: "diagnostic at the capture limit at EOF", output: tunnel + strings.Repeat(" ", checkOutputLimit-len(tunnel)),
			unterminated: true, want: errCheckProxy, wantDetail: "CONNECT tunnel failed, response 407"},
		{name: "diagnostic at EOF after noisy output", output: noisy + tunnel, unterminated: true,
			want: errCheckProxy, wantDetail: "CONNECT tunnel failed, response 407"},
		{name: "oversized diagnostic at EOF", output: tunnel + strings.Repeat(" ", checkOutputLimit-len(tunnel)+1),
			unterminated: true, want: ErrCheckFailed, wantDetail: "command exited with status 19 (no usable output)"},
		{name: "ordinary diagnostic at EOF", output: "curl: (22) The requested URL returned error: 407",
			unterminated: true, want: ErrCheckFailed, wantDetail: "The requested URL returned error: 407"},
		{name: "zero value proxy at EOF", output: tunnel, disabled: true, unterminated: true, want: ErrCheckFailed},
		{name: "zero value proxy", output: tunnel, disabled: true, want: ErrCheckFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QUEUE_TEST_DIAGNOSTIC", tc.output)
			g := Git{Proxy: httpProxy}
			if tc.socks {
				g.Proxy = socksProxy
			}
			if tc.proxyURL != "" {
				g.Proxy = config.Proxy{URL: tc.proxyURL}
			}
			if tc.disabled {
				g.Proxy = config.Proxy{}
			}
			command := `printf '%s\n' "$QUEUE_TEST_DIAGNOSTIC" "${https_proxy:+$https_proxy}" >&2; exit 19`
			if tc.unterminated {
				command = `printf '%s' "$QUEUE_TEST_DIAGNOSTIC" >&2; exit 19`
			}
			err := g.Check(t.Context(), c, command)
			if !errors.Is(err, tc.want) || (errors.Is(err, ErrCheckFailed) == errors.Is(err, errCheckProxy)) {
				t.Fatalf("wrong Check classification: %v", err)
			}
			detail := err.Error()
			if strings.ContainsAny(detail, "\r\n") ||
				strings.Contains(detail, "fixture-user") || strings.Contains(detail, "fixture-password") {
				t.Fatalf("unsafe or multi-line cause: %q", detail)
			}
			if tc.want == errCheckProxy && !strings.Contains(detail, "exit status 19") {
				t.Fatalf("proxy cause lost the real exit status: %q", detail)
			}
			if tc.wantDetail != "" && !strings.Contains(detail, tc.wantDetail) {
				t.Fatalf("check cause lost actionable detail %q: %q", tc.wantDetail, detail)
			}
		})
	}

	// The first complete match wins over a diagnostic completed at EOF.
	t.Setenv("QUEUE_TEST_DIAGNOSTIC", "curl: (5) Could not resolve proxy: proxy.invalid\n"+tunnel)
	err := (Git{Proxy: httpProxy}).Check(t.Context(), c, `printf '%s' "$QUEUE_TEST_DIAGNOSTIC" >&2; exit 19`)
	if !errors.Is(err, errCheckProxy) || errors.Is(err, ErrCheckFailed) {
		t.Fatalf("precedence check lost its proxy classification: %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "Could not resolve proxy: proxy.invalid") || strings.Contains(msg, "CONNECT tunnel failed") {
		t.Fatalf("first emitted diagnostic must win: %q", msg)
	}

	// Cancellation propagates as a context error, not a proxy or check failure.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = (Git{Proxy: httpProxy}).Check(ctx, c, "exit 19")
	if !errors.Is(err, context.Canceled) || errors.Is(err, errCheckProxy) || errors.Is(err, ErrCheckFailed) {
		t.Fatalf("cancellation lost its identity: %v", err)
	}
}

// TestCheckGitLegacyRefusalShapes pins the legacy Git diagnostic shapes
// deterministically (no alternate Git/libcurl toolchain needed): a
// recognized direct-endpoint refusal classifies as a proxy failure and
// keeps only its detail, across the three refusal tails real toolchains
// print — "Could not connect to server" (curl 8.18.0), "Couldn't connect
// to server" (curl 7.88.1 and 8.7.1), and "Connection refused" (curl 8.5.0).
func TestCheckGitLegacyRefusalShapes(t *testing.T) {
	t.Setenv("https_proxy", "")
	const wrapper = "fatal: unable to access 'https://dependency.invalid/': "
	const recognized = "Failed to connect to proxy.invalid port 3128 after 0 ms: Could not connect to server"
	g := Git{Proxy: config.Proxy{URL: "http://fixture-user:fixture-password@proxy.invalid:3128"}}
	c := &Candidate{Dir: t.TempDir(), remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	for _, tc := range []struct {
		name       string
		output     string
		want       error
		wantDetail string
	}{
		{name: "recognized direct refusal keeps detail only", output: wrapper + recognized,
			want: errCheckProxy, wantDetail: "exit status 128 " + recognized},
		{name: "recognized newer curl contraction keeps detail only", output: wrapper + strings.Replace(recognized, "Could not connect", "Couldn't connect", 1),
			want: errCheckProxy, wantDetail: "exit status 128 " + strings.Replace(recognized, "Could not connect", "Couldn't connect", 1)},
		{name: "recognized plain refused tail keeps detail only", output: wrapper + strings.Replace(recognized, "Could not connect to server", "Connection refused", 1),
			want: errCheckProxy, wantDetail: "exit status 128 " + strings.Replace(recognized, "Could not connect to server", "Connection refused", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QUEUE_TEST_DIAGNOSTIC", tc.output)
			err := g.Check(t.Context(), c, `printf '%s\n' "$QUEUE_TEST_DIAGNOSTIC" >&2; exit 128`)
			if !errors.Is(err, tc.want) || (errors.Is(err, ErrCheckFailed) == errors.Is(err, errCheckProxy)) {
				t.Fatalf("wrong Check classification: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantDetail) {
				t.Fatalf("cause lost its expected shape %q: %q", tc.wantDetail, err.Error())
			}
			if tc.want == errCheckProxy && strings.Contains(err.Error(), "fatal: unable to access") {
				t.Fatalf("recognized cause must drop the fatal wrapper: %q", err.Error())
			}
			if strings.ContainsAny(err.Error(), "\r\n") ||
				strings.Contains(err.Error(), "fixture-user") || strings.Contains(err.Error(), "fixture-password") {
				t.Fatalf("unsafe or multi-line cause: %q", err.Error())
			}
		})
	}
}

func TestCheckOverflowPreservesSafeDiagnostics(t *testing.T) {
	const cause = "error: integration: missing SDK manifest"
	c := &Candidate{Dir: t.TempDir(), remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	complete := cause + " https://full-user:" + strings.Repeat("full-secret", 90) + "@dependency.invalid/sdk\n"
	oversized := "https://clipped-user:" + strings.Repeat("clipped-secret", checkOutputLimit/5) + "@dependency.invalid/log\n"
	for _, proxy := range []struct {
		name  string
		value config.Proxy
	}{
		{name: "configured", value: config.Proxy{URL: "http://proxy.invalid:3128"}},
		{name: "zero-value"},
	} {
		t.Run(proxy.name, func(t *testing.T) {
			g := Git{Proxy: proxy.value}
			for _, tc := range []struct {
				name, output, want string
			}{
				{name: "complete cause record survives", output: oversized + complete, want: cause},
				{name: "no usable output", output: oversized, want: "command exited with status 19 (no usable output)"},
				{name: "clipped credential record discarded", output: cause + "\n" + oversized, want: "command exited with status 19 (no usable output)"},
				{name: "clipped token", output: cause + "\ntoken=\"" + strings.Repeat("clipped-secret", checkOutputLimit/5) + "\"\n", want: "command exited with status 19 (no usable output)"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("QUEUE_TEST_OVERFLOW", tc.output)
					err := g.Check(t.Context(), c, `printf '%s' "$QUEUE_TEST_OVERFLOW" >&2; exit 19`)
					if !errors.Is(err, ErrCheckFailed) || errors.Is(err, errCheckProxy) {
						t.Fatalf("expected ordinary check failure, got %v", err)
					}
					var failure *checkFailure
					if !errors.As(err, &failure) {
						t.Fatalf("expected typed check failure, got %v", err)
					}
					for _, view := range []string{err.Error(), failure.summary, failure.tail} {
						if strings.ContainsAny(view, "\r\n\t") && view != failure.tail {
							t.Fatalf("summary or error lost the single-line bound: %q", view)
						}
						if strings.Contains(view, "full-user") || strings.Contains(view, "full-secret") ||
							strings.Contains(view, "clipped-user") || strings.Contains(view, "clipped-secret") {
							t.Fatal("check diagnostic exposed a credential")
						}
					}
					if !strings.Contains(err.Error(), tc.want) {
						t.Fatalf("lost bounded check cause: %q", err.Error())
					}
					if tc.name == "complete cause record survives" &&
						(!strings.Contains(failure.tail, "[REDACTED]") || !strings.Contains(failure.tail, "dependency.invalid/sdk")) {
						t.Fatalf("tail lost the redacted connection context: %q", failure.tail)
					}
				})
			}
		})
	}
}

func TestCheckOverflowKeepsStreamsSeparate(t *testing.T) {
	const cause = "integration: missing SDK manifest"
	const userinfo = "https://clipped-user:"
	var out checkOutput
	capture := &checkCapture{out: &out}
	stdout := checkOutputStream{capture: capture}
	stderr := checkOutputStream{capture: capture}

	// The stdout record is clipped mid-userinfo by the capture budget. Its
	// orphaned fragment must never reach the sanitized view, while the
	// complete stderr record that follows stays intact.
	_, _ = io.WriteString(&stdout, userinfo+strings.Repeat("s", checkOutputLimit))
	_, _ = io.WriteString(&stderr, "\n"+cause+"\n")

	safe := newCheckRedactor(nil, "").redact(out.completeLines())
	if strings.Contains(safe, "clipped-user") || strings.Contains(safe, "clipped-secret") {
		t.Fatal("overflow retained a clipped stdout credential fragment")
	}
	if strings.TrimSpace(safe) != cause {
		t.Fatalf("overflow lost the complete stderr cause: %q", safe)
	}
}

func TestCheckScannerSplitWriteBoundaries(t *testing.T) {
	const (
		cause = "CONNECT tunnel failed, response 407"
		line  = "curl: (56) " + cause
	)
	g := Git{Proxy: config.Proxy{URL: "http://proxy.invalid:3128"}}
	var out checkOutput
	capture := &checkCapture{out: &out}
	stdout := checkOutputStream{capture: capture, scan: proxyScan{match: proxyDiagMatcher(g.Proxy.URL)}}
	write := func(parts ...string) {
		t.Helper()
		for _, part := range parts {
			if n, err := io.WriteString(&stdout, part); n != len(part) || err != nil {
				t.Fatalf("write = (%d, %v), want (%d, nil)", n, err, len(part))
			}
		}
	}

	write("https://fixture-user:", "fixture-password", "@dependency.invalid/payload\n")
	safe := newCheckRedactor(nil, "").redact(out.completeLines())
	if got := g.commandCause("exit status 19", safe); strings.Contains(got, "fixture-") ||
		!strings.Contains(got, "dependency.invalid/payload") {
		t.Fatalf("split URL userinfo must be redacted: %q", got)
	}

	// The capture limit cuts through the long URL's userinfo. A diagnostic
	// appearing at the end of that same line cannot classify independently.
	write("socks5h://", strings.Repeat("long-fixture-user:", checkOutputLimit/8), "fixture-password@proxy.invalid ", line+"\n")
	if capture.detail != "" || out.completeLines() != "" {
		t.Fatal("overflow should retain only the preceding complete record")
	}

	write("curl: (56) CONNECT tunnel ", "failed, response 407")
	if capture.detail != "" {
		t.Fatal("unfinished record matched")
	}
	write("\n")
	if capture.detail != cause {
		t.Fatalf("complete record split across writes lost its cause: %q", capture.detail)
	}
}

func TestCheckScannerKeepsStreamsSeparateAtEOF(t *testing.T) {
	const cause = "CONNECT tunnel failed, response 407"
	var out checkOutput
	capture := &checkCapture{out: &out}
	match := proxyDiagMatcher("http://proxy.invalid:3128")
	stdout := checkOutputStream{capture: capture, scan: proxyScan{match: match}}
	stderr := checkOutputStream{capture: capture, scan: proxyScan{match: match}}

	_, _ = io.WriteString(&stdout, "curl: (56) CONNECT tunnel ")
	_, _ = io.WriteString(&stderr, "failed, response 407")
	if capture.detail != "" || stdout.scan.endRecord() != "" || stderr.scan.endRecord() != "" {
		t.Fatal("joined fragments from stdout and stderr into a proxy diagnostic")
	}

	_, _ = io.WriteString(&stderr, "unfinished progress")
	_, _ = io.WriteString(&stdout, "curl: (56) "+cause)
	if capture.detail != "" || stderr.scan.endRecord() != "" {
		t.Fatal("recognized a diagnostic before its stream boundary")
	}
	if got := stdout.scan.endRecord(); got != cause {
		t.Fatalf("lost stdout diagnostic at EOF: %q", got)
	}
}
