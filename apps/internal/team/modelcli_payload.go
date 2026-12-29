package team

// Verified managed npm payload recognition for native model CLI launches.
//
// The initializer (apps/internal/bootstrap/tools_modelcli.go) publishes
// every managed model CLI as an npm global prefix that it prepared under
// a lock, audited against the official registry, probe-verified at the
// pinned version and only then renamed into place with a completion
// marker inside:
//
//	<prefix>/clickvibe-model-cli.json
//	<prefix>/bin/<cli>            (symlink into the package)
//	<prefix>/lib/node_modules/<package>/...   (Unix global prefix)
//	<prefix>/node_modules/<package>/...       (Windows global prefix)
//
// On the macOS default-deny read boundary the launch's own executable
// grant covers only the resolved entry file, so a Node launcher would
// start and then fail on its first require() of the package payload, and
// a vendored native binary sibling could not exec. The recognition here
// derives the one additional read grant that closes exactly that gap:
// the entry's own package payload directory.
//
// The lexical prefix convention is never trusted alone. The grant exists
// only when the resolved entry file provably lies inside the published
// layout: an ancestor directory named node_modules sits directly under a
// prefix whose completion marker exists, parses, records a model-cli
// install of the same CLI name, and whose declared package path both
// matches the entry's location under node_modules and is a real package
// (a package.json regular file). Anything else — a host or user install,
// a copied marker, a package declared different from the entry's
// location, a missing or special-file package.json — yields no grant and
// the launch keeps the entry-file-only behavior it had before. The grant
// is a read-only subpath of exactly that package directory: never the
// prefix, never a PATH directory, never a sibling package, and nothing
// becomes writable.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// managedModelCLIMarkerName is the completion record the initializer
// writes into a managed prefix before publication (single authoritative
// writer: apps/internal/bootstrap/tools_modelcli.go, which owns the same
// constant on the preparation side; team cannot import bootstrap because
// bootstrap already imports team).
const managedModelCLIMarkerName = "clickvibe-model-cli.json"

// managedModelCLIMarker is the subset of the completion record the grant
// derivation reads. Extra fields recorded by the initializer are ignored.
type managedModelCLIMarker struct {
	Tool    string `json:"tool"`
	Name    string `json:"name"`
	Package string `json:"package"`
}

// modelCLIPayloadDir reports the exact package payload directory of a
// managed npm model CLI prefix when the resolved entry file provably lies
// inside it, or "" when no verified payload applies.
func modelCLIPayloadDir(cliName, entry string) string {
	if cliName == "" || entry == "" {
		return ""
	}
	current := filepath.Dir(filepath.Clean(entry))
	for current != string(filepath.Separator) && current != "." && current != "" {
		if filepath.Base(current) == "node_modules" {
			if payload := nodeModulesPayloadDir(cliName, current, filepath.Clean(entry)); payload != "" {
				return payload
			}
		}
		current = filepath.Dir(current)
	}
	return ""
}

// nodeModulesPayloadDir validates one node_modules candidate: an ancestor
// of it must hold a managed prefix completion marker naming this CLI, the
// marker's package must name the directory the entry actually lives in,
// and that package must be present with a package.json regular file.
func nodeModulesPayloadDir(cliName, nodeModulesDir, entry string) string {
	prefix := ""
	for p := filepath.Dir(nodeModulesDir); ; p = filepath.Dir(p) {
		if _, err := os.Lstat(filepath.Join(p, managedModelCLIMarkerName)); err == nil {
			prefix = p
			break
		}
		if p == string(filepath.Separator) || p == "." || p == "" || p == filepath.Dir(p) {
			return ""
		}
	}
	data, err := os.ReadFile(filepath.Join(prefix, managedModelCLIMarkerName))
	if err != nil {
		return ""
	}
	var m managedModelCLIMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return ""
	}
	if m.Tool != "model-cli" || m.Name != cliName || !validNPMPackageDirName(m.Package) {
		// An npm package name is unscoped or @scope/name; anything else is
		// not a name the initializer records for a prefix install.
		return ""
	}
	packageDir := filepath.Join(nodeModulesDir, filepath.FromSlash(m.Package))
	if packageDir == nodeModulesDir {
		return ""
	}
	rel, err := filepath.Rel(packageDir, entry)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		// The declared package must be exactly the one the entry was
		// resolved from — never a sibling package of the prefix.
		return ""
	}
	fi, err := os.Stat(filepath.Join(packageDir, "package.json"))
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	if fi, err := os.Stat(packageDir); err != nil || !fi.IsDir() {
		return ""
	}
	return packageDir
}

// validNPMPackageDirName reports whether one npm package name can name a
// directory under node_modules: unscoped names as one segment, scoped
// names as exactly two @-prefixed-and-named segments.
func validNPMPackageDirName(name string) bool {
	if name == "" || strings.HasPrefix(name, "@") {
		scope, pkg, found := strings.Cut(name, "/")
		return found && strings.HasPrefix(scope, "@") && len(scope) > 1 && pkg != "" && !strings.Contains(pkg, "/")
	}
	return !strings.Contains(name, "/")
}
