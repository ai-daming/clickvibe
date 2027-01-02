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
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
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
	if dirs := trustedToolDirsFromContext(ctx); len(dirs) != 0 {
		current, err := procenv.TrustedToolDirs(dirs, dir, writable)
		if err != nil {
			return nil, nil, err
		}
		if !slices.Equal(dirs, current) {
			return nil, nil, fmt.Errorf("trusted tool dirs: sandbox setup: configured directories changed during preparation")
		}
	}
	for i := len(env) - 1; i >= 0; i-- {
		if path, ok := strings.CutPrefix(env[i], "PATH="); ok {
			env = replaceToolPATH(env, procenv.ControlledPath(dir, nil, filepath.SplitList(path)))
			break
		}
	}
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
	// same boundary flow validates; nothing else is derived. They compose
	// with the #1016-derived launch grants on the same fsbox boundary.
	readable = append(readable, toolReadGrants(ctx)...)
	boxed, runArgv, boxedEnv, err := sandboxArgvCommandReadGrantReadOnly(withSandboxTrustedSelection(ctx), argv, dir, writable, readable, env, readOnlyDir)
	if err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	if duplex && isCodexCLI(runArgv) && !(len(boxed) > len(runArgv) && slices.Equal(boxed[len(boxed)-len(runArgv):], runArgv)) {
		return nil, nil, fmt.Errorf("filesystem isolation: Codex App Server must run inside the Runner sandbox")
	}
	managedCodex(boxed, runArgv)
	// Execute the exact file granted on Darwin. Resolving the original
	// symlink again inside the sandbox would require private path access.
	if runtime.GOOS == "darwin" && len(readable) > 0 && len(boxed) > len(runArgv) {
		boxed[len(boxed)-len(runArgv)] = readable[0]
	}
	cmd := newCommand(ctx, boxed, dir, boxedEnv)
	cmd.Env = boxedEnv
	return cmd, func() error { return nil }, nil
}
