//go:build darwin

package procenv

// macOS broad-boundary rules for the trusted tool directories (Issue
// #1220). They mirror the sandbox layer's deliberately excluded broad
// grants (fsbox_darwin: nothing reaches broad /System, /Users, /private,
// /Library, /usr/local, /opt, /Volumes or the system command and config
// trees): a trusted tool directory is never one of those roots, and only
// the genuinely system command, library and configuration subtrees are
// refused wholesale below their roots, so dedicated installation locations
// — /Library/Java/JavaVirtualMachines homes, /opt/homebrew, /usr/local
// subtrees, /Applications application bundles — stay configurable. macOS
// lives its temporary directories under /var and /private/var, so those
// roots are refused only exactly, never as subtrees.

import (
	"path/filepath"
	"strings"
)

// darwinSystemSubtrees are the genuinely system command, library and
// configuration trees refused wholesale: every directory at or below them
// is host system material, never a configurable tool installation.
var darwinSystemSubtrees = []string{
	"/System",
	"/usr/libexec",
	"/etc", "/private/etc",
	"/dev",
}

// darwinSystemRoots are the broad host roots refused exactly: the root
// itself is a mixed host tree, while dedicated installations nested below
// it stay configurable.
var darwinSystemRoots = []string{
	"/Users", "/Library", "/Applications", "/opt", "/Volumes",
	"/usr", "/usr/local", "/bin", "/sbin",
	"/var", "/tmp", "/private", "/private/var", "/private/tmp",
	"/cores",
}

// toolDirsRefuseBroad returns the redacted cause refusing p as a trusted
// tool directory, or "" when p is acceptable.
func toolDirsRefuseBroad(p string) string {
	for _, root := range darwinSystemSubtrees {
		if p == root || dirCovers(root, p) {
			return "covers a broad host directory"
		}
	}
	for _, root := range darwinSystemRoots {
		if strings.EqualFold(p, root) {
			return "covers a broad host directory"
		}
	}
	home := toolDirsHome()
	if home == "" {
		return ""
	}
	if p == home || dirCovers(p, home) {
		return "covers the home directory"
	}
	for _, mixed := range broadHomeSubdirs {
		if strings.EqualFold(p, filepath.Join(home, mixed)) {
			return "covers a broad mixed home directory"
		}
	}
	return ""
}
