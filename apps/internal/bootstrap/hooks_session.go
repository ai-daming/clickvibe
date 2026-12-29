// Windows logon-session classification shared with tests on every platform.
// The Windows probe reports whether the entry runs in the logged-on desktop
// session or in a background session, because MXC isolation behavior differs
// between them and the customer must verify the same session kind the
// services will run in. These helpers hold only the wording; the Windows
// file supplies the live process and active-console session IDs.
package bootstrap

import (
	"fmt"
	"strings"
)

// windowsNoActiveConsoleSession is the value WTSGetActiveConsoleSessionId
// returns when no session is attached to the active console.
const windowsNoActiveConsoleSession = ^uint32(0)

// classifyWindowsLogonSession names the session kind. An unknown process
// session is reported as unknown, never guessed as desktop or background.
func classifyWindowsLogonSession(session uint32, sessionKnown bool, console uint32) string {
	if !sessionKnown {
		return "unknown logon session (process session could not be determined)"
	}
	if console == windowsNoActiveConsoleSession {
		return fmt.Sprintf("background session %d (no active console session)", session)
	}
	if session == console {
		return fmt.Sprintf("logged-on desktop session %d", session)
	}
	return fmt.Sprintf("background session %d (active console session is %d)", session, console)
}

// windowsSessionGuidance turns the reported session kind into the action the
// customer can take when the MXC probe fails or the executor is missing.
func windowsSessionGuidance(session string) string {
	switch {
	case strings.HasPrefix(session, "logged-on desktop"):
		return fmt.Sprintf("run this entry from the %s account that will run the services, verify the container can start a process for this user, then re-check; isolation is never downgraded to unprotected execution", session)
	case strings.HasPrefix(session, "background"):
		return fmt.Sprintf("this is a %s: sign in to the Windows desktop with the account that will run the services and re-run this entry there (unattended background sessions are not supported), then re-check; isolation is never downgraded to unprotected execution", session)
	default:
		return "the logon session could not be determined: run this entry from the logged-on desktop account that will run the services, then re-check; isolation is never downgraded to unprotected execution"
	}
}
