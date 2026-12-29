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
//     #1019's verified official-source supply applies unchanged) and
//     <Root>/managed/<tool> (official-source downloads with published
//     checksum verification). The resulting bin directory is delivered
//     through CheckResult.Resolved only.
//   - Every check and preparation is idempotent and re-enterable: nothing
//     durable is written by a check, and an interrupted preparation leaves
//     only staging directories that the next prepare run removes first.
//   - A tool that needs a system package manager or an installer with
//     admin rights (Git) is not auto-installed: the check reports exactly
//     what is missing and the recovery action, per platform.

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
)

// hostGOOS is the runtime host's operating system. It is a variable only so
// the per-platform recovery hints are testable; production code must not
// reassign it.
var hostGOOS = runtime.GOOS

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
		CompGit:         Hook{Check: checkGit},
		CompCLIRuntime:  Hook{Check: checkCLIRuntime, Prepare: prepareCLIRuntime},
		CompModelCLI:    Hook{Check: checkModelCLI, Prepare: prepareModelCLI},
		CompHostingTool: Hook{Check: checkHostingTool, Prepare: prepareHostingTool},
	}
}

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

// checkGit verifies Git with an operational probe: the resolved binary must
// actually answer "git version". Installing Git is a system-package or
// installer action the entry never performs silently, so there is no
// Prepare hook; the missing state names the per-platform recovery action.
func checkGit(ctx context.Context, req Request) CheckResult {
	const comp = CompGit
	exe, ok := lookupOnPath("git")
	if !ok {
		return missingResult(comp,
			"git was not found on PATH",
			gitInstallHint(hostGOOS))
	}
	line, err := probe(ctx, exe, "", "--version")
	if err != nil {
		return failedResult(comp,
			"git at "+exe+" is present but not usable: "+err.Error(),
			"reinstall Git ("+gitInstallHint(hostGOOS)+") and re-run this entry to re-check")
	}
	if !strings.HasPrefix(line, "git version") {
		return failedResult(comp,
			"git at "+exe+" reported "+line+" instead of a git version",
			"reinstall Git ("+gitInstallHint(hostGOOS)+") and re-run this entry to re-check")
	}
	return readyResult(comp, line+" at "+exe, exe)
}

// gitInstallHint names the recovery action per platform. Every hint leaves
// the granting of system privileges to the customer: the entry never runs
// an installer or package manager itself.
func gitInstallHint(goos string) string {
	switch goos {
	case "darwin":
		return "install Git with Homebrew (brew install git) or Apple's Command Line Tools (xcode-select --install), then re-run this entry"
	case "windows":
		return "install Git for Windows from https://git-scm.com/download/win (its installer asks for admin approval; this entry never installs it for you), then re-run this entry"
	default:
		return "install Git with your system package manager (for example: sudo apt install git), then re-run this entry"
	}
}
