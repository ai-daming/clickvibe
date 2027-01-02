package procenv

// Reusable rejection of the macOS system Java launchers (Issue #1220).
// /usr/bin/java and /usr/bin/javac are hard-linked system launchers that
// dispatch to JAVA_HOME or /usr/libexec/java_home. Resolving symlinks
// cannot identify them (a hard link has no link target) and checking
// siblings cannot either (/usr/bin/javac sits beside /usr/bin/java).
// Deriving an installation home from them yields /usr, and under
// JAVA_HOME=/usr the launcher re-executes itself — the same-PID exec loop
// that spun a check for minutes. The launchers are therefore rejected by
// their exact resolved path before anything is executed, while real JDK
// installations everywhere else — a JavaVirtualMachines home, an
// IDE-managed link, a provisioned release — keep their ordinary discovery.
// The lookup is the common one for java and javac: callers pass the entry
// spelling they hold (bare absolute path, configured alias or symlink) and
// the resolution happens here, so a direct symbolic link to a system
// launcher cannot bypass the rejection.

import (
	"path/filepath"
	"runtime"
	"strings"
)

// DarwinJavaSystemLauncher reports whether entry resolves to one of the
// macOS hard-linked system Java launchers, /usr/bin/java or /usr/bin/javac.
// The resolution runs before the match, so a direct symlink — at any chain
// depth — to a system launcher is rejected exactly like the launcher
// itself. On non-darwin hosts it always reports false: the stub launchers
// are a macOS-only shape, and /usr/bin/java on Linux is an ordinary
// alternatives link to a genuine installation. An unresolvable spelling
// matches by its cleaned form, so a dangling system-launcher alias is
// refused too (it could never run anyway).
func DarwinJavaSystemLauncher(entry string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	p := strings.TrimSpace(entry)
	if p == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		real = p
	}
	real = filepath.Clean(real)
	return strings.EqualFold(real, "/usr/bin/java") || strings.EqualFold(real, "/usr/bin/javac")
}
