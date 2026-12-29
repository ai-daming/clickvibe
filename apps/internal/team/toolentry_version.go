package team

// Requested-version selection for the Runner command entry (#1030): turns
// the declared hard facts of one tool family into one exact release token
// or compatibility line for host compatibility checks and provision.Acquire.
// Declarations that cannot be resolved to one authorized request stay an
// explicit error instead of guessing a release.

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// versionTokenParts counts the dotted numeric components of a version
// token without a leading v. It returns 0 for anything that is not a
// plain dotted-numeric token: those are constraint ranges or unproven
// spellings, never release requests.
func versionTokenParts(v string) int {
	parts, ok := numericVersionParts(v)
	if !ok {
		return 0
	}
	return len(parts)
}

// isConstraintRange reports whether a declared value is a comparator
// range (">=20", "<24") rather than a version token.
func isConstraintRange(v string) bool {
	for _, cand := range []string{">=", "<=", ">", "<", "="} {
		if strings.HasPrefix(v, cand) {
			return true
		}
	}
	return false
}

// lineMinimum is deliberately gone: a compatibility line is never
// collapsed to its lowest release — neither to accept a range (the chosen
// exact release must satisfy the range itself, not the line minimum) nor
// to reject one (a line whose upper releases satisfy the range stays
// selectable). See constraintDisjointFromLine for the provable-conflict
// rule.

// combineVersionLines merges prefix-compatible compatibility lines into
// the most specific one ("3" beside "3.12" -> "3.12"). Lines on different
// version lines are a conflict; empty input is a caller error.
func combineVersionLines(lines []string) (string, error) {
	return checkenv.CombineCompatibilityLines(lines)
}

// chooseRequestedVersion turns one tool family's declared hard facts into
// the release request plus the additional comparator constraints that the
// final concrete release (host probe, cached reuse and remote resolution)
// must satisfy. For Node.js, comparator ranges beside a compatibility line
// are returned as constraints instead of being folded into the request:
// the resolved exact release is checked against them at every selection
// point. An exact declared token already satisfied its checked constraints,
// so no extra constraints are returned for it.
func chooseRequestedVersion(tool toolenv.Tool, constraints []string) (string, []string, error) {
	var raw []string
	for _, c := range constraints {
		c = strings.TrimSpace(c)
		if c != "" {
			raw = appendUnique(raw, c)
		}
	}
	// Go and Node.js declarations are facts from the nearest go.mod go
	// directive, .node-version and engines.node. A three-part numeric token
	// names one exact published release; a one- or two-part numeric token
	// (go.mod "go 1.27", .node-version "22" or "22.14") is a compatibility
	// line: any stable release on that same line satisfies it. Exact and
	// line declarations must agree; an exact version wins the request and
	// lines alone are merged to their most specific member.
	switch tool {
	case toolenv.Go:
		if len(raw) == 0 {
			return defaultGoVersion, nil, nil
		}
		var exact, lines []string
		for _, c := range raw {
			v := strings.TrimPrefix(c, "v")
			switch versionTokenParts(v) {
			case 0:
				return "", nil, fmt.Errorf("go: declared version %q is not a numeric release token or compatibility line", c)
			case 1, 2:
				lines = appendUnique(lines, v)
			default:
				exact = appendUnique(exact, v)
			}
		}
		if len(exact) > 1 {
			return "", nil, fmt.Errorf("go: conflicting declared versions %s", strings.Join(exact, ", "))
		}
		if len(exact) == 1 {
			for _, l := range lines {
				if !toolenv.Satisfies(l, exact[0]) {
					return "", nil, fmt.Errorf("go: declared version %s does not satisfy the compatibility line %s", exact[0], l)
				}
			}
			return exact[0], nil, nil
		}
		line, err := combineVersionLines(lines)
		if err != nil {
			return "", nil, fmt.Errorf("go: %v", err)
		}
		return line, nil, nil
	case toolenv.Node:
		if len(raw) == 0 {
			return defaultNodeVersion, nil, nil
		}
		var exact, lines, ranges []string
		for _, c := range raw {
			v := strings.TrimPrefix(c, "v")
			if isConstraintRange(v) {
				ranges = appendUnique(ranges, v)
				continue
			}
			switch versionTokenParts(v) {
			case 0:
				return "", nil, fmt.Errorf("node: declared version %q is not a numeric release token, compatibility line or comparator range", c)
			case 1, 2:
				lines = appendUnique(lines, v)
			default:
				exact = appendUnique(exact, v)
			}
		}
		if len(exact) > 1 {
			return "", nil, fmt.Errorf("node: conflicting declared versions %s", strings.Join(exact, ", "))
		}
		if len(exact) == 1 {
			for _, l := range lines {
				if !toolenv.Satisfies(l, exact[0]) {
					return "", nil, fmt.Errorf("node: declared version %s does not satisfy the compatibility line %s", exact[0], l)
				}
			}
			for _, r := range ranges {
				if !versionSatisfiesConstraint(exact[0], r) {
					return "", nil, fmt.Errorf("node: declared version %s does not satisfy constraint %q", exact[0], r)
				}
			}
			return exact[0], nil, nil
		}
		if len(lines) == 0 {
			// Range-only declarations: the default stays when every range
			// accepts it; otherwise no exact release is authorized here.
			ok := true
			for _, r := range ranges {
				if !versionSatisfiesConstraint(defaultNodeVersion, r) {
					ok = false
					break
				}
			}
			if ok {
				return defaultNodeVersion, nil, nil
			}
			return "", nil, fmt.Errorf("node: cannot select an exact release satisfying %q; declare an exact version in .node-version or package.json engines.node", strings.Join(ranges, ", "))
		}
		line, err := combineVersionLines(lines)
		if err != nil {
			return "", nil, fmt.Errorf("node: %v", err)
		}
		for _, r := range ranges {
			// A provable empty intersection is a conflict; otherwise the
			// range stays a constraint on the final concrete release: the
			// host probe, the cached reuse scan and the official resolution
			// are each checked against it (never against the line minimum,
			// which is neither the release actually run nor an upper bound).
			if constraintDisjointFromLine(line, r) {
				return "", nil, fmt.Errorf("node: declared compatibility line %s and constraint %q have no common release; declare an exact version in .node-version or package.json engines.node", line, r)
			}
		}
		return line, ranges, nil
	case toolenv.JDK:
		if len(raw) == 0 {
			return defaultJDKVersion, nil, nil
		}
		var vals []string
		for _, c := range raw {
			if !isNumericVersionString(c) {
				return "", nil, fmt.Errorf("jdk: declared version %q is not a numeric compatibility line", c)
			}
			vals = appendUnique(vals, strings.TrimPrefix(c, "v"))
		}
		if len(vals) != 1 {
			return "", nil, fmt.Errorf("jdk: conflicting declared versions %s", strings.Join(vals, ", "))
		}
		return vals[0], nil, nil
	case toolenv.Python:
		if len(raw) == 0 {
			return defaultPythonVersion, nil, nil
		}
		var vals []string
		for _, c := range raw {
			v := c
			if v == "python" || v == "python3" {
				v = defaultPythonVersion
			}
			if !isNumericVersionString(v) {
				return "", nil, fmt.Errorf("python: declared version %q is not a numeric compatibility line", c)
			}
			vals = appendUnique(vals, strings.TrimPrefix(v, "v"))
		}
		if len(vals) == 1 {
			return vals[0], nil, nil
		}
		// A generic "3" beside a more specific "3.12" resolves to the
		// specific line; any other distinct declarations stay an error.
		chosen := ""
		for _, v := range vals {
			if v == defaultPythonVersion {
				continue
			}
			if chosen == "" {
				chosen = v
			} else if !strings.HasPrefix(chosen, v+".") && !strings.HasPrefix(v, chosen+".") {
				return "", nil, fmt.Errorf("python: conflicting declared versions %s", strings.Join(vals, ", "))
			} else if len(v) > len(chosen) {
				chosen = v
			}
		}
		if chosen != "" {
			return chosen, nil, nil
		}
		return defaultPythonVersion, nil, nil
	case toolenv.Pnpm:
		if len(raw) == 0 {
			return "", nil, fmt.Errorf("pnpm: project does not declare an exact packageManager version for this command (expected e.g. \"packageManager\": \"pnpm@10.34.10\"); cannot select an authorized release")
		}
		var exact []string
		for _, c := range raw {
			if !isNumericVersionString(c) {
				return "", nil, fmt.Errorf("pnpm: declared version %q is not an exact version", c)
			}
			exact = appendUnique(exact, strings.TrimPrefix(c, "v"))
		}
		if len(exact) != 1 {
			return "", nil, fmt.Errorf("pnpm: conflicting declared versions %s", strings.Join(exact, ", "))
		}
		return exact[0], nil, nil
	}
	return "", nil, fmt.Errorf("%s: unsupported tool family", tool)
}

// isNumericVersionString accepts optional leading v plus dotted numeric
// components only; prerelease/build-suffixed requests stay unproven here
// (the shared Satisfies handles exact published build metadata).
func isNumericVersionString(v string) bool {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" {
		return false
	}
	for _, part := range strings.Split(v, ".") {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func numericVersionParts(v string) ([]int, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" {
		return nil, false
	}
	var out []int
	for _, part := range strings.Split(v, ".") {
		if part == "" {
			return nil, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// versionSatisfiesConstraint checks a stable version against the shared
// checkenv constraint parser (comparators, caret/tilde, wildcards and
// AND-joined lists). An unproven constraint never accepts.
func versionSatisfiesConstraint(version, constraint string) bool {
	v, ok := checkenv.ParseStableVersion(strings.TrimSpace(version))
	if !ok {
		return false
	}
	r, ok := checkenv.ParseVersionConstraint(constraint)
	if !ok {
		return false
	}
	return r.Satisfies(v)
}

// constraintDisjointFromLine reports whether a declared compatibility line
// and a comparator constraint have a provably empty intersection, using the
// shared checkenv range parser: a line spans [line.min, next line up).
// Unproven bounds or lines never report a conflict; uncertainty stays with
// the concrete selection points.
func constraintDisjointFromLine(line, constraint string) bool {
	lr, ok := checkenv.VersionDimensionRange(line)
	if !ok {
		return false
	}
	cr, ok := checkenv.ParseVersionConstraint(constraint)
	if !ok {
		return false
	}
	return lr.Intersect(cr).Empty()
}
