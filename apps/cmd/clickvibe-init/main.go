// clickvibe-init is the standalone initialization entry for a blank machine
// (Issues #1023, #1026). It runs from the prebuilt artifact, before any
// service, project or compilation is available: no arguments, it uses the
// current directory as the install root, recognizes an earlier run there,
// records only the customer's choices, checks and prepares the components
// those choices require, then prepares or recognizes the local service
// configuration, verifies repository access or the existing Server
// connection, and verifies the selected role tools after explicit
// confirmation of any billable model call. After everything is verified
// ready, a new installation with a local Server imports its first repository
// only on explicit confirmation and starts or recognizes the selected
// services; it never changes the ambient PATH, global Git or shell
// configuration, grants a system privilege, or installs an unattended
// background service.
//
// Usage:
//
//	clickvibe-init            interactive entry (current directory is the default root)
//	clickvibe-init -version   print the build version
//
// Re-run the same entry from the install root to re-check or resume; an
// interrupted run keeps its recorded choices and already valid configuration
// and re-verifies every step from the filesystem.
//
// On Windows the entry is launched from an open terminal (PowerShell or
// Command Prompt: clickvibe-init.exe), not by double-clicking the file: the
// interactive prompts, the check report and the recovery hints must stay
// visible while they are answered and after the run ends.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
)

func main() {
	if buildinfo.PrintVersion(os.Args[1:], os.Stdout) {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, bootstrap.EntryHooks())
	stop()
	os.Exit(code)
}

// Exit codes. Every non-zero outcome names its condition and the re-run
// entry so a closed console or an interruption is never a dead end.
const (
	ExitReady       = 0 // every required component verified ready
	ExitError       = 1 // an error stopped the entry (reported on stderr; re-run to resume)
	ExitUsage       = 2 // unexpected arguments
	ExitInterrupted = 3 // the customer exited or the run was cancelled (re-run to resume)
	ExitNeedsAction = 4 // a component needs an action, or a verified tool directory cannot be placed on the service PATH (see its recovery hint)
	ExitUnknown     = 5 // one or more checks are not implemented in this build (readiness unknown)
)

// run is the testable entry with the default authorization and post-ready
// compositions.
func run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, hooks bootstrap.Hooks) int {
	return runWithAuth(ctx, args, in, out, errOut, hooks, bootstrap.EntryAuthorization(), bootstrap.EntryPostReady())
}

// runWithAuth is the testable entry with explicit authorization and post-ready
// hooks.
func runWithAuth(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, hooks bootstrap.Hooks, auth bootstrap.Authorization, postReady bootstrap.PostReadyEntries) int {
	switch {
	case len(args) == 0:
	case len(args) == 1 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help"):
		fmt.Fprintf(out, "usage: %s\n"+
			"Run without arguments from the install directory (press Enter to accept the current directory).\n"+
			"It checks and optionally prepares required components, then prepares or recognizes server.json/runner.json/intake.json, verifies repository read/pull or the existing Server connection and authorization scope, and verifies the selected role tools through their real tool channel.\n"+
			"Write permission is never probed and stays unknown. No service is started before its configuration, access and required authorization are verified; no global Git or shell configuration is changed, and billable model calls run only after their purpose and cost source are shown and you explicitly confirm them; when configuration or identity cannot be verified, paid role checks are skipped. A new server.json with zero projects is prepared, and nothing starts its Server until the first repository import is confirmed.\n"+
			"After everything is verified ready, a new installation with a local Server imports its first repository using the repository the authorization step just verified (previewing the target branch, adoption labels, history scope and check suggestions, adopted only on your explicit confirmation), registers it once, then starts or recognizes the selected services, showing the project, the Runner connection, the console URL and the session limits. Re-running with the recorded choices after the import recognizes the existing project, re-verifies configuration and repository access live, and recovers or restarts the service with the original configuration without another import confirmation or renewed billable role probes (a fresh first import still verifies the selected role tools). Services stay in the current login session (logging out, signing out on Windows, or a machine restart stops them); no unattended background service is installed, and re-running after a restart reuses the same configuration to start them again. Joining an existing Server ends after the Runner connection and role values; it imports nothing and starts no service here. The first-repository import and service launch described above apply to a new installation that includes the local Server.\n"+
			"Exit codes: 0 ready, 1 runtime error, 2 usage error, 3 interrupted (re-run to resume), 4 action required, 5 readiness unknown (unimplemented step).\n", bootstrap.EntryName())
		return ExitReady
	default:
		fmt.Fprintf(errOut, "%s: unexpected arguments %q; run without arguments (or -version)\n", bootstrap.EntryName(), args)
		return ExitUsage
	}
	flow := &bootstrap.Flow{Term: bootstrap.NewTerminal(in, out), Hooks: hooks, Auth: auth, PostReady: postReady}
	results, err := flow.Run(ctx)
	if err != nil {
		if errors.Is(err, bootstrap.ErrCancelled) || ctx.Err() != nil {
			fmt.Fprintln(errOut, "Exited before the run completed. Recorded choices are kept; re-run this entry from the same directory to resume.")
			return ExitInterrupted
		}
		fmt.Fprintln(errOut, bootstrap.EntryName()+":", err)
		return ExitError
	}
	if ctx.Err() != nil && bootstrap.Summarize(results) != bootstrap.RecoveryReady {
		// A signal during the checks is an exit, not a component failure: the
		// cancelled probes must not be reported as components needing action.
		// A run that finished verified-ready before the signal still exits ready;
		// re-running is always idempotent.
		fmt.Fprintln(errOut, "Exited before the run completed. Recorded choices are kept; re-run this entry from the same directory to resume.")
		return ExitInterrupted
	}
	switch bootstrap.Summarize(results) {
	case bootstrap.RecoveryReady:
		if rejected := bootstrap.StartupPathRejections(results); len(rejected) > 0 {
			fmt.Fprintf(errOut, "%s: startup commands are withheld: %s's verified directory cannot be placed on the service PATH (see the note in the report); fix the named directory's location, then re-run this entry to re-check\n", bootstrap.EntryName(), rejected[0].Component)
			return ExitNeedsAction
		}
		switch bootstrap.SummarizeAuth(flow.AuthResults) {
		case bootstrap.RecoveryNeedsAction:
			return ExitNeedsAction
		case bootstrap.RecoveryIncomplete:
			return ExitUnknown
		}
		if postState := bootstrap.SummarizePostReady(flow.PostReadyResults); postState != bootstrap.RecoveryReady {
			if postState == bootstrap.RecoveryNeedsAction {
				return ExitNeedsAction
			}
			return ExitUnknown
		}
		return ExitReady
	case bootstrap.RecoveryNeedsAction:
		return ExitNeedsAction
	default:
		return ExitUnknown
	}
}
