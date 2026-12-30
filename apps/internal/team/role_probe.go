package team

// Minimal role tool channel verification for standalone initialization
// (Issue #1026). It reuses the production launch primitives — role command
// resolution, private CLI state provisioning, the allowlisted/controlled
// process environment, read-only argv narrowing, the MCP tool transport and
// the platform sandbox — without creating a Team, a job, a Worktree or any
// repository write. Nothing here claims a project permission or a full
// production tool set: a successful result proves that the configured role
// command reached the real tool endpoint and executed the single read-only
// probe tool.

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/roleprobe"
)

// RoleToolProbeOptions carries the run-scoped inputs of one role probe.
// PathDirs are the verified service PATH directories (model CLI and runtime
// resolved by the initialization entry); Timeout bounds the single model
// call (zero keeps the Team role timeout).
type RoleToolProbeOptions struct {
	PathDirs []string
	Timeout  time.Duration
}

// ResolveRoleCommands resolves the actual configured command of every role
// through the same bindRoles path a real Team start uses, including
// specialist bindings, skill loading and role tool-allowlist validation.
// Callers get a fresh copy per role; no Team instance is created.
func ResolveRoleCommands(models protocol.Models) (map[string][]string, error) {
	binds, err := bindRoles(models, map[string][]skill{})
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(bindingRoles))
	for _, role := range bindingRoles {
		if b := binds[role]; b != nil {
			out[role] = append([]string(nil), b.argv...)
		}
	}
	return out, nil
}

// ReadOnlyModelArgv returns the production read-only narrowing of one model
// argv (read-only built-in tools and native sandbox policy, unknown wrappers
// unchanged). It is shared with the Intake role probe.
func ReadOnlyModelArgv(argv []string) []string { return readOnlyBoardArgv(argv) }

// ProbeRoleTool verifies one configured role entry with one real model call
// in a controlled temporary directory. The working directory is read-only
// to the sandbox, the private CLI state and managed HOME/TMPDIR live beside
// it, and service management credentials never enter the managed environment.
func ProbeRoleTool(ctx context.Context, role string, argv []string, opts RoleToolProbeOptions) roleprobe.Result {
	if len(argv) == 0 || argv[0] == "" {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: "configured role command is empty"}
	}
	if ctx.Err() != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCancelled, Cause: "run was interrupted before the role probe started"}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defTimeout
	}
	root, err := os.MkdirTemp("", "clickvibe-init-role-")
	if err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize("probe directory: " + err.Error())}
	}
	defer os.RemoveAll(root)
	work := filepath.Join(root, "work")
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, "tmp")
	art := filepath.Join(root, "artifacts")
	probeFile, err := roleprobe.Prepare(work)
	if err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize("probe directory: " + err.Error())}
	}
	if err := os.MkdirAll(art, 0o700); err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize("probe artifacts: " + err.Error())}
	}
	managed, err := procenv.Prepare(home, tmp)
	if err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize(err.Error())}
	}
	env := append([]string(nil), managed...)
	env = append(env, "CV_ARTIFACT_DIR="+art)
	baseEnv := procBaseEnvWith(opts.PathDirs)

	probe := roleprobe.New(probeFile)
	restricted := readOnlyBoardArgv(argv)
	ep, err := (modeltools.Handler{Definitions: probe.Definitions(), Call: probe.Call}).Start(root, restricted)
	if err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureTool, Cause: roleprobe.Sanitize("tool endpoint: " + err.Error())}
	}
	defer ep.Close()
	clean, _ := sanitizeSessionlessArgs(ep.Args)
	key, state, loginNote, err := privateCLI(root, clean)
	if err != nil {
		kind, cause := roleprobe.ClassifyError(clean, fmt.Errorf("CLI state: %w", err))
		return roleprobe.Result{Failure: kind, Cause: cause}
	}
	if state != "" {
		env = append(env, key+"="+state)
	}
	args := writableArgv(isolatedMemberArgs(clean), env)
	if state != "" && nativeCLIFor(args) == nativeCLIPi {
		args = piMemberSessionArgs(args, filepath.Join(state, "sessions"), "")
	}
	launchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	launchCtx = withToolReadGrants(launchCtx, nil, ep.ReadFile)
	_, runErr := runModelIsolatedModeWithBase(launchCtx, baseEnv, args, clean, work, roleprobe.Prompt(role), env, ep.Env, io.Discard, nil, nil, nil, nil, true)
	if ctx.Err() != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCancelled, Cause: "run was interrupted during the role probe; valid configuration is kept"}
	}
	if runErr != nil && launchCtx.Err() == context.DeadlineExceeded {
		return roleprobe.Result{Failure: roleprobe.FailureConnection, Cause: fmt.Sprintf("model tool probe timed out after %s", timeout)}
	}
	res := probe.ResultFromRun(clean, runErr)
	if !res.OK && res.Failure == roleprobe.FailureLogin && loginNote != "" {
		res.Cause = roleprobe.Sanitize(res.Cause + "; " + loginNote)
	}
	return res
}
