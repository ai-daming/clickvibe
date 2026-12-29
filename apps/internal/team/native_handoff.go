package team

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (t *team) refreshPlatforms(ctx context.Context, previous []string) []string {
	source, ok := t.sink.(interface {
		RunnerPlatforms(context.Context) ([]string, error)
	})
	if !ok {
		return previous
	}
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := source.RunnerPlatforms(read)
	if err != nil {
		t.note("lead", "Live platform discovery failed. Availability is unknown. Do not infer that no authorized environment exists.")
		return nil
	}
	return current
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

func (t *team) nativeWait(ctx context.Context, op operation, platforms []string, refreshed bool) (p.Result, string) {
	plat, valid := p.ParseRunnerPlatform(op.Platform)
	// Only a positive inventory refresh distinguishes a missing target from
	// an old server without the native wait protocol.
	available := slices.Contains(platforms, op.Platform)
	if !valid || len(platforms) == 0 || (!available && !refreshed) || plat.String() == runtime.GOOS+"/"+runtime.GOARCH || strings.TrimSpace(op.Summary) == "" {
		return p.Result{}, "Use a different goos/goarch and summarize the required check. Native handoff requires platform discovery. " + nativeOptions(platforms)
	}
	head, base := t.platformVerifyCandidate()
	t.mu.Lock()
	candidate := t.base
	active := t.active != 0
	for id := range t.res {
		if r := t.resultLocked(id); r != nil && len(r.commits) > 0 && !r.adopted {
			active = true
		}
	}
	wt := t.members["lead"].wt
	t.mu.Unlock()
	if active {
		return p.Result{}, "Finish or integrate pending work before handing off."
	}
	if wt != "" {
		sha, dirty, _, _ := t.checkVersionSnapshot(ctx, wt)
		if sha != candidate || dirty == nil || *dirty {
			return p.Result{}, "The Lead checkout must be clean and match the integrated candidate before handing off."
		}
	}
	// Queuing a save updates pvHead before upload. Only confirmed progress
	// can travel to a different machine.
	if candidate != t.job.Base && candidate != t.job.Head && candidate != t.progressInitial.ResumeHead() {
		if t.platformVerify == nil || head != candidate {
			return p.Result{}, "Integrate and save the candidate before handing off."
		}
		wait, cancel := context.WithTimeout(ctx, platformVerifyBindWait)
		defer cancel()
		binding, err := t.platformVerify.PlatformVerifyBinding(wait, t.job, head, base)
		if err != nil || binding.Head != head || binding.Base != base {
			return p.Result{}, "The Server has not confirmed this candidate. Keep this session and verify the upload."
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != 0 || leadInboxPending(t.inbox["lead"]) || t.base != candidate {
		return p.Result{}, "Finish active work, process pending messages and confirm the integrated candidate is saved before handoff."
	}
	reason := p.DiagnosticTail(t.failureCauseText(op.Summary))
	return p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: op.Platform, Reason: reason}}, ""
}
