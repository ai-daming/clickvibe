// Package execprep is the shared execution preparation contract (Issue
// #1021, wave 1). It extracts the managed Go and Node.js tool selection
// and supply core from the team entry so Team checks and other platform
// entries (for example Node platform verification) resolve one command's
// toolchain through the same code path instead of duplicating version
// choice, cache/lease handling or supply.
//
// The contract is caller-supplied at the three places that genuinely
// differ per entry point:
//
//   - Requirements: the caller derives one command entry's hard Go/Node
//     version facts from the current copy's checkenv snapshot with
//     Resolve and passes the result as Requirement; absent a
//     requirement the built-in default release applies. The caller derives
//     it from the current copy's checkenv snapshot for this exact command;
//     nothing is persisted or reused across candidates. Version choice is
//     never re-implemented by the caller.
//   - Environment: the caller passes the environment additions already
//     composed for the run (Request.Env) plus the task-writable
//     directories it already decided for this run (Request.ExtraWritable,
//     e.g. an evidence stage dir). The prepared additions are appended
//     after the caller's.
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
// A successful Result carries the launch argv (argv[0] replaced by the
// resolved absolute binary, so the probed entry and the executed entry
// are the same file), the environment additions in append order, the
// per-command selected tool facts, and a close function releasing every
// installation acquired for this command. An error is always a typed
// *MissingError: a bounded, pre-start missing-prerequisite report naming
// the command, the family, the target version, the stage and the actual
// gap — never a real command exit, because nothing was started.
package execprep

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// Stage names the preparation phase a MissingError comes from. They are
// bounded diagnostic facts, not execution evidence: nothing has run yet.
const (
	StageSpec         = "spec"          // the requested version is not a usable release
	StageHostEntry    = "host-entry"    // a compatible host family binary lacks the requested sibling
	StageCache        = "cache"         // the managed tool cache is unconfigured or was refused
	StageReleasePath  = "release-path"  // the planned or acquired release path could not be inspected
	StageWriteGuard   = "write-guard"   // the caller's sandbox guard refused a release directory
	StageProvision    = "provision"     // Acquire failed before a release existed
	StageValidate     = "validate"      // the acquired release failed validation
	StageReleaseEntry = "release-entry" // the release ships no executable for the requested command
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
	// naming a managed family is prepared; path-qualified entries and
	// unknown commands are returned untouched.
	Argv []string
	// Worktree is the checkout the command will run in.
	Worktree string
	// Tmp is the task's private temporary directory: a provisioned run's
	// private HOME/config/temp tree lives under it.
	Tmp string
	// Env is the environment additions already composed for this run; the
	// prepared additions are appended after it.
	Env []string
	// ExtraWritable names additional task-writable directories already
	// decided for this run (the evidence stage dir); the guard sees them.
	ExtraWritable []string
	// Cache supplies the managed shared tool cache. nil behaves like an
	// unconfigured cache and never downloads.
	Cache CacheSource
	// Acquire provisions a release. nil uses the production
	// provision.Acquire; tests may replace it.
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
}

// Selection is one family's selected tool fact for the command.
type Selection struct {
	Tool    toolenv.Tool // the managed family
	Version string       // the canonical target release version the choice was made against (Node leading "v" removed)
	Source  string       // "host" (compatible host binary reused) or "managed" (provisioned release)
	Entry   string       // the absolute binary that must actually launch
	Release string       // the managed release directory, "" for a host entry
	Env     []string     // this family's environment additions
}

// Selection sources.
const (
	SourceHost    = "host"
	SourceManaged = "managed"
)

// Result is a prepared command.
type Result struct {
	// Launch is the argv to launch: argv[0] replaced by the resolved
	// absolute binary when a managed family matched, otherwise the
	// complete original argv. The caller's report argv stays Request.Argv.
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
// the command and never runs any of its work: the only side effects are
// cache entries acquired for an accepted family. An error is a typed
// *MissingError; nothing is started and nothing was downloaded for a
// refused family, cache or guard.
func Prepare(ctx context.Context, req Request) (Result, error) {
	if req.Acquire == nil {
		req.Acquire = provision.Acquire
	}
	families := Families(req.Argv)
	if len(families) == 0 {
		// No managed family: the command runs untouched, and the launch
		// argv must stay the complete original argv (including explicit
		// path-qualified entries) so a sandbox build never sees an empty
		// argv.
		return Result{Launch: append([]string{}, req.Argv...), Close: func() {}}, nil
	}
	// Only argv[0] names a family, so at most one entry exists.
	var additions []string
	var closes []func() error
	var selections []Selection
	selectionsByRelease := map[string]Selection{}
	entry := ""
	closeAll := func() {
		for i := len(closes) - 1; i >= 0; i-- {
			_ = closes[i]()
		}
	}
	for _, tool := range families {
		sel, closeFn, err := resolveFamily(ctx, req, tool)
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
		additions = append(additions, sel.Env...)
		entry = sel.Entry
		if sel.Release != "" {
			selectionsByRelease[sel.Release] = sel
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
		real, err := req.Normalize(sel.Release)
		if err != nil {
			closeAll()
			return Result{}, &MissingError{Tool: sel.Tool, Version: sel.Version, Stage: StageReleasePath, Command: firstArg(req.Argv), Err: fmt.Errorf("managed release %s: %w", sel.Release, err)}
		}
		if err := req.Guard(additions, real); err != nil {
			closeAll()
			return Result{}, &MissingError{Tool: sel.Tool, Version: sel.Version, Stage: StageWriteGuard, Command: firstArg(req.Argv), Err: err}
		}
	}
	// The selected entry is the launched entry: pin argv[0] to the
	// resolved absolute binary so the sandbox's PATH or working directory
	// can never resolve the command to a different file than the one
	// probed here.
	launch := append([]string{}, req.Argv...)
	if entry != "" {
		launch[0] = entry
	}
	return Result{Launch: launch, Additions: additions, Selections: selections, Close: closeAll}, nil
}

// resolveFamily resolves one family to its selected tool fact. Host wins
// when it is present and compatible; the managed release is provisioned
// when the host is absent or clearly incompatible. The selection's Entry
// is always the exact file that must launch: the probed host binary or
// the release binary.
func resolveFamily(ctx context.Context, req Request, tool toolenv.Tool) (Selection, func() error, error) {
	// bin is the family binary whose version is probed; the requested
	// command must actually launch the requested entry (gofmt, npm, ...).
	// They differ exactly for the family entries that are not the probe
	// entry, and the requested entry always replaces argv[0].
	bin := familyBinary(tool)
	command := firstArg(req.Argv)
	exe := entryName(tool, commandName(command))
	// Probe the host first: a worktree-derived range constraint decides
	// host reuse against the actual probed version, not against the
	// default release.
	host, hostVersion := "", ""
	if found, hostErr := exec.LookPath(bin); hostErr == nil {
		// Pin the probe to an absolute path: a relative PATH entry resolves
		// against the caller's own working directory, which the sandboxed
		// launch does not share.
		host = found
		if abs, absErr := filepath.Abs(host); absErr == nil {
			host = abs
		}
		hostVersion = ProbeVersion(ctx, host, bin, tool)
	}
	target, exact := DefaultVersion(tool), false
	if req.Requirement != nil {
		if c, ok := req.Requirement(tool, hostVersion); ok && c.Version != "" {
			target, exact = c.Version, c.Exact
		}
	}
	target = canonicalVersion(tool, target)
	fail := func(stage string, err error) (Selection, func() error, error) {
		return Selection{}, nil, &MissingError{Tool: tool, Version: target, Stage: stage, Command: command, Err: err}
	}
	spec := toolenv.Spec{Tool: tool, Version: target}
	if !spec.Valid() {
		return fail(StageSpec, fmt.Errorf("%s: release version %q is not usable", tool, target))
	}
	if host != "" {
		// An exact constraint keeps the host only when its probed actual is
		// the requested release itself; otherwise the shared compatibility
		// rule applies (same major, not lower than the target).
		hostCompatible := (exact && hostVersion != "" &&
			normalizeVersion(tool, hostVersion) == target) ||
			(!exact && DefaultCompatible(hostVersion, target))
		if hostCompatible {
			// The host binary matching the requested command is the entry,
			// not the probed family binary: gofmt must not become go.
			hostEntry := host
			if exe != bin {
				resolved, entryErr := hostFamilyEntry(host, exe)
				if entryErr != nil {
					return fail(StageHostEntry, entryErr)
				}
				hostEntry = resolved
			}
			// Go still may not download a different toolchain past the
			// selected one.
			var add []string
			if tool == toolenv.Go {
				add = []string{"GOTOOLCHAIN=local"}
			}
			return Selection{Tool: tool, Version: target, Source: SourceHost, Entry: hostEntry, Env: add}, nil, nil
		}
	}
	// No usable host binary (or a clearly incompatible one): provision
	// through the caller's managed shared tool cache.
	cachePath, root, issue := "", "", ""
	if req.Cache != nil {
		cachePath, root, issue = req.Cache()
	}
	if cachePath == "" {
		return fail(StageCache, fmt.Errorf("%s: no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", tool, bin))
	}
	if root == "" {
		if issue != "" {
			return fail(StageCache, fmt.Errorf("%s: managed tool cache unavailable: %s", tool, issue))
		}
		return fail(StageCache, fmt.Errorf("%s: no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", tool, bin))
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
	// writable release/ancestor refuses before any download starts. The
	// same check runs again on the real Acquire Dir before the command
	// runs.
	planned := toolenv.HostDir(root, spec)
	plannedReal, err := canonicalPlannedDir(req.Normalize, planned)
	if err != nil {
		return fail(StageReleasePath, fmt.Errorf("%s %s: inspect managed release path: %w", tool, spec.Version, err))
	}
	if err := req.Guard(nil, plannedReal); err != nil {
		return fail(StageWriteGuard, err)
	}
	inst, err := req.Acquire(ctx, layout, spec)
	if err != nil {
		return fail(StageProvision, fmt.Errorf("%s %s: %w", tool, spec.Version, err))
	}
	dir := inst.Dir
	acquired := func(stage string, err error) (Selection, func() error, error) {
		_ = inst.Close()
		return fail(stage, err)
	}
	if err := toolenv.Validate(dir, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		return acquired(StageValidate, fmt.Errorf("%s %s: %w", tool, spec.Version, err))
	}
	// The release entry must be the executable the command actually
	// requested (npm, gofmt, ...). When the release has no such entry,
	// state the concrete prerequisite instead of silently running the
	// host's own, possibly incompatible binary.
	binPath := filepath.Join(toolenv.BinDir(dir), exe+exeSuffix())
	if fi, statErr := os.Stat(binPath); statErr != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return acquired(StageReleaseEntry, fmt.Errorf("%s %s: provisioned release has no executable %s (%s) for the requested command %q; acquire a distribution shipping %s or use a compatible host toolchain", tool, spec.Version, exe+exeSuffix(), binPath, command, exe))
	}
	_, private := privateEnv(tool, req.Tmp)
	add := []string{
		"PATH=" + prependPath(toolenv.BinDir(dir), envPath(req.Env)),
	}
	add = append(add, private...)
	return Selection{Tool: tool, Version: target, Source: SourceManaged, Entry: binPath, Release: dir, Env: add}, inst.Close, nil
}
