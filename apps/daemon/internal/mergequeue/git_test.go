package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
