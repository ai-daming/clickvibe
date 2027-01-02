// Package execprep is the shared execution preparation contract (Issue
// #1021). It extracts the managed Go and Node.js tool selection and supply
// core from the team entry so Team checks and other platform entries (for
// example Node platform verification) resolve one command's toolchain
// through the same code path instead of duplicating version choice,
// cache/lease handling or supply.
//
// The contract is caller-supplied at the places that genuinely differ per
// entry point:
//
//   - Requirements: the caller derives one command entry's hard Go/Node/npm
//     version facts from the current copy's checkenv snapshot with Resolve
//     and passes the result as Requirement; absent a requirement the
//     built-in default release applies. A short Node declaration remains a
//     compatibility line resolved through the supply layer's line resolver
//     with the declared comparator facts applied as a version filter; Go's
//     go directive remains a minimum and short Go declarations stay lines
//     when provisioning. Nothing is persisted or reused across candidates.
//   - Extra families: a caller that has proven a wrapped, shell or model
//     entry needs another family (for example `sh -c 'npm ci'`) supplies
//     it through Request.ExtraFamilies. Extra families add prepared tools
//     and environment but never rewrite the original wrapper argv[0].
//   - Environment: the caller passes the environment additions already
//     composed for the run (Request.Env) plus the task-writable directories
//     it already decided for this run (Request.ExtraWritable, e.g. an
//     evidence stage dir). Host tools are selected only from authorized
//     controlled PATH directories; prepared additions are appended after the
//     caller's and PATH additions accumulate across multiple families.
//   - Sandbox read/write guard: the caller owns the sandbox boundary, so
//     it supplies a Guard that compares a canonical managed release
//     directory against the fully normalized writable set its sandbox
//     will bind for this exact command and worktree, and a Normalize
//     function that canonicalizes a directory the same way. The guard is
//     consulted before any download (planned release path) and again on
//     the real acquired release before the command runs; any refusal
//     starts nothing and closes what was acquired.
//
// The cache itself stays with the caller as a CacheSource: the shared
// managed tool cache with its ownership, overlap and shared-lease checks
// is validated once per owner (team, runner client), and preparation only
// consumes its validated root. A refused or unconfigured cache never
// starts a download.
//
// A successful Result carries the launch argv (only a bare argv[0] naming
// a managed family is replaced by its resolved absolute binary), the
// environment additions in append order, the per-command selected tool
// facts including the probed actual Go/Node and companion npm versions,
// and a close function releasing every installation acquired for this
// command. An error is always a typed *MissingError: a bounded, pre-start
// missing-prerequisite report naming the command, the family, the target
// version, the stage and the actual gap — never a real command exit,
// because nothing was started.
package execprep

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// Stage names the preparation phase a MissingError comes from. They are
// bounded diagnostic facts, not execution evidence: nothing has run yet.
// The values are authoritative on the wire in protocol (EnvStage*); these
// aliases keep one shared vocabulary with no drift.
const (
	StageSpec         = protocol.EnvStageSpec
	StageHostEntry    = protocol.EnvStageHostEntry
	StageCache        = protocol.EnvStageCache
	StageReleasePath  = protocol.EnvStageReleasePath
	StageWriteGuard   = protocol.EnvStageWriteGuard
	StageProvision    = protocol.EnvStageProvision
	StageValidate     = protocol.EnvStageValidate
	StageReleaseEntry = protocol.EnvStageReleaseEntry
	StageNPM          = protocol.EnvStageNPM
)

// CacheSource is the caller's managed shared tool cache: path is the
// configured managed cache path ("" when none is configured), root is the
// validated, owned and leased shared tool root ("" when unusable), and
// issue is the bounded, already-redacted refusal reason ("" while it
// serves). A refused cache never starts a download.
type CacheSource func() (path, root, issue string)

// WriteGuard is the caller's sandbox read/write guard for one canonical
// release directory. additions are the environment additions prepared so
// far for this command (nil for the planned-path pre-check), so the guard
// can derive exactly the writable set its sandbox will bind. The release
// argument is already canonicalized by the caller's Normalize function
// (for the planned-path pre-check, canonicalPlannedDir resolves the
// nearest existing ancestor through Normalize first).
type WriteGuard func(additions []string, release string) error

// Requirement reports the constraint a worktree-derived checkenv
// requirement demands for one managed family. actual is the probed host
// actual version ("" when no usable host binary was probed), so a range
// constraint can keep a satisfying host exactly as it is. ok=false (or a
// nil Requirement) keeps the built-in default release. The caller derives
// it per command via Resolve from the current copy's checkenv snapshot;
// preparation never reinterprets or relaxes it. The supply layer
// canonicalizes a Node leading "v" to its release spelling.
type Requirement func(tool toolenv.Tool, actual string) (Constraint, bool)

// Request is one command's execution preparation.
type Request struct {
	// Argv is the command exactly as it will run. Only a bare argv[0]
	// naming a managed family is prepared and pinned; path-qualified
	// entries and unknown commands are returned untouched.
	Argv []string
	// ExtraFamilies names additional families the caller has proven this
	// command needs beyond argv[0]'s own family (for example a shell or
	// model wrapper that runs npm/node/go). Extra families are deduplicated
	// with argv[0]'s family, add prepared tools/environment/selections, and
	// never replace argv[0] or any wrapper arguments.
	ExtraFamilies []toolenv.Tool
	// Worktree is the checkout the command will run in.
	Worktree string
	// Tmp is the private temporary directory and the location of neutral probes.
	Tmp string
	// Home is the caller's prepared private HOME, if it has one.
	Home string
	// Env is the environment additions already composed for this run; the
	// prepared additions are appended after it.
	Env []string
	// ExtraWritable names additional task-writable directories already
	// decided for this run (the evidence stage dir); the guard sees them.
	ExtraWritable []string
	// Cache supplies the managed shared tool cache. nil behaves like an
	// unconfigured cache and never downloads.
	Cache CacheSource
	// Acquire provisions a managed release for a family the host cannot
	// serve. Production execution preparation is host-only (#1222): runtime
	// project checks never download, so they leave this nil and a family
	// with no usable host is a typed missing-tool gap. Only the explicitly
	// consented platform lifecycle (the Node release acceptance flow) and
	// tests set Acquire to enable the managed supply path; with Acquire
	// set, the caller's Cache/Normalize/Guard seams apply unchanged.
	Acquire func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error)
	// Normalize canonicalizes a directory the same way the caller's
	// sandbox does (symlink-refusing real path). Required whenever Cache
	// may resolve; a nil Normalize with a resolving cache is a refusal.
	Normalize func(dir string) (string, error)
	// Guard is the caller's sandbox writable-coverage guard. Required
	// whenever Cache may resolve; a nil Guard with a resolving cache is a
	// refusal.
	Guard WriteGuard
	// Requirement names the constraint a worktree-derived checkenv
	// requirement demands for a family; ok=false (or a nil Requirement)
	// keeps the built-in default release for that family.
	Requirement Requirement
	// HostDirs are the run's frozen development-tool directories (#1198):
	// the console's pushed entries first, then the Runner's local
	// declarations, in configured order. The shared Go/Node host selection
	// looks in them ahead of the controlled PATH, through the same
	// authorized-directory lookup, so a host tool the configured directories
	// carry is selected even when the ambient PATH cannot supply it. nil
	// keeps the unchanged controlled-PATH-only behavior.
	HostDirs []string
	// HostCandidates enumerates the ordered host candidate paths for one
	// family probe binary — the shared candidate strategy (#1198): the run's
	// frozen development-tool directories first, in precedence order, then
	// the ambient PATH selection. Every candidate goes through the same
	// probe, compatibility rule and required-entry check, and the first
	// usable one wins; an incompatible, unprovable or boundary-refused
	// candidate records its phase and cause and the next one decides. nil
	// keeps the built-in single controlled-PATH lookup (one candidate).
	HostCandidates func(bin string) []string
	// VerifyHost probes the runtime version inside the run's sandbox, then
	// verifies the requested companion executable if it differs from the
	// runtime. A refusal records the phase and cause before trying the next
	// candidate. Without this hook the host runtime provides the version.
	VerifyHost func(ctx context.Context, tool toolenv.Tool, entry, bin string) (version, phase, cause string)
}

// Selection is one family's selected tool fact for the command.
type Selection struct {
	Tool          toolenv.Tool // the managed family
	Version       string       // the canonical target release version the choice was made against (Node leading "v" removed)
	ActualVersion string       // actual version probed from the selected Go/Node binary ("" when it could not be verified)
	NPMVersion    string       // actual version reported by the selected Node distribution's own companion npm ("" for Go or when unavailable)
	Companions    []string     // verified companion executables exposed on the member PATH
	Source        string       // "host" (compatible host binary reused) or "managed" (provisioned release)
	Entry         string       // the absolute binary that must actually launch
	Release       string       // the managed release directory, "" for a host entry
	Env           []string     // this family's environment additions
}

// Selection sources.
const (
	SourceHost    = "host"
	SourceManaged = "managed"
)

// Result is a prepared command.
type Result struct {
	// Launch is the argv to launch: argv[0] replaced by the resolved
	// absolute binary only when the bare argv[0] itself named a managed
	// family; otherwise the complete original argv (including wrapper
	// arguments). The caller's report argv stays Request.Argv.
	Launch []string
	// Additions are the environment additions to append after Request.Env.
	Additions []string
	// Selections are the per-command selected tool facts, in family order.
	Selections []Selection
	// Close releases every installation acquired here (their shared
	// tool-cache leases). It is always non-nil.
	Close func()
}

// Prepare resolves the managed toolchain for one command. It never starts
// the command and never runs any of its work. Preparation is host-only
// unless the caller explicitly supplies Acquire: the only side effects are
// host probes (and, behind an explicit Acquire, cache entries acquired for
// an accepted family). An error is a typed *MissingError; nothing is
// started and nothing was downloaded for a refused family, cache or guard.
func Prepare(ctx context.Context, req Request) (Result, error) {
	families, err := requestedFamilies(req)
	if err != nil {
		return Result{}, err
	}
	if len(families) == 0 {
		// No managed family: the command runs untouched, and the launch
		// argv must stay the complete original argv (including explicit
		// path-qualified entries) so a sandbox build never sees an empty
		// argv.
		return Result{Launch: append([]string{}, req.Argv...), Close: func() {}}, nil
	}
	// Only a bare argv[0] naming a family is pinned; extra families and
	// wrapped entries keep the original wrapper/argv intact.
	pinFamily := toolenv.Tool("")
	if argvFamilies := Families(req.Argv); len(argvFamilies) == 1 {
		pinFamily = argvFamilies[0]
	}
	var additions []string
	var closes []func() error
	var selections []Selection
	launchEntry := ""
	closeAll := func() {
		for i := len(closes) - 1; i >= 0; i-- {
			_ = closes[i]()
		}
	}
	for _, tool := range families {
		sel, closeFn, err := resolveFamily(ctx, req, tool, additions)
		if err != nil {
			if closeFn != nil {
				_ = closeFn()
			}
			closeAll()
			return Result{}, err
		}
		if closeFn != nil {
			closes = append(closes, closeFn)
		}
		additions = mergeAdditions(additions, sel.Env)
		if tool == pinFamily {
			launchEntry = sel.Entry
		}
		selections = append(selections, sel)
	}
	// Final guard against the real release directories and the complete
	// writable set derived from the total additions (including the
	// worktree and the stage dir). Any refusal closes every installation
	// acquired for this command.
	for _, sel := range selections {
		if sel.Release == "" {
			continue
		}
		if req.Normalize == nil {
			closeAll()
			return Result{}, &MissingError{Tool: sel.Tool, Version: sel.Version, Stage: StageReleasePath, Command: firstArg(req.Argv), Err: fmt.Errorf("%s %s: no sandbox normalization provided for managed release %s", sel.Tool, sel.Version, sel.Release)}
		}
		real, err := req.Normalize(sel.Release)
		if err != nil {
			closeAll()
			return Result{}, &MissingError{Tool: sel.Tool, Version: sel.Version, Stage: StageReleasePath, Command: firstArg(req.Argv), Err: fmt.Errorf("managed release %s: %w", sel.Release, err)}
		}
		if req.Guard == nil {
			closeAll()
			return Result{}, &MissingError{Tool: sel.Tool, Version: sel.Version, Stage: StageWriteGuard, Command: firstArg(req.Argv), Err: fmt.Errorf("%s %s: no sandbox write guard provided", sel.Tool, sel.Version)}
		}
		if err := req.Guard(additions, real); err != nil {
			closeAll()
			return Result{}, &MissingError{Tool: sel.Tool, Version: sel.Version, Stage: StageWriteGuard, Command: firstArg(req.Argv), Err: err}
		}
	}
	// The selected entry of the bare argv[0] family is the launched entry:
	// pin argv[0] to the resolved absolute binary so the sandbox's PATH or
	// working directory can never resolve the command to a different file
	// than the one probed here.
	launch := append([]string{}, req.Argv...)
	if launchEntry != "" && len(launch) > 0 {
		launch[0] = launchEntry
	}
	return Result{Launch: launch, Additions: additions, Selections: selections, Close: closeAll}, nil
}

// requestedFamilies combines the bare argv[0] family (if any) with the
// caller-proven extra families, validating the latter and keeping the
// deterministic Go-then-Node order.
func requestedFamilies(req Request) ([]toolenv.Tool, error) {
	wanted := map[toolenv.Tool]bool{}
	for _, t := range Families(req.Argv) {
		wanted[t] = true
	}
	for _, t := range req.ExtraFamilies {
		if !t.Valid() {
			return nil, &MissingError{Tool: t, Stage: StageSpec, Command: firstArg(req.Argv), Err: fmt.Errorf("%s: requested extra family is not a managed Go/Node family", t)}
		}
		wanted[t] = true
	}
	var out []toolenv.Tool
	for _, t := range []toolenv.Tool{toolenv.Go, toolenv.Node} {
		if wanted[t] {
			out = append(out, t)
		}
	}
	return out, nil
}

// resolveFamily resolves one family to its selected tool fact. Host wins
// when an ordered candidate from the shared candidate strategy is present,
// compatible and usable under the real boundary; the managed release is
// provisioned when no candidate is. The selection's Entry is always the
// exact file that must launch: the probed host binary or the release
// binary.
func resolveFamily(ctx context.Context, req Request, tool toolenv.Tool, priorAdditions []string) (Selection, func() error, error) {
	// bin is the family binary whose version is probed; the requested
	// command must actually launch the requested entry (gofmt, npm, ...).
	// They differ exactly for the family entries that are not the probe
	// entry, and the requested entry always replaces argv[0] only for its
	// own bare family.
	bin := familyBinary(tool)
	command := firstArg(req.Argv)
	// Only a bare argv[0] naming this family requests that exact entry
	// (gofmt, npm, nodejs, ...). Extra families for a wrapper/model entry
	// prepare the family's own binary and never reinterpret the wrapper's
	// argv[0] as an executable inside the extra distribution.
	requested := bin
	if argvFamilies := Families(req.Argv); len(argvFamilies) == 1 && argvFamilies[0] == tool {
		requested = commandName(command)
	}
	exe := entryName(tool, requested)
	// Shared host candidate strategy (#1198): the ordered candidates are
	// enumerated once and every candidate goes through the same probe,
	// compatibility rule, required entry and real-boundary verification;
	// the first usable one wins and a rejected candidate records its phase
	// and bounded cause and the next one decides. When no candidate is
	// usable the recorded causes follow into the managed fallback's error.
	attempts := &hostAttempts{}
	selected, hardErr := (*hostSelection)(nil), error(nil)
	candidates := req.hostCandidates(bin)
	for _, cand := range candidates {
		selected, hardErr = tryHostCandidate(ctx, req, tool, bin, exe, command, cand, attempts)
		if selected != nil || hardErr != nil {
			break
		}
	}
	if hardErr != nil {
		return Selection{}, nil, hardErr
	}
	if selected == nil && req.Acquire == nil {
		// An exhausted lookup can prove a missing host entry. A candidate
		// which was found but refused does not prove absence or say
		// anything about the Runner's cache configuration.
		target := ""
		if req.Requirement != nil {
			if c, ok := req.Requirement(tool, ""); ok {
				target = c.Version
			}
		}
		cause := fmt.Errorf("no usable host %s in the trusted tool directories or controlled PATH. Install the tool in a Runner toolchain_paths directory or declare its setup in the project checks", bin)
		if causes := attempts.join(); causes != "" {
			cause = fmt.Errorf("%w; host candidates: %s", cause, causes)
		}
		stage := StageHostEntry
		if len(candidates) != 0 {
			stage = StageSpec
		}
		if attempts.npmRejected {
			stage = StageNPM
		}
		return Selection{}, nil, &MissingError{
			Tool: tool, Version: target, Stage: stage, Command: command, Err: cause,
		}
	}
	target := DefaultVersion(tool)
	line := false
	var versionConstraints, npmConstraints []string
	if selected == nil {
		// No usable host candidate and the caller enabled managed supply:
		// recompute the release target as if no host were available (the
		// compatible default, the compatibility line or the minimal release
		// in range) before provisioning.
		if req.Requirement != nil {
			if c, ok := req.Requirement(tool, ""); ok {
				if c.Version != "" {
					target, line = c.Version, c.Line
				}
				versionConstraints = append([]string(nil), c.Constraints...)
				npmConstraints = append([]string(nil), c.NPMConstraints...)
			}
		}
	} else {
		target, line = selected.target, selected.line
		versionConstraints, npmConstraints = selected.versionConstraints, selected.npmConstraints
	}
	target = canonicalVersion(tool, target)
	fail := func(stage string, err error) (Selection, func() error, error) {
		return Selection{}, nil, &MissingError{Tool: tool, Version: target, Stage: stage, Command: command, Err: err}
	}
	spec := toolenv.Spec{Tool: tool, Version: target}
	if !spec.Valid() {
		return fail(StageSpec, fmt.Errorf("%s: release version %q is not usable", tool, target))
	}
	hostNPMRejected := attempts.npmRejected
	if selected != nil {
		additions := selected.env
		if selected.release != "" {
			additions = privateEnv(tool, req.Home, req.Tmp)
		}
		return Selection{
			Tool: tool, Version: target, ActualVersion: selected.version, NPMVersion: selected.npmVersion,
			Source: selected.source, Entry: selected.entry, Release: selected.release, Env: additions,
		}, nil, nil
	}
	// No usable host binary (or no candidate that satisfies the requested
	// release, or a host whose bundled npm cannot satisfy hard npm
	// constraints): provision through the caller's managed shared tool
	// cache.
	cachePath, root, issue := "", "", ""
	if req.Cache != nil {
		cachePath, root, issue = req.Cache()
	}
	cacheGap := func(err error, unconfigured bool) (Selection, func() error, error) {
		if causes := attempts.join(); causes != "" {
			err = fmt.Errorf("%w; %s", err, causes)
		}
		if hostNPMRejected {
			// A host family binary that exists but failed its own npm
			// verification is not a deterministic "tool absent" fact.
			unconfigured = false
		}
		return Selection{}, nil, &MissingError{Tool: tool, Version: target, Stage: StageCache, Command: command, Err: err, cacheUnconfigured: unconfigured}
	}
	if cachePath == "" {
		return cacheGap(fmt.Errorf("%s: no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", tool, bin), true)
	}
	if root == "" {
		if issue != "" {
			return cacheGap(fmt.Errorf("%s: managed tool cache unavailable: %s", tool, issue), false)
		}
		return cacheGap(fmt.Errorf("%s: no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", tool, bin), true)
	}
	layout := gocache.ToolsLayout(cachePath)
	if layout.Path != root {
		return fail(StageCache, fmt.Errorf("%s: managed tool cache %s does not match the validated layout", tool, root))
	}
	if req.Normalize == nil {
		return fail(StageReleasePath, fmt.Errorf("%s %s: no sandbox normalization provided for managed release %s; refusing to prepare without the caller's sandbox boundary", tool, spec.Version, toolenv.HostDir(root, spec)))
	}
	if req.Guard == nil {
		return fail(StageWriteGuard, fmt.Errorf("%s %s: no sandbox write guard provided; refusing to prepare managed release", tool, spec.Version))
	}
	// Check the planned release path before Acquire so an accidentally
	// writable release/ancestor refuses before any download starts. For a
	// compatibility line the actual release token is resolved during
	// Acquire, so every already-published compatible release directory is
	// checked alongside the planned line path. The same check runs again on
	// the real Acquire Dir before the command runs.
	plannedPaths := []string{toolenv.HostDir(root, spec)}
	if line {
		plannedPaths = appendCompatiblePlannedReleases(plannedPaths[0], plannedPaths)
	}
	for _, planned := range plannedPaths {
		plannedReal, err := canonicalPlannedDir(req.Normalize, planned)
		if err != nil {
			return fail(StageReleasePath, fmt.Errorf("%s %s: inspect managed release path: %w", tool, spec.Version, err))
		}
		if err := req.Guard(nil, plannedReal); err != nil {
			return fail(StageWriteGuard, err)
		}
	}
	acquireCtx := ctx
	if line && len(versionConstraints) > 0 {
		acquireCtx = provision.WithVersionFilter(acquireCtx, func(exactVersion string) bool {
			return constraintsAccept(tool, exactVersion, versionConstraints)
		})
	}
	inst, err := req.Acquire(acquireCtx, layout, spec)
	if err != nil {
		return fail(StageProvision, fmt.Errorf("%s %s: %w", tool, spec.Version, err))
	}
	dir := inst.Dir
	acquired := func(stage string, err error) (Selection, func() error, error) {
		_ = inst.Close()
		return fail(stage, err)
	}
	manifest, merr := toolenv.ReadManifest(dir)
	if merr != nil {
		return acquired(StageValidate, fmt.Errorf("%s %s: %w", tool, spec.Version, merr))
	}
	if manifest.Tool != tool {
		return acquired(StageValidate, fmt.Errorf("%s %s: published release manifest names tool %q", tool, spec.Version, manifest.Tool))
	}
	if base := filepath.Base(filepath.Clean(dir)); base != manifest.Version {
		return acquired(StageValidate, fmt.Errorf("%s %s: published release directory %s does not match manifest version %s", tool, spec.Version, base, manifest.Version))
	}
	exactSpec := toolenv.Spec{Tool: manifest.Tool, Version: manifest.Version}
	if err := toolenv.Validate(dir, exactSpec, runtime.GOOS, runtime.GOARCH); err != nil {
		return acquired(StageValidate, fmt.Errorf("%s %s: %w", tool, spec.Version, err))
	}
	if line {
		if !toolenv.Satisfies(spec.Version, manifest.Version) {
			return acquired(StageValidate, fmt.Errorf("%s %s: published release version %s does not satisfy the requested compatibility line", tool, spec.Version, manifest.Version))
		}
		if !constraintsAccept(tool, manifest.Version, versionConstraints) {
			return acquired(StageValidate, fmt.Errorf("%s %s: published release version %s does not satisfy the declared constraints %s; declare an exact version and retry", tool, spec.Version, manifest.Version, strings.Join(versionConstraints, ", ")))
		}
	} else if manifest.Version != spec.Version {
		return acquired(StageValidate, fmt.Errorf("%s %s: published release version %s does not satisfy the requested version", tool, spec.Version, manifest.Version))
	}
	// The release entry must be the executable the command actually
	// requested (npm, gofmt, ...). When the release has no such entry,
	// state the concrete prerequisite instead of silently running the
	// host's own, possibly incompatible binary.
	binDir := toolenv.BinDir(dir)
	entry, entryErr := procenv.ExecutableLookup(exe, []string{binDir})
	if entryErr != nil {
		return acquired(StageReleaseEntry, fmt.Errorf("%s %s: provisioned release has no executable %s in %s for the requested command %q; acquire a distribution shipping %s or use a compatible host toolchain", tool, spec.Version, exe, binDir, command, exe))
	}
	actualVersion := ""
	if famBin, famErr := procenv.ExecutableLookup(familyBinary(tool), []string{binDir}); famErr == nil {
		actualVersion = ProbeVersion(ctx, famBin, familyBinary(tool), tool)
	}
	npmVersion := ""
	if tool == toolenv.Node {
		v, probeErr := probeNPMVersion(ctx, req, binDir)
		npmVersion = v
		if len(npmConstraints) > 0 {
			if probeErr != nil {
				cause := fmt.Errorf("%s %s: hard npm constraints %s cannot be verified: bundled npm unavailable in the selected Node distribution: %v", tool, spec.Version, quoteConstraints(npmConstraints), probeErr)
				if causes := attempts.join(); causes != "" {
					cause = fmt.Errorf("%w; host candidates: %s", cause, causes)
				}
				return acquired(StageNPM, cause)
			}
			if cerr := npmConstraintError(npmConstraints, npmVersion); cerr != nil {
				cause := fmt.Errorf("%s %s: %v; the existing Node supplier bundles npm inside each Node release and cannot satisfy this npm constraint separately", tool, spec.Version, cerr)
				if causes := attempts.join(); causes != "" {
					cause = fmt.Errorf("%w; host candidates: %s", cause, causes)
				}
				return acquired(StageNPM, cause)
			}
		}
	}
	private := privateEnv(tool, req.Home, req.Tmp)
	basePath := managedEnvPath(req, priorAdditions)
	add := []string{
		"PATH=" + prependPath(binDir, basePath),
	}
	add = append(add, private...)
	return Selection{
		Tool: tool, Version: target, ActualVersion: actualVersion, NPMVersion: npmVersion,
		Source: SourceManaged, Entry: entry, Release: dir, Env: add,
	}, inst.Close, nil
}

// mergeAdditions merges one family's environment additions into the total
// in append order: a later family overrides the same key (PATH is cumulative
// in its own value already), so the OS takes one authoritative value.
func mergeAdditions(total, add []string) []string {
	if len(add) == 0 {
		return total
	}
	out := append([]string{}, total...)
	for _, kv := range add {
		k, _, ok := strings.Cut(kv, "=")
		if ok && k != "" {
			filtered := out[:0]
			for _, old := range out {
				if ok2, _, cut := strings.Cut(old, "="); cut && ok2 == k {
					continue
				}
				filtered = append(filtered, old)
			}
			out = filtered
		}
		out = append(out, kv)
	}
	return out
}

// constraintsAccept reports whether a concrete stable version satisfies every
// declared comparator constraint. An unproven expression or version never
// accepts: the caller then refuses rather than running an unverified release.
func constraintsAccept(tool toolenv.Tool, version string, constraints []string) bool {
	if len(constraints) == 0 {
		return true
	}
	v, ok := checkenv.ParseStableVersion(normalizeVersion(tool, version))
	if !ok {
		return false
	}
	for _, expr := range constraints {
		r, ok := checkenv.ParseVersionConstraint(expr)
		if !ok || !r.Satisfies(v) {
			return false
		}
	}
	return true
}

// appendCompatiblePlannedReleases lists the already-published release
// directories beside planned that satisfy the requested compatibility line,
// so the pre-Acquire write guard checks every path the supply layer may
// reuse before any download starts.
func appendCompatiblePlannedReleases(planned string, out []string) []string {
	familyDir := filepath.Dir(planned)
	entries, err := os.ReadDir(familyDir)
	if err != nil {
		return out
	}
	request := filepath.Base(filepath.Clean(planned))
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if toolenv.Satisfies(request, e.Name()) {
			out = appendUniquePath(out, filepath.Join(familyDir, e.Name()))
		}
	}
	return out
}

func appendUniquePath(list []string, p string) []string {
	for _, x := range list {
		if x == p {
			return list
		}
	}
	return append(list, p)
}
