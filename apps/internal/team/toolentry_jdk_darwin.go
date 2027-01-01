//go:build darwin

package team

// macOS host JDK identification (#1198). /usr/bin/java and /usr/bin/javac
// are hard-linked system launchers that dispatch to JAVA_HOME or
// /usr/libexec/java_home. Resolving symlinks cannot reject them (a hard
// link has no symlink target) and checking sibling files cannot either
// (/usr/bin/javac sits beside /usr/bin/java). Deriving an installation home
// from them yields /usr, and under JAVA_HOME=/usr the launcher re-executes
// itself — the same-PID exec loop that spun a Gradle check for minutes.
// The launchers are therefore rejected by path before anything is executed,
// and real installations are discovered in the standard locations instead,
// including installs reached through a symbolic link (an IDE-managed JVM
// link resolves to its real home).

import (
	"os"
	"path/filepath"
)

// jdkSystemLauncherPath reports whether the resolved real path is one of
// the macOS system Java launchers under /usr/bin. No legitimate JDK
// installation puts its java or javac there: real distributions live in a
// JavaVirtualMachines home, so the launcher directory is rejected as a JDK
// source before any execution.
func jdkSystemLauncherPath(real string) bool {
	return filepath.Dir(real) == "/usr/bin"
}

// jdkHostHomes discovers real JDK installations on macOS in the standard
// system and per-user locations, preserving both the path as discovered
// (which may be a symbolic link) and its resolved real directory.
func jdkHostHomes() []jdkHostHome {
	var out []jdkHostHome
	for _, root := range []string{
		"/Library/Java/JavaVirtualMachines",
		filepath.Join(os.Getenv("HOME"), "Library", "Java", "JavaVirtualMachines"),
	} {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
				continue
			}
			home := filepath.Join(root, e.Name(), "Contents", "Home")
			real, err := filepath.EvalSymlinks(home)
			if err != nil {
				continue
			}
			if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
				continue
			}
			out = append(out, jdkHostHome{Path: home, Real: real})
		}
	}
	return out
}
