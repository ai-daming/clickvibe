package node

import (
	"errors"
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
// entry, a raw user name like ~other/x — is not a startup error: the probe
// reports it as an unavailable/path-invalid observation at its declaration
// index and the Runner starts and beats normally (#1079 failure contract).
// The declared text is never normalized in place; resolution happens on a
// copy, so the Runner still remembers what was configured while reports
// carry only the Index.

// Sentinel causes of a refused declaration, so callers and tests can
// branch without matching error text.
var (
	errProbePathEmpty    = errors.New("empty declared path")
	errProbePathHome     = errors.New("home directory is unavailable")
	errProbePathNotAbs   = errors.New("declared path must be absolute or home-anchored")
	errProbePathUserOnly = errors.New("only ~/ home-anchored paths are accepted")
)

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
