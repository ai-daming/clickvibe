package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// memberEnv prepares a private writable HOME, temporary directory and artifact
// directory for one member. The managed Go build cache retains its own lease.
func (t *team) memberEnv(m *member) ([]string, error) {
	tmp := filepath.Join(t.dir, "tmp", m.id)
	art := filepath.Join(t.dir, "artifacts", m.id)
	return t.envDirs(m.id, tmp, art)
}

func (t *team) envDirs(id, tmp, art string) ([]string, error) {
	home := filepath.Join(t.dir, "home", id)
	if err := t.seedMemberHome(home); err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(err.Error())))
	}
	return t.prepareHomeEnv(id, home, tmp, art)
}

func (t *team) prepareHomeEnv(id, home, tmp, art string) ([]string, error) {
	managed, err := procenv.Prepare(home, tmp)
	if err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(err.Error())))
	}
	env := managed
	if err := os.MkdirAll(art, 0o700); err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(fmt.Sprintf("create %s: %v", art, err))))
	}
	env = append(env, "CV_ARTIFACT_DIR="+art)
	cache, err := t.buildCache()
	if err != nil {
		return nil, fmt.Errorf("member %s env: %s", id, redactSecrets(oneLine(err.Error())))
	}
	env = append(env, "GOCACHE="+cache)
	return env, nil
}

// boxHomeName reduces a home base name to a safe single path element: only
// lowercase letters, digits, dot, dash and underscore survive, clipped to
// 32 bytes, with a fixed fallback when nothing survives (member ids are
// short simple names, so this is only a defensive bound).
func boxHomeName(base string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	if b.Len() == 0 {
		return "member"
	}
	return b.String()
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
		// TMPDIR already grants access to its private descendants.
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
		}
	}
	return dirs
}
func writableArgv(argv, env []string) []string {
	if !isCodexWorkspaceWrite(argv) {
		return argv
	}
	i := slices.Index(argv, "exec")
	var dirs []string
	dirs = append(dirs, writableDirs(env)...)
	for j := range dirs {
		dirs[j] = boxHomePath(env, dirs[j])
	}
	if len(dirs) == 0 || i < 0 {
		return argv
	}
	out := append([]string{}, argv[:i+1]...)
	for _, d := range dirs {
		out = append(out, "--add-dir", d)
	}
	return append(out, argv[i+1:]...)
}
