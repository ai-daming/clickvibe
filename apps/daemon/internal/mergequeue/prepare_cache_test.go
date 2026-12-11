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

// ownObjectCount counts the objects a repository stores itself. Objects that
// only an alternate holds are not counted, so the number tells a full
// download apart from the delta of one.
func ownObjectCount(t *testing.T, dir string) int {
	t.Helper()
	total := 0
	for _, line := range strings.Split(sh(t, dir, "count-objects", "-v"), "\n") {
		var n int
		if _, err := fmt.Sscanf(line, "count: %d", &n); err == nil {
			total += n
		}
		if _, err := fmt.Sscanf(line, "in-pack: %d", &n); err == nil {
			total += n
		}
	}
	return total
}

// growBase adds commits to dev so that its history is large enough for a
// full download to be told apart from a small delta.
func growBase(t *testing.T, seed string, commits int) {
	t.Helper()
	sh(t, seed, "checkout", "-q", "-B", "dev", "origin/dev")
	for i := 0; i < commits; i++ {
		name := fmt.Sprintf("file-%03d.txt", i)
		if err := os.WriteFile(filepath.Join(seed, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sh(t, seed, "add", ".")
		sh(t, seed, "commit", "-qm", "commit "+name)
	}
	sh(t, seed, "push", "-q", "origin", "dev")
}

// candidateShape is what makes two candidates the same merge: the tree they
// produce and the parents of their head. The head commits themselves differ
// by timestamp between two preparations.
func candidateShape(t *testing.T, cand *Candidate) string {
	t.Helper()
	return sh(t, cand.Dir, "rev-parse", "HEAD^{tree}") + " " +
		strings.Join(strings.Fields(sh(t, cand.Dir, "log", "-1", "--format=%P", "HEAD")), " ")
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// alternatesOf reads the alternate object stores of a repository, or "" when
// it borrows nothing.
func alternatesOf(t *testing.T, dir string) string {
	t.Helper()
	// A candidate is a repository of its own, so its object store is
	// .git/objects and no git invocation is needed: a shim that fails the
	// lookup must not fail this assertion too. Any other layout asks git.
	path := filepath.Join(dir, ".git", "objects", "info", "alternates")
	if info, err := os.Stat(filepath.Join(dir, ".git")); err != nil || !info.IsDir() {
		path = strings.TrimSpace(sh(t, dir, "rev-parse", "--git-path", "objects/info/alternates"))
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
	}
	out, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestPrepareBorrowsCacheObjects proves a candidate prepared for a
// repository with a bare cache downloads only what that cache lacks, and is
// built exactly like a candidate downloaded in full. The cache is read, never
// written.
func TestPrepareBorrowsCacheObjects(t *testing.T) {
	mq, remote, seed, cacheDir := newCacheFixture(t)
	growBase(t, seed, 30)
	base := sh(t, seed, "rev-parse", "origin/dev")
	headA := pushChange(t, seed, "task-a", "a.txt")
	// The queue inspects the target before it prepares a candidate, and
	// that read has already brought the base branch into the cache.
	if _, contains, err := mq.Inspect(t.Context(), remote, "dev", headA, InspectOptions{Repo: inspectTestRepo}); err != nil || contains {
		t.Fatalf("inspect before prepare: contains=%v err=%v", contains, err)
	}
	refsBefore := sh(t, cacheDir, "for-each-ref")
	cacheObjectsBefore := ownObjectCount(t, cacheDir)
	changes := []GitChange{{Ref: "refs/heads/task-a", Head: headA}}

	full, err := mq.Prepare(t.Context(), remote, "dev", "", changes)
	if err != nil {
		t.Fatalf("prepare without the cache: %v", err)
	}
	defer full.Close()
	borrowed, err := mq.Prepare(t.Context(), remote, "dev", "", changes, PrepareOptions{Repo: inspectTestRepo})
	if err != nil {
		t.Fatalf("prepare with the cache: %v", err)
	}
	defer borrowed.Close()

	if borrowed.Base != base || full.Base != base {
		t.Fatalf("candidate base = %s and %s, want %s", borrowed.Base, full.Base, base)
	}
	if shape, want := candidateShape(t, borrowed), candidateShape(t, full); shape != want {
		t.Fatalf("candidate built from the cache differs from a fully downloaded one:\n got %s\nwant %s", shape, want)
	}
	if err := mq.Check(t.Context(), borrowed, "true"); err != nil {
		t.Fatalf("check in the candidate built from the cache: %v", err)
	}
	if alts := alternatesOf(t, borrowed.Dir); alts != filepath.Join(cacheDir, "objects") {
		t.Fatalf("alternates = %q; want the cache's object directory %q", alts, filepath.Join(cacheDir, "objects"))
	}
	if stray := filepath.Join(borrowed.Dir, "objects"); dirExists(stray) {
		t.Fatalf("the worktree holds a stray %s directory", stray)
	}
	if dirty := sh(t, borrowed.Dir, "status", "--porcelain", "--untracked-files=all"); strings.TrimSpace(dirty) != "" {
		t.Fatalf("candidate built from the cache is not clean: %q", dirty)
	}
	stored, fullCount := ownObjectCount(t, borrowed.Dir), ownObjectCount(t, full.Dir)
	if limit := fullCount / 4; stored > limit {
		t.Fatalf("candidate built from the cache stores %d objects itself, want at most %d; a full download stores %d", stored, limit, fullCount)
	}
	if refsAfter := sh(t, cacheDir, "for-each-ref"); refsAfter != refsBefore {
		t.Fatalf("the cache's refs changed while a candidate was prepared:\nbefore %s\nafter  %s", refsBefore, refsAfter)
	}
	if got := ownObjectCount(t, cacheDir); got != cacheObjectsBefore {
		t.Fatalf("the cache went from %d to %d objects; preparing a candidate must not write to it", cacheObjectsBefore, got)
	}
}

// primeCache brings the target branch into the repository's cache, the way
// the queue's own inspection does before it prepares a candidate, so the
// cache has something to lend.
func primeCache(t *testing.T, mq *Git, remote, head string) {
	t.Helper()
	if _, _, err := mq.Inspect(t.Context(), remote, "dev", head, InspectOptions{Repo: inspectTestRepo}); err != nil {
		t.Fatalf("inspect into the cache: %v", err)
	}
}

// gitShim puts a fake git first on the PATH. It runs the shell snippet for
// the invocation that matches failCase — the snippet exits nonzero — and
// delegates every other invocation to the real git. The queue runs every
// git with a leading -c gc.auto=0, so a failCase matches the tail of the
// invocation.
func gitShim(t *testing.T, failCase string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("REAL_GIT", real)
	// The real git keeps the rest of the PATH: on macOS /usr/bin/git is a
	// dispatcher that needs it to reach the developer tools.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\ncase \"$*\" in\n" + failCase + "\nesac\nexec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

// TestPrepareWithoutUsableCacheDownloadsEverything proves the cache is an
// optimization only, and that giving it up leaves no trace. Without a
// resolver, when the resolver fails or outlives its own budget, when the
// cache stands for another remote, when its object format differs, when it
// holds no commit yet, and when any step of the borrowing fails, the
// candidate is still prepared by a full download and the temporary
// repository borrows nothing.
func TestPrepareWithoutUsableCacheDownloadsEverything(t *testing.T) {
	headA := ""
	changes := func() []GitChange { return []GitChange{{Ref: "refs/heads/task-a", Head: headA}} }
	for name, arrange := range map[string]func(t *testing.T, mq *Git, remote, cacheDir string){
		"no resolver": func(t *testing.T, mq *Git, _, _ string) {
			mq.OpenInspectionCache = nil
		},
		"resolver fails": func(t *testing.T, mq *Git, _, _ string) {
			mq.OpenInspectionCache = func(context.Context, string, string) (string, error) {
				return "", errors.New("fixture: cache unavailable")
			}
		},
		"resolver outlives its budget": func(t *testing.T, mq *Git, _, _ string) {
			// A base fetch holds the repository lock the resolver waits on.
			// The wait has a budget of its own and never delays the fetch.
			mq.lendCacheTimeout = 20 * time.Millisecond
			mq.OpenInspectionCache = func(ctx context.Context, _, _ string) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			}
		},
		"cache stands for another remote": func(t *testing.T, mq *Git, remote, cacheDir string) {
			if _, err := mq.OpenInspectionCache(t.Context(), inspectTestRepo, remote); err != nil {
				t.Fatalf("create the cache: %v", err)
			}
			other := filepath.Join(mq.Root, "another.git")
			sh(t, mq.Root, "init", "--bare", "--quiet", "another.git")
			sh(t, cacheDir, "config", "url."+other+".insteadOf", remote)
		},
		"cache uses another object format": func(t *testing.T, mq *Git, remote, _ string) {
			shaDir := filepath.Join(mq.Root, "sha256-cache.git")
			sh(t, mq.Root, "init", "--bare", "--quiet", "--object-format=sha256", "sha256-cache.git")
			sh(t, shaDir, "config", "remote.origin.url", remote)
			mq.OpenInspectionCache = func(context.Context, string, string) (string, error) {
				return shaDir, nil
			}
		},
		"cache holds no commit yet": func(t *testing.T, mq *Git, remote, _ string) {
			// The resolver creates an empty cache where none exists yet.
			if _, err := mq.OpenInspectionCache(t.Context(), inspectTestRepo, remote); err != nil {
				t.Fatalf("create the cache: %v", err)
			}
		},
		"listing the cache refs fails": func(t *testing.T, mq *Git, remote, _ string) {
			primeCache(t, mq, remote, headA)
			gitShim(t, `*"for-each-ref --format=%(objectname) %(objecttype) %(refname)") echo 'cache unreadable' >&2 ; exit 128 ;;`)
		},
		"locating the temp repo object store fails": func(t *testing.T, mq *Git, remote, _ string) {
			primeCache(t, mq, remote, headA)
			gitShim(t, `*"rev-parse --git-path objects/info/alternates") echo 'no object store' >&2 ; exit 128 ;;`)
		},
		"seeding the temp repo fails": func(t *testing.T, mq *Git, remote, _ string) {
			primeCache(t, mq, remote, headA)
			gitShim(t, `"update-ref --stdin") while IFS= read -r line ; do case "$line" in *refs/mergequeue/seed/*) echo 'seed refused' >&2 ; exit 128 ;; esac ; done ; echo 'unexpected update-ref' >&2 ; exit 128 ;;`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mq, remote, seed, cacheDir := newCacheFixture(t)
			growBase(t, seed, 12)
			headA = pushChange(t, seed, "task-a", "a.txt")
			full, err := mq.Prepare(t.Context(), remote, "dev", "", changes())
			if err != nil {
				t.Fatalf("prepare without the cache: %v", err)
			}
			defer full.Close()

			arrange(t, mq, remote, cacheDir)
			cand, err := mq.Prepare(t.Context(), remote, "dev", "", changes(), PrepareOptions{Repo: inspectTestRepo})
			if err != nil {
				t.Fatalf("prepare with an unusable cache: %v", err)
			}
			defer cand.Close()
			if alts := alternatesOf(t, cand.Dir); alts != "" {
				t.Fatalf("the temporary repository borrows objects from an unusable cache: %q", alts)
			}
			if seeds := sh(t, cand.Dir, "for-each-ref", "--format=%(refname)", prepareSeedPrefix); strings.TrimSpace(seeds) != "" {
				t.Fatalf("a refused borrowing left seeds behind:\n%s", seeds)
			}
			if shape, want := candidateShape(t, cand), candidateShape(t, full); shape != want {
				t.Fatalf("candidate differs from a fully downloaded one:\n got %s\nwant %s", shape, want)
			}
			if got, want := ownObjectCount(t, cand.Dir), ownObjectCount(t, full.Dir); got != want {
				t.Fatalf("temporary repository stores %d objects itself, want the full %d", got, want)
			}
		})
	}
}

// shIn runs Git in dir with the given standard input and fails the test on
// a nonzero exit.
func shIn(t *testing.T, dir, input string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// hasRef reports whether the repository in dir holds the ref.
func hasRef(t *testing.T, dir, ref string) bool {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", ref)
	cmd.Dir = dir
	return cmd.Run() == nil
}

// TestPrepareKeepsTheQueueRefsPastTheSeedLimit proves the refs the queue
// keeps for each target survive the seed limit. A cache gains a task ref
// for every issue it serves, and in refname order refs/heads/ sorts before
// refs/mergequeue/, so without a preference the first thousand refs would
// crowd out the exact tip the candidate is built on.
func TestPrepareKeepsTheQueueRefsPastTheSeedLimit(t *testing.T) {
	mq, remote, seed, cacheDir := newCacheFixture(t)
	growBase(t, seed, 4)
	headA := pushChange(t, seed, "task-a", "a.txt")
	if _, contains, err := mq.Inspect(t.Context(), remote, "dev", headA, InspectOptions{Repo: inspectTestRepo}); err != nil || contains {
		t.Fatalf("inspect before prepare: contains=%v err=%v", contains, err)
	}
	var crowd strings.Builder
	for i := 0; i <= prepareSeedLimit; i++ {
		fmt.Fprintf(&crowd, "create refs/heads/task-%04d %s\n", i, sh(t, seed, "rev-parse", "origin/dev"))
	}
	shIn(t, cacheDir, crowd.String(), "update-ref", "--stdin")
	queueRef := inspectRefPrefix + inspectTargetHash(remote, "refs/heads/dev")
	refsBefore := sh(t, cacheDir, "for-each-ref", "--format=%(refname)")

	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}},
		PrepareOptions{Repo: inspectTestRepo})
	if err != nil {
		t.Fatalf("prepare with a crowded cache: %v", err)
	}
	defer cand.Close()

	if seed := prepareSeedPrefix + strings.TrimPrefix(queueRef, "refs/"); !hasRef(t, cand.Dir, seed) {
		t.Fatalf("the queue's ref for the target was not seeded as %s", seed)
	}
	if alts := alternatesOf(t, cand.Dir); alts != filepath.Join(cacheDir, "objects") {
		t.Fatalf("alternates = %q; want the cache's object directory %q", alts, filepath.Join(cacheDir, "objects"))
	}
	if seeded := strings.Fields(sh(t, cand.Dir, "for-each-ref", "--format=%(refname)", prepareSeedPrefix)); len(seeded) != prepareSeedLimit {
		t.Fatalf("%d refs seeded, want exactly the limit %d", len(seeded), prepareSeedLimit)
	}
	if refsAfter := sh(t, cacheDir, "for-each-ref", "--format=%(refname)"); refsAfter != refsBefore {
		t.Fatalf("the cache's refs changed while a candidate was prepared")
	}
}

// TestMergeQueuePrepareForwardsRepoIdentity proves the queue names the
// repository when it prepares a candidate, the way it already does when it
// inspects the target, so the Git layer can find that repository's cache.
func TestMergeQueuePrepareForwardsRepoIdentity(t *testing.T) {
	q, git, _ := testQueue(t)
	req := testRequest(0)
	req.Repo = "ai-daming/clickvibe"
	insertQueueRequests(t, q, 1)
	if _, err := q.Submit(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if git.lastPrepareOpts != (PrepareOptions{Repo: req.Repo}) {
		t.Fatalf("prepare options not forwarded: %+v", git.lastPrepareOpts)
	}
}
