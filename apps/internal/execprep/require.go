package execprep

// Worktree-derived requirement resolution (issue #1021, wave 2): one
// command entry's hard Go, Node.js and npm version facts from the current
// copy's checkenv snapshot become the exact Requirement the shared
// selection consumes. No version choice is re-implemented by callers and
// nothing is persisted: Resolve derives fresh facts per candidate from
// the same copy the command runs in, through the shared bounded worktree
// Reader, and uses checkenv's single stable-version range parser.
//
// Constraint semantics:
//
//   - the go.mod `go` directive is a minimum constraint (existing #1021
//     behavior): a newer stable host satisfies it and is kept exactly;
//     when no host satisfies it, a short declaration stays a compatibility
//     line ("1.27") for the official Go line resolver (never a collapsed
//     exact minimum patch), while a three-part declaration passes through
//     exact (#1030 accepted line semantics on top of #1021);
//   - a bare exact Node pin (.node-version three-part, packageManager
//     npm@..., a bare engine version) is exact: the host may be reused
//     only when its probed actual equals the pin, otherwise the pin is
//     provisioned;
//   - a short Node declaration ("22", "22.14") is a compatibility line:
//     the host is reused only when it is stable on that same line and
//     satisfies every comparator constraint; otherwise the line is handed
//     to the official Node line resolver with the comparator constraints
//     as provision.WithVersionFilter, so a real published patch is chosen;
//   - Node comparator ranges (engines comparators, ^, ~, x-wildcards and
//     AND-joined lists) keep a host whose probed actual satisfies the whole
//     range (Exact on the actual); when the host is absent or violates the
//     range, the existing default release is preferred when it satisfies
//     the range, otherwise a reasonable stable release inside the range
//     is requested;
//   - hard constraints whose expression is outside the supported predicate
//     set (OR ranges, dist-tags, lts/* aliases, pre-releases, hyphen
//     ranges) are an explicit pre-start inability to verify, never a
//     silent fallback to the default;
//   - a provably empty intersection of one family's hard version facts
//     is a typed *ConstraintError carrying every fact with its file
//     provenance;
//   - npm hard facts (packageManager npm@... and engines.npm) do not
//     choose a Node release: the selected Node distribution's bundled npm
//     must satisfy them, checked by Prepare after selection.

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
// Version is the canonical target release (Node leading "v" removed) or,
// when Line is true, a compatibility line ("1.27", "22", "22.14"). Exact
// demands host equality before reuse; a non-exact three-part constraint
// keeps any host the shared compatibility rule already accepts. Line
// demands a stable host on the same line and satisfying every Constraints
// predicate; its release is resolved from the official release listing
// with the same predicates as a version filter. NPMConstraints are the
// normalized hard npm version expressions (for a Node selection) that the
// selected Node distribution's own bundled npm must satisfy.
type Constraint struct {
	Version        string
	Exact          bool
	Line           bool
	Constraints    []string
	NPMConstraints []string
}

// ConstraintError reports hard version facts of one family whose
// intersection is provably empty, or a hard expression that cannot be
// verified. Every fact keeps its file and entry provenance so the report
// names the files that declare or disagree. It is a pre-start refusal: no
// command ran because of it.
type ConstraintError struct {
	Tool    toolenv.Tool // managed family the selection is for (Go or Node)
	Manager string       // optional companion manager constrained ("npm")
	Command string
	Facts   []checkenv.Fact
	Reason  string // non-empty for an explicit inability to verify; empty for a conflict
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
	subject := string(e.Tool)
	if e.Manager != "" {
		subject = e.Manager + " bundled with " + subject
	}
	var line string
	if e.Reason != "" {
		line = fmt.Sprintf("checkenv: cannot verify hard %s constraint for command %q: %s: %s",
			subject, e.Command, e.Reason, strings.Join(parts, "; "))
	} else {
		line = fmt.Sprintf("checkenv: conflicting hard %s constraints for command %q: %s",
			subject, e.Command, strings.Join(parts, " vs "))
	}
	line = strings.ToValidUTF8(line, "\uFFFD")
	line = protocol.ExecutionDiagnosticSummary(line, utf8.RuneCountInString(line))
	return boundMissingLine(line, constraintErrorLimit)
}

// Resolve derives the Requirement for one exact command entry from the
// current copy's checkenv snapshot: it reads the entry's declared files
// through the shared bounded worktree Reader over worktree and turns the
// entry's hard Go, Node.js and npm version facts into per-family
// constraints. The returned Requirement is never nil when the error is
// nil: with no applicable fact for a family it reports ok=false and the
// built-in default release applies.
//
// Resolve never runs repository code and never provisions anything. An
// error is a *ConstraintError (provably empty intersection of hard
// version facts, or an unsupported hard expression that cannot be
// verified, always with provenance); the caller surfaces it as a pre-start
// missing-prerequisite, never as a command exit.
func Resolve(ctx context.Context, worktree string, entry checkenv.Entry) (Requirement, error) {
	command := ""
	if len(entry.Argv) > 0 {
		command = entry.Argv[0]
	}
	// Resolve never fails on read problems: missing, truncated or
	// unparsable declarations land in Snapshot.Unknowns and leave the
	// selection at its defaults.
	snap := checkenv.Resolve(ctx, checkenv.NewWorktreeReader(worktree), []checkenv.Entry{entry})
	return ResolveFacts(snap.StepFacts(entry.Index), command)
}

// ResolveFacts uses the same Go, Node and bundled npm rules for callers
// that already discovered the relevant declaration facts.
func ResolveFacts(facts []checkenv.Fact, command string) (Requirement, error) {
	type familyFacts struct {
		facts          []checkenv.Fact
		exact          []string
		lines          []string
		line           string
		goMin          checkenv.Version
		goMinSet       bool
		ranges         []checkenv.VersionRange
		rangeExprs     []string
		npmFacts       []checkenv.Fact
		npmRanges      []checkenv.VersionRange
		npmConstraints []string
	}
	families := map[toolenv.Tool]*familyFacts{
		toolenv.Go:   {},
		toolenv.Node: {},
	}
	for _, f := range facts {
		if f.Kind != checkenv.FactHard {
			continue
		}
		switch f.Tool {
		case "go":
			ff := families[toolenv.Go]
			ff.facts = append(ff.facts, f)
			raw := strings.TrimSpace(f.Constraint)
			if line, ok := checkenv.VersionLine(raw); ok {
				ff.lines = appendUniqueString(ff.lines, line)
				if v, _, ok := checkenv.CanonicalReleaseVersion(raw); ok {
					if !ff.goMinSet || checkenv.CompareVersions(v, ff.goMin) > 0 {
						ff.goMin, ff.goMinSet = v, true
					}
				}
				continue
			}
			if v, ok := checkenv.ParseStableVersion(raw); ok {
				ff.exact = appendUniqueString(ff.exact, v.String())
				if !ff.goMinSet || checkenv.CompareVersions(v, ff.goMin) > 0 {
					ff.goMin, ff.goMinSet = v, true
				}
				continue
			}
			return nil, &ConstraintError{
				Tool:    toolenv.Go,
				Command: command,
				Facts:   append([]checkenv.Fact{}, ff.facts...),
				Reason:  fmt.Sprintf("hard constraint %q is outside the supported stable version syntax", f.Constraint),
			}
		case "node":
			ff := families[toolenv.Node]
			ff.facts = append(ff.facts, f)
			raw := strings.TrimSpace(f.Constraint)
			if line, ok := checkenv.VersionLine(raw); ok {
				ff.lines = appendUniqueString(ff.lines, line)
				continue
			}
			if v, ok := checkenv.ParseStableVersion(raw); ok {
				ff.exact = appendUniqueString(ff.exact, v.String())
				continue
			}
			r, ok := checkenv.ParseVersionConstraint(raw)
			if !ok {
				return nil, &ConstraintError{
					Tool:    toolenv.Node,
					Command: command,
					Facts:   append([]checkenv.Fact{}, ff.facts...),
					Reason:  fmt.Sprintf("hard constraint %q is outside the supported stable version range syntax", f.Constraint),
				}
			}
			ff.ranges = append(ff.ranges, r)
			ff.rangeExprs = appendUniqueString(ff.rangeExprs, raw)
		case "npm":
			if strings.HasPrefix(f.Constraint, "lockfile ") {
				continue // lock-file existence is not a version constraint
			}
			ff := families[toolenv.Node]
			ff.npmFacts = append(ff.npmFacts, f)
			expr := strings.TrimSpace(f.Constraint)
			// packageManager may carry an integrity suffix such as
			// "npm@10.8.2+sha512..."; the version part before "+" is the
			// declared npm release.
			if i := strings.IndexByte(expr, '+'); i > 0 {
				expr = strings.TrimSpace(expr[:i])
			}
			r, ok := checkenv.ParseVersionConstraint(expr)
			if !ok {
				return nil, &ConstraintError{
					Tool:    toolenv.Node,
					Manager: "npm",
					Command: command,
					Facts:   append([]checkenv.Fact{}, ff.npmFacts...),
					Reason:  fmt.Sprintf("hard constraint %q is outside the supported stable version range syntax", f.Constraint),
				}
			}
			ff.npmRanges = append(ff.npmRanges, r)
			ff.npmConstraints = append(ff.npmConstraints, expr)
		default:
			// Platform os/cpu sets, python, pnpm/yarn manager pins and
			// unknown tools do not constrain the managed Go/Node selection;
			// they stay visible in the checkenv snapshot log.
		}
	}
	// A provably empty intersection is a conflict before anything runs,
	// with every contributing fact named. Go facts are minimum bounds
	// (#1021); Node short numeric declarations are compatibility lines
	// whose whole [line, next line) range participates in the intersection,
	// so a line beside a release inside it never conflicts while a line
	// beside a disjoint range still does.
	goFacts := families[toolenv.Go]
	if len(goFacts.exact) > 1 {
		return nil, &ConstraintError{Tool: toolenv.Go, Command: command, Facts: goFacts.facts}
	}
	if goFacts.goMinSet {
		// The go.mod go directive is a minimum constraint (#1021): a newer
		// stable host (including a newer minor) satisfies it. When no host
		// satisfies it, a short declaration stays a compatibility line for
		// the official line resolver instead of collapsing to an exact
		// minimum patch; a three-part declaration passes through exact.
		lineReq := ""
		if len(goFacts.lines) > 0 {
			combinedLine, err := checkenv.CombineCompatibilityLines(goFacts.lines)
			if err != nil {
				return nil, &ConstraintError{Tool: toolenv.Go, Command: command, Facts: goFacts.facts}
			}
			lineReq = combinedLine
		}
		goFacts.line = lineReq
		if len(goFacts.exact) == 1 {
			ev, _ := checkenv.ParseStableVersion(goFacts.exact[0])
			if lineReq == "" {
				goFacts.line = goFacts.exact[0]
			} else if lv, _, ok := checkenv.CanonicalReleaseVersion(lineReq); ok && checkenv.CompareVersions(ev, lv) >= 0 {
				goFacts.line = goFacts.exact[0]
			}
		}
	}
	nodeFacts := families[toolenv.Node]
	if len(nodeFacts.exact) > 1 {
		return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
	}
	if len(nodeFacts.exact) == 1 {
		ev, ok := checkenv.ParseStableVersion(nodeFacts.exact[0])
		if !ok {
			return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts,
				Reason: fmt.Sprintf("declared version %q is not a stable release", nodeFacts.exact[0])}
		}
		for _, line := range nodeFacts.lines {
			lr, ok := checkenv.VersionDimensionRange(line)
			if !ok || !lr.Satisfies(ev) {
				return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
			}
		}
		for _, r := range nodeFacts.ranges {
			if !r.Satisfies(ev) {
				return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
			}
		}
	} else if len(nodeFacts.lines) > 0 {
		line, err := checkenv.CombineCompatibilityLines(nodeFacts.lines)
		if err != nil {
			return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
		}
		nodeFacts.line = line
		lr, ok := checkenv.VersionDimensionRange(line)
		if !ok {
			return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
		}
		combined := lr
		for _, r := range nodeFacts.ranges {
			combined = combined.Intersect(r)
		}
		if combined.Empty() {
			return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
		}
	} else if len(nodeFacts.ranges) > 0 && intersectRanges(nodeFacts.ranges).Empty() {
		return nil, &ConstraintError{Tool: toolenv.Node, Command: command, Facts: nodeFacts.facts}
	}
	if len(nodeFacts.npmRanges) > 0 && intersectRanges(nodeFacts.npmRanges).Empty() {
		return nil, &ConstraintError{Tool: toolenv.Node, Manager: "npm", Command: command, Facts: nodeFacts.npmFacts}
	}
	return func(tool toolenv.Tool, actual string) (Constraint, bool) {
		ff := families[tool]
		if ff == nil {
			return Constraint{}, false
		}
		npm := append([]string(nil), ff.npmConstraints...)
		if tool == toolenv.Go && ff.goMinSet {
			combined := checkenv.AtLeastVersion(ff.goMin)
			if v, ok := checkenv.ParseStableVersion(normalizeVersion(tool, actual)); ok && combined.Satisfies(v) {
				return Constraint{Version: normalizeVersion(tool, actual), Exact: true, NPMConstraints: npm}, true
			}
			if _, isLine := checkenv.VersionLine(ff.line); isLine {
				return Constraint{Version: ff.line, Line: true, NPMConstraints: npm}, true
			}
			return Constraint{Version: ff.line, Exact: true, NPMConstraints: npm}, true
		}
		if len(ff.exact) == 1 {
			return Constraint{Version: ff.exact[0], Exact: true, NPMConstraints: npm}, true
		}
		if ff.line != "" {
			// A short declaration is a compatibility line: keep it as the
			// target so the supply layer resolves a real published patch
			// on that line, and carry comparator facts as concrete-release
			// constraints (version filter) instead of collapsing the line
			// to its lowest patch.
			return Constraint{Version: ff.line, Line: true, Constraints: append([]string(nil), ff.rangeExprs...), NPMConstraints: npm}, true
		}
		if len(ff.ranges) == 0 {
			if tool == toolenv.Node && len(npm) > 0 {
				// No Node version constraint, but the bundled npm is
				// constrained: keep the normal Node default/compatibility
				// while carrying the npm constraint to Prepare.
				return Constraint{Version: DefaultVersion(tool), NPMConstraints: npm}, true
			}
			return Constraint{}, false
		}
		combined := intersectRanges(ff.ranges)
		if pin, ok := combined.ExactPin(); ok {
			return Constraint{Version: pin.String(), Exact: true, NPMConstraints: npm}, true
		}
		if v, ok := checkenv.ParseStableVersion(normalizeVersion(tool, actual)); ok && combined.Satisfies(v) {
			return Constraint{Version: normalizeVersion(tool, actual), Exact: true, NPMConstraints: npm}, true
		}
		if dv, ok := checkenv.ParseStableVersion(DefaultVersion(tool)); ok && combined.Satisfies(dv) {
			return Constraint{Version: DefaultVersion(tool), Exact: true, NPMConstraints: npm}, true
		}
		if rel, ok := combined.MinimumRelease(); ok {
			return Constraint{Version: rel.String(), Exact: true, NPMConstraints: npm}, true
		}
		// The intersection is non-empty and the parsers validated the
		// facts, so this is only a defensive fallback; keep the default
		// rather than guessing a made-up release.
		return Constraint{Version: DefaultVersion(tool), Exact: true, NPMConstraints: npm}, true
	}, nil
}

func appendUniqueString(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func intersectRanges(rs []checkenv.VersionRange) checkenv.VersionRange {
	out := rs[0]
	for _, r := range rs[1:] {
		out = out.Intersect(r)
	}
	return out
}
