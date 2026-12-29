//go:build darwin

// macOS isolation probe (Issue #1023): the same sandbox-exec boundary the
// team's isolated commands use (team.SandboxArgv) is exercised with a real
// probe run, so readiness reflects an actual sandboxed launch, not merely
// the presence of /usr/bin/sandbox-exec.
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
var isolationProbeArgv = []string{"/usr/bin/true"}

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
		Detail:   fmt.Sprintf("sandbox-exec (%s) launched a real probe process inside its sandbox boundary", isolationToolPath()),
		Resolved: filepath.Dir(isolationToolPath()),
	}
}

func isolationBuildResult(err error) CheckResult {
	tool := isolationToolPath()
	if _, statErr := os.Stat(tool); errors.Is(statErr, os.ErrNotExist) {
		return CheckResult{
			Status:       StatusMissing,
			Detail:       fmt.Sprintf("sandbox-exec is not available: %s is absent (%v)", tool, err),
			RecoveryHint: fmt.Sprintf("restore the missing macOS system component (install the command-line tools with xcode-select --install if needed) so %s is available, then re-run this entry to re-check; isolation is never skipped while it is missing", tool),
		}
	}
	return failed(
		fmt.Sprintf("sandbox-exec (%s) is present but could not be used for the probe: %v", tool, err),
		fmt.Sprintf("check that %s is executable by the current user and that the generated sandbox profile is valid, then re-run this entry to re-check; isolation is never downgraded to unprotected execution", tool),
	)
}

func isolationRunResult(err error) CheckResult {
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "operation not permitted") ||
		strings.Contains(lower, "deprecated") ||
		strings.Contains(lower, "sandbox_apply") ||
		strings.Contains(lower, "permission denied") {
		return failed(
			fmt.Sprintf("sandbox-exec (%s) is present but the probe run failed: %s", isolationToolPath(), msg),
			"sandbox-exec is deprecated by Apple and newer macOS versions or an enclosing sandbox may refuse profiles: run this entry on the exact host and session where the services will run (not inside another sandbox), verify sandbox-exec with the documented check, then re-check; isolation is never downgraded to unprotected execution",
		)
	}
	return failed(
		fmt.Sprintf("sandbox-exec (%s) is present but the probe run failed: %s", isolationToolPath(), msg),
		"read the probe failure above, fix the named condition, then re-run this entry to re-check; isolation is never downgraded to unprotected execution",
	)
}
