//go:build windows

// Windows isolation probe (Issue #1023): the MXC executor is looked up on
// PATH, the current session kind is reported (logged-on desktop vs
// background session — the customer must verify the MXC boundary in the
// same session kind they will run the services in), and a real MXC
// ProcessContainer launch is exercised through the team boundary. A missing
// or failed facility names the exact component and the recovery action;
// isolation is never downgraded or skipped.
package bootstrap

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/team"
	"golang.org/x/sys/windows"
)

// mxcExecutorName is the MXC executor the team's isolated commands resolve
// on PATH.
const mxcExecutorName = "wxc-exec.exe"

// The lookups are variables so tests can inject the missing, failing and
// successful probes without installing an executor.
var (
	mxcLookPath       = exec.LookPath
	probeMXCContainer = team.ProbeMXCContainer
)

func checkIsolation(ctx context.Context, req Request) CheckResult {
	session := windowsSessionReport()
	executor, err := mxcLookPath(mxcExecutorName)
	if err != nil {
		return CheckResult{
			Status:       StatusMissing,
			Detail:       fmt.Sprintf("the MXC executor %s was not found on PATH for this account (session: %s): %v", mxcExecutorName, session, err),
			RecoveryHint: fmt.Sprintf("install the MXC executor (Microsoft MXC SDK) and put %s on PATH for the account that runs the services, then re-run this entry from the logged-on desktop session that will run them; isolation is never skipped while it is missing", mxcExecutorName),
		}
	}
	// The probe needs an authorized directory; a fresh temporary directory
	// is created for it and removed afterwards, so the customer's root is
	// never touched by this check.
	work, err := os.MkdirTemp("", "clickvibe-mxc-probe-*")
	if err != nil {
		return failed(
			fmt.Sprintf("the MXC probe could not create its temporary work directory: %v (session: %s)", err, session),
			"check that the current user can create temporary directories (TEMP/TMP) and has free space, then re-run this entry to re-check",
		)
	}
	defer os.RemoveAll(work)
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if err := probeMXCContainer(pctx, work); err != nil {
		return failed(
			fmt.Sprintf("the MXC executor %s is on PATH but the container probe failed: %v (session: %s)", executor, err, session),
			windowsSessionGuidance(session),
		)
	}
	return CheckResult{
		Status:   StatusReady,
		Detail:   fmt.Sprintf("MXC (%s) launched a real process inside its ProcessContainer boundary; session: %s — verify the services run in this same session kind", executor, session),
		Resolved: filepath.Dir(executor),
	}
}

// windowsSessionReport classifies the current process's logon session: a
// session equal to the active console session is the logged-on desktop
// session, session 0 is a background services session, and any other
// session is of unverified kind (a remote-desktop or other interactive
// desktop is possible and is never overclaimed as background).
func windowsSessionReport() string {
	var session uint32
	known := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session) == nil
	console := windows.WTSGetActiveConsoleSessionId()
	return classifyWindowsLogonSession(session, known, console)
}
