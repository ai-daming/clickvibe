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

// inspectTestRepo identity used by the cache tests.
const inspectTestRepo = "ai-daming/clickvibe"

// cacheRefPath returns the private ref file path for a target inside the
// persistent cache.
func cacheRefPath(cacheDir, remote, qual string) string {
	return filepath.Join(cacheDir, "refs", "mergequeue", "inspect", inspectTargetHash(remote, qual))
}

// newCacheFixture wraps newFixture with a daemon-side resolver that creates
// the valid persistent bare cache exactly once and always returns its path.
func newCacheFixture(t *testing.T) (mq *Git, remote, seed, cacheDir string) {
	t.Helper()
	mq, remote, seed = newFixture(t)
	cacheDir = filepath.Join(mq.Root, "inspect-cache.git")
	mq.OpenInspectionCache = func(_ context.Context, repo, _ string) (string, error) {
		if repo != inspectTestRepo {
			t.Fatalf("resolver repo identity = %q, want %q", repo, inspectTestRepo)
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "HEAD")); errors.Is(err, os.ErrNotExist) {
			sh(t, mq.Root, "init", "--bare", "--quiet", "inspect-cache.git")
			sh(t, cacheDir, "config", "core.hooksPath", "/dev/null")
			sh(t, cacheDir, "config", "remote.origin.url", remote)
		}
		return cacheDir, nil
	}
	return mq, remote, seed, cacheDir
}

// publishAndAdvance prepares and publishes one candidate, then advances the
// dev branch once, returning the candidate head and the new tip.
func publishAndAdvance(t *testing.T, mq *Git, remote, seed string) (head, tip string) {
	t.Helper()
	taskHead := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: taskHead}})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cand.Close()
	if err := mq.Publish(t.Context(), remote, "dev", cand); err != nil {
		t.Fatalf("publish: %v", err)
	}
	head = cand.Head

	// Catch the seed up with the published merge, then advance dev once.
	sh(t, seed, "fetch", "-q", "origin")
	sh(t, seed, "checkout", "-q", "-B", "dev", "origin/dev")
	if err := os.WriteFile(filepath.Join(seed, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "later")
	sh(t, seed, "push", "-q", "origin", "dev")
	return head, sh(t, seed, "rev-parse", "dev")
}

// writeFetchShim installs a pass-through git shim that counts every real
// fetch invocation into a marker file and returns its path.
func writeFetchShim(t *testing.T, dir string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git: %v", err)
	}
	marker := filepath.Join(dir, "fetches")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$1" = "-c" ]; do shift 2; done
if [ "$1" = "fetch" ]; then
  marker="%s"
  first=
  if [ ! -f "$marker" ]; then first=yes; fi
  echo fetch >> "$marker"
  if [ "$first" = yes ] && [ "$CV_TEST_HANG_FIRST_TRANSFER" = 1 ]; then exec sleep 60; fi
fi
exec "%s" "$@"
`, marker, realGit)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return marker
}

func fetchCount(t *testing.T, marker string) int {
	t.Helper()
	data, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "fetch")
}

func TestMergeQueueRetriesTimedOutTransfer(t *testing.T) {
	for _, phase := range []string{"candidate", "persistent inspection cache", "temporary inspection cache"} {
		t.Run(phase, func(t *testing.T) {
			mq, remote, seed, _ := newCacheFixture(t)
			head, tip := publishAndAdvance(t, mq, remote, seed)
			change := pushChange(t, seed, "task-b", "b.txt")
			shim := t.TempDir()
			marker := writeFetchShim(t, shim)
			t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CV_TEST_HANG_FIRST_TRANSFER", "1")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if phase == "candidate" {
				cand, err := mq.Prepare(ctx, remote, "dev", tip, []GitChange{{Ref: "refs/heads/task-b", Head: change}})
				if err != nil {
					t.Fatalf("prepare after hung bulk fetch: %v", err)
				}
				defer cand.Close()
				if err := mq.Check(ctx, cand, "true"); err != nil {
					t.Fatalf("check recovered candidate: %v", err)
				}
			} else {
				var opts InspectOptions
				if phase == "persistent inspection cache" {
					opts.Repo = inspectTestRepo
				}
				gotTip, contains, err := mq.Inspect(ctx, remote, "dev", head, opts)
				if err != nil || !contains || gotTip != tip {
					t.Fatalf("inspect after hung fetch: tip=%s contains=%v err=%v, want tip=%s contains=true", gotTip, contains, err, tip)
				}
			}
			if got := fetchCount(t, marker); got != 2 {
				t.Fatalf("fetch attempts = %d, want 2", got)
			}
		})
	}
}

// TestInspectCacheWarmFastPathAvoidsFetch proves the warm fast path needs no
// transfer: a cached tip with a cached candidate settles true, and a cached
// tip with an absent or unrelated candidate settles false, all with zero
// fetch invocations once the target is warm.
func TestInspectCacheWarmFastPathAvoidsFetch(t *testing.T) {
	mq, remote, seed, cacheDir := newCacheFixture(t)
	head, tip := publishAndAdvance(t, mq, remote, seed)
	opts := InspectOptions{Repo: inspectTestRepo}

	shimDir := t.TempDir()
	marker := writeFetchShim(t, shimDir)
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// First call fetches the target into the private ref.
	gotTip, contains, err := mq.Inspect(t.Context(), remote, "dev", head, opts)
	if err != nil || !contains || gotTip != tip {
		t.Fatalf("first inspect: tip=%s contains=%v err=%v, want tip=%s contains=true", gotTip, contains, err, tip)
	}
	if got := fetchCount(t, marker); got != 1 {
		t.Fatalf("fetch count after cold inspect = %d, want 1", got)
	}
	refState := sh(t, cacheDir, "rev-parse", inspectRefPrefix+inspectTargetHash(remote, "refs/heads/dev"))
	if refState != tip {
		t.Fatalf("private ref = %s, want %s", refState, tip)
	}

	// A fetch-only budget must never expire a warm local proof.
	opts.FetchTimeout = time.Nanosecond
	gotTip, contains, err = mq.Inspect(t.Context(), remote, "dev", head, opts)
	if err != nil || !contains || gotTip != tip {
		t.Fatalf("warm inspect: tip=%s contains=%v err=%v, want tip=%s contains=true", gotTip, contains, err, tip)
	}
	if got := fetchCount(t, marker); got != 1 {
		t.Fatalf("warm fast path must not fetch, count = %d", got)
	}

	// A candidate absent from the cache under a cached tip settles false
	// via traversable ancestry, again without any fetch.
	tipZ := pushChange(t, seed, "task-z", "z.txt")
	_, contains, err = mq.Inspect(t.Context(), remote, "dev", tipZ, opts)
	if err != nil || contains {
		t.Fatalf("warm absent inspect: contains=%v err=%v, want false", contains, err)
	}
	if got := fetchCount(t, marker); got != 1 {
		t.Fatalf("absent-candidate fast path must not fetch, count = %d", got)
	}

	// A candidate present in the cache but unrelated to the tip also
	// settles false without any fetch: the fetch below only stocks the
	// object store, it is not the daemon's transfer.
	sh(t, cacheDir, "fetch", "-q", remote, "refs/heads/task-z:refs/mergequeue/task-z")
	if got := fetchCount(t, marker); got != 2 {
		t.Fatalf("fixture fetch count = %d, want 2", got)
	}
	_, contains, err = mq.Inspect(t.Context(), remote, "dev", tipZ, opts)
	if err != nil || contains {
		t.Fatalf("warm unrelated-candidate inspect: contains=%v err=%v, want false", contains, err)
	}
	if got := fetchCount(t, marker); got != 2 {
		t.Fatalf("present-but-unrelated candidate must not fetch, count = %d", got)
	}
}

// TestInspectCachePersistsAndAdvances verifies the cache persists across
// independent Git instances, advances the private ref on later branch
// movement, and never creates task refs or fetches the candidate directly.
func TestInspectCachePersistsAndAdvances(t *testing.T) {
	mq, remote, seed, cacheDir := newCacheFixture(t)
	head, tip := publishAndAdvance(t, mq, remote, seed)
	opts := InspectOptions{Repo: inspectTestRepo}

	gotTip, contains, err := mq.Inspect(t.Context(), remote, "dev", head, opts)
	if err != nil || !contains || gotTip != tip {
		t.Fatalf("first inspect: tip=%s contains=%v err=%v", gotTip, contains, err)
	}
	if entries, derr := os.ReadDir(filepath.Join(cacheDir, "refs", "heads")); derr == nil && len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("cache must not create branch refs, found %v", names)
	}

	// Advance dev; a fresh Git instance on the same cache must prove the
	// candidate under the newer tip and advance the private ref.
	sh(t, seed, "fetch", "-q", "origin")
	sh(t, seed, "checkout", "-q", "-B", "dev", "origin/dev")
	if err := os.WriteFile(filepath.Join(seed, "newer.txt"), []byte("newer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "newer")
	sh(t, seed, "push", "-q", "origin", "dev")
	newTip := sh(t, seed, "rev-parse", "dev")

	fresh := &Git{Root: mq.Root, OpenInspectionCache: mq.OpenInspectionCache}
	gotTip, contains, err = fresh.Inspect(t.Context(), remote, "dev", head, opts)
	if err != nil || !contains || gotTip != newTip {
		t.Fatalf("advanced inspect: tip=%s contains=%v err=%v, want tip=%s contains=true", gotTip, contains, err, newTip)
	}
	if got := sh(t, cacheDir, "rev-parse", inspectRefPrefix+inspectTargetHash(remote, "refs/heads/dev")); got != newTip {
		t.Fatalf("private ref = %s, want advanced tip %s", got, newTip)
	}
	if typ := sh(t, cacheDir, "cat-file", "-t", head); typ != "commit" {
		t.Fatalf("candidate object missing from cache: %s", typ)
	}
}

func TestInspectCacheIncompleteHistoryCannotProveAbsence(t *testing.T) {
	mq, remote, seed, cacheDir := newCacheFixture(t)
	candidate, _ := publishAndAdvance(t, mq, remote, seed)
	opts := InspectOptions{Repo: inspectTestRepo}
	if _, err := mq.OpenInspectionCache(t.Context(), opts.Repo, remote); err != nil {
		t.Fatal(err)
	}
	sh(t, cacheDir, "-c", "fetch.unpackLimit=1000", "fetch", remote, "refs/heads/dev:refs/remotes/origin/dev")
	sh(t, cacheDir, "commit-graph", "write", "--reachable")
	if err := os.Remove(filepath.Join(cacheDir, "objects", candidate[:2], candidate[2:])); err != nil {
		t.Fatal(err)
	}

	_, contains, err := mq.Inspect(t.Context(), remote, "dev", candidate, opts)
	if contains || err == nil || !strings.Contains(err.Error(), "validate complete history") {
		t.Fatalf("incomplete cache settled the candidate: contains=%v err=%v", contains, err)
	}
}

// TestInspectCacheFetchTimeoutAndCancellation uses a git shim that stalls
// only real fetch invocations to prove the configured FetchTimeout and the
// parent context both bound the transfer phase, while the probe completes.
func TestInspectCacheFetchTimeoutAndCancellation(t *testing.T) {
	mq, remote, seed, _ := newCacheFixture(t)
	head, _ := publishAndAdvance(t, mq, remote, seed)
	opts := InspectOptions{Repo: inspectTestRepo, FetchTimeout: 2 * time.Second}

	shimDir := t.TempDir()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git: %v", err)
	}
	marker := filepath.Join(shimDir, "fetch-started")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$1" = "-c" ]; do shift 2; done
if [ "$1" = "fetch" ]; then
  echo started > "%s"
  sleep 30
fi
exec "%s" "$@"
`, marker, realGit)
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	t.Run("configured fetch deadline", func(t *testing.T) {
		start := time.Now()
		_, _, err := mq.Inspect(t.Context(), remote, "dev", head, opts)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("deadline not honored, elapsed %s", elapsed)
		}
		if _, serr := os.Stat(marker); serr != nil {
			t.Fatalf("fetch never actually started under the shim: %v", serr)
		}
	})

	t.Run("parent cancellation wins", func(t *testing.T) {
		// Observe this run's own fetch start, then cancel while it stalls.
		if rerr := os.Remove(marker); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			t.Fatalf("clear fetch marker: %v", rerr)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := make(chan struct{})
		go func() {
			defer close(ready)
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					cancel()
					return
				}
				if time.Now().After(deadline) {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		start := time.Now()
		_, _, err := mq.Inspect(ctx, remote, "dev", head, opts)
		<-ready
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("cancellation not honored, elapsed %s", elapsed)
		}
	})
}

// TestInspectCacheResolverErrorFailsClosed proves a resolver error
// propagates instead of silently falling back to the temporary path.
func TestInspectCacheResolverErrorFailsClosed(t *testing.T) {
	mq, remote, seed, _ := newCacheFixture(t)
	head, tip := publishAndAdvance(t, mq, remote, seed)
	mq.OpenInspectionCache = func(context.Context, string, string) (string, error) {
		return "", errors.New("resolver exploded")
	}
	_, _, err := mq.Inspect(t.Context(), remote, "dev", head, InspectOptions{Repo: inspectTestRepo})
	if err == nil || !strings.Contains(err.Error(), "resolver exploded") {
		t.Fatalf("expected resolver error propagation, got %v", err)
	}
	// The compatibility path without options is unaffected.
	gotTip, contains, err := mq.Inspect(t.Context(), remote, "dev", head)
	if err != nil || !contains || gotTip != tip {
		t.Fatalf("compat inspect: tip=%s contains=%v err=%v, want tip=%s contains=true", gotTip, contains, err, tip)
	}
}

// TestInspectCacheEndpointRewriteRejected proves a repo-local url.*.insteadOf
// rewrite inside the cache cannot silently retarget the transfer.
func TestInspectCacheEndpointRewriteRejected(t *testing.T) {
	mq, remote, seed, _ := newCacheFixture(t)
	head, _ := publishAndAdvance(t, mq, remote, seed)

	// A valid cold cache whose repo-local config rewrites the exact remote
	// to an unrelated endpoint.
	cacheDir := filepath.Join(mq.Root, "rewritten-cache.git")
	other := filepath.Join(mq.Root, "other.git")
	sh(t, mq.Root, "init", "--bare", "--quiet", "-b", "dev", "other.git")
	sh(t, mq.Root, "init", "--bare", "--quiet", "rewritten-cache.git")
	sh(t, cacheDir, "config", "core.hooksPath", "/dev/null")
	sh(t, cacheDir, "config", "remote.origin.url", remote)
	sh(t, cacheDir, "config", "url."+other+".insteadOf", remote)
	mq.OpenInspectionCache = func(context.Context, string, string) (string, error) { return cacheDir, nil }

	_, _, err := mq.Inspect(t.Context(), remote, "dev", head, InspectOptions{Repo: inspectTestRepo})
	if err == nil || !strings.Contains(err.Error(), "resolves differently inside") {
		t.Fatalf("expected endpoint mismatch rejection, got %v", err)
	}
	if entries, derr := os.ReadDir(filepath.Join(cacheDir, "refs", "mergequeue")); derr == nil && len(entries) != 0 {
		t.Fatalf("rejected transfer must not create private refs")
	}
}

// TestInspectCacheRejections keeps the fail-closed cases that still belong
// to the adapter: a missing resolver and a non-commit candidate.
func TestInspectCacheRejections(t *testing.T) {
	mq, remote, seed, _ := newCacheFixture(t)
	head, tip := publishAndAdvance(t, mq, remote, seed)
	opts := InspectOptions{Repo: inspectTestRepo}

	t.Run("missing resolver", func(t *testing.T) {
		mq.OpenInspectionCache = nil
		_, _, err := mq.Inspect(t.Context(), remote, "dev", head, opts)
		if err == nil || !strings.Contains(err.Error(), "resolver") {
			t.Fatalf("expected missing resolver failure, got %v", err)
		}
	})

	t.Run("non-commit candidate", func(t *testing.T) {
		cacheDir := filepath.Join(mq.Root, "inspect-cache.git")
		sh(t, mq.Root, "init", "--bare", "--quiet", "inspect-cache.git")
		sh(t, cacheDir, "config", "core.hooksPath", "/dev/null")
		sh(t, cacheDir, "config", "remote.origin.url", remote)
		mq.OpenInspectionCache = func(context.Context, string, string) (string, error) { return cacheDir, nil }
		tree := sh(t, seed, "rev-parse", "dev^{tree}")
		_, _, err := mq.Inspect(t.Context(), remote, "dev", tree, opts)
		if err == nil || !strings.Contains(err.Error(), "not a commit") {
			t.Fatalf("expected non-commit candidate rejection, got %v", err)
		}
	})

	t.Run("temporary compatibility unaffected", func(t *testing.T) {
		mq.OpenInspectionCache = nil
		gotTip, contains, err := mq.Inspect(t.Context(), remote, "dev", head)
		if err != nil || !contains || gotTip != tip {
			t.Fatalf("compat inspect: tip=%s contains=%v err=%v, want tip=%s contains=true", gotTip, contains, err, tip)
		}
	})
}
