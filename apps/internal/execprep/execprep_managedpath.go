// Managed-cache recognition for host-resolved selections (Issue #1023).
// When the entry's startup PATH carries its own verified managed releases
// (<Root>/tools/toolchain/<tool>/<os>-<arch>/<version>, the shared tool
// cache layout), execprep's host resolution finds those binaries on PATH
// and would otherwise select them as host entries. A host selection grants
// only the exact entry file, so on macOS the default-deny boundary could
// not read the release payload (dynamic libraries, resources, npm tree) —
// the selected Node would fail to load inside a sandboxed service. The
// recognition here maps a resolved binary that provably lies inside the
// caller's managed cache layout back to its release directory, so the
// selection carries Release and the macOS boundary grants the exact
// validated release recursively — never a PATH directory, never a
// neighboring release, and only when the caller configured the managed
// cache this boundary already normalizes.
package execprep

import (
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// cacheReleaseDir reports the managed release directory of a resolved
// binary found on the controlled PATH, when that binary provably lies in
// the caller's managed tool cache layout for the tool:
//
//	<root>/toolchain/<tool>/<os>-<arch>/<version>/bin/<entry>
//
// It returns the release directory and its version only when every layout
// component matches exactly — the toolchain top directory, the tool
// itself, the running host's os-arch pair, a non-empty version, and the
// release's own bin directory. The lexical match alone is a convention,
// never a proof: the caller must still confirm the release's existing
// manifest (toolenv.Validate) records exactly this tool, version and
// host before treating the directory as a managed release, so a
// directory that merely mimics the layout is never promoted.
func cacheReleaseDir(entry, root string, tool toolenv.Tool) (string, string) {
	root = filepath.Clean(root)
	entry = filepath.Clean(entry)
	rel, err := filepath.Rel(root, entry)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	// toolchain/<tool>/<os>-<arch>/<version>/bin/<name>
	if len(parts) != 6 ||
		parts[0] != "toolchain" ||
		parts[1] != string(tool) ||
		parts[2] != runtime.GOOS+"-"+runtime.GOARCH ||
		parts[3] == "" ||
		parts[4] != "bin" ||
		parts[5] == "" {
		return "", ""
	}
	return filepath.Join(root, filepath.FromSlash(strings.Join(parts[:4], "/"))), parts[3]
}
