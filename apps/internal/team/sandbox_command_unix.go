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
	"runtime"
	"slices"
)

func sandboxToolUsable() error { return checkSandboxExecutable(fsboxToolPath) }

// sandboxCommand builds the isolated command for one launch. argv, dir,
// writable and env are final: env is the complete filtered environment of
// this run and is the only environment the command receives. On failure
// nothing has started and no command is returned.
func sandboxCommand(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
	return sandboxCommandReadOnly(ctx, argv, dir, writable, env, duplex, false, false)
}

func sandboxCommandReadOnly(ctx context.Context, argv []string, dir string, writable, env []string, duplex, readOnlyDir, identity bool) (*exec.Cmd, func() error, error) {
	// The explicit read grants (#1016) are derived from the same argv and
	// filtered environment the launch was built from, so the granted
	// program is exactly the program the exec resolves. An unresolvable
	// program refuses the launch before anything starts. Identity
	// configuration grants exist only when the trusted model dispatch says
	// this launch is a native model CLI one; ordinary entries never gain
	// them, whatever their argv or environment carries.
	readable, err := sandboxLaunchReadGrants(argv, dir, env, identity)
	if err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	// The launch's selected managed tools (#1021): their validated release
	// directories or exact host entry files are explicit read grants the
	// same boundary flow validates; nothing else is derived.
	readable = append(readable, toolReadGrants(ctx)...)
	boxed, err := sandboxArgvReadGrants(argv, dir, writable, readable, readOnlyDir)
	if err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	if duplex && isCodexCLI(argv) && !(len(boxed) > len(argv) && slices.Equal(boxed[len(boxed)-len(argv):], argv)) {
		return nil, nil, fmt.Errorf("filesystem isolation: Codex App Server must run inside the Runner sandbox")
	}
	managedCodex(boxed, argv)
	// Execute the exact file granted on Darwin. Resolving the original
	// symlink again inside the sandbox would require private path access.
	if runtime.GOOS == "darwin" && len(readable) > 0 && len(boxed) > len(argv) {
		boxed[len(boxed)-len(argv)] = readable[0]
	}
	cmd := newCommand(ctx, boxed, dir, env)
	cmd.Env = env
	return cmd, func() error { return nil }, nil
}
