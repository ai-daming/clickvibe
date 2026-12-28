package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// memberEnv builds the environment additions for one member's model
// invocation on top of the scrubbed base environment runCommand applies.
// Each member gets a private writable TMPDIR and CV_ARTIFACT_DIR under the
// team directory. GOCACHE is carried over when explicitly set; otherwise
// the Runner's managed cache (or team-local fallback) is used. Tool caches
// (Go modules, npm, pip, Playwright browsers, pnpm, Yarn, Gradle and
// Maven) share the Runner's managed sibling tool cache when configured and
// healthy, fall back to task-private paths under TMPDIR on failure, and
// always resolve explicitly to a managed directory: ambient host cache
// variables never reach a managed child (procBaseEnv), so none is adopted
// or carried over — the host cache stays untouched in its own right, and
// GOCACHE keeps its explicit authorization rule in buildCache (#1015).
// JVM user.home is pinned to the managed identity home (jvmHomeEnv): the
// Linux JVM derives user.home from the account database, never from HOME,
// so without the pin a Maven, Gradle or plain java child would read and
// write personal configuration such as ~/.m2/settings.xml outside every
// managed path (#1015).
func (t *team) memberEnv(m *member) ([]string, error) {
	tmp := filepath.Join(t.dir, "tmp", m.id)
	art := filepath.Join(t.dir, "artifacts", m.id)
	return t.envDirs(m.id, tmp, art)
}

func (t *team) envDirs(id, tmp, art string) ([]string, error) {
	// Managed identity home: the model CLI, the check and the queue
	// re-verification never see or write the personal home (#1015). A
	// preparation failure names the entry point and the cause and never
	// falls back to the personal HOME.
	home := filepath.Join(t.dir, "home", id)
	managed, err := procenv.Prepare(home, tmp)
	if err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(err.Error())))
	}
	env := append(managed, jvmHomeEnv(home))
	if err := os.MkdirAll(art, 0o700); err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(fmt.Sprintf("create %s: %v", art, err))))
	}
	env = append(env, "CV_ARTIFACT_DIR="+art)
	cache, err := t.buildCache()
	if err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(err.Error())))
	}
	env = append(env, "GOCACHE="+cache)
	return append(env, t.toolCacheEnv(tmp)...), nil
}

// jvmHomeEnv pins the JVM system property user.home to the managed identity
// home. On Linux the HotSpot JVM fills user.home from the account database
// (getpwuid), never from the HOME environment variable — verified locally on
// JDK 21.0.1, 21.0.13 and 25.0.2 with an isolated HOME — so env-only home
// isolation cannot reach JVM tools. JAVA_TOOL_OPTIONS reaches every JVM
// launcher (java, javac, mvn, gradle and their daemons) and is applied
// before the command line, so an explicit -Duser.home from a tool's own
// deployment configuration still wins; ambient JAVA_TOOL_OPTIONS and
// _JAVA_OPTIONS never enter the managed composition (procBaseEnv
// allowlist), so the managed value is never overridden or extended by the
// host. Gradle reads GRADLE_USER_HOME and Maven the MAVEN_OPTS repo
// redirect independently; the pin covers what those leave open: Maven's
// default settings.xml lookup under user.home/.m2 on Maven 3.8 and earlier,
// the JVM preferences and .java directories, and any plain java tool.
func jvmHomeEnv(home string) string {
	return "JAVA_TOOL_OPTIONS=-Duser.home=" + home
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
	if !isCodexCLI(argv) {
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
	var tmpDir string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok && v != "" {
			tmpDir = filepath.Clean(v)
			break
		}
	}
	var dirs []string
	seen := map[string]bool{}
	add := func(v string) {
		if v == "" {
			return
		}
		clean := filepath.Clean(v)
		if seen[clean] {
			return
		}
		// Skip tool cache paths nested inside TMPDIR: TMPDIR itself is
		// already granted writable and task-private fallback subdirs do
		// not need to be pre-created just to satisfy sandbox validation.
		if tmpDir != "" && clean != tmpDir && containsPath(tmpDir, clean) {
			return
		}
		seen[clean] = true
		dirs = append(dirs, v)
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			continue
		}
		switch {
		case k == "TMPDIR" || k == "CV_ARTIFACT_DIR" || k == "GOCACHE" || k == "HOME" || k == "PI_CODING_AGENT_DIR" || k == "CODEX_HOME" || k == "CLAUDE_CONFIG_DIR":
			add(v)
		case isToolCacheEnvKey(k):
			add(v)
		case k == "MAVEN_OPTS":
			if repo := mavenRepoFromOpts(v); repo != "" {
				add(repo)
			}
		}
	}
	return dirs
}
