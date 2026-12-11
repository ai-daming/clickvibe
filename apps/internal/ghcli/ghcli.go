// Package ghcli provides the shared GitHub CLI process construction layer
// for ClickVibe: a single wrapper that binds an exec command to a context,
// a fixed child environment and a bounded WaitDelay. It deliberately does
// nothing else — no retry, no classification, no capture — so each call
// site keeps its own validation, redaction and single-shot semantics.
package ghcli

import (
	"context"
	"os/exec"
	"time"
)

// Command builds one executable invocation bound to ctx with the given
// environment and WaitDelay (the wait for I/O pipes after cancellation).
// It wraps exec.CommandContext only: exec errors and context semantics are
// preserved untouched, and the caller owns everything else (Dir, Stdin,
// Stdout/Stderr capture, run, classification, retries).
func Command(ctx context.Context, executable string, env []string, waitDelay time.Duration, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = env
	cmd.WaitDelay = waitDelay
	return cmd
}
