package team

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestNativeOptionsMissingPlatformGuidance(t *testing.T) {
	for _, platforms := range [][]string{nil, {runtime.GOOS + "/" + runtime.GOARCH}} {
		got := nativeOptions(platforms)
		for _, want := range []string{
			"When no matching authorized environment is available",
			"untested items, post-deployment checks and residual risks",
			"continue with required checks available on this Runner, in authorized environments and in hosted CI",
			"explicitly required pre-merge on-device testing and provided a usable environment",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("nativeOptions(%v) missing %q: %s", platforms, want, got)
			}
		}
		if strings.Contains(got, "automatic retry") {
			t.Errorf("nativeOptions(%v) still directs automatic retry: %s", platforms, got)
		}
	}
}

func TestEnvironmentRecheck(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/recheck"
	target := "linux/amd64"
	if runtime.GOOS == "linux" {
		target = "darwin/arm64"
	}
	j.Platforms = []string{"windows/386"}
	j.PriorPR.ID = "47"
	sink := &inventorySink{memSink: &memSink{repo: repo}, target: target}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 2 ]; then grep -q 'Native execution' "$d.in-$n.md" || exit 75; fi`, []string{
		`{"name":"cv_needs_input","arguments":{"summary":"move acceptance?"}}`,
		`{"name":"cv_wait","arguments":{"platform":"` + target + `","summary":"native model login"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	if err != nil || got.Status != "wait" || got.Wait == nil || got.Wait.Platform != target || sink.reads != 1 || sink.hasEvent("asked", "") {
		t.Fatalf("result %+v %v", got, err)
	}
}

// nativeWait rejects both a target confirmed missing after a live refresh
// and an unconfirmed (failed or never-run) inventory query, each with its own
// guidance, and never returns a platform wait for either (#1128).
func TestNativeWaitRejectsMissingAndUnknownInventory(t *testing.T) {
	tm, _, _ := pvFixture(t)
	target := "linux/amd64"
	if runtime.GOOS == "linux" {
		target = "darwin/arm64"
	}
	tm.base = tm.pvHead
	op := operation{Platform: target, Summary: "test login " + tm.job.Claim}
	// Confirmed missing: a successful live refresh that excludes the target.
	known := []string{runtime.GOOS + "/" + runtime.GOARCH}
	got, note := tm.nativeWait(t.Context(), op, known, true)
	if got.Status != "" || got.Wait != nil {
		t.Fatalf("missing target must be rejected, got %+v", got)
	}
	for _, want := range []string{
		"does not include " + target,
		"Do not call cv_wait for " + target + " again",
		"cv_needs_input once",
		"untested items, post-deployment checks and residual risks",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("missing-target note lacks %q: %s", want, note)
		}
	}
	if strings.Contains(note, "is unknown") {
		t.Errorf("missing-target note must not claim unknown availability: %s", note)
	}
	// Unknown inventory: the live query never ran or failed.
	got, note = tm.nativeWait(t.Context(), op, nil, false)
	if got.Status != "" || got.Wait != nil {
		t.Fatalf("unknown inventory must be rejected, got %+v", got)
	}
	if !strings.Contains(note, "is unknown") || strings.Contains(note, "does not include "+target) {
		t.Errorf("unknown-inventory note conflates absence with unknown availability: %s", note)
	}
}

func TestNativeHandoffPreservesWork(t *testing.T) {
	tm, _, fake := pvFixture(t)
	target := "linux/amd64"
	if runtime.GOOS == "linux" {
		target = "darwin/arm64"
	}
	tm.job.Platforms = []string{target}
	tm.base = tm.pvHead
	op := operation{Platform: target, Summary: "test login " + tm.job.Claim}
	check := func(want bool) {
		t.Helper()
		got, note := tm.nativeWait(t.Context(), op, tm.job.Platforms, false)
		if strings.Contains(got.Summary, tm.job.Claim) {
			t.Fatal("claim in handoff")
		}
		if (got.Status == "wait") != want || (note == "") != want {
			t.Fatalf("want transfer %v, got %+v %q", want, got, note)
		}
	}
	fake.bindErr = context.DeadlineExceeded
	check(false)
	fake.bindErr = nil
	tm.active = 1
	check(false)
	tm.active = 0
	tm.res = map[string]*workResult{"w": {commits: []string{"pending"}}}
	check(false)
	tm.res = nil
	check(true)
	op.Platform = "unknown/unknown"
	check(false)
}

type inventorySink struct {
	*memSink
	target string
	reads  int
}

func (s *inventorySink) RunnerPlatforms(context.Context) ([]string, error) {
	s.reads++
	return []string{s.target}, nil
}

// A platform absent from the refreshed live inventory must be rejected with
// explicit guidance instead of a platform wait result (#1128): the run must
// not fall back to idling on the original platform waiting for a handoff no
// online Runner can take.
func TestEnvironmentRecheckNoMatchingRunner(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/absent"
	j.Platforms = []string{runtime.GOOS + "/" + runtime.GOARCH}
	j.PriorPR.ID = "37"
	sink := &inventorySink{memSink: &memSink{repo: repo}, target: j.Platforms[0]}
	target := "windows/amd64"
	if runtime.GOOS == "windows" {
		target = "darwin/arm64"
	}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 2 ]; then grep -q 'does not include `+target+`' "$d.in-2.md" || exit 75; fi`, []string{
		`{"name":"cv_wait","arguments":{"platform":"` + target + `","summary":"requires authorized desktop"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"the required ` + target + ` host is missing; how should the untested items be handled?"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	assertAsked(t, sink.memSink, got, err, "the required "+target+" host is missing; how should the untested items be handled?")
	if sink.reads != 1 {
		t.Fatalf("live inventory reads: %d", sink.reads)
	}
	if got.Status != "" || got.Wait != nil {
		t.Fatalf("rejected handoff must not deliver a wait: %+v", got)
	}
}

func TestEnvironmentRecheckRetainsHumanDecision(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/permission"
	j.Platforms = []string{"linux/amd64"}
	j.PriorPR.ID = "37"
	sink := &inventorySink{memSink: &memSink{repo: repo}, target: "linux/amd64"}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"need environment?"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"approve paid capacity?"}}`})
	_, err := Run(t.Context(), j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	assertAsked(t, sink.memSink, p.Result{}, err, "approve paid capacity?")
	if sink.reads != 1 || len(sink.comments) != 1 {
		t.Fatal("duplicate escalation")
	}
}
