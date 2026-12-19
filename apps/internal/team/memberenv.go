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
// a missing path.
func (t *team) memberEnv(m *member) ([]string, error) {
	tmp := filepath.Join(t.dir, "tmp", m.id)
	art := filepath.Join(t.dir, "artifacts", m.id)
	for _, d := range []string{tmp, art} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("member %s env: %s", m.id, redactSecrets(oneLine(fmt.Sprintf("create %s: %v", d, err))))
		}
	}
	env := []string{"TMPDIR=" + tmp, "CV_ARTIFACT_DIR=" + art}
	cache, err := t.buildCache()
	if err != nil {
		return nil, fmt.Errorf("member %s env: %s", m.id, redactSecrets(oneLine(err.Error())))
	}
	return append(env, "GOCACHE="+cache), nil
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
