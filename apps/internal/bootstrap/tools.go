// Tool checks and preparation for the standalone initialization entry
// (Issue #1023): Git, the model CLI runtime (Node.js), the selected model
// CLI, and the hosting client required by the chosen hosting (gh for
// GitHub). ToolHooks is the single registration point; the entry's flow
// invokes these hooks through the same Hook contracts as every other
// component.
//
// Guarantees, per the issue contract and the runner environments design:
//
//   - The customer's own tools come first: every check resolves the tool
//     on the ambient PATH and verifies it by actually running it (an
//     operational probe, not a file-existence guess). An existing usable
//     install is never overwritten, shadowed or reinstalled.
//   - Preparation never grants a privilege and never touches the ambient
//     PATH or any directory outside the chosen install root. Managed tools
//     land under <Root>/tools (the gocache managed toolchain layout, so
//     #1019's verified official-source supply applies unchanged) and the
//     model CLI prefix under <Root>/managed/model-cli. The resolved bin
//     directory is delivered through CheckResult.Resolved only; it is
//     always an existing absolute directory holding the executable, and
//     Detail names the executable itself.
//   - Every check and preparation is idempotent and re-enterable: nothing
//     durable is written by a check, and an interrupted preparation leaves
//     only staging directories that the next prepare run removes first.
//     Check never executes a prefix without its completion record.
//   - A system component that needs administrator authorization (Git on
//     macOS/Linux) is never auto-installed: the check reports the exact
//     operating-system action and the re-run that re-checks it. On Windows
//     the official portable MinGit release is prepared user-locally.

package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// hostGOOS and hostGOARCH are the running host's platform. They are
// variables only so the per-platform paths, artifact naming and recovery
// hints are testable; production code must not reassign them.
var (
	hostGOOS   = runtime.GOOS
	hostGOARCH = runtime.GOARCH
)

// probeTimeout bounds one operational version probe of a found tool.
const probeTimeout = 30 * time.Second

// detailLimit bounds one Detail or RecoveryHint line.
const detailLimit = 300

// ToolHooks returns the hooks for the tool components this build can check
// and prepare: Git, the CLI runtime, the model CLI and the hosting client.
// Components absent from the map are reported StatusNotImplemented by the
// flow, never as ready.
func ToolHooks() Hooks {
	return Hooks{
		CompGit:         Hook{Check: checkGit, Prepare: prepareGit},
		CompCLIRuntime:  Hook{Check: checkCLIRuntime, Prepare: prepareCLIRuntime},
		CompModelCLI:    Hook{Check: checkModelCLI, Prepare: prepareModelCLI},
		CompHostingTool: Hook{Check: checkHostingTool, Prepare: prepareHostingTool},
	}
}

// provisionGit, provisionNode and provisionGH are the #1019 supply
// entries. They are variables only so tests can replace them; production
// always uses provision.Acquire.
var (
	provisionGit  = provision.Acquire
	provisionNode = provision.Acquire
	provisionGH   = provision.Acquire
)

// ambientPath returns the process's PATH entries. Hooks never change it.
func ambientPath() []string { return filepath.SplitList(os.Getenv("PATH")) }

// lookupOnPath resolves program on the ambient PATH the way the platform
// resolves commands (including the Windows executable-suffix rules the
// callers already rely on). A false result means "not found", distinct
// from "found but not usable".
func lookupOnPath(program string) (string, bool) {
	found, err := procenv.ExecutableLookup(program, ambientPath())
	if err != nil {
		return "", false
	}
	return found, true
}

// lookupInDir resolves program on an explicit PATH holding exactly dir.
func lookupInDir(program, dir string) (string, bool) {
	found, err := procenv.ExecutableLookup(program, []string{dir})
	if err != nil {
		return "", false
	}
	return found, true
}

// lookupLauncher resolves a managed launcher inside dir for goos. On the
// running host it uses the platform's real executable rules (including
// PATHEXT on Windows). The cross-platform seam lets tests assert the
// Windows .exe/.cmd launcher contract on another host; production always
// has goos == runtime.GOOS.
func lookupLauncher(name, dir, goos string) (string, bool) {
	if goos == runtime.GOOS {
		return lookupInDir(name, dir)
	}
	if goos == "windows" {
		for _, ext := range []string{".exe", ".cmd", ".bat"} {
			p := filepath.Join(dir, name+ext)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				return p, true
			}
		}
		return "", false
	}
	return lookupInDir(name, dir)
}

// toolExeName appends the platform executable suffix for a native binary.
func toolExeName(base, goos string) string {
	if goos == "windows" {
		return base + ".exe"
	}
	return base
}

// probe runs exe with args and returns the first line of its combined
// output, bounded. An error means the tool did not answer: the check must
// never treat an unlaunchable file as a usable tool. pathPrepend, when
// non-empty, is added to the command's own PATH only (so a managed CLI
// launcher can resolve its runtime); the ambient environment is never
// changed.
func probe(ctx context.Context, exe string, pathPrepend string, args ...string) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := probeCommand(pctx, exe, args...)
	if pathPrepend != "" {
		cmd.Env = append(os.Environ(), "PATH="+pathPrepend+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		line := firstLine(string(out))
		if line != "" {
			return "", fmt.Errorf("%s did not answer %s: %s", exe, strings.Join(args, " "), line)
		}
		return "", fmt.Errorf("%s did not answer %s: %v", exe, strings.Join(args, " "), err)
	}
	if line := firstLine(string(out)); line != "" {
		return line, nil
	}
	return "", fmt.Errorf("%s printed nothing for %s", exe, strings.Join(args, " "))
}

// firstLine returns the first non-empty line of s, bounded to detailLimit.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return boundText(line)
		}
	}
	return ""
}

// boundText trims s to detailLimit with a visible truncation marker.
func boundText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= detailLimit {
		return s
	}
	return s[:detailLimit] + "…"
}

// readyResult, missingResult and failedResult are the three check outcomes
// used by the tool hooks; they keep the recovery wording next to the cause.
func readyResult(comp Component, detail, resolved string) CheckResult {
	return CheckResult{Component: comp, Status: StatusReady, Detail: boundText(detail), Resolved: resolved}
}

func missingResult(comp Component, detail, hint string) CheckResult {
	return CheckResult{Component: comp, Status: StatusMissing, Detail: boundText(detail), RecoveryHint: boundText(hint)}
}

func failedResult(comp Component, detail, hint string) CheckResult {
	return CheckResult{Component: comp, Status: StatusFailed, Detail: boundText(detail), RecoveryHint: boundText(hint)}
}

// gitSpec is the pinned official Git for Windows portable release prepared
// on Windows through the shared #1019 supply layer.
var gitSpec = toolenv.Spec{Tool: toolenv.Git, Version: provision.GitPinnedVersion}

// managedGitRelease returns the managed MinGit release directory under the
// root's tool cache for the target platform.
func managedGitRelease(root, goos, goarch string) string {
	return toolenv.Dir(installToolCache(root).Path, gitSpec, goos, goarch)
}

// managedGitBinDir returns the directory of the MinGit launcher (cmd/
// holds git.exe in the official MinGit layout).
func managedGitBinDir(release string) string { return filepath.Join(release, "cmd") }

// checkGit verifies Git with an operational probe: the resolved binary must
// actually answer "git version". The customer's own Git on PATH wins; then
// a published managed MinGit release under the root is probed too. A
// missing system Git on macOS/Linux names the exact OS action and recheck;
// Windows names user-local MinGit preparation.
func checkGit(ctx context.Context, req Request) CheckResult {
	const comp = CompGit
	hostExe, hostFound := lookupOnPath("git")
	var hostErr string
	if hostFound {
		line, err := probe(ctx, hostExe, "", "--version")
		if err == nil && strings.HasPrefix(line, "git version") {
			return readyResult(comp, line+" at "+hostExe, filepath.Dir(hostExe))
		}
		if err != nil {
			hostErr = err.Error()
		} else {
			hostErr = "reported " + line + " instead of a git version"
		}
	}
	if req.Context != nil && req.Context.Root != "" {
		if r, ok := managedGitResult(ctx, req.Context); ok {
			return r
		}
	}
	if hostFound {
		return failedResult(comp,
			"git at "+hostExe+" is present but not usable: "+hostErr,
			gitRecoveryHint(hostGOOS))
	}
	if hostGOOS == "windows" {
		return missingResult(comp,
			"git was not found on PATH and no published managed MinGit release exists under the install root",
			gitWindowsPrepareHint())
	}
	return missingResult(comp, "git was not found on PATH", gitSystemActionHint(hostGOOS))
}

// managedGitResult probes a published managed MinGit release under the
// root. It returns ok=false only when no release directory exists at all;
// an incomplete or broken managed release is a failed result, never ready.
func managedGitResult(ctx context.Context, bctx *Context) (CheckResult, bool) {
	const comp = CompGit
	release := managedGitRelease(bctx.Root, hostGOOS, hostGOARCH)
	if _, err := os.Stat(release); err != nil {
		return CheckResult{}, false
	}
	if err := toolenv.Validate(release, gitSpec, hostGOOS, hostGOARCH); err != nil {
		return failedResult(comp,
			"managed Git release at "+release+" is not a valid published release: "+err.Error(),
			"remove "+release+" and re-run this entry to prepare it again"), true
	}
	exe, ok := lookupLauncher("git", managedGitBinDir(release), hostGOOS)
	if !ok {
		return failedResult(comp,
			"managed Git release at "+release+" has no git executable in "+managedGitBinDir(release),
			"remove "+release+" and re-run this entry to prepare it again"), true
	}
	line, err := probe(ctx, exe, "", "--version")
	if err != nil {
		return failedResult(comp,
			"managed git at "+exe+" is present but not usable: "+err.Error(),
			"remove "+release+" and re-run this entry to prepare it again"), true
	}
	if !strings.HasPrefix(line, "git version ") {
		return failedResult(comp,
			"managed git at "+exe+" reported "+line+" instead of a git version",
			"remove "+release+" and re-run this entry to prepare it again"), true
	}
	return readyResult(comp, line+" at "+exe, filepath.Dir(exe)), true
}

// prepareGit installs the official user-local MinGit release on Windows
// through #1019's verified supply. On macOS/Linux system Git is installed
// only by the customer through the operating system; preparation reports
// the exact action and the re-run that re-checks it, without writing or
// elevating anything.
func prepareGit(ctx context.Context, req Request) CheckResult {
	const comp = CompGit
	if hostGOOS != "windows" {
		return failedResult(comp,
			"Git on "+hostGOOS+" is a system component installed through the operating system; this entry never installs it or elevates privileges",
			gitSystemActionHint(hostGOOS))
	}
	bctx := req.Context
	if bctx == nil || bctx.Root == "" {
		return failedResult(comp, "no confirmed install root", "re-run this entry and confirm the install directory first")
	}
	inst, err := provisionGit(ctx, installToolCache(bctx.Root), gitSpec)
	if err != nil {
		return failedResult(comp,
			"preparing the official Git for Windows MinGit "+provision.GitPinnedVersion+" release failed: "+err.Error(),
			"check network access to github.com and free space under "+bctx.Root+", remove any damaged release named in the detail, then re-run to resume")
	}
	release := inst.Dir
	exe, ok := lookupLauncher("git", managedGitBinDir(release), hostGOOS)
	if !ok {
		_ = inst.Close()
		return failedResult(comp,
			"managed Git release at "+release+" has no git executable in "+managedGitBinDir(release),
			"check free writable space under "+bctx.Root+", then re-run this entry to prepare it again")
	}
	line, probeErr := probe(ctx, exe, "", "--version")
	closeErr := inst.Close()
	if probeErr != nil {
		return failedResult(comp,
			"prepared git at "+exe+" is present but not usable: "+probeErr.Error(),
			"re-run this entry; an interrupted preparation resumes without losing anything")
	}
	if closeErr != nil {
		return failedResult(comp,
			"MinGit release published but its cache lease could not be released: "+closeErr.Error(),
			"re-run this entry to re-check the release")
	}
	if !strings.HasPrefix(line, "git version "+gitSpec.Version) {
		return failedResult(comp,
			"prepared git at "+exe+" reported "+line+" instead of the pinned "+gitSpec.Version,
			"re-run this entry to re-check the release")
	}
	return readyResult(comp, line+" at "+exe, filepath.Dir(exe))
}

// gitSystemActionHint names the exact operating-system action and the
// re-run that re-checks it. The action asks the customer to authorize the
// system package/installer themselves.
func gitSystemActionHint(goos string) string {
	switch goos {
	case "darwin":
		return "run `xcode-select --install` and approve the Command Line Tools prompt (or run `brew install git`), then re-run this entry to re-check the installed git (`git --version`)"
	default:
		return "run `sudo apt-get update && sudo apt-get install -y git` (Ubuntu/Debian; it asks for your administrator password), then re-run this entry to re-check the installed git (`git --version`)"
	}
}

// gitWindowsPrepareHint names the user-local MinGit preparation or a
// customer-installed Git, followed by the re-check.
func gitWindowsPrepareHint() string {
	return "re-run this entry and accept preparation to download the official Git for Windows MinGit " + provision.GitPinnedVersion + " portable ZIP (SHA-256 verified, user-local under the install root, no admin), or install Git for Windows yourself; then re-run this entry to re-check"
}

// gitRecoveryHint is the failed-host recovery text.
func gitRecoveryHint(goos string) string {
	if goos == "windows" {
		return "repair or reinstall Git: " + gitWindowsPrepareHint()
	}
	return "repair or reinstall Git: " + gitSystemActionHint(goos)
}
