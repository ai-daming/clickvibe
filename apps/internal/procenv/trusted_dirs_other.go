//go:build !linux && !darwin

package procenv

// Broad-boundary rules for the trusted tool directories on the remaining
// platforms (Windows and other hosts, Issue #1220). The compilation is
// shared so the strict validation API exists everywhere; the refused set is
// the platform-agnostic core: the volume roots, the Windows system
// directory, the home directory with its ancestors and the shared broad
// home subdirs.

import (
	"os"
	"path/filepath"
	"strings"
)

// toolDirsRefuseBroad returns the redacted cause refusing p as a trusted
// tool directory, or "" when p is acceptable.
func toolDirsRefuseBroad(p string) string {
	if len(p) == 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return "covers a broad host directory"
	}
	for _, key := range []string{"SystemRoot", "WINDIR"} {
		sys := strings.TrimSpace(os.Getenv(key))
		if sys == "" || !filepath.IsAbs(sys) {
			continue
		}
		if dirCovers(filepath.Clean(sys), p) {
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
		if p == filepath.Join(home, mixed) {
			return "covers a broad mixed home directory"
		}
	}
	return ""
}
