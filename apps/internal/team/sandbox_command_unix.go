//go:build darwin || linux

package team

// Unix isolated command construction: the platform sandboxArgv prefix, the
// Codex App Server duplex check and the managed-Codex rewrite stay exactly
// as the shared model launch derived them, and the command runs with the
// caller's final filtered environment verbatim. The sandbox prefix execs
// the command in place, so the outer Start already proves the inner start
// and the wait is a no-op. No ambient environment is appended here: env is
// authoritative, so host credentials outside it never reach the command.

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
)

// sandboxCommand builds the isolated command for one launch. argv, dir,
// writable and env are final: env is the complete filtered environment of
// this run and is the only environment the command receives. On failure
// nothing has started and no command is returned.
func sandboxCommand(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
	return sandboxCommandReadOnly(ctx, argv, dir, writable, env, duplex, false)
}

func sandboxCommandReadOnly(ctx context.Context, argv []string, dir string, writable, env []string, duplex, readOnlyDir bool) (*exec.Cmd, func() error, error) {
	boxed, runArgv, boxedEnv, err := sandboxArgvCommandReadOnly(withSandboxTrustedSelection(ctx), argv, dir, writable, env, readOnlyDir)
	if err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	if duplex && isCodexCLI(runArgv) && !(len(boxed) > len(runArgv) && slices.Equal(boxed[len(boxed)-len(runArgv):], runArgv)) {
		return nil, nil, fmt.Errorf("filesystem isolation: Codex App Server must run inside the Runner sandbox")
	}
	managedCodex(boxed, runArgv)
	cmd := newCommand(ctx, boxed, dir, boxedEnv)
	cmd.Env = boxedEnv
	return cmd, func() error { return nil }, nil
}
