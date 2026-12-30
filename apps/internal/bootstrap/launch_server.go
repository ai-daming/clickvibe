// Server launch: starting or recognizing the prebuilt clickvibe-server and
// confirming its identity before reuse. This is one responsibility of the
// launch composition (see launch.go for the composition and its rules).
//
// Recognition is identity, never occupancy: a running Server is reused only
// after the read-only execution verification endpoint accepts this
// installation's CV_SERVER_TOKEN and the status view already carries the
// imported project. An address whose state is unknown before any start —
// a probe that neither proves a listener nor a free port — stops the
// launch: the entry never starts a second Server writer on an unknown or
// occupied address. A second Server on the same data directory is stopped
// by the Server's own data-dir lock; a second Server on the same project
// repository from another root, data directory or listen address is
// stopped by the Server's own repository ownership lock. Both bounded
// diagnostics surface from the service log.
package bootstrap

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// launchServerSpec is one Server launch's verified inputs.
type launchServerSpec struct {
	program     string
	cfg         servercfg.Config
	cfgPath     string
	root        string
	url         string
	token       string
	adminPW     string
	intakeToken string
	wantIntake  bool
}

// ensureServer starts or recognizes the Server and confirms its identity
// before reuse. It returns nil when the Server is verified serving this
// installation's imported project; a non-nil result is the failure to show.
func ensureServer(ctx context.Context, s launchServerSpec, project string) *StepResult {
	reachable, probeErr := probeHealthz(ctx, s.url)
	if ctx.Err() != nil {
		return &StepResult{Status: StatusFailed, Detail: "launch was interrupted before the Server check",
			RecoveryHint: "re-run this entry; a running Server is recognized, not started twice"}
	}
	if reachable {
		return verifyRunningServer(ctx, s, project)
	}
	if probeErr != nil {
		// Unknown address state: a second writer must never start on an
		// answer that proves neither a listener nor a free port.
		return &StepResult{Status: StatusFailed,
			Detail:       "the Server address state is unknown before any start: " + probeErr.Error(),
			RecoveryHint: "verify what is on " + displayServerAddr(s.url) + " before re-running this entry; the entry never starts a second Server writer on an unknown address"}
	}
	// Nothing answers the health probe and the address is free: start the
	// prebuilt Server detached.
	proc, err := startLaunchService(s.program, []string{"-config", s.cfgPath},
		serviceEnv(credentialGrants{serverToken: s.token, adminPW: s.adminPW, intakeToken: s.intakeToken, feishuSecret: true}),
		s.root, filepath.Join(s.root, "logs", "clickvibe-server.log"))
	if err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "could not start clickvibe-server: " + err.Error(),
			RecoveryHint: "check the prebuilt program and permissions, then re-run this entry"}
	}
	deadline := time.Now().Add(launchStartWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return &StepResult{Status: StatusFailed, Detail: "launch was interrupted while the Server was starting",
				RecoveryHint: "check <root>/logs/clickvibe-server.log, then re-run this entry; a running instance is recognized"}
		}
		if proc.exited() {
			return &StepResult{Status: StatusFailed,
				Detail:       "clickvibe-server exited during startup: " + proc.cause(),
				RecoveryHint: "fix the reported cause, then re-run this entry"}
		}
		if ok, _ := probeHealthz(ctx, s.url); ok {
			return verifyRunningServer(ctx, s, project)
		}
		time.Sleep(launchPollInterval)
	}
	// Unknown outcome: the process may still be coming up. Never claim
	// ready, never start a second one; the next run recognizes whichever
	// instance exists.
	return &StepResult{Status: StatusFailed,
		Detail:       "clickvibe-server startup outcome unknown after " + launchStartWait.String() + " (process " + proc.describe() + ")",
		RecoveryHint: "check the current state of " + displayServerAddr(s.url) + " and <root>/logs/clickvibe-server.log before re-running this entry"}
}

// verifyRunningServer confirms a running instance's identity before reuse:
// the read-only verification endpoint must accept this installation's
// token, and the status view must already carry the imported project.
func verifyRunningServer(ctx context.Context, s launchServerSpec, project string) *StepResult {
	if _, err := node.VerifyServer(ctx, s.url, s.token); err != nil {
		return &StepResult{Status: StatusFailed, Detail: serverIdentityFailure(err, s.url),
			RecoveryHint: "verify what is running on " + displayServerAddr(s.url) + " before re-running this entry; the entry never starts a second Server writer on an occupied address"}
	}
	cred := makeLaunchStatusCredential(&s.cfg, s.adminPW)
	view, err := fetchLaunchStatus(ctx, s.url, cred)
	if err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "the running Server verified its identity but its status view is unreadable: " + err.Error(),
			RecoveryHint: "check the console login settings and the running instance, then re-run this entry"}
	}
	if s.wantIntake && !view.intakePresent() {
		return &StepResult{Status: StatusFailed,
			Detail:       "the running Server predates the selected Intake endpoint and does not forward to it",
			RecoveryHint: "stop the running Server and re-run this entry so it starts with the Intake endpoint"}
	}
	if !view.hasProject(project) {
		return &StepResult{Status: StatusFailed,
			Detail:       "the running Server predates the imported project and does not serve it",
			RecoveryHint: "stop the running Server and re-run this entry so it loads server.json with the imported project"}
	}
	return nil
}

// serverIdentityFailure reduces a verification error to a bounded,
// credential-free cause. Never starting a second writer is unconditional:
// even an unauthorized or unverifiable answer means the address is
// occupied.
func serverIdentityFailure(err error, serverURL string) string {
	switch {
	case err == nil:
		return ""
	case node.ErrVerifyUnauthorized.Error() == err.Error() || isUnauthorizedVerify(err):
		return "an instance is answering on " + displayServerAddr(serverURL) + " but rejects this installation's CV_SERVER_TOKEN (possible Server from another installation)"
	case isUnsupportedVerify(err):
		return "an instance is answering on " + displayServerAddr(serverURL) + " but offers no read-only identity probe (older build); its identity is unverified"
	case isInterruptedVerify(err):
		return "the running-Server identity check was interrupted before an answer"
	default:
		return "the running-Server identity check did not complete: " + err.Error()
	}
}

func isUnauthorizedVerify(err error) bool {
	return err != nil && strings.Contains(err.Error(), node.ErrVerifyUnauthorized.Error())
}
func isUnsupportedVerify(err error) bool {
	return err != nil && strings.Contains(err.Error(), node.ErrVerifyUnsupported.Error())
}
func isInterruptedVerify(err error) bool {
	return err != nil && strings.Contains(err.Error(), node.ErrVerifyInterrupted.Error())
}

// displayServerAddr renders a safe scheme://host form of the configured
// Server address (no path, no credentials).
func displayServerAddr(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return raw
}
