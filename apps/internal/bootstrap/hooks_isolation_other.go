//go:build !darwin && !linux && !windows

package bootstrap

import "context"

// On a platform without a shipped isolation probe this build reports the
// component as not implemented: readiness is never claimed and the failure
// is never invented.
func checkIsolation(ctx context.Context, req Request) CheckResult {
	return CheckResult{
		Status:       StatusNotImplemented,
		Detail:       "no isolation probe for " + HostOSArch() + " is implemented in this build; readiness is unknown",
		RecoveryHint: "re-check with a build that includes this platform's isolation probe",
	}
}
