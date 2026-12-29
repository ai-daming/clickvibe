package checkenv

// Shared stable-version and range parsing for declared hard toolchain
// constraints (issue #1020 conflict detection and issue #1021 execution
// preparation). Keeping one parser here means checkenv's conflict check and
// the execution-preparation selection apply exactly the same supported range
// syntax; callers never maintain a second semver dialect. Unsupported forms
// (OR ranges, dist-tags, lts/* aliases, pre-releases, hyphen ranges) are
// reported as not parseable so the caller can state an explicit inability to
// verify instead of guessing or silently relaxing the hard fact.

import (
	"fmt"
	"strconv"
	"strings"
)

// Version is a stable numeric three-part release version.
type Version [3]int

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

// CompareVersions compares two stable release versions.
func CompareVersions(a, b Version) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// ParseStableVersion parses an already-complete stable three-part numeric
// version (an optional leading "v" is accepted). Pre-release or development
// markers do not parse.
func ParseStableVersion(raw string) (Version, bool) {
	var out Version
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		if part == "" {
			return out, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return out, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// CanonicalReleaseVersion canonicalizes a release version token to the
// three-part stable form the supply layer names: an optional leading "v" is
// stripped and one- or two-part versions pad ".0". Pre-release, tag and
// wildcard tokens are refused.
func CanonicalReleaseVersion(raw string) (Version, string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return Version{}, "", false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return Version{}, "", false
	}
	for _, p := range parts {
		if p == "" {
			return Version{}, "", false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return Version{}, "", false
			}
		}
	}
	for len(parts) < 3 {
		parts = append(parts, "0")
	}
	v, ok := ParseStableVersion(strings.Join(parts, "."))
	if !ok {
		return Version{}, "", false
	}
	return v, v.String(), true
}

type versionBound struct {
	v   Version
	inc bool
	set bool
}

// VersionRange is a conjunction of lower/upper stable-version bounds.
// The zero value is unconstrained.
type VersionRange struct {
	lo versionBound
	hi versionBound
}

// ExactVersionRange returns the singleton range containing exactly v.
func ExactVersionRange(v Version) VersionRange {
	return VersionRange{
		lo: versionBound{v: v, inc: true, set: true},
		hi: versionBound{v: v, inc: true, set: true},
	}
}

// AtLeastVersion returns the minimum range >= v.
func AtLeastVersion(v Version) VersionRange {
	return VersionRange{lo: versionBound{v: v, inc: true, set: true}}
}

// ExactPin reports whether the range pins one exact stable version.
func (r VersionRange) ExactPin() (Version, bool) {
	if r.lo.set && r.hi.set && r.lo.v == r.hi.v && r.lo.inc && r.hi.inc {
		return r.lo.v, true
	}
	return Version{}, false
}

// Empty reports a provably empty interval.
func (r VersionRange) Empty() bool {
	if r.lo.set && r.hi.set {
		c := CompareVersions(r.lo.v, r.hi.v)
		if c > 0 {
			return true
		}
		if c == 0 {
			return !r.lo.inc || !r.hi.inc
		}
	}
	return false
}

// Satisfies reports whether v lies inside the range.
func (r VersionRange) Satisfies(v Version) bool {
	if r.lo.set {
		c := CompareVersions(v, r.lo.v)
		if c < 0 || (c == 0 && !r.lo.inc) {
			return false
		}
	}
	if r.hi.set {
		c := CompareVersions(v, r.hi.v)
		if c > 0 || (c == 0 && !r.hi.inc) {
			return false
		}
	}
	return true
}

// Intersect returns the conjunction of two ranges.
func (r VersionRange) Intersect(o VersionRange) VersionRange {
	out := VersionRange{lo: r.lo, hi: r.hi}
	if o.lo.set {
		if !out.lo.set {
			out.lo = o.lo
		} else {
			c := CompareVersions(o.lo.v, out.lo.v)
			if c > 0 {
				out.lo = o.lo
			} else if c == 0 && !o.lo.inc {
				out.lo.inc = false
			}
		}
	}
	if o.hi.set {
		if !out.hi.set {
			out.hi = o.hi
		} else {
			c := CompareVersions(o.hi.v, out.hi.v)
			if c < 0 {
				out.hi = o.hi
			} else if c == 0 && !o.hi.inc {
				out.hi.inc = false
			}
		}
	}
	return out
}

// MinimumRelease picks a reasonable stable release inside a non-empty
// range without consulting the network or guessing patch levels: an
// inclusive lower bound is used directly, an exclusive lower bound advances
// to the next minor ".0" when that stays in range (rather than inventing a
// possibly unpublished patch), and an upper-only range starts from the
// nearest stable ".0" below the bound.
func (r VersionRange) MinimumRelease() (Version, bool) {
	if r.Empty() {
		return Version{}, false
	}
	if r.lo.set {
		if r.lo.inc {
			if r.Satisfies(r.lo.v) {
				return r.lo.v, true
			}
		} else {
			m := r.lo.v
			for _, c := range []Version{
				{m[0], m[1] + 1, 0},
				{m[0], m[1], m[2] + 1},
				{m[0] + 1, 0, 0},
			} {
				if r.Satisfies(c) {
					return c, true
				}
			}
		}
	}
	if r.hi.set {
		if r.hi.inc && r.Satisfies(r.hi.v) {
			return r.hi.v, true
		}
		u := r.hi.v
		var cands []Version
		if u[1] > 0 {
			cands = append(cands, Version{u[0], u[1] - 1, 0})
		}
		if u[0] > 0 {
			cands = append(cands, Version{u[0] - 1, 0, 0})
		}
		if u[2] > 0 {
			cands = append(cands, Version{u[0], u[1], u[2] - 1})
		}
		cands = append(cands, Version{0, 0, 0})
		for _, c := range cands {
			if r.Satisfies(c) {
				return c, true
			}
		}
	}
	if r.Satisfies(Version{0, 0, 0}) {
		return Version{0, 0, 0}, true
	}
	return Version{}, false
}

// partialVersion is one parsed version token with its precision and whether
// it used an x-wildcard component.
type partialVersion struct {
	v         Version
	precision int // number of numeric components, 1..3
	wildcard  bool
}

func parsePartial(raw string) (partialVersion, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return partialVersion{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return partialVersion{}, false
	}
	var out partialVersion
	sawWildcard := false
	numeric := make([]int, 0, 3)
	for _, p := range parts {
		if p == "" {
			return partialVersion{}, false
		}
		if p == "x" || p == "X" || p == "*" {
			sawWildcard = true
			continue
		}
		if sawWildcard {
			return partialVersion{}, false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return partialVersion{}, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return partialVersion{}, false
		}
		numeric = append(numeric, n)
	}
	if len(numeric) == 0 {
		return partialVersion{}, false
	}
	out.precision = len(numeric)
	out.wildcard = sawWildcard || len(parts) != len(numeric)
	for i := 0; i < 3; i++ {
		if i < len(numeric) {
			out.v[i] = numeric[i]
		}
	}
	return out, true
}

// VersionLine reports whether raw is a bare one- or two-part numeric
// compatibility line (an optional leading "v" is accepted) and returns its
// canonical line spelling ("22", "22.14", "1.27"). Wildcards, ranges and
// three-part exact pins are not lines.
func VersionLine(raw string) (string, bool) {
	p, ok := parsePartial(strings.TrimSpace(raw))
	if !ok || p.wildcard || p.precision >= 3 {
		return "", false
	}
	parts := make([]string, p.precision)
	for i := 0; i < p.precision; i++ {
		parts[i] = strconv.Itoa(p.v[i])
	}
	return strings.Join(parts, "."), true
}

// CombineCompatibilityLines merges prefix-compatible compatibility lines
// into the most specific one ("3" beside "3.12" -> "3.12"). Lines on
// different version lines are a conflict; empty input is a caller error.
func CombineCompatibilityLines(lines []string) (string, error) {
	if len(lines) == 0 {
		return "", fmt.Errorf("no compatibility line among the declared versions")
	}
	chosen := lines[0]
	for _, l := range lines[1:] {
		if l == chosen || strings.HasPrefix(chosen, l+".") {
			continue
		}
		if strings.HasPrefix(l, chosen+".") {
			chosen = l
			continue
		}
		return "", fmt.Errorf("conflicting declared version lines %s and %s", chosen, l)
	}
	return chosen, nil
}

// VersionDimensionRange parses one hard version declaration into the range
// it constrains: a bare short numeric token is a compatibility line (its
// whole [line, next-line) range), otherwise the shared ParseVersionConstraint
// syntax applies. Conflict detection and execution-preparation selection
// therefore agree on short declarations.
func VersionDimensionRange(raw string) (VersionRange, bool) {
	if p, ok := parsePartial(strings.TrimSpace(raw)); ok && !p.wildcard && p.precision < 3 {
		return xWildcardRange(p), true
	}
	return ParseVersionConstraint(raw)
}

func nextPrecision(p partialVersion) Version {
	switch p.precision {
	case 1:
		return Version{p.v[0] + 1, 0, 0}
	case 2:
		return Version{p.v[0], p.v[1] + 1, 0}
	default:
		return Version{p.v[0], p.v[1], p.v[2] + 1}
	}
}

func xWildcardRange(p partialVersion) VersionRange {
	return VersionRange{
		lo: versionBound{v: p.v, inc: true, set: true},
		hi: versionBound{v: nextPrecision(p), inc: false, set: true},
	}
}

func caretUpper(p partialVersion) Version {
	if p.precision == 1 || p.v[0] > 0 {
		return Version{p.v[0] + 1, 0, 0}
	}
	if p.precision == 2 || p.v[1] > 0 {
		return Version{0, p.v[1] + 1, 0}
	}
	return Version{0, 0, p.v[2] + 1}
}

func tildeUpper(p partialVersion) Version {
	if p.precision == 1 {
		return Version{p.v[0] + 1, 0, 0}
	}
	return Version{p.v[0], p.v[1] + 1, 0}
}

func parseConstraintPart(tok string) (VersionRange, bool) {
	type opDef struct {
		text string
	}
	op := ""
	for _, cand := range []string{">=", "<=", ">", "<", "=", "^", "~"} {
		if strings.HasPrefix(tok, cand) {
			op = cand
			break
		}
	}
	rest := strings.TrimSpace(tok[len(op):])
	if rest == "" {
		return VersionRange{}, false
	}
	p, ok := parsePartial(rest)
	if !ok {
		return VersionRange{}, false
	}
	switch op {
	case "^":
		return VersionRange{
			lo: versionBound{v: p.v, inc: true, set: true},
			hi: versionBound{v: caretUpper(p), inc: false, set: true},
		}, true
	case "~":
		return VersionRange{
			lo: versionBound{v: p.v, inc: true, set: true},
			hi: versionBound{v: tildeUpper(p), inc: false, set: true},
		}, true
	case "", "=":
		if p.wildcard {
			return xWildcardRange(p), true
		}
		return ExactVersionRange(p.v), true
	case ">=":
		return VersionRange{lo: versionBound{v: p.v, inc: true, set: true}}, true
	case ">":
		if p.precision < 3 || p.wildcard {
			return VersionRange{lo: versionBound{v: nextPrecision(p), inc: true, set: true}}, true
		}
		return VersionRange{lo: versionBound{v: p.v, inc: false, set: true}}, true
	case "<=":
		if p.precision < 3 || p.wildcard {
			return VersionRange{hi: versionBound{v: nextPrecision(p), inc: false, set: true}}, true
		}
		return VersionRange{hi: versionBound{v: p.v, inc: true, set: true}}, true
	case "<":
		return VersionRange{hi: versionBound{v: p.v, inc: false, set: true}}, true
	}
	return VersionRange{}, false
}

// ParseVersionConstraint parses the supported hard range syntax: exact
// pins, comparators (>=, >, <=, <, =), caret/tilde ranges, x-wildcards and
// AND-joined lists. It returns false for anything outside that set (OR,
// dist-tags, aliases, pre-releases) instead of guessing.
func ParseVersionConstraint(raw string) (VersionRange, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "||") {
		return VersionRange{}, false
	}
	if s == "*" || s == "x" || s == "X" {
		return VersionRange{}, true
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return VersionRange{}, false
	}
	var out VersionRange
	for i, f := range fields {
		r, ok := parseConstraintPart(f)
		if !ok {
			return VersionRange{}, false
		}
		if i == 0 {
			out = r
		} else {
			out = out.Intersect(r)
		}
	}
	return out, true
}
