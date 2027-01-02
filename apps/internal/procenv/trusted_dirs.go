package procenv

// Strict validation of the Runner's explicit toolchain directory snapshot
// (Issue #1220). The snapshot is the one trusted source for tool discovery:
// it lists resolved absolute directories in precedence order — the console's
// pushed entries first, then the Runner's local declarations — and is
// handed over with the job. It is never derived from, and never mixed with,
// the ambient PATH: ambient PATH entries keep their ordinary authorized
// behavior (ControlledPath), and only the directories this function returns
// may receive a broad directory grant (controlled PATH precedence plus the
// required read-only sandbox mounts the caller composes from them).
//
// Every entry is validated fail-closed, stage by stage: lexical form, broad
// host boundaries and AI CLI credential roots (before any filesystem touch,
// so a credential path is refused with its real cause even when absent),
// existence / directory type / readability, symlink resolution to the
// canonical location, the same boundaries on the resolved location, and
// overlap with the member workspace and the writable set in both
// directions. Any failing entry aborts the whole call with a bounded,
// single-line diagnostic that names the stage and a redacted cause and
// never carries a raw host path — a configured directory that is missing,
// unusable or refused is never silently dropped and never silently degrades
// the launch to unisolated execution.
//
// The returned slice holds the canonical directories (symlink-resolved,
// cleaned, deduplicated, precedence order preserved). They feed the
// controlled PATH as the managed, configured directories and travel to the
// platform sandbox as required read-only grants; nothing outside this
// configured set is granted wholesale.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// broadHomeSubdirs are the mixed personal-home directories no trusted tool
// directory may coincide with, whatever the platform: package-manager and
// CLI state roots whose contents are never a dedicated tool installation.
// Dedicated versioned installs nested below them stay allowed. The list is
// shared with the Linux mount layer's linuxRejectBroad so both boundaries
// refuse exactly the same directories.
var broadHomeSubdirs = []string{
	".local", ".local/lib", ".local/share", ".local/opt",
	".codex", ".claude", ".config", ".cache",
}

// TrustedToolDirs validates the Runner's explicit toolchain directory
// snapshot against the workspace and the writable set and returns the
// canonical trusted directories, in the snapshot's precedence order. An
// empty configuration yields no trusted directories and no error.
func TrustedToolDirs(dirs []string, workdir string, writable []string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	work := ""
	if strings.TrimSpace(workdir) != "" {
		p, cause := toolDirsSidePath(workdir)
		if cause != "" {
			return nil, toolDirsDiag(-1, "workspace", cause)
		}
		work = p
	}
	writs := make([]string, 0, len(writable))
	for i, raw := range writable {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		p, cause := toolDirsSidePath(raw)
		if cause != "" {
			return nil, toolDirsDiag(i, "writable", cause)
		}
		writs = append(writs, p)
	}
	var out []string
	seen := map[string]bool{}
	for i, raw := range dirs {
		canonical, cause := validateToolDir(raw, work, writs)
		if cause != "" {
			return nil, toolDirsDiag(i, "dir", cause)
		}
		if !seen[canonical] {
			seen[canonical] = true
			out = append(out, canonical)
		}
	}
	return out, nil
}

// validateToolDir runs the strict stage pipeline for one configured entry
// and returns its canonical location, or the redacted cause of the stage
// that refused it.
func validateToolDir(raw, work string, writs []string) (string, string) {
	// Stage 1: lexical form. The entry must be one absolute, cleanable,
	// control-character-free directory spelling — never a whole PATH
	// string, a relative workspace-relative location, or the filesystem
	// root.
	clean := strings.TrimSpace(raw)
	if cause := toolDirPathCause(clean); cause != "" {
		return "", cause
	}
	clean = filepath.Clean(clean)

	// Stage 2: boundaries on the configured spelling, before any
	// filesystem access, so the diagnostic names the real refusal.
	if cause := toolDirRefuse(clean); cause != "" {
		return "", cause
	}

	// Stage 3: the configured directory must exist, be a directory and be
	// readable. Causes classify the failure; the raw host path never
	// enters the diagnostic.
	fi, err := os.Stat(clean)
	if err != nil {
		switch {
		case os.IsNotExist(err):
			return "", "missing"
		case os.IsPermission(err):
			return "", "not readable (permission denied)"
		default:
			return "", "unusable"
		}
	}
	if !fi.IsDir() {
		return "", "not a directory"
	}
	if err := toolDirReadable(clean); err != nil {
		if os.IsPermission(err) {
			return "", "not readable (permission denied)"
		}
		return "", "not readable"
	}

	// Stage 4: canonical location. A symlinked configured directory is
	// resolved so every downstream consumer — controlled PATH, sandbox
	// grants, overlap comparisons — sees exactly the directory that
	// exists.
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", "does not resolve"
	}
	real = filepath.Clean(real)
	if cause := toolDirPathCause(real); cause != "" {
		return "", cause
	}

	// Stage 5: the same boundaries on the resolved location — a symlink
	// must never widen the grant into the home directory, a system tree or
	// a credential root.
	if cause := toolDirRefuse(real); cause != "" {
		return "", cause
	}

	// Stage 6: workspace and writable overlap, in both directions, on
	// canonical locations (both spellings are compared so a not-yet-
	// resolvable side still matches lexically).
	if work != "" && (toolDirsOverlap(clean, work) || toolDirsOverlap(real, work)) {
		return "", "overlaps the workspace"
	}
	for _, w := range writs {
		if toolDirsOverlap(clean, w) || toolDirsOverlap(real, w) {
			return "", "overlaps a writable directory"
		}
	}
	return real, ""
}

func toolDirPathCause(path string) string {
	switch {
	case path == "":
		return "empty"
	case !filepath.IsAbs(path):
		return "not an absolute path"
	case toolDirHasControlChar(path):
		return "contains a control character"
	case strings.ContainsRune(path, os.PathListSeparator):
		return "contains a PATH separator"
	case filepath.Clean(path) == string(filepath.Separator):
		return "covers the filesystem root"
	}
	return ""
}

// toolDirRefuse applies the AI CLI credential roots and the broad host
// boundaries to one spelling of a configured tool directory. The more
// specific credential refusal is evaluated first, so a root that is both
// (a CLI state root and a broad home directory) reports its real cause.
func toolDirRefuse(p string) string {
	if cause := toolDirsRefuseCredential(p); cause != "" {
		return cause
	}
	return toolDirsRefuseBroad(p)
}

// toolDirsRefuseCredential refuses a tool directory that is an AI CLI
// credential root, contains one, or sits inside one: such a directory can
// never be mounted wholesale, because the grant would carry the CLI's
// authentication state into the sandbox.
func toolDirsRefuseCredential(p string) string {
	for _, root := range cliCredentialRoots() {
		if toolDirsOverlap(p, root) {
			return "covers an AI CLI credential directory"
		}
	}
	return ""
}

// cliCredentialRoots collects the documented state roots of the supported
// AI CLIs: the CLI's own environment override when it is set (the
// authoritative resolution the launch provisioning uses), plus the default
// roots under the user home. Both spellings of an existing root — as
// configured and as resolved — are returned.
func cliCredentialRoots() []string {
	var roots []string
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		clean := filepath.Clean(p)
		if clean == string(filepath.Separator) {
			return
		}
		roots = append(roots, clean)
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			real = filepath.Clean(real)
			if real != clean && real != string(filepath.Separator) {
				roots = append(roots, real)
			}
		}
	}
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			add(v)
		}
	}
	if home := toolDirsHome(); home != "" {
		add(filepath.Join(home, ".codex"))
		add(filepath.Join(home, ".claude"))
		add(filepath.Join(home, ".pi", "agent"))
	}
	return roots
}

// toolDirsSidePath canonicalizes one workspace or writable reference the
// same way the tool directory itself is canonicalized, so overlap
// comparisons happen between comparable spellings.
func toolDirsSidePath(raw string) (string, string) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", "empty"
	}
	if !filepath.IsAbs(p) {
		return "", "not an absolute path"
	}
	if toolDirHasControlChar(p) {
		return "", "contains a control character"
	}
	if strings.ContainsRune(p, os.PathListSeparator) {
		return "", "contains a PATH separator"
	}
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return "", "covers the filesystem root"
	}
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(real), ""
	}
	return clean, ""
}

// toolDirReadable probes that the directory's entries can be listed,
// without enumerating them.
func toolDirReadable(p string) error {
	// Keep the trailing dot so opening also checks search permission on p.
	f, err := os.Open(p + string(filepath.Separator) + ".")
	if err != nil {
		return err
	}
	return f.Close()
}

// toolDirHasControlChar reports whether p carries a control character that
// would corrupt a PATH value or a diagnostic.
func toolDirHasControlChar(p string) bool {
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return true
		}
	}
	return false
}

func toolDirsOverlap(a, b string) bool {
	return dirCovers(a, b) || dirCovers(b, a)
}

// dirCovers reports whether parent lexically contains child (parent is the
// same directory or an ancestor of it).
func dirCovers(parent, child string) bool {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		parent, child = strings.ToLower(parent), strings.ToLower(child)
	}
	return parent == child || strings.HasPrefix(child, parent+string(filepath.Separator))
}

// toolDirsHome returns the cleaned user home, or "" when none is usable.
func toolDirsHome() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ""
	}
	h = filepath.Clean(h)
	if h == string(filepath.Separator) {
		return ""
	}
	return h
}

// maxToolDirsCause bounds the cause part of one diagnostic.
const maxToolDirsCause = 160

// toolDirsDiag builds the bounded, single-line, redacted diagnostic: the
// stage, the entry index (when the refusal names one configured entry) and
// the cause — never a raw host path.
func toolDirsDiag(index int, stage, cause string) error {
	cause = strings.Join(strings.Fields(cause), " ")
	if runes := []rune(cause); len(runes) > maxToolDirsCause {
		cause = string(runes[:maxToolDirsCause]) + "…"
	}
	if index >= 0 {
		return fmt.Errorf("trusted tool dirs: %s %d: %s", stage, index, cause)
	}
	return fmt.Errorf("trusted tool dirs: %s: %s", stage, cause)
}
