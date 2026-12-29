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
	return "Native execution here: " + current + ". Observed online Runner platforms: " + platforms + ". This is availability information only. Credentials, desktop, VM images and permission remain unproven. Reuse scoped observations and earlier work. A sandbox denial does not establish host absence. Check authorized alternatives before asking. Use cv_platform_verify for isolated commands. For a check requiring a different native Team environment (such as its configured model login), save work and use cv_wait with platform and summary. If discovery confirms the required platform is missing, use the same wait for a bounded automatic retry. Never request general permission to search. Report an unavailable prerequisite separately from a decision. Do not ask to wait, retry or waive required tests. A saved candidate updates a PR only after checks and independent review. Reassess historical findings against the actual issue and changes since the evidence."
}

func (t *team) nativeWait(ctx context.Context, op operation, platforms []string, refreshed bool) (p.Result, string) {
	plat, valid := p.ParseRunnerPlatform(op.Platform)
	// Only a positive inventory refresh distinguishes a missing target from
	// an old server without the native wait protocol.
	available := slices.Contains(platforms, op.Platform)
	if !valid || len(platforms) == 0 || (!available && !refreshed) || plat.String() == runtime.GOOS+"/"+runtime.GOARCH || strings.TrimSpace(op.Summary) == "" {
		return p.Result{}, "Use a different goos/goarch and summarize the required check. Native handoff requires platform discovery. " + nativeOptions(platforms)
	}
	if note := t.handoffGate(ctx); note != "" {
		return p.Result{}, note
	}
	reason := p.DiagnosticTail(t.failureCauseText(op.Summary))
	return p.Result{Status: "wait", Summary: reason, Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: op.Platform, Reason: reason}}, ""
}
