//go:build linux

package team

import (
	"path/filepath"
	"strings"
)

// boxHomePath maps one host path onto the short sandbox spelling of the
// managed identity home when it lies inside it: the sandbox environment is
// rewritten onto the box spelling (boxHomeAlias), so an --add-dir grant
// passed to a sandboxed Codex must use the same spelling or the tool would
// resolve a directory that does not exist inside the box. Paths outside the
// home are returned unchanged.
func boxHomePath(env []string, path string) string {
	var home string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok && v != "" {
			home = filepath.Clean(v)
			break
		}
	}
	if home == "" || home == "/" || !filepath.IsAbs(path) {
		return path
	}
	clean := filepath.Clean(path)
	if clean == home || containsPath(home, clean) {
		return filepath.Join("/home", boxHomeName(filepath.Base(home)), strings.TrimPrefix(clean, home))
	}
	return path
}

// writableArgv grants a Codex workspace-write sandbox access to the member's
// writable paths via --add-dir entries inserted right after the exec
// subcommand. Read-only sandboxes and non-Codex commands are returned
// unchanged: an explicitly read-only role is never escalated.
