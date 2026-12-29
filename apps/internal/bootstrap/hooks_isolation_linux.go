//go:build linux

// Linux isolation probe (Issue #1023): the same unprivileged bubblewrap
// boundary the team's isolated commands use (team.SandboxArgv) is exercised
// with a real probe run, so readiness reflects an actual container launch,
// not merely the presence of /usr/bin/bwrap. A missing or failed facility
// names the exact component and the recovery action; isolation is never
// downgraded or skipped.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// isolationProbeArgv is the command the sandbox actually runs. It is a var
// so tests can pin a path that exists in the test environment.
var isolationProbeArgv = []string{"/bin/true"}

// sandboxArgvProbe is the boundary builder. It is a var so tests can inject
// the missing and failing cases without touching the host.
var sandboxArgvProbe = team.SandboxArgv

// isolationToolPath names the exact Unix isolation tool the team boundary
// uses. It is a function variable so tests can exercise the missing and
// non-executable cases without modifying the shared team package.
var isolationToolPath = team.SandboxToolPath

func checkIsolation(ctx context.Context, req Request) CheckResult {
	work := nearestExistingDir(req.Context.Root)
	argv, err := sandboxArgvProbe(isolationProbeArgv, work, []string{work})
	if err != nil {
		return isolationBuildResult(err)
	}
	if err := runProbeArgv(ctx, argv, work); err != nil {
		return isolationRunResult(err)
	}
	return CheckResult{
		Status:   StatusReady,
		Detail:   fmt.Sprintf("unprivileged bubblewrap (%s) launched a real probe process inside its read-only-root sandbox", isolationToolPath()),
		Resolved: filepath.Dir(isolationToolPath()),
	}
}

// isolationBuildResult classifies a boundary-construction failure: a
// missing bwrap is missing; a present but unusable tool or invalid layout is
// failed. Both carry the exact condition and the re-check action.
func isolationBuildResult(err error) CheckResult {
	tool := isolationToolPath()
	if _, statErr := os.Stat(tool); errors.Is(statErr, os.ErrNotExist) {
		return CheckResult{
			Status:       StatusMissing,
			Detail:       fmt.Sprintf("bubblewrap is not installed: %s is absent (%v)", tool, err),
			RecoveryHint: "install the bubblewrap package with your system package manager (on Ubuntu: sudo apt-get install bubblewrap), then re-run this entry to re-check; isolation is never skipped while it is missing",
		}
	}
	return failed(
		fmt.Sprintf("bubblewrap (%s) is present but could not be used for the probe: %v", tool, err),
		fmt.Sprintf("check that %s is executable by the current user and that its dependencies are intact, then re-run this entry to re-check; isolation is never downgraded to unprotected execution", tool),
	)
}

// isolationRunResult classifies a probe-run failure. The common unprivileged
// cause — user namespaces refused by the host kernel or by an outer
// container — gets its own recovery hint; every other failure keeps the
// probe's own bounded output.
func isolationRunResult(err error) CheckResult {
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "namespace") ||
		strings.Contains(lower, "userns") ||
		strings.Contains(lower, "operation not permitted") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "no permissions") ||
		strings.Contains(lower, "uid map") {
		return failed(
			fmt.Sprintf("bubblewrap (%s) is installed but the unprivileged probe run failed: %s", isolationToolPath(), msg),
			"unprivileged user namespaces are unavailable on this host: allow them for this user (kernel.unprivileged_userns_clone, or on Ubuntu 24.04+ the AppArmor unprivileged-userns restriction), or run outside the container/VM that denies them, then re-run this entry to re-check; isolation is never downgraded to unprotected execution",
		)
	}
	return failed(
		fmt.Sprintf("bubblewrap (%s) is installed but the probe run failed: %s", isolationToolPath(), msg),
		"read the probe failure above, fix the named condition (permissions, missing bind sources, outer-container restrictions), then re-run this entry to re-check; isolation is never downgraded to unprotected execution",
	)
}
