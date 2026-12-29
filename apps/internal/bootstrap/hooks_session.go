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
// A session that is neither session 0 nor the active console is NOT claimed
// as background: it can be a remote-desktop or otherwise interactive
// desktop session the console ID alone cannot identify, so its kind is
// reported as unverified, never overclaimed.
func classifyWindowsLogonSession(session uint32, sessionKnown bool, console uint32) string {
	if !sessionKnown {
		return "unknown logon session (process session could not be determined)"
	}
	if session == 0 {
		return "background session 0 (Windows services never run interactive desktops)"
	}
	if console == windowsNoActiveConsoleSession {
		return fmt.Sprintf("session %d of unverified kind (no active console session; could still be an interactive remote-desktop session)", session)
	}
	if session == console {
		return fmt.Sprintf("logged-on desktop session %d", session)
	}
	return fmt.Sprintf("session %d of unverified kind (not the active console session %d; could be a remote-desktop or other interactive desktop)", session, console)
}

// windowsSessionGuidance turns the reported session kind into the action the
// customer can take when the MXC probe fails or the executor is missing.
func windowsSessionGuidance(session string) string {
	switch {
	case strings.HasPrefix(session, "logged-on desktop"):
		return fmt.Sprintf("run this entry from the %s account that will run the services, verify the container can start a process for this user, then re-check; isolation is never downgraded to unprotected execution", session)
	case strings.HasPrefix(session, "background session 0"):
		return fmt.Sprintf("this is a %s: sign in to the Windows desktop with the account that will run the services and re-run this entry there (unattended background sessions are not supported), then re-check; isolation is never downgraded to unprotected execution", session)
	default:
		return fmt.Sprintf("the session kind could not be verified (%s): run this entry from the logged-on desktop account that will run the services — its desktop or an interactive remote-desktop session in the same account — then re-check; isolation is never downgraded to unprotected execution", session)
	}
}
