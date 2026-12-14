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

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// Issue #490 transport records: Git prints these when the peer drops a
// transfer mid-write or an HTTP/2 stream dies. Before the shared classifier
// learned them, each read landed as deterministic evidence, so a pure read
// demanded a human /resume instead of a bounded retry. The RPC records are
// Git's own curl lines, not a synthetic "unable to access" nesting.
const (
	brokenPipeStderr = "fatal: unable to access 'https://github.com/ai-daming/clickvibe': Send failure: Broken pipe"
	rpcCurl55Stderr  = "error: RPC failed; curl 55 Send failure: Broken pipe"
	rpcCurl52Stderr  = "error: RPC failed; curl 52 Empty reply from server"
	rpcCurl92Stderr  = "error: RPC failed; curl 92 HTTP/2 stream 7 was not closed cleanly: CANCEL (err 8)"
)

// newStderrRefusalFixture wraps newFixture with a local PATH git shim that
// fails the first `fails` invocations of `verb` with the given diagnostic,
// then delegates to the real Git.
func newStderrRefusalFixture(t *testing.T, verb string, fails int, stderr string) (mq *Git, remote, seed, shimDir string) {
	t.Helper()
	mq, remote, seed = newFixture(t)
	shimDir = installStderrRefusalShim(t, verb, fails, stderr)
	return mq, remote, seed, shimDir
}

// installStderrRefusalShim places the failing shim on PATH for an existing
// fixture and returns its directory, where the per-verb counter lives.
func installStderrRefusalShim(t *testing.T, verb string, fails int, stderr string) (shimDir string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git: %v", err)
	}
	shimDir = t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
count_file="%s/count.%s"
sub="$1"
if [ "$sub" = "-c" ]; then
  sub="$3"
fi
if [ "$sub" = "%s" ]; then
  n=$(cat "$count_file" 2>/dev/null || echo 0)
  echo $((n+1)) > "$count_file"
  if [ "$n" -lt "%d" ]; then
    cat >&2 <<'RECORD'
%s
RECORD
    exit 128
  fi
fi
exec "%s" "$@"
`, shimDir, verb, verb, fails, stderr, realGit)
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return shimDir
}

// TestGitErrorCarriesWaitableClassOnNewTransportRecords pins that each of
// the issue #490 transport diagnostics is waitable evidence at the gitError
// boundary, while a bare "RPC failed" without a curl code stays without
// waitable evidence.
func TestGitErrorCarriesWaitableClassOnNewTransportRecords(t *testing.T) {
	newGitErrorShim(t)
	g := Git{}
	dir := t.TempDir()
	for _, tc := range []struct {
		name   string
		stderr string
		want   gitexec.FailureClass
		wantOK bool
	}{
		{name: "send failure broken pipe", stderr: brokenPipeStderr, want: gitexec.FailureWaitable, wantOK: true},
		{name: "rpc failed curl 55", stderr: rpcCurl55Stderr, want: gitexec.FailureWaitable, wantOK: true},
		{name: "rpc failed curl 52 empty reply", stderr: rpcCurl52Stderr, want: gitexec.FailureWaitable, wantOK: true},
		{name: "rpc failed curl 92 http2 stream", stderr: rpcCurl92Stderr, want: gitexec.FailureWaitable, wantOK: true},
		{name: "bare rpc failed stays deterministic", stderr: "error: RPC failed", want: gitexec.FailureDeterministic, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MQ_SHIM_VERB", "fetch")
			t.Setenv("MQ_SHIM_STDERR", tc.stderr)
			t.Setenv("MQ_SHIM_HANG", "")
			var err error
			if _, err = g.git(t.Context(), dir, "fetch", "argument"); err == nil {
				t.Fatal("expected the shimmed command to fail")
			}
			class, ok := gitexec.FailureClassOf(err)
			if ok != tc.wantOK || (ok && class != tc.want) {
				t.Fatalf("gitError class = (%s, %v), want (%s, %v)", class, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestFetchBrokenPipeDiagnosticRetriesThenSucceeds proves a first Broken
// pipe on the candidate fetch is waitable: the second attempt runs real Git
// and Prepare pulls the actual fresh SHA.
func TestFetchBrokenPipeDiagnosticRetriesThenSucceeds(t *testing.T) {
	for name, stderr := range map[string]string{
		"send failure": brokenPipeStderr,
		"rpc curl 55":  rpcCurl55Stderr,
		"rpc curl 52":  rpcCurl52Stderr,
		"rpc curl 92":  rpcCurl92Stderr,
	} {
		t.Run(name, func(t *testing.T) {
			mq, remote, seed, shimDir := newStderrRefusalFixture(t, "fetch", 1, stderr)
			headA := pushChange(t, seed, "task-a", "a.txt")
			cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
			if err != nil {
				t.Fatalf("prepare after one broken transport: %v", err)
			}
			defer cand.Close()
			if n := verbAttemptCount(t, shimDir, "fetch"); n != 2 {
				t.Fatalf("fetch shim attempts = %d, want 2", n)
			}
		})
	}
}

// TestRemoteTipBrokenPipeDiagnosticRetriesThenSucceeds proves the same for
// the read-only ls-remote tip read.
func TestRemoteTipBrokenPipeDiagnosticRetriesThenSucceeds(t *testing.T) {
	mq, remote, _, shimDir := newStderrRefusalFixture(t, "ls-remote", 1, brokenPipeStderr)
	tip, err := mq.remoteTip(t.Context(), remote, "refs/heads/dev")
	if err != nil {
		t.Fatalf("remote tip after one broken transport: %v", err)
	}
	if tip == "" {
		t.Fatal("remote tip must be the actual fresh SHA, not empty")
	}
	if n := verbAttemptCount(t, shimDir, "ls-remote"); n != 2 {
		t.Fatalf("ls-remote shim attempts = %d, want 2", n)
	}
}

// TestFetchPersistentBrokenPipeKeepsQueuedEntryAndWaitableClass proves that
// after the bounded read retries are exhausted, a persistently broken
// transport stays waitable at the submit boundary, keeps the single-line
// redacted phase cause, and never returns a stale cache as success.
func TestFetchPersistentBrokenPipeKeepsQueuedEntryAndWaitableClass(t *testing.T) {
	mq, remote, seed, _ := newStderrRefusalFixture(t, "fetch", 99, brokenPipeStderr)
	head := pushChange(t, seed, "task-a", "a.txt")
	db, err := store.Open(filepath.Join(t.TempDir(), "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queue := New(db, *mq, 1)
	req := Request{
		Lane: Lane("local/project", "dev", remote), TaskID: "task-a",
		Remote: remote, Branch: "dev", Ref: "refs/heads/task-a", Head: head,
		CheckCommand: "true", BatchSize: 1, ParallelChecks: 1,
	}
	if _, err := queue.Submit(t.Context(), req); err == nil {
		t.Fatal("a persistently broken fetch must fail the submit")
	} else {
		if strings.Contains(err.Error(), "\n") {
			t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "fetch base and changes") {
			t.Fatalf("lost the phase context: %q", err.Error())
		}
		if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("broken-transport fetch class = (%s, %v), want waitable", class, ok)
		}
	}
	entry, err := db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeQueued || entry.Ref != req.Ref || entry.Head != req.Head {
		t.Fatalf("the durable entry must stay queued untouched: %+v, %v", entry, err)
	}
}

// TestPushKeepsSingleAttemptOnBrokenPipeReadback pins the write side of the
// same diagnostics: the push lands, its acknowledgement is lost with a
// Broken pipe, the first reconciliation read fails with the new transport
// record and the second recovers — with exactly one push and visible read
// attempts, never a second push.
func TestPushKeepsSingleAttemptOnBrokenPipeReadback(t *testing.T) {
	git, remote, seed := newFixture(t)
	head := pushChange(t, seed, "task-a", "a.txt")
	db, err := store.Open(filepath.Join(t.TempDir(), "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queue := New(db, *git, 1)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	pushes := filepath.Join(shim, "pushes")
	readbackFailures := filepath.Join(shim, "readback-failures")
	t.Setenv("CV_TEST_REAL_GIT", realGit)
	t.Setenv("CV_TEST_PUSHES", pushes)
	t.Setenv("CV_TEST_READBACK_FAILURES", readbackFailures)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(`#!/bin/sh
subcommand() {
    while [ "${1-}" = "-c" ]; do shift 2; done
    printf '%s' "${1-}"
}
case "$(subcommand "$@")" in
    push)
        printf 'push\n' >> "$CV_TEST_PUSHES"
        "$CV_TEST_REAL_GIT" "$@" || exit $?
        # The write landed; only its acknowledgement is lost.
        printf 'lost\n' >> "$CV_TEST_READBACK_FAILURES"
        printf 'error: RPC failed; curl 55 Send failure: Broken pipe\n' >&2
        exit 128 ;;
    ls-remote)
        n=$(grep -c '^lost$' "$CV_TEST_READBACK_FAILURES" 2>/dev/null || echo 0)
        # The confirmation read fails transiently exactly once, then the
        # real Git recovers and reads the landed tip.
        if [ "$n" = 1 ] && ! grep -q '^read1$' "$CV_TEST_READBACK_FAILURES"; then
            printf 'read1\n' >> "$CV_TEST_READBACK_FAILURES"
            printf 'error: RPC failed; curl 55 Send failure: Broken pipe\n' >&2
            exit 128
        fi ;;
esac
exec "$CV_TEST_REAL_GIT" "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}

	req := Request{
		Lane: Lane("local/project", "dev", remote), TaskID: "task-a",
		Remote: remote, Branch: "dev", Ref: "refs/heads/task-a", Head: head,
		CheckCommand: "true", BatchSize: 1, ParallelChecks: 1,
	}
	result, err := queue.Submit(t.Context(), req)
	if err != nil {
		t.Fatalf("a landed push and transient broken-pipe readback should reconcile: %v", err)
	}
	attempts, err := os.ReadFile(pushes)
	if err != nil || string(attempts) != "push\n" {
		t.Fatalf("push attempts = %q, err = %v", attempts, err)
	}
	marker, err := os.ReadFile(readbackFailures)
	if err != nil || !strings.Contains(string(marker), "read1") {
		t.Fatalf("confirmation read fault was not exercised: %q, %v", marker, err)
	}
	tip := queueFixtureGit(t, remote, "rev-parse", "refs/heads/dev")
	entry, err := db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || result.Candidate != tip || entry.Candidate != tip || entry.State != store.MergeMerged {
		t.Fatalf("expected the published tip to be confirmed: result=%+v tip=%s entry=%+v err=%v", result, tip, entry, err)
	}
}

// TestFetchPersistentBrokenPipeNeverResolvesThroughStaleCache seeds the
// persistent inspection cache with a known older result, advances the remote
// with a newer local commit, then fails every fetch with the new transport
// record. Prepare must fail with the existing bounded attempt cap instead of
// serving the cached base as confirmed.
func TestFetchPersistentBrokenPipeNeverResolvesThroughStaleCache(t *testing.T) {
	mq, remote, seed, cacheDir := newCacheFixture(t)
	head, oldTip := publishAndAdvance(t, mq, remote, seed)
	opts := InspectOptions{Repo: inspectTestRepo}
	if got, contains, err := mq.Inspect(t.Context(), remote, "dev", head, opts); err != nil || !contains || got != oldTip {
		t.Fatalf("seed inspect: tip=%s contains=%v err=%v, want %s", got, contains, err, oldTip)
	}
	if cached := sh(t, cacheDir, "rev-parse", inspectRefPrefix+inspectTargetHash(remote, "refs/heads/dev")); cached != oldTip {
		t.Fatalf("seed cache ref = %s, want %s", cached, oldTip)
	}

	// The remote moves to a newer commit the cache has never seen.
	sh(t, seed, "fetch", "-q", "origin")
	sh(t, seed, "checkout", "-q", "-B", "dev", "origin/dev")
	if err := os.WriteFile(filepath.Join(seed, "newer.txt"), []byte("newer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "newer")
	sh(t, seed, "push", "-q", "origin", "dev")
	newTip := sh(t, seed, "rev-parse", "dev")

	shimDir := installStderrRefusalShim(t, "fetch", 99, rpcCurl55Stderr)
	head2 := pushChange(t, seed, "task-b", "b.txt")
	_, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-b", Head: head2}}, PrepareOptions{Repo: inspectTestRepo})
	if err == nil {
		t.Fatal("a persistently broken fetch must not resolve prepare through the stale cache")
	}
	if n := verbAttemptCount(t, shimDir, "fetch"); n != 3 {
		t.Fatalf("persistent broken-pipe fetch attempts = %d, want the existing cap 3", n)
	}
	if strings.Contains(err.Error(), oldTip) || strings.Contains(err.Error(), newTip) {
		t.Fatalf("the failure must report the read, not a cached or advanced tip: %v", err)
	}
	if cached := sh(t, cacheDir, "rev-parse", inspectRefPrefix+inspectTargetHash(remote, "refs/heads/dev")); cached != oldTip {
		t.Fatalf("failed fetch advanced the stale cache ref to %s, want untouched %s", cached, oldTip)
	}
}

// TestRemoteTipBrokenPipeCancellationStopsRetries proves the caller's cancel
// ends the bounded read retry after the first new-record failure: exactly one
// attempt and the caller's cancellation identity are preserved.
func TestRemoteTipBrokenPipeCancellationStopsRetries(t *testing.T) {
	mq, remote, _, shimDir := newStderrRefusalFixture(t, "ls-remote", 99, brokenPipeStderr)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if verbAttemptCount(t, shimDir, "ls-remote") >= 1 {
				time.Sleep(20 * time.Millisecond)
				cancel()
				return
			}
			<-ticker.C
		}
	}()
	_, err := mq.remoteTip(ctx, remote, "refs/heads/dev")
	<-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled broken-pipe remote tip = %v, want context.Canceled", err)
	}
	if n := verbAttemptCount(t, shimDir, "ls-remote"); n != 1 {
		t.Fatalf("ls-remote attempts after cancellation = %d, want 1", n)
	}
}
