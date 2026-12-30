package team

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// refreshPlatforms runs one live discovery query. It reports whether the
// live inventory was confirmed; a confirmed result may legitimately be
// empty (no online Runner). When the sink does not support discovery or the
// query fails, nothing is confirmed and the caller must not treat the
// platform list as absence evidence.
func (t *team) refreshPlatforms(ctx context.Context, previous []string) ([]string, bool) {
	source, ok := t.sink.(interface {
		RunnerPlatforms(context.Context) ([]string, error)
	})
	if !ok {
		return previous, false
	}
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := source.RunnerPlatforms(read)
	if err != nil {
		t.note("lead", "Live platform discovery failed. Availability is unknown. Do not infer that no authorized environment exists.")
		return nil, false
	}
	return current, true
}

func nativeOptions(observed []string) string {
	current := runtime.GOOS + "/" + runtime.GOARCH
	platforms := strings.Join(observed, ", ")
	if platforms == "" {
		platforms = "unknown"
	}
	return "Native execution here: " + current + ". Observed online Runner platforms: " + platforms + ". This is availability information only. Credentials, desktop, VM images and permission remain unproven. Reuse scoped observations and earlier work. A sandbox denial does not establish host absence. Check authorized alternatives before asking. " +
		"Use cv_platform_verify for isolated commands on a matching authorized Runner. If a required check needs a different native Team environment and that environment is available and authorized, save work and use cv_wait with platform and summary. " +
		"When no matching authorized environment is available, record the untested items, post-deployment checks and residual risks. Complete the project test plan's mandatory checks and continue with required checks available on this Runner, in authorized environments and in hosted CI. " +
		"ClickVibe assumes no device acceptance environment by default. If the user explicitly required pre-merge on-device testing and provided a usable environment, treat the missing evidence from that environment as a normal verification gap. " +
		"Never request general permission to search. Report an unavailable prerequisite separately from a decision. Do not ask to wait, retry or waive required tests. A saved candidate updates a PR only after checks and independent review. Reassess historical findings against the actual issue and changes since the evidence."
}

// nativeWait gates the platform handoff on real inventory evidence. known
// is the cached positive inventory (the job's platforms); live is the
// refreshed inventory with refreshed reporting whether that query actually
// confirmed a result (including a successful empty one). A cached positive
// entry releases the handoff without a fresh query; the Server rechecks the
// platform at settlement.
func (t *team) nativeWait(ctx context.Context, op operation, known, live []string, refreshed bool) (p.Result, string) {
	plat, valid := p.ParseRunnerPlatform(op.Platform)
	if !valid || plat.String() == runtime.GOOS+"/"+runtime.GOARCH || strings.TrimSpace(op.Summary) == "" {
		return p.Result{}, "Use a different goos/goarch and summarize the required check. Native handoff requires platform discovery. " + nativeOptions(known)
	}
	// A cached or live confirmed inventory entry releases the handoff (the
	// Server rechecks the platform at settlement). Anything else — a target
	// absent after a confirmed refresh, or an inventory that was never
	// confirmed — is rejected with guidance instead of a wait result,
	// so the run never spins on the original platform waiting for a handoff
	// that no online Runner can take (#1128).
	if slices.Contains(known, op.Platform) || (refreshed && slices.Contains(live, op.Platform)) {
		// Cached or live positive inventory releases the handoff.
	} else if refreshed {
		return p.Result{}, "The live Runner inventory was refreshed and does not include " + op.Platform + ": no online Runner can take this handoff, so cv_wait cannot wait for it. Do not call cv_wait for " + op.Platform + " again. Complete the required checks that are verifiable here, in authorized environments and in hosted CI; record the untested items, post-deployment checks and residual risks; and use cv_needs_input once only if the missing " + op.Platform + " environment is a hard user requirement that needs a human decision. " + nativeOptions(live)
	} else {
		return p.Result{}, "Platform availability for " + op.Platform + " is unknown: no live Runner inventory has confirmed it and no cached inventory includes it. Do not treat this as absence and do not wait. Continue the current verification on this Runner. " + nativeOptions(known)
	}
	if note := t.handoffGate(ctx); note != "" {
		return p.Result{}, note
	}
	reason := p.DiagnosticTail(t.failureCauseText(op.Summary))
	return p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: op.Platform, Reason: reason}}, ""
}
