package execprep

// Worktree-derived requirement resolution (issue #1021, wave 2): one
// command entry's hard Go and Node.js version facts from the current
// copy's checkenv snapshot become the exact Requirement the shared
// selection consumes. No version choice is re-implemented by callers and
// nothing is persisted: Resolve derives fresh facts per candidate from
// the same copy the command runs in, through the shared bounded worktree
// Reader (issue #1020), so there is no second parser.
//
// Constraint semantics (hard facts only; recommended versions, CI
// examples, lockfile existence, platform os/cpu sets, python facts and
// package-manager pins never constrain the managed Go/Node selection
// here — they stay visible in the checkenv log and keep the default):
//
//   - a bare stable version pin (optionally leading "v"; a two-part
//     version pads ".0") is exact: the host may be reused only when its
//     probed actual equals the pin, otherwise the pin is provisioned;
//   - a minimum or range (go.mod `go` directive, engines comparators,
//     ^, ~, x-wildcards, and AND-joined lists) keeps a host whose probed
//     actual satisfies the whole range (Exact on the actual) and
//     otherwise provisions the minimal satisfying release;
//   - constraints outside this predicate set (OR ranges, dist-tags,
//     lts/*, pre-releases) do not constrain the selection: the default
//     release stays, and the fact remains in the snapshot for the log;
//   - a provably empty intersection of one family's hard version facts
//     is a typed *ConstraintError carrying every fact with its file
//     provenance — it is a pre-start refusal, never a silent relaxation.

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// constraintErrorLimit bounds a ConstraintError message, like MissingError.
const constraintErrorLimit = 512

// Constraint is one resolved version choice for a managed family.
// Version is the canonical target release (Node leading "v" removed).
// Exact demands host equality before reuse; a non-exact constraint keeps
// any host the shared compatibility rule already accepts.
type Constraint struct {
	Version string
	Exact   bool
}

// ConstraintError reports hard version facts of one family whose
// intersection is provably empty. Every fact keeps its file and entry
// provenance so the conflict names the files that disagree. It is a
// pre-start refusal: no command ran because of it.
type ConstraintError struct {
	Tool    toolenv.Tool
	Command string
	Facts   []checkenv.Fact
}

func (e *ConstraintError) Error() string {
	parts := make([]string, 0, len(e.Facts))
	for _, f := range e.Facts {
		file := f.Origin.File
		if file == "" {
			file = "entry"
		}
		parts = append(parts, fmt.Sprintf("%q (from %s)", f.Constraint, file))
	}
	line := fmt.Sprintf("checkenv: conflicting hard %s constraints for command %q: %s",
		e.Tool, e.Command, strings.Join(parts, " vs "))
	line = strings.ToValidUTF8(line, "\uFFFD")
	line = protocol.ExecutionDiagnosticSummary(line, utf8.RuneCountInString(line))
	return boundMissingLine(line, constraintErrorLimit)
}

// Resolve derives the Requirement for one exact command entry from the
// current copy's checkenv snapshot: it reads the entry's declared files
// through the shared bounded worktree Reader over worktree and turns the
// entry's hard Go and Node.js version facts into per-family constraints.
// The returned Requirement is never nil when the error is nil: with no
// applicable fact for a family it reports ok=false and the built-in
// default release applies.
//
// Resolve never runs repository code and never provisions anything. An
// error is a *ConstraintError (provably empty intersection of hard
// version facts for one family, with provenance); the caller surfaces it
// as a pre-start missing-prerequisite, never as a command exit.
func Resolve(ctx context.Context, worktree string, entry checkenv.Entry) (Requirement, error) {
	command := ""
	if len(entry.Argv) > 0 {
		command = entry.Argv[0]
	}
	// Resolve never fails on read problems: missing, truncated or
	// unparsable declarations land in Snapshot.Unknowns and leave the
	// selection at its defaults.
	snap := checkenv.Resolve(ctx, checkenv.NewWorktreeReader(worktree), []checkenv.Entry{entry})
	type familyFacts struct {
		pin    string // exact pin, canonical form; "" when none
		bounds []bound
		facts  []checkenv.Fact // hard version facts seen (provenance)
	}
	families := map[toolenv.Tool]*familyFacts{
		toolenv.Go:   {},
		toolenv.Node: {},
	}
	for _, f := range snap.StepFacts(entry.Index) {
		if f.Kind != checkenv.FactHard {
			continue
		}
		tool, ok := familyOfFact(f.Tool)
		if !ok {
			continue
		}
		ff := families[tool]
		ff.facts = append(ff.facts, f)
		pin, b, ok := parseConstraint(tool, f.Constraint, f.Origin.File)
		if !ok {
			continue // outside the supported predicate set: keeps the default
		}
		if b == nil {
			if ff.pin != "" && ff.pin != pin {
				return nil, &ConstraintError{Tool: tool, Command: command, Facts: ff.facts}
			}
			ff.pin = pin
			continue
		}
		ff.bounds = append(ff.bounds, *b)
	}
	// A provably empty range intersection is a conflict before anything
	// runs, with every contributing fact named.
	for tool, ff := range families {
		if pinV, ok := parseStableVersion(ff.pin); ok && !satisfies(pinV, intersect(ff.bounds)) {
			return nil, &ConstraintError{Tool: tool, Command: command, Facts: ff.facts}
		}
		if b := intersect(ff.bounds); b != nil && b.empty() {
			return nil, &ConstraintError{Tool: tool, Command: command, Facts: ff.facts}
		}
	}
	return func(tool toolenv.Tool, actual string) (Constraint, bool) {
		ff := families[tool]
		if ff == nil || (ff.pin == "" && len(ff.bounds) == 0) {
			return Constraint{}, false
		}
		if ff.pin != "" {
			return Constraint{Version: ff.pin, Exact: true}, true
		}
		// Range versus actual: a host whose probed actual satisfies the
		// whole range is kept exactly as it is; anything else provisions
		// the minimal satisfying release.
		act, actOK := parseVersion(actual)
		if actOK && satisfies(act, intersect(ff.bounds)) {
			return Constraint{Version: normalizeVersion(tool, actual), Exact: true}, true
		}
		return Constraint{Version: minimalSatisfying(ff.bounds), Exact: false}, true
	}, nil
}

// familyOfFact maps a checkenv fact tool name to the managed family it
// constrains. Only Go and Node.js version facts constrain the managed
// selection; npm/pnpm/yarn manager pins, lockfile existence, platform
// sets, python and unknown tools do not.
func familyOfFact(tool string) (toolenv.Tool, bool) {
	switch tool {
	case "go":
		return toolenv.Go, true
	case "node":
		return toolenv.Node, true
	}
	return "", false
}

// parseConstraint interprets one hard constraint string. It returns an
// exact pin (b == nil) or a range bound (b != nil); ok=false marks a
// constraint outside the supported predicate set, which keeps the
// default release instead of guessing.
func parseConstraint(tool toolenv.Tool, constraint, file string) (string, *bound, bool) {
	c := strings.TrimSpace(constraint)
	if c == "" {
		return "", nil, false
	}
	if tool == toolenv.Go {
		// A go.mod `go` directive is a minimum: the toolchain must be at
		// least this version. Pre-release directives are not interpretable
		// here. A two-part directive pads ".0" to the stable release form.
		if v, ok := stableVersion(tool, c); ok {
			n, _ := parseVersion(v)
			return v, &bound{lower: verBound{v: n, inc: true, set: true}}, true
		}
		return "", nil, false
	}
	// Node-family npm range syntax. AND-joined comparators are supported;
	// OR ("||"), tags and anything else are not.
	if strings.Contains(c, "||") {
		return "", nil, false
	}
	if pin, b, ok := parseNodeRangePart(c); ok {
		return pin, b, true
	}
	parts := strings.Fields(c)
	if len(parts) < 2 {
		return "", nil, false
	}
	var bounds []bound
	for _, p := range parts {
		pin, b, ok := parseNodeRangePart(p)
		if !ok {
			return "", nil, false
		}
		if pin != "" {
			// An exact inside an AND list: treat as an inclusive lower
			// bound and an upper bound at the same version, i.e. exact.
			return pin, nil, true
		}
		bounds = append(bounds, *b)
	}
	joined := intersect(bounds)
	if joined == nil {
		return "", nil, false
	}
	return "", joined, true
}

// parseNodeRangePart parses one npm range comparator: ^X.Y.Z, ~X.Y.Z,
// >=v, >v, <=v, <v, =v, a bare stable pin, or an x-wildcard X / X.Y /
// X.Y.Z form. ok=false leaves the part unconstraining.
func parseNodeRangePart(p string) (string, *bound, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil, false
	}
	switch {
	case strings.HasPrefix(p, "^"), strings.HasPrefix(p, "~"):
		core := strings.TrimPrefix(strings.TrimPrefix(p, "^"), "~")
		base := strings.TrimSuffix(strings.TrimSuffix(core, ".x"), ".X")
		base = strings.TrimSuffix(base, ".*")
		v, ok := stableVersion(toolenv.Node, base)
		if !ok {
			return "", nil, false
		}
		n, _ := parseVersion(v)
		caret := strings.HasPrefix(p, "^")
		upper := n
		if caret {
			upper[0]++
			upper[1], upper[2] = 0, 0
		} else if base != v || len(strings.Split(core, ".")) > 2 {
			// ~X.Y.Z allows the next patch; ~X allows the next minor.
			if len(strings.Split(core, ".")) > 1 {
				upper[1]++
				upper[2] = 0
			} else {
				upper[0]++
				upper[1], upper[2] = 0, 0
			}
		}
		return "", &bound{lower: verBound{v: n, inc: true, set: true}, upper: verBound{v: upper, inc: false, set: true}}, true
	case strings.HasPrefix(p, ">="), strings.HasPrefix(p, "<="), strings.HasPrefix(p, ">"), strings.HasPrefix(p, "<"), strings.HasPrefix(p, "="):
		op := p[:2]
		if op != ">=" && op != "<=" {
			op = p[:1]
		}
		v, ok := stableVersion(toolenv.Node, strings.TrimSpace(p[len(op):]))
		if !ok {
			return "", nil, false
		}
		b := &bound{}
		switch op {
		case ">=":
			b.lower = verBound{v: mustV(v), inc: true, set: true}
		case ">":
			b.lower = verBound{v: mustV(v), inc: false, set: true}
		case "<=":
			b.upper = verBound{v: mustV(v), inc: true, set: true}
		case "<":
			b.upper = verBound{v: mustV(v), inc: false, set: true}
		case "=":
			return v, nil, true
		}
		return "", b, true
	}
	// Bare pin or x-wildcard.
	base := strings.TrimSuffix(strings.TrimSuffix(p, ".x"), ".X")
	base = strings.TrimSuffix(base, ".*")
	if base != p {
		v, ok := stableVersion(toolenv.Node, base)
		if !ok {
			return "", nil, false
		}
		n, _ := parseVersion(v)
		if len(strings.Split(base, ".")) == 1 {
			n[0]++
			n[1], n[2] = 0, 0
		} else {
			n[1]++
			n[2] = 0
		}
		return "", &bound{lower: verBound{v: mustV(v), inc: true, set: true}, upper: verBound{v: n, inc: false, set: true}}, true
	}
	if v, ok := stableVersion(toolenv.Node, p); ok {
		return v, nil, true
	}
	return "", nil, false
}

// stableVersion canonicalizes one bare version token to the three-part
// stable release form the supply layer names: a leading "v" is stripped
// for Node, a two-part version pads ".0". Pre-release or non-numeric
// tokens are not interpretable.
func stableVersion(tool toolenv.Tool, v string) (string, bool) {
	v = strings.TrimSpace(v)
	if tool == toolenv.Node {
		v = strings.TrimPrefix(v, "v")
	}
	parts := strings.Split(v, ".")
	switch len(parts) {
	case 1:
		v += ".0.0"
	case 2:
		v += ".0"
	case 3:
	default:
		return "", false
	}
	if _, ok := parseStableVersion(v); !ok {
		return "", false
	}
	return v, true
}

// verBound is one parsed boundary of a version interval.
type verBound struct {
	v   [3]int
	inc bool // inclusive
	set bool
}

// bound is one range constraint: an optional lower and upper boundary.
type bound struct {
	lower, upper verBound
}

// empty reports a provably empty interval.
func (b *bound) empty() bool {
	if b.lower.set && b.upper.set {
		if b.lower.v[0] != b.upper.v[0] {
			return b.lower.v[0] > b.upper.v[0]
		}
		for i := 1; i < 3; i++ {
			if b.lower.v[i] != b.upper.v[i] {
				return b.lower.v[i] > b.upper.v[i]
			}
		}
		if b.lower.v == b.upper.v {
			return !b.lower.inc || !b.upper.inc
		}
	}
	return false
}

// intersect folds bounds into their conjunction; nil is the empty set of
// bounds (unconstrained).
func intersect(bs []bound) *bound {
	if len(bs) == 0 {
		return nil
	}
	out := &bound{}
	for _, b := range bs {
		if b.lower.set && (!out.lower.set || greater(b.lower.v, out.lower.v) || (b.lower.v == out.lower.v && !b.lower.inc)) {
			out.lower = b.lower
		}
		if b.upper.set && (!out.upper.set || less(b.upper.v, out.upper.v) || (b.upper.v == out.upper.v && !b.upper.inc)) {
			out.upper = b.upper
		}
	}
	return out
}

// satisfies reports whether version v lies inside the interval b (nil is
// unconstrained and always satisfied).
func satisfies(v [3]int, b *bound) bool {
	if b == nil {
		return true
	}
	if b.lower.set {
		if v == b.lower.v {
			if !b.lower.inc {
				return false
			}
		} else if less(v, b.lower.v) {
			return false
		}
	}
	if b.upper.set {
		if v == b.upper.v {
			if !b.upper.inc {
				return false
			}
		} else if greater(v, b.upper.v) {
			return false
		}
	}
	return true
}

// minimalSatisfying returns the smallest stable release inside the
// interval: the lower boundary, bumped one patch when it is exclusive.
// The interval is known non-empty, so the result exists.
func minimalSatisfying(bs []bound) string {
	b := intersect(bs)
	if b == nil || !b.lower.set {
		return "0.0.0"
	}
	v := b.lower.v
	if !b.lower.inc {
		v[2]++
	}
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

// parseVersion parses a stable three-part version core; ok=false marks
// an unusable actual (failed probe, pre-release, two-part host report),
// which never satisfies a range and never keeps a host.
func parseVersion(v string) ([3]int, bool) {
	return parseStableVersion(v)
}

func less(a, b [3]int) bool    { return compareVersions(a, b) < 0 }
func greater(a, b [3]int) bool { return compareVersions(a, b) > 0 }

func compareVersions(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// mustV parses a version already canonicalized by stableVersion; the
// parse cannot fail there.
func mustV(v string) [3]int {
	n, _ := parseVersion(v)
	return n
}
