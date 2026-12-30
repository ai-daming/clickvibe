// Symlink-aware path comparison shared by the authorization read/fetch
// verification (authorization_access.go) and the repo-local commit identity
// write (authorization_config_git.go), Issue #1026. Git resolves the
// repository root to its physical path (every symlink component — final or
// intermediate — is resolved, e.g. macOS /var → /private/var), while the
// customer supplies the path in whatever form the system aliases it. Both
// checks therefore compare directories, not path strings: a symlinked alias
// of the repository root must be accepted, while a descendant directory —
// whose resolved root is still a strict ancestor — stays refused.
package bootstrap

import "path/filepath"

// sameDirPath reports whether the two absolute directory paths denote the
// same directory on disk. It compares the cleaned paths literally first and
// only resolves symlinks on both sides when the literal forms differ, so an
// unreadable or non-existent path (resolution fails) keeps the existing
// refusal instead of silently passing.
func sameDirPath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	ra, ea := filepath.EvalSymlinks(a)
	rb, eb := filepath.EvalSymlinks(b)
	return ea == nil && eb == nil && ra == rb
}
