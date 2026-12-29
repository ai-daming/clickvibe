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

func chooseRequestedVersion(tool toolenv.Tool, constraints []string) (string, error) {
	var raw []string
	for _, c := range constraints {
		c = strings.TrimSpace(c)
		if c != "" {
			raw = appendUnique(raw, c)
		}
	}
	switch tool {
	case toolenv.Go:
		if len(raw) == 0 {
			return defaultGoVersion, nil
		}
		var exact []string
		for _, c := range raw {
			if isNumericVersionString(c) {
				exact = appendUnique(exact, strings.TrimPrefix(c, "v"))
			}
		}
		if len(exact) == 1 {
			return exact[0], nil
		}
		if len(exact) > 1 {
			return "", fmt.Errorf("go: conflicting declared versions %s", strings.Join(exact, ", "))
		}
		return "", fmt.Errorf("go: no exact version among declared constraints %q", strings.Join(raw, ", "))
	case toolenv.Node:
		if len(raw) == 0 {
			return defaultNodeVersion, nil
		}
		var exact, ranges []string
		for _, c := range raw {
			if isNumericVersionString(c) {
				exact = appendUnique(exact, strings.TrimPrefix(c, "v"))
			} else {
				ranges = append(ranges, c)
			}
		}
		if len(exact) > 1 {
			return "", fmt.Errorf("node: conflicting declared versions %s", strings.Join(exact, ", "))
		}
		if len(exact) == 1 {
			for _, r := range ranges {
				if !versionSatisfiesConstraint(exact[0], r) {
					return "", fmt.Errorf("node: declared version %s does not satisfy constraint %q", exact[0], r)
				}
			}
			return exact[0], nil
		}
		ok := true
		for _, r := range ranges {
			if !versionSatisfiesConstraint(defaultNodeVersion, r) {
				ok = false
				break
			}
		}
		if ok {
			return defaultNodeVersion, nil
		}
		return "", fmt.Errorf("node: cannot select an exact release satisfying %q; declare an exact version in .node-version or package.json engines.node", strings.Join(ranges, ", "))
	case toolenv.JDK:
		if len(raw) == 0 {
			return defaultJDKVersion, nil
		}
		var vals []string
		for _, c := range raw {
			if !isNumericVersionString(c) {
				return "", fmt.Errorf("jdk: declared version %q is not a numeric compatibility line", c)
			}
			vals = appendUnique(vals, strings.TrimPrefix(c, "v"))
		}
		if len(vals) != 1 {
			return "", fmt.Errorf("jdk: conflicting declared versions %s", strings.Join(vals, ", "))
		}
		return vals[0], nil
	case toolenv.Python:
		if len(raw) == 0 {
			return defaultPythonVersion, nil
		}
		var vals []string
		for _, c := range raw {
			v := c
			if v == "python" || v == "python3" {
				v = defaultPythonVersion
			}
			if !isNumericVersionString(v) {
				return "", fmt.Errorf("python: declared version %q is not a numeric compatibility line", c)
			}
			vals = appendUnique(vals, strings.TrimPrefix(v, "v"))
		}
		if len(vals) == 1 {
			return vals[0], nil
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
				return "", fmt.Errorf("python: conflicting declared versions %s", strings.Join(vals, ", "))
			} else if len(v) > len(chosen) {
				chosen = v
			}
		}
		if chosen != "" {
			return chosen, nil
		}
		return defaultPythonVersion, nil
	case toolenv.Pnpm:
		if len(raw) == 0 {
			return "", fmt.Errorf("pnpm: project does not declare an exact packageManager version for this command (expected e.g. \"packageManager\": \"pnpm@10.34.10\"); cannot select an authorized release")
		}
		var exact []string
		for _, c := range raw {
			if !isNumericVersionString(c) {
				return "", fmt.Errorf("pnpm: declared version %q is not an exact version", c)
			}
			exact = appendUnique(exact, strings.TrimPrefix(c, "v"))
		}
		if len(exact) != 1 {
			return "", fmt.Errorf("pnpm: conflicting declared versions %s", strings.Join(exact, ", "))
		}
		return exact[0], nil
	}
	return "", fmt.Errorf("%s: unsupported tool family", tool)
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

func compareNumericParts(a, b []int) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// versionSatisfiesConstraint checks a numeric version against a bare
// numeric pin or a simple single comparator range (>=, >, <=, <, =).
// Anything more complex is not proven and returns false.
func versionSatisfiesConstraint(version, constraint string) bool {
	v, ok := numericVersionParts(version)
	if !ok {
		return false
	}
	c := strings.TrimSpace(constraint)
	op := ""
	for _, cand := range []string{">=", "<=", ">", "<", "="} {
		if strings.HasPrefix(c, cand) {
			op = cand
			c = strings.TrimSpace(strings.TrimPrefix(c, cand))
			break
		}
	}
	w, ok := numericVersionParts(c)
	if !ok {
		return false
	}
	cmp := compareNumericParts(v, w)
	switch op {
	case ">=":
		return cmp >= 0
	case ">":
		return cmp > 0
	case "<=":
		return cmp <= 0
	case "<":
		return cmp < 0
	default:
		return cmp == 0
	}
}
