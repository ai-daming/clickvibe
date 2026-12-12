package mergequeue

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

func TestMergeQueueRetriesTimedOutRemoteRead(t *testing.T) {
	for _, fault := range []string{"before checks", "source verification", "publish preflight", "after push timeout"} {
		t.Run(fault, func(t *testing.T) {
			git, remote, seed := newFixture(t)
			head := pushChange(t, seed, "task-a", "a.txt")
			db, err := store.Open(filepath.Join(t.TempDir(), "queue.db"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			git.refReadAttemptTimeout = 750 * time.Millisecond
			queue := New(db, *git, 1)
			if fault == "after push timeout" {
				// The injected lost acknowledgement must only ever kill the
				// hang after the real push has completed, never the push
				// itself: under load the push needs several process spawns,
				// and a budget that can end the real push turns a lost-ack
				// reconcile into a genuinely uncertain publish.
				queue.BeginPublish = func(ctx context.Context) (context.Context, func(), error) {
					ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
					return ctx, cancel, nil
				}
			}

			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			shim := t.TempDir()
			pushes := filepath.Join(shim, "pushes")
			pushLanded := filepath.Join(shim, "push-landed")
			probeHang := filepath.Join(shim, "probe-hang")
			t.Setenv("CV_TEST_REAL_GIT", realGit)
			t.Setenv("CV_TEST_PUSHES", pushes)
			t.Setenv("CV_TEST_PUSH_LANDED", pushLanded)
			t.Setenv("CV_TEST_PROBE_HANG", probeHang)
			t.Setenv("CV_TEST_FAULT", fault)
			t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := os.WriteFile(filepath.Join(shim, "git"), []byte(`#!/bin/sh
verb() {
    while [ "${1-}" = "-c" ]; do shift 2; done
    printf '%s' "${1-}"
}
case "$(verb "$@")" in
    push)
        printf 'push\n' >> "$CV_TEST_PUSHES"
        "$CV_TEST_REAL_GIT" "$@" || exit $?
        if [ "$CV_TEST_FAULT" = "after push timeout" ]; then
            : > "$CV_TEST_PUSH_LANDED"
            exec sleep 60
        fi
        exit 0 ;;
    ls-remote)
        for ref do :; done
        if [ ! -f "$CV_TEST_PROBE_HANG" ]; then
            if [ "$CV_TEST_FAULT" = "source verification" ] && [ "$ref" = "refs/heads/task-a" ]; then
                touch "$CV_TEST_PROBE_HANG"
                exec sleep 60
            fi
            if [ "$ref" = "refs/heads/dev" ]; then
                first="${CV_TEST_PROBE_HANG}-first-target-read"
                if [ "$CV_TEST_FAULT" = "before checks" ] ||
                   { [ "$CV_TEST_FAULT" = "publish preflight" ] && [ -f "$first" ]; } ||
                   [ -f "$CV_TEST_PUSHES" ]; then
                    touch "$CV_TEST_PROBE_HANG"
                    exec sleep 60
                fi
                touch "$first"
            fi
        fi ;;
esac
exec "$CV_TEST_REAL_GIT" "$@"
`), 0o700); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			req := Request{
				Lane: Lane("local/project", "dev", remote), TaskID: "task-a",
				Remote: remote, Branch: "dev", Ref: "refs/heads/task-a", Head: head,
				CheckCommand: "true", BatchSize: 1, ParallelChecks: 1,
			}
			result, err := queue.Submit(ctx, req)
			if err != nil {
				t.Fatalf("queue did not complete after target read timed out: %v", err)
			}
			if _, err := os.Stat(probeHang); err != nil {
				t.Fatalf("target read hang was not exercised: %v", err)
			}
			if attempts, err := os.ReadFile(pushes); err != nil || string(attempts) != "push\n" {
				t.Fatalf("push attempts = %q, err = %v", attempts, err)
			}
			if fault == "after push timeout" {
				// The kill must have landed in the injected hang, not in the
				// real push: only then did the queue reconcile a lost
				// acknowledgement instead of an unfinished publish.
				if _, err := os.Stat(pushLanded); err != nil {
					t.Fatalf("the injected hang did not preserve a completed push: %v", err)
				}
			}
			tip := queueFixtureGit(t, remote, "rev-parse", "refs/heads/dev")
			entry, err := db.MergeQueueEntry(ctx, req.Lane, req.TaskID)
			if err != nil || result.Candidate != tip || entry.Candidate != tip || entry.State != store.MergeMerged {
				t.Fatalf("expected the published tip to be confirmed: result=%+v tip=%s entry=%+v err=%v", result, tip, entry, err)
			}
		})
	}
}

// TestMergeQueueReconcilesLandedPublicationOnALaterClaim proves the
// queue-side contract for a write whose outcome stayed unknown across a
// claim boundary: the push lands, its acknowledgement is lost, and the
// confirmation read ladder is exhausted, so the first Submit returns a
// waitable ErrPublishUnknown while the durable entry keeps the publishing
// intent and the write barrier is released. A later claim's identical
// re-submission reconciles first — read-only, no gate bypass — and settles
// the landed candidate with exactly one effective push.
func TestMergeQueueReconcilesLandedPublicationOnALaterClaim(t *testing.T) {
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
	readbackDown := filepath.Join(shim, "readback-down")
	t.Setenv("CV_TEST_REAL_GIT", realGit)
	t.Setenv("CV_TEST_PUSHES", pushes)
	t.Setenv("CV_TEST_READBACK_DOWN", readbackDown)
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
        : > "$CV_TEST_READBACK_DOWN"
        printf 'error: connection reset by peer\n' >&2
        exit 128 ;;
    ls-remote)
        if [ -f "$CV_TEST_READBACK_DOWN" ]; then
            printf 'error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.\nerror: 29801 bytes of body are still expected\nfatal: early EOF\n' >&2
            exit 128
        fi ;;
esac
exec "$CV_TEST_REAL_GIT" "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}

	var gateOpens, gateCloses atomic.Int32
	beginPublish := func(ctx context.Context) (context.Context, func(), error) {
		gateOpens.Add(1)
		ctx, cancel := context.WithCancel(ctx)
		return ctx, func() { cancel(); gateCloses.Add(1) }, nil
	}
	queue.BeginPublish = beginPublish

	req := Request{
		Lane: Lane("local/project", "dev", remote), TaskID: "task-a",
		Remote: remote, Branch: "dev", Ref: "refs/heads/task-a", Head: head,
		CheckCommand: "true", BatchSize: 1, ParallelChecks: 1,
	}
	_, submitErr := queue.Submit(t.Context(), req)
	if !errors.Is(submitErr, ErrPublishUnknown) {
		t.Fatalf("a lost acknowledgement with an exhausted read ladder must stay uncertain: %v", submitErr)
	}
	if class, ok := gitexec.FailureClassOf(submitErr); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("uncertain publish class = (%s, %v), want waitable", class, ok)
	}
	// The uncertain write joins its own cause with the failed confirmation
	// read. Each cause stays a bounded single line; the folded form the
	// coordinator persists (github.SummarizeDiagnostic) renders the whole
	// chain as one bounded redacted line.
	var joined interface{ Unwrap() []error }
	if !errors.As(submitErr, &joined) || len(joined.Unwrap()) != 2 {
		t.Fatalf("uncertain publish must carry its write cause and its read cause: %T", submitErr)
	}
	for _, cause := range joined.Unwrap() {
		if strings.Contains(cause.Error(), "\n") {
			t.Fatalf("each cause must stay single-line, got %q", cause.Error())
		}
		if class, ok := gitexec.FailureClassOf(cause); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("joined cause class = (%s, %v), want waitable: %v", class, ok, cause)
		}
	}
	entry, err := db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergePublishing || entry.Candidate == "" {
		t.Fatalf("the publishing intent must survive the uncertain write: %+v, %v", entry, err)
	}
	if attempts, readErr := os.ReadFile(pushes); readErr != nil || string(attempts) != "push\n" {
		t.Fatalf("push attempts = %q, err = %v", attempts, readErr)
	}
	if gateOpens.Load() != 1 || gateCloses.Load() != 1 {
		t.Fatalf("write barrier leaked across the uncertain return: opens=%d closes=%d", gateOpens.Load(), gateCloses.Load())
	}

	// A later claim revisits the identical lane and head: the recorded
	// intent is reconciled by reading only — the landed publication is
	// confirmed, the entry settles merged, and the remote sees no second
	// write.
	if err := os.Remove(readbackDown); err != nil {
		t.Fatal(err)
	}
	resumed := New(db, *git, 1)
	resumed.BeginPublish = beginPublish
	result, err := resumed.Submit(t.Context(), req)
	if err != nil || result.Candidate == "" {
		t.Fatalf("the later claim must reconcile the landed publication: %+v, %v", result, err)
	}
	if attempts, readErr := os.ReadFile(pushes); readErr != nil || string(attempts) != "push\n" {
		t.Fatalf("reconciliation replayed the write: push attempts = %q, err = %v", attempts, readErr)
	}
	tip := queueFixtureGit(t, remote, "rev-parse", "refs/heads/dev")
	entry, err = db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || result.Candidate != tip || entry.Candidate != tip || entry.State != store.MergeMerged {
		t.Fatalf("expected the landed tip to be confirmed: result=%+v tip=%s entry=%+v err=%v", result, tip, entry, err)
	}
	if gateOpens.Load() != 1 || gateCloses.Load() != 1 {
		t.Fatalf("read-only reconciliation must not take the write barrier: opens=%d closes=%d", gateOpens.Load(), gateCloses.Load())
	}
}

// TestMergeQueueKeepsQueuedEntryAndWaitableClassOnFetchNetworkFailure
// proves the queue-side contract for a candidate fetch network failure: the
// durable entry stays queued untouched, and the returned diagnostic is a
// single-line, phase-named cause carrying the waitable class, so the
// coordinator can wait out the network instead of pausing for a human.
func TestMergeQueueKeepsQueuedEntryAndWaitableClassOnFetchNetworkFailure(t *testing.T) {
	mq, remote, seed, _ := newVerbRefusalFixture(t, "fetch", 99)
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
		t.Fatal("a persistently refused fetch must fail the submit")
	} else {
		if strings.Contains(err.Error(), "\n") {
			t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "fetch base and changes") {
			t.Fatalf("lost the phase context: %q", err.Error())
		}
		if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("fetch refusal class = (%s, %v), want waitable", class, ok)
		}
	}
	entry, err := db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || entry.State != store.MergeQueued || entry.Ref != req.Ref || entry.Head != req.Head {
		t.Fatalf("the durable entry must stay queued untouched: %+v, %v", entry, err)
	}
}

func TestMergeQueueRetriesConfirmationAfterLostPushAcknowledgement(t *testing.T) {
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
	readbackFailure := filepath.Join(shim, "readback-failed")
	t.Setenv("CV_TEST_REAL_GIT", realGit)
	t.Setenv("CV_TEST_PUSHES", pushes)
	t.Setenv("CV_TEST_READBACK_FAILURE", readbackFailure)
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
        printf 'error: connection reset by peer\n' >&2
        exit 128 ;;
    ls-remote)
        if [ -f "$CV_TEST_PUSHES" ] && [ ! -f "$CV_TEST_READBACK_FAILURE" ]; then
            touch "$CV_TEST_READBACK_FAILURE"
            printf 'error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.\nerror: 29801 bytes of body are still expected\nfatal: early EOF\n' >&2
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
		t.Fatalf("a lost push response and transient read failure should reconcile: %v", err)
	}
	if _, err := os.Stat(readbackFailure); err != nil {
		t.Fatalf("confirmation fault was not exercised: %v", err)
	}
	if attempts, err := os.ReadFile(pushes); err != nil || string(attempts) != "push\n" {
		t.Fatalf("push attempts = %q, err = %v", attempts, err)
	}
	tip := queueFixtureGit(t, remote, "rev-parse", "refs/heads/dev")
	entry, err := db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || result.Candidate != tip || entry.Candidate != tip || entry.State != store.MergeMerged {
		t.Fatalf("expected the published tip to be confirmed: result=%+v tip=%s entry=%+v err=%v", result, tip, entry, err)
	}
}
