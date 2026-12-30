package intake

// Configuration validation and the minimal role tool channel probe for
// standalone initialization (Issue #1026). The probe uses the production
// Intake model launch (modelRunner.invoke): the same managed environment,
// private CLI state, tool transport, argv handling and timeout, with one
// fixed read-only probe tool. It never creates an issue, loads project data
// or speaks to the Server; service credentials stay out of the model
// environment.

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/roleprobe"
)

// ModelToolProbeOptions carries the run-scoped inputs for the Intake probe.
// PathDirs are the verified service PATH directories; Timeout overrides the
// configured model_timeout when positive.
type ModelToolProbeOptions struct {
	PathDirs []string
	Timeout  time.Duration
}

// ProbeModelTool verifies the configured Intake model command through the
// real Intake model launch and tool transport in an isolated temporary
// directory. Success requires a received and successfully executed
// structured probe tool call; the model's final text alone is never proof.
func ProbeModelTool(ctx context.Context, cfg Config, opts ModelToolProbeOptions) roleprobe.Result {
	if len(cfg.Model) == 0 || cfg.Model[0] == "" {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: "configured Intake model command is empty"}
	}
	if err := ValidateModelCommand(cfg.Model); err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize(err.Error())}
	}
	if ctx.Err() != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCancelled, Cause: "run was interrupted before the Intake probe started"}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = time.Duration(cfg.ModelTimeout) * time.Second
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	root, err := os.MkdirTemp("", "clickvibe-init-intake-")
	if err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize("probe directory: " + err.Error())}
	}
	defer os.RemoveAll(root)
	work := filepath.Join(root, "work")
	probeFile, err := roleprobe.Prepare(work)
	if err != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCLI, Cause: roleprobe.Sanitize("probe directory: " + err.Error())}
	}
	probe := roleprobe.New(probeFile)
	runner := &modelRunner{
		argv:             append([]string(nil), cfg.Model...),
		timeout:          timeout,
		pathDirs:         append([]string(nil), opts.PathDirs...),
		restrictReadOnly: true,
		tempRoot:         root,
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err = runner.invoke(probeCtx, "init_role_tool", roleprobe.Prompt("intake"), modeltools.Handler{
		Definitions: probe.Definitions(),
		Call:        probe.Call,
	})
	if ctx.Err() != nil {
		return roleprobe.Result{Failure: roleprobe.FailureCancelled, Cause: "run was interrupted during the Intake probe; valid configuration is kept"}
	}
	if err != nil {
		if probeCtx.Err() == context.DeadlineExceeded {
			return roleprobe.Result{Failure: roleprobe.FailureConnection, Cause: "Intake model tool probe timed out"}
		}
		kind, cause := roleprobe.ClassifyError(cfg.Model, err)
		return roleprobe.Result{Failure: kind, Cause: cause}
	}
	return probe.ResultFromRun(cfg.Model, nil)
}
