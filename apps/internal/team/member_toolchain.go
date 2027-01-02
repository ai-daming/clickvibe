package team

// Member sandbox startup assembly (issue #1164 wave 2): when a member's
// model session starts, the declared managed toolchains of the current
// worktree are derived with the shared declaration discovery
// (checkenv.DiscoverDeclarations — never project.checks, never repository
// code execution) and provisioned per family through the same resolution
// used by the command entry (host probe, shared managed cache, Acquire,
// validation, writable guard). The member then starts with the selected
// families already on PATH and JAVA_HOME, so a Worker or Reviewer can run
// `java -version`, javac and non-container builds of a git-only-checks
// project without a host JDK.
//
// Every family is assembled independently: a conflict, an explicit unknown
// or a download/verification failure records one bounded, redacted note for
// that family and never blocks the launch, the other families or the checks
// that need none of them. Nothing falls back silently: a family either
// resolves through the ordinary contracts or its concrete reason is on the
// team record. A declaration of a family whose version cannot be
// established because the version is absent (a versionless Gradle project)
// resolves through the family's established compatibility default and says
// so in the note. An explicitly unreadable version expression is never
// resolved by guessing: even beside a parseable literal the family is
// recorded and skipped, and the note names its file.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// maxMemberNotes bounds the number of startup diagnostics one member launch
// records; overflow is stated once instead of flooding the run log.
const maxMemberNotes = 24

// memberAssembly carries the startup result of one member launch.
type memberAssembly struct {
	selections []execprep.Selection // selected tools, for evidence and read grants
	additions  []string             // launch additions (PATH/JAVA_HOME/GOTOOLCHAIN only reach the member env)
	close      func()               // releases every acquired lease; always non-nil
	notes      []string             // bounded, redacted per-family diagnostics
	dropped    int                  // diagnostics beyond maxMemberNotes
}

// note records one bounded, redacted diagnostic line and counts any
// overflow so the log says how many were omitted rather than growing
// without a bound.
func (a *memberAssembly) note(text string) {
	if len(a.notes) >= maxMemberNotes {
		a.dropped++
		return
	}
	a.notes = append(a.notes, memberNote(text))
}

// finishStatesOverflow appends the single bounded statement of how many
// diagnostics were omitted past the cap.
func (a *memberAssembly) finishStatesOverflow() {
	if a.dropped > 0 {
		a.notes = append(a.notes, memberNote(fmt.Sprintf("member toolchain assembly: %d further diagnostics omitted", a.dropped)))
		a.dropped = 0
	}
}

// stateFacts appends the sandbox environment facts past the per-family
// diagnostics cap: they are fixed, bounded statements the Worker and the
// Reviewer must always be able to observe, so a flood of family notes can
// never squeeze them out.
func (a *memberAssembly) stateFacts() {
	for _, fact := range sandboxEnvironmentFacts() {
		a.notes = append(a.notes, memberNote(fact))
	}
}

// memberNote flattens, bounds and redacts one diagnostic line: declaration
// files and failure causes may carry arbitrary repository text, so no note
// can grow past the shared text bound or echo a configured credential.
func memberNote(text string) string {
	return oneLine(redactSecrets(text))
}

// sandboxEnvironmentFacts returns the bounded host-level capability facts
// of the member sandbox, stated as environment facts so the Worker and the
// Reviewer judge the boundary honestly. These are capabilities outside the
// managed toolchain boundary: the member sandbox itself never mounts the
// host Docker daemon socket or any container runtime, so a member never
// runs containers ad hoc; the project's container-based integration
// coverage travels through its declared formal container checks (the
// @services entries), which the Runner executes in the platform's isolated
// task containers — never by mounting a container runtime into the sandbox.
func sandboxEnvironmentFacts() []string {
	return []string{
		sandboxEnvironmentFactDocker,
	}
}

// sandboxEnvironmentFactDocker is the fixed wording of the Docker boundary
// environment fact.
const sandboxEnvironmentFactDocker = "sandbox environment fact: the member sandbox never mounts the host Docker daemon socket or any container runtime, so containers are never run ad hoc inside it; container-based integration coverage runs through the project's declared formal container checks (@services entries), which the platform executes in isolated task containers, and coverage with no declared route still belongs to hosted CI or an authorized environment — never faked or silently skipped"

// familyForFactTool maps one checkenv fact tool to its managed family and
// the executable entry the family serves.
func familyForFactTool(name string) (toolenv.Tool, string) {
	switch name {
	case "go":
		return toolenv.Go, "go"
	case "node":
		return toolenv.Node, "node"
	case "npm":
		return toolenv.Node, "npm"
	case "npx":
		return toolenv.Node, "npx"
	case "pnpm":
		return toolenv.Pnpm, "pnpm"
	case "jdk", "java":
		return toolenv.JDK, "java"
	case "python":
		return toolenv.Python, "python3"
	}
	return "", ""
}

// memberResolutionOrder fixes the per-family resolution order: pnpm is
// resolved after Node so its supply pairing sees the selected runtime.
var memberResolutionOrder = []toolenv.Tool{toolenv.Go, toolenv.Node, toolenv.JDK, toolenv.Python, toolenv.Pnpm}

// familyDefaultVersion names the established compatibility default of a
// family for the note of a declared family whose version could not be
// established; pnpm has no default and returns "".
func familyDefaultVersion(tool toolenv.Tool) string {
	switch tool {
	case toolenv.Go:
		return defaultGoVersion
	case toolenv.Node:
		return defaultNodeVersion
	case toolenv.JDK:
		return defaultJDKVersion
	case toolenv.Python:
		return defaultPythonVersion
	}
	return ""
}

// collapseGoMinimumConstraints reduces Go's minimum-version declarations
// (the go.mod go directive: a larger minimum satisfies a smaller one) to
// the single highest minimum. Constraints that are not numeric release
// tokens are left untouched so chooseRequestedVersion reports its explicit
// error instead of the assembly guessing. On an equal minimum a shorter
// compatibility line wins over an exact three-part pin, so the line still
// resolves to any stable release on that line.
func collapseGoMinimumConstraints(constraints []string) []string {
	if len(constraints) < 2 {
		return constraints
	}
	best := -1
	var bestV checkenv.Version
	for i, c := range constraints {
		v, _, ok := checkenv.CanonicalReleaseVersion(c)
		if !ok {
			return constraints
		}
		if best < 0 {
			best, bestV = i, v
			continue
		}
		switch cmp := checkenv.CompareVersions(v, bestV); {
		case cmp > 0:
			best, bestV = i, v
		case cmp == 0 && versionTokenParts(c) < versionTokenParts(constraints[best]):
			best = i
		}
	}
	return []string{constraints[best]}
}

// assembleMemberToolchains discovers the declared managed families of wt and
// provisions each one independently. env is the member environment already
// composed for this launch (the additions' PATH base). A missing or unusable
// worktree yields notes, not a launch failure: discovery classifies read
// problems as unknowns and this assembly turns them into bounded notes.
// The returned notes also carry the sandbox environment facts (the host
// capabilities the member sandbox never provides, such as a Docker daemon).
func (t *team) assembleMemberToolchains(ctx context.Context, wt, tmp string, env []string) (asm memberAssembly) {
	if ctx == nil {
		ctx = context.Background()
	}
	// One read of the frozen development-tool directories per member launch:
	// every family of this launch selects under the same effective snapshot
	// through the team.toolchainDirs() consumption entry.
	dirs := t.toolchainDirs()
	asm = memberAssembly{close: func() {}}

	// Every return path, including a worktree with no declarations, states
	// the sandbox environment facts once after the per-family diagnostics.
	defer func() {
		// The sandbox environment facts are fixed, bounded statements the
		// Worker and the Reviewer must always be able to observe; they bypass
		// the per-family diagnostics cap so a flood of family notes can
		// never squeeze them past the overflow statement.
		asm.stateFacts()
		asm.finishStatesOverflow()
	}()
	snap := checkenv.DiscoverDeclarations(ctx, newWorktreeReader(wt))
	// Conflicts exclude their family outright: the resolver's provable-empty
	// rule already named every source.
	skip := map[toolenv.Tool]bool{}
	for _, c := range snap.Conflicts {
		families := map[toolenv.Tool]bool{}
		var details string
		for _, f := range c.Facts {
			fam, _ := familyForFactTool(f.Tool)
			if fam.Valid() {
				families[fam] = true
			}
			if details != "" {
				details += " vs "
			}
			details += fmt.Sprintf("%s %s (from %s)", f.Tool, f.Constraint, originFile(f.Origin.File))
		}
		for _, fam := range memberResolutionOrder {
			if !families[fam] {
				continue
			}
			skip[fam] = true
			asm.note(fmt.Sprintf("%s: conflicting declared constraints %s — %s; %s assembly skipped, other families and checks continue",
				fam, details, c.Note, fam))
		}
	}

	// An explicit unknown version is never resolved by guessing: even when a
	// parseable literal stands beside the unreadable expression, choosing the
	// literal would silently override the declaration the repository actually
	// wrote. The family is recorded and skipped; the other families and the
	// checks that need none of it continue.
	for _, u := range snap.Unknowns {
		if u.Cause != checkenv.UnknownUnparsed {
			continue
		}
		fam, _ := familyForFactTool(u.Tool)
		if !fam.Valid() || skip[fam] {
			continue
		}
		skip[fam] = true
		asm.note(fmt.Sprintf("%s: declared version could not be established (%s, %s); %s assembly skipped, other families and checks continue",
			fam, u.Cause, originFile(u.Origin.File), fam))
	}

	// One plan across every declared family; constraints are collected per
	// family over all declaration directories. Go keeps its multi-module
	// minimum-version semantics (the highest declared minimum), which
	// collapseGoMinimumConstraints applies before the shared chooser.
	plan := &toolPlan{byTool: map[toolenv.Tool]*toolRequirement{}}
	constraints := map[toolenv.Tool][]string{}
	declared := map[toolenv.Tool][]checkenv.Fact{}
	for _, e := range snap.Entries {
		for _, f := range snap.StepFacts(e.Index) {
			if f.Kind != checkenv.FactHard {
				continue
			}
			fam, _ := familyForFactTool(f.Tool)
			if !fam.Valid() || skip[fam] {
				continue
			}
			if fam == toolenv.Pnpm {
				plan.add(toolenv.Node, "node", false)
			}
			plan.add(fam, planEntryForFamily(fam), false)
			declared[fam] = append(declared[fam], f)
			if versionFactTool(fam) != f.Tool || f.Constraint == "" {
				continue
			}
			if fam == toolenv.Pnpm && strings.HasPrefix(f.Constraint, "lockfile ") {
				continue
			}
			constraints[fam] = appendUnique(constraints[fam], f.Constraint)
		}
	}

	// Unknowns: a declaration of a managed family whose version could not be
	// established (an unreadable file, an explicit dynamic expression, or a
	// Gradle project that states no version) still declares the family. It
	// resolves through the family's established compatibility default with a
	// note naming the cause and the source file — never silently. An unknown
	// beside an established version fact is only saying the other file is
	// absent and needs no note here. Read failures with no family attribution
	// are noted so the Team knows a declaration could not be read.
	notedUnknown := map[toolenv.Tool]bool{}
	for _, u := range snap.Unknowns {
		fam, entry := familyForFactTool(u.Tool)
		if !fam.Valid() {
			if u.Cause == checkenv.UnknownTruncated || u.Cause == checkenv.UnknownError {
				asm.note(fmt.Sprintf("unattributed: declaration %s could not be read (%s); no toolchain is guessed for this source", originFile(u.Origin.File), u.Cause))
			}
			continue
		}
		if skip[fam] || len(constraints[fam]) > 0 || notedUnknown[fam] {
			continue
		}
		notedUnknown[fam] = true
		if fam == toolenv.Pnpm {
			plan.add(fam, entry, false)
			asm.note(fmt.Sprintf("pnpm: declared version is not established (%s, %s); pnpm has no compatibility default and is not assembled", u.Cause, originFile(u.Origin.File)))
			continue
		}
		plan.add(fam, entry, false)
		asm.note(fmt.Sprintf("%s: declared version is not established (%s, %s); using the compatibility default %s",
			fam, u.Cause, originFile(u.Origin.File), familyDefaultVersion(fam)))
	}

	// A configured directory can opt an undeclared family into the same
	// plan as a declaration. Version choice and fallback stay with the
	// family. In particular, pnpm still requires an exact declaration.
	configured := configuredManagedFamilies(dirs)
	for _, family := range memberResolutionOrder {
		if configured[family] && !skip[family] && !plan.needs(family) {
			plan.add(family, planEntryForFamily(family), false)
		}
	}

	resolved := map[toolenv.Tool]*resolvedTool{}
	var closes []func() error
	var kept []*toolRequirement
	finish := func() {
		for i := len(closes) - 1; i >= 0; i-- {
			_ = closes[i]()
		}
	}
	for _, tool := range memberResolutionOrder {
		req := plan.byTool[tool]
		if req == nil || skip[tool] {
			continue
		}
		res, rerr := t.resolveMemberTool(ctx, req, constraints[tool], declared[tool], resolved, wt, tmp, env, dirs)
		if rerr != nil {
			asm.note(fmt.Sprintf("%s: %s; assembly skipped, other families and checks continue",
				tool, rerr.Error()))
			continue
		}
		if res.closeFn != nil {
			closes = append(closes, res.closeFn)
		}
		resolved[tool] = res
		kept = append(kept, req)
	}
	for _, req := range kept {
		if !configured[req.tool] {
			continue
		}
		res := resolved[req.tool]
		for _, name := range memberToolCompanions(req.tool) {
			entry, ok := toolchainDirExecutable(res.binDir, name)
			if !ok {
				continue
			}
			if res.releaseDir == "" {
				_, phase, cause := verifyHostCandidate(ctx, req.tool, entry, req.entry, env, env, wt, tmp, nil)
				if cause != "" {
					asm.note(fmt.Sprintf("%s: %s: %s", entry, phase, cause))
					continue
				}
			}
			res.companions = append(res.companions, entry)
		}
	}
	if len(kept) > 0 {
		familyPlan := &toolPlan{byTool: map[toolenv.Tool]*toolRequirement{}, required: kept}
		for _, req := range kept {
			familyPlan.byTool[req.tool] = req
		}
		asm.close = finish
		asm.additions = toolchainAdditions(familyPlan, resolved, tmp, env, configured)
		for _, req := range kept {
			res := resolved[req.tool]
			source := execprep.SourceHost
			if res.releaseDir != "" {
				source = execprep.SourceManaged
			}
			asm.selections = append(asm.selections, execprep.Selection{
				Tool:          req.tool,
				Version:       req.request,
				ActualVersion: res.actual,
				Source:        source,
				Entry:         res.entry,
				Release:       res.releaseDir,
				Companions:    res.companions,
			})
		}
	}
	// Non-managed tools use the same candidate and sandbox probe as checks.
	// Gradle's launcher receives the JDK already selected for this launch.
	var devResolved []*devToolRequirement
	for _, spec := range toolenv.DevTools {
		req := planDevTool(spec.Name, dirs)
		if req == nil {
			continue
		}
		if err := resolveDevTools(ctx, []*devToolRequirement{req}, wt, tmp, env, nil, resolved[toolenv.JDK]); err != nil {
			asm.note(err.Error())
			continue
		}
		devResolved = append(devResolved, req)
	}
	additions, err := selectedToolPath(&toolPlan{required: kept, devTools: devResolved}, resolved, asm.additions, tmp, env)
	if err != nil {
		asm.note(err.Error())
		asm.additions = nil
		asm.selections = nil
		return asm
	}
	asm.additions = additions
	asm.selections = append(asm.selections, devToolSelections(devResolved)...)
	return asm
}

// memberTmpDir is the member's private temporary directory (the additions'
// task-private wiring base).
func memberTmpDir(teamDir, id string) string {
	return filepath.Join(teamDir, "tmp", id)
}

// Resolve member declarations through the same preparation used by formal
// checks, while retaining discovery across the entire member worktree.
func (t *team) resolveMemberTool(ctx context.Context, req *toolRequirement, constraints []string, facts []checkenv.Fact, resolved map[toolenv.Tool]*resolvedTool, wt, tmp string, env, dirs []string) (*resolvedTool, error) {
	argv := []string{req.entry}
	if req.tool == toolenv.Go || req.tool == toolenv.Node {
		if req.tool == toolenv.Go {
			minimum := collapseGoMinimumConstraints(constraints)
			var relevant []checkenv.Fact
			for _, fact := range facts {
				if containsString(minimum, fact.Constraint) {
					relevant = append(relevant, fact)
				}
			}
			facts = relevant
		}
		requirement, err := execprep.ResolveFacts(facts, req.entry)
		if err != nil {
			return nil, err
		}
		prepared, err := execprep.Prepare(ctx, t.sharedPrepareRequest(argv, wt, tmp, env, nil, nil, requirement, dirs))
		if err != nil {
			return nil, err
		}
		sel := prepared.Selections[0]
		req.request = sel.Version
		res := resolvedSharedTool(sel)
		res.closeFn = func() error { prepared.Close(); return nil }
		return res, nil
	}
	request, ranges, err := chooseRequestedVersion(req.tool, constraints)
	if err != nil {
		return nil, err
	}
	if req.tool == toolenv.Pnpm && resolved[toolenv.Node] == nil {
		return nil, fmt.Errorf("no selected Node.js runtime (its declaration failed or none exists)")
	}
	req.request, req.ranges = request, ranges
	return t.resolveCommandTool(ctx, argv, req, resolved, wt, tmp, env, nil, dirs)
}
