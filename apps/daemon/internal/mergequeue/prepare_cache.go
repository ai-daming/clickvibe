// Cache support for Prepare. The daemon-owned resolver (Git.OpenInspectionCache)
// owns cache creation and validation; this file lets a fresh candidate
// repository read that cache so the remote sends only what the cache lacks.
// The cache is never written from here.

package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PrepareOptions tunes one Prepare call. The zero value keeps the behavior of
// an isolated temporary repository that downloads everything it needs.
type PrepareOptions struct {
	// Repo identifies the configured repository whose bare cache may lend its
	// objects to the temporary repository. Empty keeps the full download.
	Repo string
}

// prepareSeedPrefix holds, inside the temporary repository, the refs the
// cache already has. It sits beside the slots of the bulk fetch without
// touching them. At most prepareSeedLimit refs are brought over, the
// queue's own first and the rest in the remaining room.
const (
	prepareSeedPrefix = "refs/mergequeue/seed/"
	prepareSeedLimit  = 1024
)

// defaultLendCacheTimeout bounds the whole attempt to borrow the cache. It
// is a budget of its own, taken from the candidate's budget: resolving the
// cache waits on the repository lock, which a base fetch holds for as long
// as it runs, and that wait must not shorten the fetch that follows.
const defaultLendCacheTimeout = 30 * time.Second

// lendCache lets a fresh temporary repository borrow the objects of the
// repository's bare cache and start from the refs that cache already holds,
// so the bulk fetch that follows makes the remote send only what is missing.
// The cache is never written from here. Any doubt about the cache — none
// configured, another remote, another object format, a cache without a
// commit, a failed step — leaves the temporary repository exactly as it
// was, and the fetch downloads everything as before.
//
// Corrupt objects in the cache are not looked for. Every object a candidate
// takes from it is read again by the fetch, the checkout and the merge, so
// a missing one fails the preparation and never reaches publication; a
// connectivity walk per candidate would buy nothing that preparation does
// not already prove.
func (g Git) lendCache(ctx context.Context, repo, remote, dir string) error {
	if g.OpenInspectionCache == nil {
		return errors.New("mergequeue: no inspection cache resolver is configured")
	}
	cacheDir, err := g.OpenInspectionCache(ctx, repo, remote)
	if err != nil {
		return fmt.Errorf("mergequeue: resolve cache for candidate preparation: %w", err)
	}

	// A cache in another object format cannot supply a single object.
	cacheFormat, err := g.git(ctx, cacheDir, "rev-parse", "--show-object-format")
	if err != nil {
		return fail(err, "read cache object format")
	}
	dirFormat, err := g.git(ctx, dir, "rev-parse", "--show-object-format")
	if err != nil {
		return fail(err, "read temp repo object format")
	}
	if strings.TrimSpace(cacheFormat) != strings.TrimSpace(dirFormat) {
		return errors.New("mergequeue: cache object format differs from the temp repository")
	}

	// The fetch runs inside the temporary repository, so the remote must
	// resolve to the same URL there and inside the cache: a repo-local URL
	// rewrite must not make the cache stand in for another remote's history.
	// ls-remote --get-url is a local lookup.
	here, err := g.git(ctx, dir, "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return fail(err, "resolve remote URL")
	}
	inside, err := g.git(ctx, cacheDir, "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return fail(err, "resolve remote URL in cache")
	}
	if strings.TrimSpace(here) != strings.TrimSpace(inside) {
		return errors.New("mergequeue: remote resolves differently inside the cache")
	}

	// Every commit the cache holds a ref for is a place the negotiation with
	// the remote can start from. Only commits qualify. The queue's own refs
	// come first: each is exactly the tip of a target branch, the commit a
	// candidate is built on, while the cache gains a task ref for every
	// issue it ever served.
	refs, err := g.git(ctx, cacheDir, "for-each-ref",
		"--format=%(objectname) %(objecttype) %(refname)")
	if err != nil {
		return fail(err, "list cache refs")
	}
	var preferred, others []string
	for _, line := range strings.Split(strings.TrimSpace(refs), "\n") {
		oid, kind, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		kind, name, ok := strings.Cut(kind, " ")
		if !ok || kind != "commit" || !validOID(oid) || !strings.HasPrefix(name, "refs/") {
			continue
		}
		// The name stays recognizable, inside a prefix of its own.
		seed := "create " + prepareSeedPrefix + strings.TrimPrefix(name, "refs/") + " " + oid + "\n"
		if strings.HasPrefix(name, inspectRefPrefix) {
			preferred = append(preferred, seed)
		} else {
			others = append(others, seed)
		}
	}
	preferred = preferred[:min(len(preferred), prepareSeedLimit)]
	room := prepareSeedLimit - len(preferred)
	seeds := append(preferred, others[:min(len(others), room)]...)
	// A cache without a single commit has nothing to lend.
	if len(seeds) == 0 {
		return errors.New("mergequeue: the cache holds no commit to start from")
	}

	objects, err := filepath.Abs(filepath.Join(cacheDir, "objects"))
	if err != nil {
		return fmt.Errorf("mergequeue: locate cache objects: %w", err)
	}
	// The candidate directory is a worktree; its object store lives in its
	// own Git directory, so Git is asked where that is.
	alternates, err := g.git(ctx, dir, "rev-parse", "--git-path", "objects/info/alternates")
	if err != nil {
		return fail(err, "locate temp repo object store")
	}
	alternates = strings.TrimSpace(alternates)
	if !filepath.IsAbs(alternates) {
		alternates = filepath.Join(dir, alternates)
	}
	if err := os.MkdirAll(filepath.Dir(alternates), 0o700); err != nil {
		return fmt.Errorf("mergequeue: prepare alternates: %w", err)
	}
	if err := os.WriteFile(alternates, []byte(objects+"\n"), 0o600); err != nil {
		return fmt.Errorf("mergequeue: write alternates: %w", err)
	}

	// With the objects shared, naming the refs moves none: each command only
	// records a commit that is already visible through the alternate. A
	// fetch could not do this, because a repository without refs has nothing
	// to negotiate with and would take a copy of the whole history. Should
	// this fail, the repository goes back to borrowing nothing, so what
	// follows is the ordinary full download.
	cmd := g.command(ctx, dir, "git", "update-ref", "--stdin")
	cmd.Stdin = strings.NewReader(strings.Join(seeds, ""))
	if _, _, err := g.runGit(ctx, cmd, "update-ref"); err != nil {
		os.Remove(alternates)
		return fail(err, "seed temp repo from cache")
	}
	return nil
}
