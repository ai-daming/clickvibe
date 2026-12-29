// Platform, root and space hooks for the standalone initialization entry
// (Issue #1023). PlatformHooks is the build's registration point for these
// components plus the platform's isolation probe; the entry composes it
// with the other waves' hooks. Every check is read-only against the chosen
// root and reports the live machine state; every recovery hint names the
// permission, component or external resource the customer must act on.
// Nothing here grants privileges, walks private directories, or installs
// anything.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// PlanSpaceEstimateBytes is the advisory planning estimate of what a new
// installation may download at the working root: the prebuilt programs plus
// the managed tooling the selected services fetch there (runtime, model CLI
// releases and caches). Tools the customer already has installed and that
// the entry reuses from PATH are not counted. Joining an existing Server
// installs no local Server or repository but still prepares managed Git,
// the CLI runtime and the selected model CLI where absent, so it carries
// the smaller JoinPlanSpaceEstimateBytes estimate. Estimates are advisory
// only: the space check gates on positive actual free space, and each
// verified download reports a real insufficient-space failure with recovery
// when it actually writes.
const PlanSpaceEstimateBytes = int64(2) << 30

// JoinPlanSpaceEstimateBytes is the advisory planning estimate of join mode:
// the local Runner's prebuilt programs plus managed tooling fetched only
// where absent, and no local Server.
const JoinPlanSpaceEstimateBytes = int64(512) << 20

// probeTimeout bounds one real probe run (isolation, and any later real
// execution probe) so an interrupted or wedged run cannot hang the entry.
const probeTimeout = 30 * time.Second

// Platform probes that touch the filesystem or a subprocess are variables so
// tests can exercise the over-quota and failure branches without filling a
// volume or breaking the host. Production always uses the real functions.
var (
	freeSpaceProbe = freeSpace
	rootWriteProbe = probeWrite
)

// PlatformHooks returns the hooks this build ships for the platform, root,
// space and isolation components. A component not in this map (or without a
// Check) stays StatusNotImplemented: readiness is never claimed without a
// probe.
func PlatformHooks() Hooks {
	return Hooks{
		CompPlatform:  Hook{Check: checkPlatform},
		CompRoot:      Hook{Check: checkRoot, Prepare: prepareRoot},
		CompSpace:     Hook{Check: checkSpace},
		CompIsolation: Hook{Check: checkIsolation},
	}
}

// EntryHooks composes every hook this build ships for the standalone
// initialization entry: the platform, root, space and isolation components
// plus the tool components (Git, CLI runtime, model CLI, hosting client).
// The production entry registers exactly this map; tests compare against
// its parts so readiness is never claimed without the real probes.
func EntryHooks() Hooks {
	hooks := PlatformHooks()
	for comp, hook := range ToolHooks() {
		hooks[comp] = hook
	}
	return hooks
}

// checkPlatform reports the host's operating system and architecture. The
// component is ready whenever the report succeeds: platform is a fact the
// customer matches their downloaded artifact set against, not a deficiency.
func checkPlatform(ctx context.Context, req Request) CheckResult {
	return CheckResult{
		Status: StatusReady,
		Detail: fmt.Sprintf("host is %s; match the prebuilt artifact set to exactly this operating system and architecture", HostOSArch()),
	}
}

// checkRoot verifies the chosen root: existing (or creatable on prepare)
// and writable by the current user, without granting anything or looking
// outside it.
func checkRoot(ctx context.Context, req Request) CheckResult {
	return probeRoot(req.Context.Root)
}

func probeRoot(root string) CheckResult {
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return CheckResult{
			Status:       StatusMissing,
			Detail:       fmt.Sprintf("install root %s does not exist yet", root),
			RecoveryHint: "continue with this entry to prepare the root; its parent directory must already exist, or re-run and choose another install root",
		}
	}
	if err != nil {
		return failed(
			fmt.Sprintf("install root %s is not accessible by this user: %v", root, err),
			fmt.Sprintf("check the permissions of %s and its parent directory for the current user, then re-run this entry to re-check", root),
		)
	}
	if !info.IsDir() {
		return failed(
			fmt.Sprintf("install root %s is a file, not a directory", root),
			fmt.Sprintf("choose a directory as the install root, or remove the file at %s, then re-run this entry to re-check", root),
		)
	}
	if err := rootWriteProbe(root); err != nil {
		return failed(
			fmt.Sprintf("install root %s is not writable by this user: %v", root, err),
			fmt.Sprintf("grant the current user write permission on %s, or re-run this entry and choose another install root, then re-check", root),
		)
	}
	return CheckResult{
		Status: StatusReady,
		Detail: fmt.Sprintf("install root %s exists and is writable by this user", root),
	}
}

// probeWrite proves writability by creating and removing one uniquely named
// probe file directly inside root, so an existing file of the customer's is
// never overwritten.
func probeWrite(root string) error {
	f, err := os.CreateTemp(root, ".clickvibe-write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(name)
		return cerr
	}
	return os.Remove(name)
}

// prepareRoot creates the missing root when its parent already exists. It
// never creates a chain of directories the customer did not choose (no
// silent escalation and no traversal into unrelated paths).
func prepareRoot(ctx context.Context, req Request) CheckResult {
	root := req.Context.Root
	if _, err := os.Stat(root); err == nil {
		return probeRoot(root)
	} else if !errors.Is(err, os.ErrNotExist) {
		return failed(
			fmt.Sprintf("install root %s cannot be inspected: %v", root, err),
			fmt.Sprintf("check the permissions of %s for the current user, or re-run this entry and choose another install root", root),
		)
	}
	parent := filepath.Dir(root)
	pinfo, perr := os.Stat(parent)
	if errors.Is(perr, os.ErrNotExist) {
		return failed(
			fmt.Sprintf("the parent directory %s of %s does not exist, so the root cannot be created without creating a path you did not choose", parent, root),
			fmt.Sprintf("create %s yourself, or re-run this entry and choose a root whose parent directory already exists, then re-check", parent),
		)
	}
	if perr != nil {
		return failed(
			fmt.Sprintf("the parent directory %s of %s is not accessible by this user: %v", parent, root, perr),
			fmt.Sprintf("check the permissions of %s for the current user, or re-run this entry and choose another install root", parent),
		)
	}
	if !pinfo.IsDir() {
		return failed(
			fmt.Sprintf("the parent %s of %s is not a directory", parent, root),
			"choose an install root whose parent is an existing directory, then re-run this entry to re-check",
		)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		return failed(
			fmt.Sprintf("could not create install root %s: %v", root, err),
			fmt.Sprintf("grant the current user permission to create %s in %s, or re-run this entry and choose another install root, then re-check", root, parent),
		)
	}
	return probeRoot(root)
}

// checkSpace verifies that the volume holding the root has positive free
// writable space and reports the actual number together with an advisory
// planning estimate. The root itself need not exist yet: the nearest
// existing directory identifies the volume, and the detail names it so the
// customer knows which volume to free. No threshold gate is applied to the
// estimate: selected verified downloads report real insufficient-space
// failures with recovery as they write, and the check never speculatively
// fetches anything.
func checkSpace(ctx context.Context, req Request) CheckResult {
	root := req.Context.Root
	estimate, scope := spaceEstimate(req.Context.Choices)
	volumeDir := nearestExistingDir(root)
	free, err := freeSpaceProbe(volumeDir)
	if err != nil {
		return failed(
			fmt.Sprintf("could not read the free space for %s (root %s): %v", volumeDir, root, err),
			fmt.Sprintf("check that the current user can read the volume of %s, or re-run this entry and choose another install root, then re-check", volumeDir),
		)
	}
	if free <= 0 {
		return failed(
			fmt.Sprintf("%.1f GiB free on the volume of %s (root %s): no free writable space for the installation", gib(free), volumeDir, root),
			fmt.Sprintf("free space on the volume of %s, or re-run this entry and choose a root on another volume, then re-check", volumeDir),
		)
	}
	detail := fmt.Sprintf("%.1f GiB free on the volume of %s (root %s); planning estimate about %.1f GiB for %s (advisory only; actual downloads verify space as they write and report a real failure with recovery if the volume fills)", gib(free), volumeDir, root, gib(estimate), scope)
	if free < estimate {
		detail += "; current free space is below this estimate, so managed downloads may need the volume freed first"
	}
	return CheckResult{Status: StatusReady, Detail: detail}
}

// spaceEstimate names the advisory planning estimate and what it covers,
// from the customer's selections. It is a named assumption, not a hidden
// constant: the ready detail states what the estimate covers so the
// customer can judge it against their actual plan. Join mode prepares the
// same managed tools as a new installation (Git, the CLI runtime and the
// selected model CLI) wherever absent; it only skips the local Server,
// the primary repository and the irrelevant hosting client.
func spaceEstimate(choices Choices) (int64, string) {
	if choices.Mode == ModeJoin {
		return JoinPlanSpaceEstimateBytes, "the local Runner's prebuilt programs plus managed tooling fetched only where absent (Git, the CLI runtime, the selected model CLI); no local Server or repository is installed"
	}
	return PlanSpaceEstimateBytes, "the prebuilt programs and the managed tooling the selected services download at the root (tools reused from the customer's existing PATH installation are not counted)"
}

// nearestExistingDir walks up from root to the nearest directory that
// exists, bounded by the filesystem root. A file at the chosen path is
// skipped so the volume of its containing directory is reported.
func nearestExistingDir(root string) string {
	dir := filepath.Clean(root)
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}

func gib(b int64) float64 { return float64(b) / (1 << 30) }

// failed builds a failed check result with its actionable recovery hint.
func failed(detail, hint string) CheckResult {
	return CheckResult{Status: StatusFailed, Detail: detail, RecoveryHint: hint}
}

// runProbeArgv executes one prepared probe argv (the isolation boundary's
// own command line) under a bounded timeout and returns the combined
// bounded output tail on failure. The child receives an empty environment:
// a probe needs none of the customer's ambient variables or credentials.
func runProbeArgv(ctx context.Context, argv []string, dir string) error {
	if len(argv) == 0 || argv[0] == "" {
		return errors.New("probe command is empty")
	}
	if info, err := os.Stat(dir); err != nil {
		return fmt.Errorf("probe work directory %s is not usable: %w", dir, err)
	} else if !info.IsDir() {
		return fmt.Errorf("probe work directory %s is not a directory", dir)
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// #nosec G204 -- argv comes from the platform sandbox builder, never
	// from untrusted input.
	cmd := exec.CommandContext(pctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{}
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		if tail := probeOutputTail(out.String()); tail != "" {
			return fmt.Errorf("%w: %s", err, tail)
		}
		return err
	}
	return nil
}

// probeOutputTail keeps a bounded single-line tail of a probe's combined
// output for a failure message.
func probeOutputTail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[len(s)-200:]
	}
	return s
}
