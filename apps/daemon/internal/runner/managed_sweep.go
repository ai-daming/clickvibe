package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

var goCacheObjectName = regexp.MustCompile(`^[0-9a-f]{64}-[ad]$`)

// SweepAgentStorage reports errors entry by entry. inactive runs only for
// stale issue directories, with the launch lock held, and must use local state.
func (w *Worktrees) SweepAgentStorage(ctx context.Context, tempCutoff, cacheCutoff time.Time,
	inactive func(context.Context, string, int) (bool, error), report func(error),
) {
	w.sweepAgentStorage(ctx, tempCutoff, cacheCutoff, inactive, report, (*os.Root).RemoveAll)
}

func (w *Worktrees) sweepAgentStorage(ctx context.Context, tempCutoff, cacheCutoff time.Time,
	inactive func(context.Context, string, int) (bool, error), report func(error), removeTemp func(*os.Root, string) error,
) {
	if w.StateDir == "" || ctx.Err() != nil {
		return
	}
	reportFailure := func(err error) {
		if err != nil && ctx.Err() == nil {
			report(err)
		}
	}
	state, err := openManagedState(w.StateDir, w.Proxy)
	if err != nil {
		reportFailure(err)
		return
	}
	defer state.Close()
	if inactive != nil {
		reportFailure(w.sweepAgentTemp(ctx, state, tempCutoff, inactive, reportFailure, removeTemp))
	}
	if ctx.Err() == nil {
		reportFailure(w.trimGoCache(ctx, state, cacheCutoff, reportFailure))
	}
}

func (w *Worktrees) sweepAgentTemp(ctx context.Context, state *os.Root, cutoff time.Time,
	inactive func(context.Context, string, int) (bool, error), report func(error), remove func(*os.Root, string) error,
) error {
	temp, err := openManagedDir(state, agentTempRoot, false, w.Proxy)
	if err != nil || temp == nil {
		return err
	}
	defer temp.Close()
	return visitManagedEntries(ctx, temp, w.Proxy, func(entry fs.DirEntry) error {
		key := entry.Name()
		repo, ok := managedRepoFromKey(key)
		if !ok || !entry.IsDir() {
			return nil
		}
		dir, err := openManagedDir(temp, key, false, w.Proxy)
		if err != nil || dir == nil {
			return err
		}
		defer dir.Close()
		return visitManagedEntries(ctx, dir, w.Proxy, func(entry fs.DirEntry) error {
			suffix, issue := strings.CutPrefix(entry.Name(), "issue-")
			number, valid := managedIssueNumber(suffix)
			if !issue || !valid || !entry.IsDir() {
				return nil
			}
			_, err := w.cleanupStaleIssueTemp(ctx, state, key, number, cutoff, func(ctx context.Context) (bool, error) {
				ok, err := inactive(ctx, repo.Repo, number)
				if err != nil {
					return false, managedPathError(w.Proxy, "check ownership of managed agent temp", filepath.Join(dir.Name(), entry.Name()), err)
				}
				return ok, nil
			}, remove)
			return err
		}, report)
	}, report)
}

// The Go disk cache stores lowercase hash names in shards matching the first
// byte. As with Go's own trim, its approximate last-use mtime is the signal.
func (w *Worktrees) trimGoCache(ctx context.Context, state *os.Root, cutoff time.Time, report func(error)) error {
	cache, err := openManagedDir(state, agentCacheRoot, false, w.Proxy)
	if err != nil || cache == nil {
		return err
	}
	defer cache.Close()
	build, err := openManagedDir(cache, goBuildCacheName, false, w.Proxy)
	if err != nil || build == nil {
		return err
	}
	defer build.Close()
	for i := 0; i < 256 && ctx.Err() == nil; i++ {
		report(w.trimGoCacheShard(ctx, build, fmt.Sprintf("%02x", i), cutoff, report))
	}
	return nil
}

func (w *Worktrees) trimGoCacheShard(ctx context.Context, build *os.Root, shard string, cutoff time.Time, report func(error)) error {
	dir, err := openManagedDir(build, shard, false, w.Proxy)
	if err != nil || dir == nil {
		return err
	}
	defer dir.Close()
	return visitManagedEntries(ctx, dir, w.Proxy, func(entry fs.DirEntry) error {
		name := entry.Name()
		if !strings.HasPrefix(name, shard) || !goCacheObjectName.MatchString(name) {
			return nil
		}
		info, err := dir.Lstat(name)
		if err != nil {
			return w.cacheEntryError(dir, name, "inspect Go cache object", err)
		}
		if !info.ModTime().Before(cutoff) {
			return nil
		}
		switch {
		case info.Mode().IsRegular():
			_, err := w.removeOldCacheFile(dir, name, info, cutoff)
			return err
		case info.IsDir() && strings.HasSuffix(name, "-d"):
			return w.trimGoCacheExecutable(dir, name, info, cutoff)
		default:
			return nil
		}
	}, report)
}

func (w *Worktrees) trimGoCacheExecutable(shard *os.Root, name string, before fs.FileInfo, cutoff time.Time) error {
	dir, err := openManagedDir(shard, name, false, w.Proxy)
	if err != nil || dir == nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil {
		return w.cacheEntryError(shard, name, "inspect Go cache executable object", err)
	}
	if !os.SameFile(before, opened) {
		return nil
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return w.cacheEntryError(dir, ".", "list Go cache executable object", err)
	}
	// Go's cache reader expects exactly one executable. Leave other
	// layouts alone and never recursively delete cache directories.
	if len(entries) != 1 {
		return nil
	}
	payload := entries[0].Name()
	info, err := dir.Lstat(payload)
	if err != nil {
		return w.cacheEntryError(dir, payload, "inspect Go cache executable", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil
	}
	current, err := shard.Lstat(name)
	if err != nil {
		return w.cacheEntryError(shard, name, "recheck Go cache executable object", err)
	}
	if !os.SameFile(before, current) || !current.ModTime().Before(cutoff) {
		return nil
	}
	removed, err := w.removeOldCacheFile(dir, payload, info, cutoff)
	if err != nil || !removed {
		return err
	}
	current, err = shard.Lstat(name)
	if err != nil {
		return w.cacheEntryError(shard, name, "recheck Go cache executable object", err)
	}
	if !os.SameFile(before, current) {
		return nil
	}
	// Remove only an empty directory. A concurrently added or refreshed
	// payload is left alone.
	return w.cacheEntryError(shard, name, "remove Go cache executable object", shard.Remove(name))
}

func (w *Worktrees) removeOldCacheFile(dir *os.Root, name string, before fs.FileInfo, cutoff time.Time) (bool, error) {
	current, err := dir.Lstat(name)
	if err != nil {
		return false, w.cacheEntryError(dir, name, "recheck Go cache file", err)
	}
	if !os.SameFile(before, current) || !current.Mode().IsRegular() || !current.ModTime().Before(cutoff) {
		return false, nil
	}
	err = dir.Remove(name)
	return err == nil, w.cacheEntryError(dir, name, "remove Go cache file", err)
}

func (w *Worktrees) cacheEntryError(dir *os.Root, name, action string, err error) error {
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return managedPathError(w.Proxy, action, filepath.Join(dir.Name(), name), err)
}

func visitManagedEntries(ctx context.Context, dir *os.Root, proxy config.Proxy, visit func(fs.DirEntry) error, report func(error)) error {
	entries, err := fs.ReadDir(dir.FS(), ".")
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		if err := visit(entry); err != nil {
			report(err)
		}
	}
	if err != nil {
		return managedPathError(proxy, "list managed directory", dir.Name(), err)
	}
	return nil
}
