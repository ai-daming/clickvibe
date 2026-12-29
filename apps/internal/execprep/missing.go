package execprep

// Typed pre-start missing-prerequisite error and family-matching helpers
// shared by every execution entry (Issue #1021, wave 1).

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// missingErrorLimit bounds a MissingError message; the actual gap stays a
// single bounded line with its trailing cause preserved.
const missingErrorLimit = 512

// MissingError is the typed, bounded pre-start missing-prerequisite
// report. It is never a command exit: nothing was started for the refused
// family, cache or guard. Error() keeps the inner cause text behind a
// bounded, redacted single-line prefix naming the command, family, target
// version and stage; when bounded, the trailing cause is preserved.
type MissingError struct {
	Tool    toolenv.Tool // the managed family, "" when no family matched
	Version string       // the target release version the choice was made against
	Stage   string       // one of the Stage* constants
	Command string       // the requested command name (argv[0])
	Err     error        // the actual gap

	// cacheUnconfigured marks the cache-stage refusal that means no
	// managed tool cache is configured at all (after the host probe
	// already found no usable toolchain): a deterministic machine fact,
	// unlike an unavailable, mismatched or refused cache which may be
	// transient.
	cacheUnconfigured bool
}

func (e *MissingError) Error() string {
	cause := ""
	if e.Err != nil {
		cause = e.Err.Error()
	}
	line := fmt.Sprintf("%s %s (%s stage, command %q): %s",
		e.Tool, e.Version, e.Stage, e.Command, cause)
	line = strings.ToValidUTF8(line, "\uFFFD")
	// Sanitize (redact credentials/claim paths and collapse whitespace)
	// without shortening, then fit the byte bound while keeping the
	// prefix and the trailing cause.
	line = protocol.ExecutionDiagnosticSummary(line, utf8.RuneCountInString(line))
	return boundMissingLine(line, missingErrorLimit)
}

// boundMissingLine fits s into limit bytes, keeping the head prefix and the
// trailing cause on UTF-8 rune boundaries. The ellipsis marks where bytes
// were dropped from the middle.
func boundMissingLine(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	if limit <= len(ellipsis) {
		return strings.Repeat(".", limit)
	}
	room := limit - len(ellipsis)
	head := room / 3
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - (room - head)
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return s[:head] + ellipsis + s[tailStart:]
}

func (e *MissingError) Unwrap() error { return e.Err }

// CurrentlyMissingTool reports whether the typed gap deterministically
// proves that the requested tool is currently absent from this machine,
// after the shared preparation has already run its host probe, cache
// resolution and acquisition attempt for this exact command:
//
//   - host-entry: a compatible host family provably lacks the requested
//     sibling executable;
//   - release-entry: the provisioned release provably ships no executable
//     for the requested command;
//   - cache in its unconfigured form: the host probe already found no
//     usable toolchain and no managed tool cache is configured at all.
//
// Every other refusal stays generic and must never be read as "the tool is
// missing": an unusable spec or an unsatisfiable npm constraint is a
// declaration contradiction, a release-path or write-guard refusal is a
// sandbox boundary fact, and a failed acquisition, validation or an
// unavailable/mismatched cache may be transient. The stage value alone is
// never sufficient evidence; callers combine this fact with their own
// recovery and settlement rules.
func (e *MissingError) CurrentlyMissingTool() bool {
	if e == nil {
		return false
	}
	switch e.Stage {
	case StageHostEntry, StageReleaseEntry:
		return true
	case StageCache:
		return e.cacheUnconfigured
	}
	return false
}

// Families reports the managed toolchain families a command explicitly
// names, deduplicated, Go first. Only a bare command name counts: a
// path-qualified executable is already fixed by the command itself and
// PATH prepending cannot change it. Unknown commands name nothing.
func Families(argv []string) []toolenv.Tool {
	return FamiliesForOS(argv, runtime.GOOS)
}

// FamiliesForOS reports the managed toolchain families a command
// explicitly names using an explicit runtime GOOS vocabulary. The Server
// uses it to judge a report against the Runner's observed platform rather
// than the Server host's own runtime.
func FamiliesForOS(argv []string, goos string) []toolenv.Tool {
	if len(argv) == 0 {
		return nil
	}
	name := commandNameForOS(argv[0], goos)
	if name == "" || strings.ContainsAny(name, `:/\`) {
		return nil
	}
	var out []toolenv.Tool
	seen := map[toolenv.Tool]bool{}
	add := func(t toolenv.Tool) {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	switch name {
	case "go", "gofmt":
		add(toolenv.Go)
	case "node", "nodejs", "npm", "npx", "corepack":
		add(toolenv.Node)
	}
	return out
}

// commandName normalizes an argv[0] command name for family matching: on
// Windows the trailing .exe/.cmd/.bat launcher suffix is dropped
// case-insensitively; elsewhere the name is used as written.
func commandName(argv0 string) string {
	return commandNameForOS(argv0, runtime.GOOS)
}

func commandNameForOS(argv0, goos string) string {
	if goos == "windows" {
		lower := strings.ToLower(argv0)
		for _, suffix := range []string{".exe", ".cmd", ".bat"} {
			if trimmed, ok := strings.CutSuffix(lower, suffix); ok {
				return trimmed
			}
		}
		return lower
	}
	return argv0
}

// entryName maps the requested command name to the executable the command
// must actually launch. nodejs is the same program as node; every other
// family entry (go, gofmt, npm, npx, corepack) launches under its own
// name: gofmt must never become go and npm must never become node.
func entryName(tool toolenv.Tool, cmd string) string {
	if tool == toolenv.Node && cmd == "nodejs" {
		return "node"
	}
	return cmd
}

// familyBinary is the probe entry binary of a family.
func familyBinary(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return "go"
	}
	return "node"
}

// hostFamilyEntry resolves the requested sibling binary of a compatible
// host family binary (for example gofmt beside the probed go). Only the
// sibling in the same distribution's bin directory is accepted: another
// binary found on PATH could be a different, incompatible build, and the
// task must never silently run it.
func hostFamilyEntry(host, req string) (string, error) {
	resolved, err := procenv.ExecutableLookup(req, []string{filepath.Dir(host)})
	if err == nil {
		return resolved, nil
	}
	return "", fmt.Errorf("host %s at %s has no executable %s beside it; install a complete host toolchain distribution or configure the Runner's go_build_cache", filepath.Base(host), host, req)
}

// firstArg is the requested command name of an argv ("" when empty).
func firstArg(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return argv[0]
}

// canonicalPlannedDir canonicalizes a release path that Acquire may not
// have created yet, using the caller's sandbox normalization: it resolves
// the nearest existing ancestor through the same symlink-refusing
// normalization the caller's sandbox uses, then reattaches the planned
// suffix.
func canonicalPlannedDir(normalize func(string) (string, error), p string) (string, error) {
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	cur := clean
	var tail []string
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return "", fmt.Errorf("%s is not a real directory", cur)
			}
			if normalize == nil {
				return "", fmt.Errorf("no sandbox normalization provided for planned release %s", p)
			}
			real, err := normalize(cur)
			if err != nil {
				return "", err
			}
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %s", p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
