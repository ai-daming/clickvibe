//go:build !windows

package team

import (
	"context"
	"fmt"
)

// privateGitOverrides pin the private clone's safety semantics on every
// invocation: hooks, fsmonitor and signing stay off regardless of the
// member's own configuration — each as a per-command override, never a
// change to the user's global Git configuration. These are exactly the
// original three parameters, in the original order.
var privateGitOverrides = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "commit.gpgsign=false",
}

// checkoutPrivateCopy keeps the original checkout command, parameters and
// order: git's own checkout semantics already represent the tree exactly
// here, so no override is added and no probe runs.
func checkoutPrivateCopy(ctx context.Context, wt, at string) error {
	if _, err := runCmd(ctx, []string{"git", "-C", wt, "checkout", "--detach", at}, wt, ""); err != nil {
		return fmt.Errorf("detach checkout: %v", err)
	}
	return nil
}

// verifyPrivateCheckout is a no-op where git's own checkout already
// materializes the commit exactly; no extra command or probe runs.
func verifyPrivateCheckout(ctx context.Context, wt string) error {
	return nil
}
