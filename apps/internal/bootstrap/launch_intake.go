// Intake launch: starting or recognizing the optional clickvibe-intake.
// This is one responsibility of the launch composition (see launch.go for
// the composition and its rules).
//
// Recognition and its stated limit. A listening address is occupancy,
// never identity: the Intake offers only an unauthenticated health
// endpoint, so an answer to it proves the occupant speaks the Intake
// health shape but not that it is this installation's Intake. The entry
// never starts a second Intake on an occupied address, and an occupant
// that does not answer the health shape at all is an actionable unknown.
package bootstrap

import (
	"context"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
)

// launchIntakeSpec is one Intake launch's verified inputs.
type launchIntakeSpec struct {
	program string
	cfg     intake.Config
	cfgPath string
	root    string
	token   string
}

// ensureIntake starts or recognizes the optional Intake. It returns the
// handoff line stating what was observed — including the unverified-
// identity limit of an occupancy-based recognition — and a non-nil result
// on failure.
func ensureIntake(ctx context.Context, s launchIntakeSpec) (string, *StepResult) {
	listen := s.cfg.Listen
	if listen == "" {
		listen = "127.0.0.1:8788"
	}
	if dialLaunch(ctx, listen) {
		// Occupied: never start a second Intake. The unauthenticated health
		// endpoint is the only existing read/health protocol; use it and
		// state exactly what it does and does not prove.
		if ok, err := probeIntakeHealth(ctx, listen); err != nil {
			return "", &StepResult{Status: StatusFailed,
				Detail:       listen + " is occupied, but the occupant could not be probed: " + err.Error(),
				RecoveryHint: "verify what is listening on " + listen + " before re-running this entry; the entry never starts a second Intake on an occupied address"}
		} else if ok {
			return "Intake already listening at " + listen + " (answers the Intake health endpoint; it offers no authenticated identity probe, so the occupant's identity is unverified)", nil
		}
		return "", &StepResult{Status: StatusFailed,
			Detail:       listen + " is occupied by a service that does not answer the Intake health endpoint; its identity is unknown",
			RecoveryHint: "verify what is listening on " + listen + " before re-running this entry; the entry never starts a second Intake on an occupied address"}
	}
	proc, err := startLaunchService(s.program, []string{"-config", s.cfgPath},
		serviceEnv(credentialGrants{intakeToken: s.token}),
		s.root, filepath.Join(s.root, "logs", "clickvibe-intake.log"))
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "could not start clickvibe-intake: " + err.Error(),
			RecoveryHint: "check the prebuilt program and permissions, then re-run this entry"}
	}
	deadline := time.Now().Add(launchIntakeWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", &StepResult{Status: StatusFailed, Detail: "launch was interrupted while the Intake was starting",
				RecoveryHint: "check <root>/logs/clickvibe-intake.log, then re-run this entry"}
		}
		if proc.exited() {
			return "", &StepResult{Status: StatusFailed,
				Detail:       "clickvibe-intake exited during startup: " + proc.cause(),
				RecoveryHint: "fix the reported cause (typically a CV_INTAKE_TOKEN conflict), then re-run this entry"}
		}
		if dialLaunch(ctx, listen) {
			return "Intake started and listening at " + listen, nil
		}
		time.Sleep(launchPollInterval)
	}
	return "", &StepResult{Status: StatusFailed,
		Detail:       "clickvibe-intake startup outcome unknown after " + launchIntakeWait.String(),
		RecoveryHint: "check " + listen + " and <root>/logs/clickvibe-intake.log before re-running this entry"}
}
