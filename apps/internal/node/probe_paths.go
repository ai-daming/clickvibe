package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1079 wave 1: the one shared interpretation of the Runner's local
// custom probe path declarations (toolchain_paths and cli_paths). The
// declarations are local configuration; the capability probe (later wave)
// probes exactly this interpretation and reports each result by
// PathObservation.Kind + Index, so the configured path itself never leaves
// the Runner.
//
// Accepted declaration forms:
//
//   - an absolute path, e.g. /opt/custom/bin or C:\tools\bin;
//   - a home-anchored path, e.g. ~/tools/jdk-21/bin (also ~\tools on
//     Windows), resolved against the Runner's own home directory.
//
// Anything else — a relative path, a bare "~" without a home, an empty
// entry, a raw user name like ~other/x — is a local configuration error:
// Validate refuses it before it can become an ambiguous Index. The
// declared text is never normalized in place; resolution happens on a
// copy, so the Runner still remembers what was configured while reports
// carry only the Index. Every error here is a local configuration message
// that names neither the declared path nor the home directory.

// Sentinel causes of a refused declaration, so callers and tests can
// branch without matching error text.
var (
	errProbePathEmpty    = errors.New("empty declared path")
	errProbePathHome     = errors.New("home directory is unavailable")
	errProbePathNotAbs   = errors.New("declared path must be absolute or home-anchored")
	errProbePathUserOnly = errors.New("only ~/ home-anchored paths are accepted")
)

// probePathLabel names the runner.json field for one custom path kind.
func probePathLabel(kind string) string {
	switch kind {
	case p.PathKindToolchain:
		return "toolchain_paths"
	case p.PathKindCLI:
		return "cli_paths"
	}
	return ""
}

// declaredProbePaths returns this Runner's local declarations for one
// custom path kind, in configuration order, mapped to the wire kind
// (PathKindToolchain or PathKindCLI). It is the single place a later-wave
// probe reads the declared lists from; an unknown kind returns nil.
func (c Config) declaredProbePaths(kind string) []string {
	switch kind {
	case p.PathKindToolchain:
		return c.ToolchainPaths
	case p.PathKindCLI:
		return c.CLIPaths
	}
	return nil
}

// ResolveDeclaredPath resolves one custom probe path declaration against
// home into the absolute, cleaned local path the probe observes. A leading
// "~/" (or "~\" on Windows) is expanded against home; a bare "~" resolves
// to home itself; an absolute declaration is cleaned. Anything else is an
// error.
func ResolveDeclaredPath(decl, home string) (string, error) {
	raw := strings.TrimSpace(decl)
	if raw == "" {
		return "", errProbePathEmpty
	}
	switch {
	case raw == "~":
		if home == "" {
			return "", errProbePathHome
		}
		return filepath.Clean(home), nil
	case strings.HasPrefix(raw, "~/"), isWindowsHomePrefix(raw):
		if home == "" {
			return "", errProbePathHome
		}
		return filepath.Clean(filepath.Join(home, raw[2:])), nil
	case strings.HasPrefix(raw, "~"):
		return "", errProbePathUserOnly
	}
	if !filepath.IsAbs(raw) {
		return "", errProbePathNotAbs
	}
	return filepath.Clean(raw), nil
}

// isWindowsHomePrefix reports the "~\" home anchor; on Unix a backslash is
// an ordinary file-name character, so only "/" anchors a home path there.
func isWindowsHomePrefix(raw string) bool {
	return filepath.Separator == '\\' && strings.HasPrefix(raw, `~\`)
}

// validateProbePaths checks one class of locally declared probe paths
// (#1079): every entry must resolve through ResolveDeclaredPath (an
// absolute path or a home-anchored ~/ path), and duplicates within the
// class are refused — they would make the Index correlation ambiguous.
// Errors name only the config field and the kind of problem, never the
// path or the home directory.
func validateProbePaths(kind string, paths []string) error {
	field := probePathLabel(kind)
	home, homeErr := os.UserHomeDir()
	seen := make(map[string]bool, len(paths))
	for _, decl := range paths {
		if homeErr != nil && strings.HasPrefix(strings.TrimSpace(decl), "~") {
			return fmt.Errorf("%s: %w", field, errProbePathHome)
		}
		resolved, err := ResolveDeclaredPath(decl, home)
		if errors.Is(err, errProbePathEmpty) {
			return fmt.Errorf("%s entries must not be empty", field)
		}
		if err != nil {
			return fmt.Errorf("%s entries must be absolute or begin with ~/", field)
		}
		if seen[resolved] {
			return fmt.Errorf("%s contains a duplicate entry", field)
		}
		seen[resolved] = true
	}
	return nil
}
