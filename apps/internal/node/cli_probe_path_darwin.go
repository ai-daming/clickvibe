//go:build darwin

package node

import (
	"os"
	"path/filepath"
	"strings"
)

// homebrewProbePathCandidates are the standard Homebrew bin directories in
// priority order. A variable only so the darwin tests can point it at
// fixture directories; production never writes it.
var homebrewProbePathCandidates = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// Issue #1131: on macOS, Homebrew installs `node` and other base runtimes
// in /opt/homebrew/bin (Apple Silicon) or /usr/local/bin (Intel), which the
// Runner's own PATH normally carries — so `pi` and other Node-based AI CLIs
// run fine in real tasks — but the probe's minimal PATH historically
// dropped them, producing `env: node: No such file or directory` (exit 127)
// inside the sandbox self-check and, through piRuntimeReads, no Homebrew
// `node` runtime grants. The probe's default PATH now appends the standard
// Homebrew bin directories that actually exist as directories, after the
// declared toolchain paths (explicit user configuration keeps priority)
// and before /usr/bin:/bin. Only the standard prefix directories are ever
// considered: no user home, no arbitrary host PATH entry travels into the
// probe, and a missing directory contributes nothing (a fresh Linux-style
// layout or an uninstalled Homebrew keeps the previous PATH shape).
func defaultProbePathDirs() []string {
	var out []string
	for _, dir := range homebrewProbePathCandidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			out = append(out, dir)
		}
	}
	return out
}

// probeEnvPath assembles the macOS probe PATH: the executable's directory,
// the explicit toolchain paths, the existing standard Homebrew bin
// directories, then /usr/bin and /bin. Every entry is an absolute cleaned
// path, duplicates collapse keeping first position, and an empty or
// relative input (including ".") is dropped so no implicit current
// directory can enter PATH.
func probeEnvPath(exe string, pathDirs []string) string {
	raw := make([]string, 0, 1+len(pathDirs)+len(homebrewProbePathCandidates)+2)
	raw = append(raw, filepath.Dir(exe))
	raw = append(raw, pathDirs...)
	raw = append(raw, defaultProbePathDirs()...)
	raw = append(raw, "/usr/bin", "/bin")
	entries := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, dir := range raw {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		entries = append(entries, clean)
	}
	return strings.Join(entries, string(os.PathListSeparator))
}
