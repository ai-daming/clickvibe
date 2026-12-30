//go:build !darwin

package node

import (
	"os"
	"path/filepath"
	"strings"
)

// Issue #1131: the standard Homebrew probe PATH directories exist on macOS
// only. Linux and Windows keep exactly the pre-#1131 default probe PATH
// expression unchanged — no behavior change outside darwin.
func defaultProbePathDirs() []string { return nil }

// probeEnvPath preserves the literal pre-#1131 non-darwin PATH assembly:
// the executable's directory, the deduped declared toolchain directories,
// then /usr/bin and /bin, with no platform-specific default directories.
func probeEnvPath(exe string, pathDirs []string) string {
	return filepath.Dir(exe) + string(os.PathListSeparator) + strings.Join(dedupePaths(pathDirs), string(os.PathListSeparator)) + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
}
