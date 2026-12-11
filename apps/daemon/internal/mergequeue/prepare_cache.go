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
// touching them. At most this many refs are brought over.
const (
	prepareSeedPrefix = "refs/mergequeue/seed/"
	prepareSeedLimit  = 1024
)

// lendCache lets a fresh temporary repository borrow the objects of the
// repository's bare cache and start from the refs that cache already holds,
// so the bulk fetch that follows makes the remote send only what is missing.
// The cache is read, never written. Any doubt about the cache (none
// configured, another remote, another object format) leaves the temporary
// repository exactly as it was, and the fetch downloads everything as before.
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

	// The exact remote must resolve identically from inside the cache, so a
	// repo-local URL rewrite cannot make the cache stand in for another
	// remote's history. ls-remote --get-url is a local lookup.
	outside, err := g.git(ctx, "", "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return fail(err, "resolve remote URL")
	}
	inside, err := g.git(ctx, cacheDir, "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return fail(err, "resolve remote URL in cache")
	}
	if strings.TrimSpace(outside) != strings.TrimSpace(inside) {
		return errors.New("mergequeue: remote resolves differently inside the cache")
	}

	// Every commit the cache holds a ref for is a place the negotiation with
	// the remote can start from. Only commits qualify.
	refs, err := g.git(ctx, cacheDir, "for-each-ref",
		"--format=%(objectname) %(objecttype) %(refname)")
	if err != nil {
		return fail(err, "list cache refs")
	}
	var seeds []string
	for _, line := range strings.Split(strings.TrimSpace(refs), "\n") {
		if len(seeds) == prepareSeedLimit {
			break
		}
		oid, rest, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		kind, name, ok := strings.Cut(rest, " ")
		if !ok || kind != "commit" || !validOID(oid) || !strings.HasPrefix(name, "refs/") {
			continue
		}
		// The name stays recognizable, inside a prefix of its own.
		seeds = append(seeds, "create "+prepareSeedPrefix+strings.TrimPrefix(name, "refs/")+" "+oid+"\n")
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
	if len(seeds) > 0 {
		cmd := g.command(ctx, dir, "git", "update-ref", "--stdin")
		cmd.Stdin = strings.NewReader(strings.Join(seeds, ""))
		if _, _, err := g.runGit(ctx, cmd, "update-ref"); err != nil {
			os.Remove(alternates)
			return fail(err, "seed temp repo from cache")
		}
	}
	return nil
}
