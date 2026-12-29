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
//   - a bare exact version pin (.node-version, packageManager npm@..., a
//     bare engine version) is exact: the host may be reused only when its
//     probed actual equals the pin, otherwise the pin is provisioned;
//   - a minimum or range (go.mod `go` directive, engines comparators,
//     ^, ~, x-wildcards, and AND-joined lists) keeps a host whose probed
//     actual satisfies the whole range (Exact on the actual); when the
//     host is absent or violates the range, the existing default release
//     is preferred when it satisfies the range, otherwise a reasonable
//     stable release inside the range is requested;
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
// Version is the canonical target release (Node leading "v" removed).
// Exact demands host equality before reuse; a non-exact constraint keeps
// any host the shared compatibility rule already accepts. NPMConstraints
// are the normalized hard npm version expressions (for a Node selection)
// that the selected Node distribution's own bundled npm must satisfy.
type Constraint struct {
	Version        string
	Exact          bool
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
	type familyFacts struct {
		facts          []checkenv.Fact
		ranges         []checkenv.VersionRange
		npmFacts       []checkenv.Fact
		npmRanges      []checkenv.VersionRange
		npmConstraints []string
	}
	families := map[toolenv.Tool]*familyFacts{
		toolenv.Go:   {},
		toolenv.Node: {},
	}
	for _, f := range snap.StepFacts(entry.Index) {
		if f.Kind != checkenv.FactHard {
			continue
		}
		switch f.Tool {
		case "go":
			ff := families[toolenv.Go]
			ff.facts = append(ff.facts, f)
			v, _, ok := checkenv.CanonicalReleaseVersion(f.Constraint)
			if !ok {
				return nil, &ConstraintError{
					Tool:    toolenv.Go,
					Command: command,
					Facts:   append([]checkenv.Fact{}, ff.facts...),
					Reason:  fmt.Sprintf("hard constraint %q is outside the supported stable version syntax", f.Constraint),
				}
			}
			ff.ranges = append(ff.ranges, checkenv.AtLeastVersion(v))
		case "node":
			ff := families[toolenv.Node]
			ff.facts = append(ff.facts, f)
			r, ok := checkenv.ParseVersionConstraint(f.Constraint)
			if !ok {
				return nil, &ConstraintError{
					Tool:    toolenv.Node,
					Command: command,
					Facts:   append([]checkenv.Fact{}, ff.facts...),
					Reason:  fmt.Sprintf("hard constraint %q is outside the supported stable version range syntax", f.Constraint),
				}
			}
			ff.ranges = append(ff.ranges, r)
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
	// with every contributing fact named.
	for _, tool := range []toolenv.Tool{toolenv.Go, toolenv.Node} {
		ff := families[tool]
		if len(ff.ranges) > 0 && intersectRanges(ff.ranges).Empty() {
			return nil, &ConstraintError{Tool: tool, Command: command, Facts: ff.facts}
		}
		if len(ff.npmRanges) > 0 && intersectRanges(ff.npmRanges).Empty() {
			return nil, &ConstraintError{Tool: toolenv.Node, Manager: "npm", Command: command, Facts: ff.npmFacts}
		}
	}
	return func(tool toolenv.Tool, actual string) (Constraint, bool) {
		ff := families[tool]
		if ff == nil {
			return Constraint{}, false
		}
		npm := append([]string(nil), ff.npmConstraints...)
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

func intersectRanges(rs []checkenv.VersionRange) checkenv.VersionRange {
	out := rs[0]
	for _, r := range rs[1:] {
		out = out.Intersect(r)
	}
	return out
}
