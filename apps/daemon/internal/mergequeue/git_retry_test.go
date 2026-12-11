package mergequeue

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// newRetryFixture wraps newFixture with a local PATH git shim that fails the
// first `fails` fetch invocations with the actual observed multiline
// truncated-response record (GnuTLS recv error, 29801 bytes remaining,
// fetch-pack disconnect, early EOF), then delegates to the real Git. No
// credentials are involved anywhere in the fixture.
func newRetryFixture(t *testing.T, fails int) (mq *Git, remote, seed, shimDir string) {
	t.Helper()
	mq, remote, seed = newFixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git: %v", err)
	}
	shimDir = t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
count_file="%s/fetch.count"
verb=$1
if [ "$verb" = "-c" ]; then
  verb=$3
fi
if [ "$verb" = "ls-remote" ]; then
  echo x > "%s/lsremote.seen"
fi
if [ "$verb" = "fetch" ]; then
  n=$(cat "$count_file" 2>/dev/null || echo 0)
  echo $((n+1)) > "$count_file"
  if [ "$n" -lt "%d" ]; then
    cat >&2 <<'RECORD'
error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.
error: 29801 bytes of body are still expected
fetch-pack: unexpected disconnect while reading sideband packet
fatal: early EOF
RECORD
    exit 128
  fi
fi
exec "%s" "$@"
`, shimDir, shimDir, fails, realGit)
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return mq, remote, seed, shimDir
}

func fetchAttemptCount(t *testing.T, shimDir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(shimDir, "fetch.count"))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse fetch.count: %v", err)
	}
	return n
}

// TestFetchReadRetry verifies the shared bounded read retry: one transient
// truncated-response failure followed by real Git success, and a persistent
// transient failure bounded to the three default attempts.
func TestFetchReadRetry(t *testing.T) {
	t.Run("first fetch failure then real git proceeds through check", func(t *testing.T) {
		mq, remote, seed, shimDir := newRetryFixture(t, 1)
		headA := pushChange(t, seed, "task-a", "a.txt")
		cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
		if err != nil {
			t.Fatalf("prepare after one transient failure: %v", err)
		}
		defer cand.Close()
		if n := fetchAttemptCount(t, shimDir); n != 2 {
			t.Fatalf("fetch shim attempts = %d, want 2", n)
		}
		if err := mq.Check(t.Context(), cand, "true"); err != nil {
			t.Fatalf("check after retry: %v", err)
		}
	})

	t.Run("persistent transient failure bounded to three attempts", func(t *testing.T) {
		mq, remote, seed, shimDir := newRetryFixture(t, 99)
		headB := pushChange(t, seed, "task-b", "b.txt")
		_, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-b", Head: headB}})
		if err == nil {
			t.Fatal("persistent fetch failure must fail Prepare")
		}
		if n := fetchAttemptCount(t, shimDir); n != 3 {
			t.Fatalf("bounded attempts = %d, want 3", n)
		}
		msg := err.Error()
		if strings.Count(msg, "\n") != 0 {
			t.Fatalf("diagnostic must stay single-line, got %q", msg)
		}
		if !strings.Contains(msg, "fetch base and changes") {
			t.Fatalf("lost operation context: %q", msg)
		}
		_, statErr := os.Stat(filepath.Join(shimDir, "lsremote.seen"))
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unexpected fallback ls-remote after transient failure, stat err=%v", statErr)
		}
	})
}

func TestPrepareReportsDeletedSourceAfterFetchFailure(t *testing.T) {
	git, remote, seed := newFixture(t)
	head := pushChange(t, seed, "task-a", "a.txt")
	const ref = "refs/heads/task-a"
	queueFixtureGit(t, remote, "update-ref", "-d", ref)

	_, err := git.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: ref, Head: head}})
	var moved *ChangeMovedError
	if !errors.As(err, &moved) || moved.Ref != ref || moved.Expected != head || moved.Actual != "" {
		t.Fatalf("expected a deleted source with the original head, got %v", err)
	}
}
