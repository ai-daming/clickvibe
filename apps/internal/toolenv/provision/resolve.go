// Version resolution for the managed tool families. Exact #1019
// families (Go, Node.js) and pnpm keep the requested exact version. JDK
// and Python accept either an exact published release token or a
// compatibility line ("21", "3", "3.12"): a compatible published release
// already in the cache is reused first, otherwise the pinned official
// release metadata resolves the request to one exact stable release token
// that is stored under its exact version directory and manifest.
package provision

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// resolveSpecFor resolves a requested spec to the exact release token to
// store. It is a variable only so tests can pin fixture resolution
// without any network.
var resolveSpecFor = officialResolveSpec

// officialResolveSpec resolves compatibility lines for the language
// toolchains from their pinned official release metadata. pnpm is already
// exact and passes through unchanged; Go and Node.js resolve short
// declarations (go.mod "go 1.27", .node-version "22"/"22.14") from their
// official release listings so no bare-name archive is ever constructed.
func officialResolveSpec(ctx context.Context, spec toolenv.Spec, goos, goarch string) (string, error) {
	switch spec.Tool {
	case toolenv.JDK:
		return resolveJDKVersion(ctx, spec, goos, goarch)
	case toolenv.Python:
		return resolvePythonVersion(ctx, spec, goos, goarch)
	case toolenv.Go:
		return resolveGoVersion(ctx, spec, goos, goarch)
	case toolenv.Node:
		return resolveNodeVersion(ctx, spec, goos, goarch)
	case toolenv.Pnpm:
		return spec.Version, nil
	default:
		return "", fmt.Errorf("resolve %s %s: unsupported tool family", spec.Tool, spec.Version)
	}
}

// compatibilityLineRequest reports whether spec asks for a compatibility
// line rather than one exact release: JDK/Python accept lines by design;
// Go/Node accept the short numeric declarations their project files use.
// pnpm is always exact.
func compatibilityLineRequest(spec toolenv.Spec) bool {
	switch spec.Tool {
	case toolenv.JDK, toolenv.Python:
		return true
	case toolenv.Go, toolenv.Node:
		parts, ok := numericParts(strings.TrimPrefix(spec.Version, "v"))
		return ok && len(parts) < 3
	}
	return false
}

// findCompatibleRelease scans published releases of spec.Tool for the
// host under parent and returns the best release whose exact manifest is
// valid and satisfies the requested line/version. A caller version filter
// (WithVersionFilter) additionally constrains every candidate. Invalid,
// symlinked or unrelated entries are skipped, never reused. A missing
// parent is simply "no candidate".
func findCompatibleRelease(ctx context.Context, parent string, spec toolenv.Spec, goos, goarch string) (string, bool, error) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("acquire %s %s on %s/%s: scan published releases in %s: %w", spec.Tool, spec.Version, goos, goarch, parent, err)
	}
	var candidates []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		exact := toolenv.Spec{Tool: spec.Tool, Version: name}
		if !exact.Valid() {
			continue
		}
		dir := filepath.Join(parent, name)
		if err := toolenv.Validate(dir, exact, goos, goarch); err != nil {
			continue
		}
		if !toolenv.Satisfies(spec.Version, name) {
			continue
		}
		if !acceptsVersion(ctx, name) {
			continue
		}
		candidates = append(candidates, name)
	}
	if len(candidates) == 0 {
		return "", false, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		// Prefer an exact spelling of the request when several builds are
		// compatible (Temurin 21.0.5+11 matches 21.0.5+12 under Satisfies).
		if candidates[i] == spec.Version || candidates[j] == spec.Version {
			return candidates[i] == spec.Version && candidates[j] != spec.Version
		}
		return comparePublishedVersions(candidates[i], candidates[j]) > 0
	})
	return candidates[0], true, nil
}

// comparePublishedVersions orders two exact release tokens by their
// numeric core components first (ignoring "+build" metadata as
// toolenv.Satisfies does), then by a numeric build/date suffix when
// present, then lexicographically as a stable tiebreak.
func comparePublishedVersions(a, b string) int {
	acore, abuild := splitVersionToken(a)
	bcore, bbuild := splitVersionToken(b)
	ac, aok := numericParts(acore)
	bc, bok := numericParts(bcore)
	if aok && bok {
		n := len(ac)
		if len(bc) > n {
			n = len(bc)
		}
		for i := 0; i < n; i++ {
			av, bv := 0, 0
			if i < len(ac) {
				av = ac[i]
			}
			if i < len(bc) {
				bv = bc[i]
			}
			if av != bv {
				if av > bv {
					return 1
				}
				return -1
			}
		}
	}
	if abuild != bbuild {
		if abuild > bbuild {
			return 1
		}
		return -1
	}
	return strings.Compare(a, b)
}

// splitVersionToken splits "21.0.5+11-LTS" into core "21.0.5" and build
// "11"; a missing build is empty. Non-numeric suffixes after the first
// build token are left out of the ordering key.
func splitVersionToken(v string) (core, build string) {
	v = strings.TrimPrefix(v, "v")
	core = v
	if i := strings.IndexByte(v, '+'); i >= 0 {
		core = v[:i]
		build = v[i+1:]
		if j := strings.IndexAny(build, "-."); j >= 0 {
			build = build[:j]
		}
	}
	return core, build
}

func numericParts(v string) ([]int, bool) {
	if v == "" {
		return nil, false
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil, false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return nil, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// exactPnpmVersion reports whether a pnpm request names one exact version
// (all dotted numeric components, at least major.minor.patch) rather than
// a compatibility line. pnpm is selected by the exact version a project
// declares.
func exactPnpmVersion(v string) bool {
	parts, ok := numericParts(v)
	return ok && len(parts) >= 3
}

func exactPnpmError(spec toolenv.Spec, goos, goarch string) error {
	return fmt.Errorf("acquire %s %q on %s/%s: pnpm must be requested at an exact version such as 10.34.10 (compatibility lines are not resolved); declare an exact packageManager version and retry", spec.Tool, spec.Version, goos, goarch)
}

// supplyFailure wraps a source/metadata failure with the tool, host
// platform, required condition and a recovery hint while preserving the
// underlying cause for errors.Is/As and diagnostic evidence.
func supplyFailure(spec toolenv.Spec, goos, goarch, condition string, err error) error {
	return fmt.Errorf("%s %s on %s/%s: %s: %w; check network access and the official release metadata, then retry (existing releases are preserved)", spec.Tool, spec.Version, goos, goarch, condition, err)
}

// ensureResolvedCompatible guards against a resolver returning a token
// that does not actually satisfy the requested line.
func ensureResolvedCompatible(requested toolenv.Spec, exact string, goos, goarch string) error {
	if exactSpec := (toolenv.Spec{Tool: requested.Tool, Version: exact}); !exactSpec.Valid() {
		return fmt.Errorf("resolve %s %q on %s/%s: official metadata produced unusable release token %q", requested.Tool, requested.Version, goos, goarch, exact)
	}
	if !toolenv.Satisfies(requested.Version, exact) {
		return fmt.Errorf("resolve %s %q on %s/%s: official metadata selected %q, which does not satisfy the request; update the version declaration or retry after metadata refresh", requested.Tool, requested.Version, goos, goarch, exact)
	}
	return nil
}
