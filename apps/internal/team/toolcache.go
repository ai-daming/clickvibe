package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// toolCacheEnv resolves the tool cache environment additions for one member
// (Go modules, npm, pip, Playwright browsers, pnpm, Yarn, Gradle, Maven).
// Any variable already set in the host environment is skipped untouched so
// user-owned caches are never overwritten, adopted, or cleaned up. When the
// run carries a managed cache path from the Runner and the sibling shared
// tool cache passes validation, ownership and lease checks, every
// non-inherited variable points at that shared root. Any failure — bad path,
// overlap with repo or team dir, foreign/unmarked directory, symlink, lease
// contention or unwritable subdir — records one bounded redacted note per
// team and falls back safely to task-private paths under tmp.
func (t *team) toolCacheEnv(tmp string) []string {
	root := t.resolveSharedToolCache()
	fallback := root == ""
	if fallback {
		root = tmp
	}
	var env []string
	var created map[string]bool
	if !fallback {
		created = map[string]bool{}
	}
	// Identity-scoped tool homes (Gradle, Maven user homes) mix init
	// scripts, tool configuration, credentials and session state into the
	// same tree as their downloads: they never enter the shared root, so
	// one member's writes can never change another member's execution or
	// review result (#1015). Only regenerable downloads are shared.
	for _, spec := range gocache.SharedToolCacheSpecs() {
		if os.Getenv(spec.Env) != "" {
			continue // inherited user cache: leave untouched
		}
		target := filepath.Join(root, spec.Subdir)
		if !fallback && !created[spec.Subdir] {
			if err := ensureToolSubdir(root, spec.Subdir); err != nil {
				t.failToolCache(root, err)
				return privateToolCacheEnv(tmp)
			}
			created[spec.Subdir] = true
		}
		env = append(env, spec.Env+"="+target)
	}
	// Identity-scoped tool homes always stay under the member's private
	// temporary directory, shared root or not.
	for _, spec := range gocache.ToolCacheSpecs {
		if spec.Shared || os.Getenv(spec.Env) != "" {
			continue
		}
		env = append(env, spec.Env+"="+filepath.Join(tmp, spec.Subdir))
	}
	if base := os.Getenv("MAVEN_OPTS"); mavenRepoFromOpts(base) == "" {
		repoDir := filepath.Join(root, gocache.MavenRepoSubdir)
		if !fallback {
			if err := ensureToolSubdir(root, gocache.MavenRepoSubdir); err != nil {
				t.failToolCache(root, err)
				return privateToolCacheEnv(tmp)
			}
		}
		maven := "-Dmaven.repo.local=" + repoDir
		if base != "" {
			maven = base + " " + maven
		}
		env = append(env, "MAVEN_OPTS="+maven)
	}
	return env
}

// privateToolCacheEnv builds task-private cache variables under tmp for
// all non-inherited tool cache entries.
func privateToolCacheEnv(tmp string) []string {
	var env []string
	for _, spec := range gocache.ToolCacheSpecs {
		if os.Getenv(spec.Env) != "" {
			continue
		}
		env = append(env, spec.Env+"="+filepath.Join(tmp, spec.Subdir))
	}
	if base := os.Getenv("MAVEN_OPTS"); mavenRepoFromOpts(base) == "" {
		maven := "-Dmaven.repo.local=" + filepath.Join(tmp, gocache.MavenRepoSubdir)
		if base != "" {
			maven = base + " " + maven
		}
		env = append(env, "MAVEN_OPTS="+maven)
	}
	return env
}

// resolveSharedToolCache ensures and leases the managed shared tool cache
// once per team, returning "" when no managed cache is configured or when
// validation, ownership, or lease acquisition failed.
func (t *team) resolveSharedToolCache() string {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	if t.cachePath == "" || t.toolCacheIssue != "" {
		return ""
	}
	layout := gocache.ToolsLayout(t.cachePath)
	real, err := expectedSandboxPath(layout.Path)
	if err != nil {
		t.recordToolCacheIssueLocked(layout.Path, err)
		return ""
	}
	if t.overlapsWorkspace(real) {
		t.recordToolCacheIssueLocked(layout.Path, fmt.Errorf("tool cache %s overlaps the repo or team directory", layout.Path))
		return ""
	}
	if err := layout.Ensure(); err != nil {
		t.recordToolCacheIssueLocked(layout.Path, err)
		return ""
	}
	if t.toolCacheLease == nil {
		lease, lerr := layout.SharedLease()
		if lerr != nil {
			t.recordToolCacheIssueLocked(layout.Path, lerr)
			return ""
		}
		t.toolCacheLease = lease
	}
	return layout.Path
}

func (t *team) failToolCache(root string, err error) {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	if t.toolCacheLease != nil {
		t.toolCacheLease.Close()
		t.toolCacheLease = nil
	}
	t.recordToolCacheIssueLocked(root, err)
}

func (t *team) recordToolCacheIssueLocked(root string, err error) {
	if t.toolCacheIssue != "" {
		return
	}
	msg := err.Error()
	if root != "" {
		msg = strings.ReplaceAll(msg, root, "[tool-cache]")
	}
	if t.cachePath != "" {
		msg = strings.ReplaceAll(msg, t.cachePath, "[go-build-cache]")
	}
	reason := protocol.Diagnostic(oneLine(msg))
	t.toolCacheIssue = reason
	if t.sink != nil {
		_ = t.logf(context.Background(), "system", "system", "note", "lead",
			"managed shared tool cache unavailable, using task-private caches: "+reason)
	}
}

// ensureToolSubdir creates subdir inside the already-validated, owned, and
// leased managed tool cache root and rejects any symlink or non-directory
// along the path.
func ensureToolSubdir(root, subdir string) error {
	clean := filepath.Clean(subdir)
	if !filepath.IsLocal(clean) || clean == "." {
		return fmt.Errorf("invalid tool cache subdir %q", subdir)
	}
	cur := root
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0o700); err != nil && !os.IsExist(err) {
				return fmt.Errorf("create tool cache %s: %w", cur, err)
			}
			fi, err = os.Lstat(cur)
		}
		if err != nil {
			return fmt.Errorf("stat tool cache %s: %w", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("tool cache %s is not a real directory", cur)
		}
	}
	if _, err := normalizeSandboxDir(cur); err != nil {
		return fmt.Errorf("tool cache %s: %w", cur, err)
	}
	return nil
}

// isToolCacheEnvKey reports whether k is one of the managed tool cache path
// environment variables whose value should be writable inside the sandbox.
func isToolCacheEnvKey(k string) bool {
	for _, spec := range gocache.ToolCacheSpecs {
		if spec.Env == k {
			return true
		}
	}
	return false
}

// mavenRepoFromOpts extracts the path from a -Dmaven.repo.local=<path>
// option inside MAVEN_OPTS, or "" when absent.
func mavenRepoFromOpts(opts string) string {
	for _, tok := range strings.Fields(opts) {
		if p, ok := strings.CutPrefix(tok, "-Dmaven.repo.local="); ok && p != "" {
			return p
		}
	}
	return ""
}
