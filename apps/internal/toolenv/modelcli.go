// Managed npm model CLI contract shared by the standalone initialization
// entry (apps/internal/bootstrap, the single writer of managed prefixes)
// and the Runner's launch boundary (apps/internal/team, the consumer that
// grants the verified payload). One authoritative source for the pinned
// official packages, the completion-record format, the global-prefix
// layout and the verified-payload recognition, so the writer and the
// consumer can never drift apart.
//
// The recognition here is bounded by construction: it derives the one
// exact installed prefix from the configured launcher's canonical target
// (a resolved entry file whose path contains the prefix's global
// node_modules directory), reads only that prefix's own completion marker
// with a regular-file and size bound, and never walks arbitrary ancestor
// directories — so no private directory above the prefix is ever scanned
// and a marker copied elsewhere proves nothing.
package toolenv

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ModelCLIPin is one pinned official npm package and the published
// integrity of its top-level tarball.
type ModelCLIPin struct {
	Package   string
	Version   string
	Integrity string
}

// PackageSpec returns the package@version string npm installs.
func (p ModelCLIPin) PackageSpec() string { return p.Package + "@" + p.Version }

// TarballURL is the deterministic official registry tarball URL for the
// pin. registry is the official registry base URL (with trailing slash).
func (p ModelCLIPin) TarballURL(registry string) string {
	base := p.Package
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return registry + p.Package + "/-/" + base + "-" + p.Version + ".tgz"
}

// ModelCLIPins maps each supported model CLI to the pinned official npm
// package it is prepared from. The integrity is the registry's published
// top-level dist.integrity (sha512); bumping a pin updates both.
var ModelCLIPins = map[string]ModelCLIPin{
	"codex": {
		Package:   "@openai/codex",
		Version:   "0.180.0",
		Integrity: "sha512-zzTQhaseqFwVMeOSQmZEsNfdB/WfNwntpu2AQ9LBpolgdCPJswsdPSbjqT4e4jzrUjM/bcNyCtzoVEfk3UUNXA==",
	},
	"claude": {
		Package:   "@anthropic-ai/claude-code",
		Version:   "2.1.358",
		Integrity: "sha512-vOhjx8df1dHH0dG1bIX7ww+xQaYmbZYbAgwHYNZzLPq78/iDfGthO9tBUbtu2sSuLacgtzAUTRrjlXWq/KfX6A==",
	},
	"pi": {
		Package:   "@earendil-works/pi-coding-agent",
		Version:   "1.12.0",
		Integrity: "sha512-DI7YaoRnLoudJD1Foj+eN1aqTuXowMkM8Biix+IAstlSNPOMSdcESqQO8/YGLenf/JZOBzt5Cgc4FZs+ZANtXQ==",
	},
}

// ModelCLIMarkerName is the completion record the initializer writes into
// a managed prefix before atomic publication. A prefix without a matching
// record is never executed or treated as ready.
const ModelCLIMarkerName = "clickvibe-model-cli.json"

// ModelCLIMarker is the completion record of a managed prefix. It records
// exactly what the initializer pinned and verified before publication.
type ModelCLIMarker struct {
	Tool      string `json:"tool"`
	Name      string `json:"name"`
	Package   string `json:"package"`
	Version   string `json:"version"`
	Integrity string `json:"integrity"`
}

// maxModelCLIMarkerBytes bounds one completion record. The initializer
// writes a few hundred bytes; anything larger is not a record.
const maxModelCLIMarkerBytes = 64 << 10

// ValidNPMPackageDirName reports whether one npm package name can name a
// directory under node_modules: an unscoped name as one segment, or a
// scoped name as exactly two segments @scope/name. Every segment must be
// non-empty and must not be a dot segment ("." or ".."), so the name can
// only ever denote a location directly inside node_modules.
func ValidNPMPackageDirName(name string) bool {
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, "@") {
		seg := strings.Split(name, "/")
		return len(seg) == 2 && validNPMScopeSegment(seg[0]) && validNPMSegment(seg[1])
	}
	return !strings.Contains(name, "/") && validNPMSegment(name)
}

func validNPMSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "\\/")
}

func validNPMScopeSegment(s string) bool {
	return strings.HasPrefix(s, "@") && len(s) > 1 && validNPMSegment(s)
}

// ModelCLIPrefixBinDir returns the directory holding the npm launcher shim
// for a prefix: bin/ on Unix, the prefix root itself on Windows (npm puts
// <name>.cmd/.ps1 directly in the global prefix on Windows).
func ModelCLIPrefixBinDir(prefix, goos string) string {
	if goos == "windows" {
		return prefix
	}
	return filepath.Join(prefix, "bin")
}

// ModelCLINodeModulesDir returns the node_modules directory of a global
// npm prefix on goos.
func ModelCLINodeModulesDir(prefix, goos string) string {
	if goos == "windows" {
		return filepath.Join(prefix, "node_modules")
	}
	return filepath.Join(prefix, "lib", "node_modules")
}

// MarkerMatchesPin reports whether one completion record is exactly the
// initializer's published record for cliName under the given pin.
func MarkerMatchesPin(m ModelCLIMarker, cliName string, pin ModelCLIPin) bool {
	return m.Tool == "model-cli" && m.Name == cliName && m.Package == pin.Package &&
		m.Version == pin.Version && m.Integrity == pin.Integrity
}

// ReadModelCLIMarker reads the completion record of a managed prefix. The
// record must be a real regular file (never a symlink or special file) of
// bounded size directly inside prefix.
func ReadModelCLIMarker(prefix string) (ModelCLIMarker, error) {
	path := filepath.Join(prefix, ModelCLIMarkerName)
	fi, err := os.Lstat(path)
	if err != nil {
		return ModelCLIMarker{}, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ModelCLIMarker{}, fmt.Errorf("%s is not a real regular file", path)
	}
	if fi.Size() > maxModelCLIMarkerBytes {
		return ModelCLIMarker{}, fmt.Errorf("%s is larger than the record bound (%d bytes)", path, fi.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ModelCLIMarker{}, err
	}
	var m ModelCLIMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return ModelCLIMarker{}, fmt.Errorf("parse %s: %w", ModelCLIMarkerName, err)
	}
	return m, nil
}

// WriteModelCLIMarker writes the completion record into a staged prefix
// (atomic temp+rename inside the prefix) before publication.
func WriteModelCLIMarker(prefix string, m ModelCLIMarker) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := filepath.Join(prefix, "."+ModelCLIMarkerName+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write model-cli completion record: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(prefix, ModelCLIMarkerName)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("publish model-cli completion record: %w", err)
	}
	return nil
}

// ModelCLIPayloadDir reports the verified dependency payload directory of
// a managed npm model CLI — the global node_modules directory of the one
// prefix the resolved entry file was installed into — or "" when no
// verified payload applies.
//
// The prefix is derived from the launcher's canonical target, never from a
// convention alone: entry is symlink-resolved, and its path must name the
// prefix's global node_modules (<prefix>/lib/node_modules on Unix,
// <prefix>/node_modules on Windows) with the prefix's completion marker
// sitting directly inside the derived prefix. The derivation touches only
// that one candidate prefix per node_modules occurrence in the resolved
// path — never arbitrary ancestors — and a marker copied anywhere else is
// never read. The record must be the initializer's exact published pin for
// cliName (package identity, pinned version and published integrity), and
// the resolved entry must lie inside the pinned package's own directory.
//
// The payload is the whole node_modules directory, not only the pinned
// package: npm hoists required and optional dependencies — the platform
// binaries of Codex and Claude (@openai/codex-linux-x64,
// @anthropic-ai/claude-code-linux-x64) and, for Pi, dozens of transitive
// packages — to sibling positions the CLI's require() graph resolves at
// runtime. Every tarball in that directory was integrity-verified against
// official registry metadata during the initializer's pinned install, so
// it is exactly the verified dependency payload, never an arbitrary
// sibling or PATH folder.
func ModelCLIPayloadDir(cliName, entry string) string {
	if cliName == "" || entry == "" {
		return ""
	}
	pin, ok := ModelCLIPins[cliName]
	if !ok {
		return ""
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(entry))
	if err != nil {
		return ""
	}
	parts := strings.Split(real, string(os.PathSeparator))
	// Candidate node_modules occurrences, innermost first: a nested
	// transitive-dependency node_modules fails its structure check and
	// falls through to the owning prefix's global one.
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "node_modules" {
			continue
		}
		var prefixParts []string
		switch runtime.GOOS {
		case "windows":
			prefixParts = parts[:i]
		default:
			if i < 1 || parts[i-1] != "lib" {
				continue
			}
			prefixParts = parts[:i-1]
		}
		if len(prefixParts) == 0 {
			continue
		}
		prefix := filepath.Join(prefixParts...)
		if runtime.GOOS != "windows" {
			// The split dropped the leading separator; restore it so the
			// derived prefix stays absolute.
			prefix = string(os.PathSeparator) + prefix
		}
		if nm := modelCLIPayloadUnderPrefix(cliName, pin, prefix, real); nm != "" {
			return nm
		}
	}
	return ""
}

// modelCLIPayloadUnderPrefix validates one candidate prefix: a real
// directory (not a symlink) holding the initializer's exact completion
// record for cliName, with a real global node_modules directory whose
// pinned package contains the resolved entry. It returns that
// node_modules directory, or "" on any mismatch.
func modelCLIPayloadUnderPrefix(cliName string, pin ModelCLIPin, prefix, real string) string {
	fi, err := os.Lstat(prefix)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return ""
	}
	m, err := ReadModelCLIMarker(prefix)
	if err != nil || !MarkerMatchesPin(m, cliName, pin) || !ValidNPMPackageDirName(m.Package) {
		return ""
	}
	nm := ModelCLINodeModulesDir(prefix, runtime.GOOS)
	fi, err = os.Lstat(nm)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return ""
	}
	packageDir := filepath.Join(nm, filepath.FromSlash(m.Package))
	if packageDir == nm {
		return ""
	}
	rel, err := filepath.Rel(packageDir, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		// The resolved entry must lie inside the pinned package's own
		// directory — never a sibling or an unrelated tree.
		return ""
	}
	// Every directory from the pinned package down to the entry must be a
	// real directory (the resolved path cannot contain symlinks, but this
	// also rejects a package directory that is itself not a real dir).
	for d := filepath.Dir(real); ; d = filepath.Dir(d) {
		fi, err := os.Lstat(d)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return ""
		}
		if d == packageDir {
			break
		}
		if len(d) <= len(prefix) {
			return ""
		}
	}
	return nm
}
