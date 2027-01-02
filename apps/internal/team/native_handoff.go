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
// live inventory was confirmed; a confirmed result may legitimately
// be empty (no online Runner). When the sink does not support discovery
// or the query fails, nothing is confirmed and the caller keeps its
// previous inventory as cached knowledge, never as absence evidence.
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
		return previous, false
	}
	return current, true
}

// The platform list is an online-platform observation kept for native
// migration — it may come from the job list or a refreshed live result and
// can be legitimately empty — deduplicated and possibly including this
// Runner's own platform, so a platform appearing there is availability
// information, never proof that a second, independent Runner of the same
// platform is online. The text must not push the Lead into a doomed
// same-platform platform-verify against this machine, and it must not
// forbid the call when a live discovery confirms an independent
// same-platform Runner.
func nativeOptions(observed []string) string {
	current := runtime.GOOS + "/" + runtime.GOARCH
	platforms := strings.Join(observed, ", ")
	if platforms == "" {
		platforms = "unknown"
	}
	return "Native execution here: " + current + ". Online-platform observation (kept for native migration; deduplicated; may include this Runner's own platform): " + platforms + ". This observation cannot prove an independent second Runner of the same platform is online: do not start cv_platform_verify for this Runner's own platform from this observation alone, and do not treat the observation as forbidding the call when live discovery confirms an independent same-platform Runner. This is availability information only. Credentials, desktop, VM images and permission remain unproven. Reuse scoped observations and earlier work. A sandbox denial does not establish host absence. Check authorized alternatives before asking. " +
		"Use cv_platform_verify for isolated commands on a matching authorized Runner. If a required check needs a different native Team environment and that environment is available and authorized, save work and use cv_wait with platform and summary. " +
		"When no matching authorized environment is available, record the untested items, post-deployment checks and residual risks. Complete the project test plan's mandatory checks and continue with required checks available on this Runner, in authorized environments and in hosted CI. " +
		"ClickVibe assumes no device acceptance environment by default. If the user explicitly required pre-merge on-device testing and provided a usable environment, treat the missing evidence from that environment as a normal verification gap. " +
		"The Runner sandbox has no GitHub write access: only clickvibe-server updates the current Issue's PR through delivery, so never propose an independent PR or temporary branch and never ask the user for a writable GitHub session. It also cannot nest privileged isolation — Linux bwrap has no host Docker daemon and macOS sandbox-exec cannot nest sandbox-exec — so a check that depends solely on those capabilities is recorded as unexecuted with its hosted-CI or local manual owner and residual risk, never a blocking gap or wait — unless the user explicitly required pre-merge local, manual, or real-device verification, in which case that acceptance gate stays and its missing evidence follows the normal verification-gap rules. The member sandbox never runs containers ad hoc: container-based integration coverage the project declared runs through the formal container checks (the @services entries) in the platform's isolated task containers, outside the member sandbox. Route the checks: a declared formal container check runs through the task's isolated container route, other in-scope work goes through the current Issue's PR and hosted CI when applicable; required manual verification is arranged and reported, resuming when its evidence is supplied; out-of-scope independent work is recommended as a separate Issue. " +
		"Never request general permission to search. Report an unavailable prerequisite separately from a decision. Do not ask to wait, retry or waive required tests. A saved candidate updates a PR only after checks and independent review. Reassess historical findings against the actual issue and changes since the evidence."
}

// nativeWait gates the platform handoff on real inventory evidence.
// platforms is the one effective inventory: the job's cached platforms,
// replaced by the refreshed inventory once a live query has run. confirmed
// reports whether that query actually confirmed a result (including a
// successful empty one). A cached positive entry releases the handoff
// without a fresh query; the Server rechecks the platform at settlement.
func (t *team) nativeWait(ctx context.Context, op operation, platforms []string, confirmed bool) (p.Result, string) {
	plat, valid := p.ParseRunnerPlatform(op.Platform)
	if !valid || plat.String() == runtime.GOOS+"/"+runtime.GOARCH || strings.TrimSpace(op.Summary) == "" {
		return p.Result{}, "Use a different goos/goarch and summarize the required check. Native handoff requires platform discovery. " + nativeOptions(platforms)
	}
	if slices.Contains(platforms, op.Platform) {
		// Cached or live positive inventory releases the handoff; the
		// Server rechecks the platform at settlement.
	} else if confirmed {
		return p.Result{}, "The live Runner inventory was refreshed and does not include " + op.Platform + ": no online Runner can take this handoff, so cv_wait cannot wait for it. Do not call cv_wait for " + op.Platform + " again. Complete the required checks that are verifiable here, in authorized environments and in hosted CI; record the untested items, post-deployment checks and residual risks; and use cv_needs_input once only if the missing " + op.Platform + " environment is a hard user requirement that needs a human decision. " + nativeOptions(platforms)
	} else {
		return p.Result{}, "Platform availability for " + op.Platform + " is unknown: no live Runner inventory has confirmed it and no cached inventory includes it. Do not treat this as absence and do not wait. Continue the current verification on this Runner. " + nativeOptions(platforms)
	}
	if note := t.handoffGate(ctx); note != "" {
		return p.Result{}, note
	}
	reason := p.DiagnosticTail(t.failureCauseText(op.Summary))
	return p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: op.Platform, Reason: reason}}, ""
}
