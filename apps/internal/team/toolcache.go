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
// Every managed entry is emitted explicitly: the managed-process base
// environment (procBaseEnv) never forwards ambient cache variables, so
// skipping a variable because the host happens to set it would leave the
// child with tool defaults derived from its managed home — an unshared,
// unintended location — instead of a managed directory (#1015). A host-set
// cache variable stays untouched in its own right: the managed paths are
// separate directories, so the host cache is never adopted, written, or
// cleaned up. The managed MAVEN_OPTS never carries the ambient value over:
// arbitrary JVM options such as -Duser.home would direct builds to host
// configuration; the managed home and MAVEN_USER_HOME cover that role.
// When the run carries a managed cache path from the Runner and the sibling
// shared tool cache passes validation, ownership and lease checks, every
// regenerable-download variable points at that shared root. Any failure —
// bad path, overlap with repo or team dir, foreign/unmarked directory,
// symlink, lease contention or unwritable subdir — records one bounded
// redacted note per team and falls back safely to task-private paths under
// tmp. GOCACHE keeps its existing explicit authorization rule in
// buildCache and is not handled here.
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
	// Identity-scoped tool homes (Gradle, Maven user homes) and the Maven
	// local repository mix init scripts, tool configuration, credentials,
	// session state or project-built artifacts into the same tree as their
	// downloads: they never enter the shared root, so one member's writes
	// can never change another member's execution or review result
	// (#1015). Only regenerable downloads are shared.
	for _, spec := range gocache.SharedToolCacheSpecs() {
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
		if spec.Shared {
			continue
		}
		env = append(env, spec.Env+"="+filepath.Join(tmp, spec.Subdir))
	}
	// The Maven local repository is never shared, shared root or not: the
	// install phase writes project-built JAR/POM artifacts into it next to
	// the downloads, so a shared repository would let one member's build
	// satisfy another member's resolution and change its execution or
	// review result (#1015). Every entry keeps the fallback task-private
	// composition: MAVEN_OPTS points inside this member's TMPDIR (or is
	// omitted for whitespace-bearing roots, see mavenRepoEnv), where the
	// pinned JVM user.home and MAVEN_USER_HOME already live.
	if mvn := mavenRepoEnv(filepath.Join(tmp, gocache.MavenRepoSubdir)); mvn != "" {
		env = append(env, mvn)
	}
	return env
}

// mavenRepoEnv renders the managed task-private-repository redirect for MAVEN_OPTS
// and "" when the repository path cannot survive the Maven launcher: the
// bin/mvn shell script expands $MAVEN_OPTS unquoted, so the shell splits on
// whitespace and does not re-parse embedded quotes or backslashes — a
// space-bearing repo dir breaks the java argv before Maven starts, no
// quoting form helps (verified against the launcher's exec line with the
// system shell), and no Maven distribution exists locally to test one.
// Rather than break startup, the override is omitted and Maven falls back
// to its default user.home/.m2/repository — the JVM user.home pin
// (procenv jvmHomeEnv) already points that inside the managed home, which
// is writable and task-private, so the boundary holds; only the sharing of
// the local repo is lost for such roots.
func mavenRepoEnv(repoDir string) string {
	if strings.ContainsAny(repoDir, " \t\n\r") {
		return ""
	}
	return "MAVEN_OPTS=-Dmaven.repo.local=" + repoDir
}

// privateToolCacheEnv builds task-private cache variables under tmp for
// every managed tool cache entry, including the Maven local repository;
// like toolCacheEnv it never carries the ambient MAVEN_OPTS value over
// (#1015).
func privateToolCacheEnv(tmp string) []string {
	var env []string
	for _, spec := range gocache.ToolCacheSpecs {
		env = append(env, spec.Env+"="+filepath.Join(tmp, spec.Subdir))
	}
	if mvn := mavenRepoEnv(filepath.Join(tmp, gocache.MavenRepoSubdir)); mvn != "" {
		env = append(env, mvn)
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
