// clickvibe-init is the standalone initialization entry for a blank machine
// (Issue #1023). It runs from the prebuilt artifact, before any service,
// project or compilation is available: no arguments, it uses the current
// directory as the install root, recognizes an earlier run there, records
// only the customer's choices and reports the live state of the components
// those choices require. It never starts a service, authenticates anyone,
// changes the ambient PATH or grants a system privilege.
//
// Usage:
//
//	clickvibe-init            interactive entry (current directory is the default root)
//	clickvibe-init -version   print the build version
//
// Re-run the same entry from the install root to re-check or resume; an
// interrupted run keeps its recorded choices and re-verifies every component
// from the filesystem.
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

// run is the testable entry with the default authorization composition.
func run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, hooks bootstrap.Hooks) int {
	return runWithAuth(ctx, args, in, out, errOut, hooks, bootstrap.EntryAuthorization())
}

// runWithAuth is the testable entry with explicit authorization hooks.
func runWithAuth(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, hooks bootstrap.Hooks, auth bootstrap.Authorization) int {
	switch {
	case len(args) == 0:
	case len(args) == 1 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help"):
		fmt.Fprintf(out, "usage: %s\nNo arguments are needed: run it from the install directory, or press Enter to accept the current directory.\n", bootstrap.EntryName())
		return ExitReady
	default:
		fmt.Fprintf(errOut, "%s: unexpected arguments %q; run without arguments (or -version)\n", bootstrap.EntryName(), args)
		return ExitUsage
	}
	flow := &bootstrap.Flow{Term: bootstrap.NewTerminal(in, out), Hooks: hooks, Auth: auth}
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
		return ExitReady
	case bootstrap.RecoveryNeedsAction:
		return ExitNeedsAction
	default:
		return ExitUnknown
	}
}
