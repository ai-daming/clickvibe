package node

// Issue #1064: the entry/platform-verify capability. The observation is a
// bounded, harmless, side-effect-free no-op command run through the exact
// native verification execution path the Runner uses for acceptance checks
// (runVerifyCommand: shared execprep preparation, verified managed
// environment, filesystem sandbox) — no issue claim, no hosted fetch, no
// receipt assertion, no model call and no dependency install (the probe's
// isolated scratch workspace declares no requirements and carries no
// lockfile, so preparation resolves nothing and the restore planner plans
// nothing).
//
// What ran, precisely: an isolated command launch (e.g. `sh -c "exit 0"` on
// Unix, `cmd /d /c exit 0` on Windows) in a fresh throwaway scratch
// directory under the same launcher, environment preparation and sandbox
// wrapper as a real verification command, with a hard per-probe bound and
// the result discarded. Unsupported or inconclusive probes — sandbox
// unavailable, preparation refused, bound exceeded — stay unknown with the
// fixed probe-failed reason, never a false ready.

import (
	"context"
	"os"
	"runtime"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// verifyEntryProbeBound bounds one probe command end to end,
	// preparation included. It stays far below the heartbeat cadence.
	verifyEntryProbeBound = 5 * time.Second
	// verifyEntryProbeTTL memoizes one positive or negative conclusion so
	// the heartbeat loop never launches a probe process every beat.
	verifyEntryProbeTTL = time.Minute
)

// probeVerifyEntryNoopArgv is the harmless built-in per platform.
func probeVerifyEntryNoopArgv() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/d", "/c", "exit 0"}
	}
	return []string{"sh", "-c", "exit 0"}
}

// probeVerifyEntryState runs the no-op once through the real verification
// path and maps the receipt outcome onto the capability contract: a passed
// execution is a confirmed ready; a failed execution (the command ran and
// refused) is a confirmed unavailable with no reason; anything that never
// started or could not conclude is unknown with probe-failed.
func probeVerifyEntryState(ctx context.Context) (state, reason string) {
	failed := func() (string, string) {
		return p.CapabilityUnknown, p.CapabilityReasonProbeFailed
	}
	scratch, err := os.MkdirTemp("", "cv-capprobe-")
	if err != nil {
		return failed()
	}
	defer os.RemoveAll(scratch)
	env, toolPath, err := verifyAttemptEnv(scratch, scratch)
	if err != nil {
		return failed()
	}
	res := runVerifyCommand(ctx, scratch, scratch, env, toolPath,
		p.PlatformVerifyCommand{Name: "capability-probe", Argv: probeVerifyEntryNoopArgv()},
		nil, verifyEntryProbeBound)
	switch res.Outcome {
	case p.PlatformVerifyPassed:
		return p.CapabilityReady, ""
	case p.PlatformVerifyFailed:
		// Confirmed unavailability is allowed an empty reason by contract.
		return p.CapabilityUnavailable, ""
	default: // untested or unknown outcome: inconclusive, never a guess
		return failed()
	}
}

// verifyEntryCapability returns the memoized platform-verify entry
// observation. The memo is bounded by the TTL and written only under the
// mutex; a failed or expired memo is simply re-probed by the next caller.
func (c *Client) verifyEntryCapability(ctx context.Context) p.EntryCapability {
	c.capProbeMu.Lock()
	defer c.capProbeMu.Unlock()
	if c.capProbeAt.IsZero() || time.Since(c.capProbeAt) >= verifyEntryProbeTTL {
		c.capProbeState, c.capProbeReason = probeVerifyEntryState(ctx)
		c.capProbeAt = time.Now()
	}
	return p.EntryCapability{ID: "platform-verify", State: c.capProbeState, Reason: c.capProbeReason}
}
