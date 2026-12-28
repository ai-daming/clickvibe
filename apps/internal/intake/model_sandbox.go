package intake

import (
	"os"
	"path/filepath"
	"strings"
)

// modelSandbox carries the explicit grants of one Linux model launch. Every
// field is a path the launch actually needs; nothing else is exposed to the
// sandboxed CLI and its descendants (#1017). The directory and credential
// scope itself follows #1015 (procenv managed HOME/TMPDIR inside the call's
// own work directory, controlled PATH of authorized tool directories,
// private CLI state with the selected identity); this type only assembles
// the fsbox.Spec that enforces it on Linux.
type modelSandbox struct {
	// dir is the per-call temporary work directory holding the managed
	// HOME/TMPDIR, the marker lock and (uncaptured) the CLI state parent.
	dir string
	// workDir is the process working directory (the per-call dir, or the
	// durable conversation's stable cwd). It is the writable Dir of the
	// spec.
	workDir string
	// callDir is the claimed call-spool directory of a captured call; it
	// stays writable so the CLI's private state and the occupancy lock keep
	// working. Empty when the launch is uncaptured (independent test entry).
	callDir string
	// stateDir is the private CLI state directory with the selected
	// identity; empty when the configured command is not a supported CLI.
	stateDir string
	// tools lists the authorized tool directories of the controlled PATH.
	tools []string
	// exe is the resolved absolute model CLI executable.
	exe string
	// tempRoot is an additional writable grant of the per-call temp parent,
	// set only by the test fixture hook so fake CLI fixtures can write
	// their artifact paths verbatim. Production leaves it empty: the
	// writable set stays the per-call work directory, the call spool, the
	// durable cwd and the private CLI state.
	tempRoot string
}

// callDirName returns the claimed call-spool directory of a captured call,
// or "" when the launch is uncaptured.
func callDirName(c *captureCall) string {
	if c == nil {
		return ""
	}
	return c.dir
}

// stateDirLinkTargets resolves the symlinked entries of the private state
// directory to their real host targets. Targets that lie inside one of the
// writable grants are skipped (already covered); the rest must be granted
// read-only or the CLI loses its login and configuration inside the
// sandbox. A target covering the home directory itself is refused by the
// fsbox validation, failing the launch closed.
func (s modelSandbox) stateDirLinkTargets(writable []string) []string {
	if s.stateDir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.stateDir)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, e := range entries {
		p := filepath.Join(s.stateDir, e.Name())
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		real = filepath.Clean(real)
		if seen[real] {
			continue
		}
		covered := false
		for _, w := range writable {
			if real == filepath.Clean(w) || strings.HasPrefix(real, filepath.Clean(w)+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		seen[real] = true
		out = append(out, real)
	}
	return out
}

// dedupePaths keeps the first occurrence of each cleaned path; fsbox
// validation rejects exact duplicates, and callers compose grants from
// overlapping sources (tool PATH, resolved executable, spool and state
// directories) that can name the same directory twice.
func dedupePaths(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		c := filepath.Clean(p)
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}
