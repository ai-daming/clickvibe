package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// memberEnv builds the environment additions for one member's model
// invocation on top of the scrubbed base environment runCommand applies.
// Each member gets a private writable TMPDIR and CV_ARTIFACT_DIR under the
// team directory. GOCACHE is carried over when explicitly set (so the
// writable sandbox can access it); otherwise the standard Go default
// os.UserCacheDir()/go-build is used, falling back to a team-local
// directory when the user cache dir cannot be resolved. The cache
// directory is always created so sandbox --add-dir flags never point at
// a missing path. Every supported toolchain's writable cache — Go modules,
// npm, pip, pnpm, Yarn, Gradle and Maven — is pinned under the member's
// private temporary directory, so the three entry points (model session,
// cv_exec shell and project checks) share one layout and the caches are
// reclaimed with the task directory.
func (t *team) memberEnv(m *member) ([]string, error) {
	tmp := filepath.Join(t.dir, "tmp", m.id)
	art := filepath.Join(t.dir, "artifacts", m.id)
	return t.envDirs(m.id, tmp, art)
}

func (t *team) envDirs(id, tmp, art string) ([]string, error) {
	for _, d := range []string{tmp, art} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(fmt.Sprintf("create %s: %v", d, err))))
		}
	}
	env := []string{"TMPDIR=" + tmp, "CV_ARTIFACT_DIR=" + art}
	cache, err := t.buildCache()
	if err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(err.Error())))
	}
	return append(env, append(toolCacheEnv(tmp), "GOCACHE="+cache)...), nil
}

// toolCacheEnv pins each toolchain's writable cache under tmp. The caches
// sit inside the member's TMPDIR, so the sandbox already grants write
// access to them and the task's reclamation removes them. Yarn 4 (Berry)
// keeps its metadata cache-dir under the global folder, so YARN_CACHE_FOLDER
// alone still leaves files in ~/.yarn/berry/cache; YARN_GLOBAL_FOLDER pins
// that folder as well. pnpm 10 ignores PNPM_CONFIG_STORE_DIR and honours
// npm_config_store_dir, while pnpm 12 honours the dedicated variable, so
// both are set; a global XDG_DATA_HOME change is avoided because it would
// affect other installed tools. The download metadata cache-dir behaves the
// same way: pnpm 10 reads npm_config_cache_dir and pnpm 12 reads
// PNPM_CONFIG_CACHE_DIR (verified with `pnpm config get cache-dir` on
// 10.12.1/10.34.0 and 12.4.1/12.30.1), so both are set. Maven wrapper dists follow MAVEN_USER_HOME
// (default ~/.m2) while MAVEN_OPTS only redirects the local repository, so
// both are set and an ambient MAVEN_OPTS keeps its other settings.
// GOCACHE itself is
// handled separately by buildCache, which carries over an explicitly set
// personal cache for cross-task reuse.
func toolCacheEnv(tmp string) []string {
	maven := "-Dmaven.repo.local=" + filepath.Join(tmp, "maven-repo")
	if base := os.Getenv("MAVEN_OPTS"); base != "" {
		maven = base + " " + maven
	}
	return []string{
		"GOMODCACHE=" + filepath.Join(tmp, "go-mod"),
		"npm_config_cache=" + filepath.Join(tmp, "npm"),
		"npm_config_cache_dir=" + filepath.Join(tmp, "pnpm-cache"),
		"npm_config_store_dir=" + filepath.Join(tmp, "pnpm"),
		"PIP_CACHE_DIR=" + filepath.Join(tmp, "pip"),
		"PNPM_CONFIG_CACHE_DIR=" + filepath.Join(tmp, "pnpm-cache"),
		"PNPM_CONFIG_STORE_DIR=" + filepath.Join(tmp, "pnpm"),
		"YARN_CACHE_FOLDER=" + filepath.Join(tmp, "yarn", "cache"),
		"YARN_GLOBAL_FOLDER=" + filepath.Join(tmp, "yarn"),
		"GRADLE_USER_HOME=" + filepath.Join(tmp, "gradle"),
		"MAVEN_USER_HOME=" + filepath.Join(tmp, "maven"),
		"MAVEN_OPTS=" + maven,
	}
}

// writableArgv grants a Codex workspace-write sandbox access to the member's
// writable paths via --add-dir entries inserted right after the exec
// subcommand. Read-only sandboxes and non-Codex commands are returned
// unchanged: an explicitly read-only role is never escalated.
func writableArgv(argv, env []string) []string {
	if !isCodexWorkspaceWrite(argv) {
		return argv
	}
	dirs := writableDirs(env)
	i := slices.Index(argv, "exec")
	if len(dirs) == 0 || i < 0 {
		return argv
	}
	out := append([]string{}, argv[:i+1]...)
	for _, d := range dirs {
		out = append(out, "--add-dir", d)
	}
	return append(out, argv[i+1:]...)
}

func isCodexWorkspaceWrite(argv []string) bool {
	if len(argv) == 0 || filepath.Base(argv[0]) != "codex" {
		return false
	}
	for i, a := range argv {
		if a == "--sandbox=workspace-write" || (a == "--sandbox" || a == "-s") && i+1 < len(argv) && argv[i+1] == "workspace-write" {
			return true
		}
	}
	return false
}

func writableDirs(env []string) []string {
	var dirs []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && (k == "TMPDIR" || k == "CV_ARTIFACT_DIR" || k == "GOCACHE" || k == "PI_CODING_AGENT_DIR" || k == "CODEX_HOME" || k == "CLAUDE_CONFIG_DIR") && v != "" {
			dirs = append(dirs, v)
		}
	}
	return dirs
}
