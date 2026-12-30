// Runner launch: starting or recognizing the local clickvibe-runner and
// verifying its online association with the Server through the Server's
// own status view. This is one responsibility of the launch composition
// (see launch.go for the composition and its rules).
package bootstrap

import (
	"context"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	"path/filepath"
)

// launchRunnerSpec is one Runner launch's verified inputs.
type launchRunnerSpec struct {
	program     string
	cfgPath     string
	root        string
	token       string
	statusAdmin launchStatusCredential
}

// ensureRunner starts or recognizes the local Runner and verifies its
// online association with the Server through the Server's own status view
// (matched by the stable RunnerID). Any capability the Runner explicitly
// reports unavailable is carried in the returned handoff line instead of
// being read as ready.
func ensureRunner(ctx context.Context, s launchRunnerSpec) (string, *StepResult) {
	cfg, err := node.LoadConfig(s.cfgPath)
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "runner.json is missing or invalid for the selected Runner",
			RecoveryHint: "fix runner.json, then re-run this entry"}
	}
	if problem := node.ServerURLProblem(cfg.Server); problem != "" {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "runner.json server address is unusable",
			RecoveryHint: "fix the server address in runner.json, then re-run this entry"}
	}
	runnerID := node.RunnerID(cfg.Runtime)
	view, err := fetchLaunchStatus(ctx, cfg.Server, s.statusAdmin)
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "the Server status view is unreadable, so the Runner association cannot be checked: " + err.Error(),
			RecoveryHint: "check the Server first, then re-run this entry"}
	}
	if r := view.runnerByID(runnerID); r != nil && r.Online {
		return runnerHandoffLine(r, true), nil
	}
	proc, err := startLaunchService(s.program, []string{"-config", s.cfgPath},
		serviceEnv(credentialGrants{serverToken: s.token}),
		s.root, filepath.Join(s.root, "logs", "clickvibe-runner.log"))
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "could not start clickvibe-runner: " + err.Error(),
			RecoveryHint: "check the prebuilt program and permissions, then re-run this entry"}
	}
	deadline := time.Now().Add(launchRunnerWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", &StepResult{Status: StatusFailed, Detail: "launch was interrupted while the Runner was starting",
				RecoveryHint: "check <root>/logs/clickvibe-runner.log, then re-run this entry; a running Runner is recognized"}
		}
		if proc.exited() {
			return "", &StepResult{Status: StatusFailed,
				Detail:       "clickvibe-runner exited during startup: " + proc.cause(),
				RecoveryHint: "fix the reported cause (typically a CV_SERVER_TOKEN mismatch with the Server), then re-run this entry"}
		}
		if view, err := fetchLaunchStatus(ctx, cfg.Server, s.statusAdmin); err == nil {
			if r := view.runnerByID(runnerID); r != nil && r.Online {
				return runnerHandoffLine(r, false), nil
			}
		}
		time.Sleep(launchPollInterval)
	}
	if proc.exited() {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "clickvibe-runner exited: " + proc.cause(),
			RecoveryHint: "fix the reported cause, then re-run this entry"}
	}
	return "", &StepResult{Status: StatusFailed,
		Detail:       "the Runner process is alive but has not appeared online in the Server status view within " + launchRunnerWait.String(),
		RecoveryHint: "check that runner.json's server address and CV_SERVER_TOKEN match the running Server, then re-run this entry"}
}

// runnerHandoffLine is the customer-facing Runner connection fact, with any
// explicitly observed unavailable capability stated, never absorbed into
// ready.
func runnerHandoffLine(r *launchRunnerView, reused bool) string {
	verb := "started"
	if reused {
		verb = "already running"
	}
	line := "Runner " + verb + " and online"
	if note := r.unavailableNote(); note != "" {
		line += "; " + note
	}
	return line
}
