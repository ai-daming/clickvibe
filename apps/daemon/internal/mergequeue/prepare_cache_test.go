package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	path := strings.TrimSpace(sh(t, dir, "rev-parse", "--git-path", "objects/info/alternates"))
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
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

// TestPrepareWithoutUsableCacheDownloadsEverything proves the cache is an
// optimization only. Without a resolver, when the resolver fails, when the
// cache stands for another remote, and when its object format differs, the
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
			if shape, want := candidateShape(t, cand), candidateShape(t, full); shape != want {
				t.Fatalf("candidate differs from a fully downloaded one:\n got %s\nwant %s", shape, want)
			}
			if got, want := ownObjectCount(t, cand.Dir), ownObjectCount(t, full.Dir); got != want {
				t.Fatalf("temporary repository stores %d objects itself, want the full %d", got, want)
			}
		})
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
