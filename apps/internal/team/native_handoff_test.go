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

// #1163: the platform list shown to the Lead is an online-platform
// observation kept for native migration, fed both by the job list and by
// refreshed live results (including a valid empty result). The prompt must
// describe it generically as deduplicated and possibly including this
// Runner's own platform, must deny that it proves an independent
// same-platform Runner is online, must not push a same-platform
// platform-verify from it alone, and must not forbid the call when live
// discovery confirms an independent same-platform Runner.
func TestNativeOptionsSnapshotCannotProveIndependentRunner(t *testing.T) {
	for _, platforms := range [][]string{nil, {}, {runtime.GOOS + "/" + runtime.GOARCH}} {
		got := nativeOptions(platforms)
		for _, want := range []string{
			"Online-platform observation",
			"kept for native migration",
			"deduplicated; may include this Runner's own platform",
			"cannot prove an independent second Runner of the same platform is online",
			"do not start cv_platform_verify for this Runner's own platform from this observation alone",
			"do not treat the observation as forbidding the call when live discovery confirms an independent same-platform Runner",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("nativeOptions(%v) missing %q: %s", platforms, want, got)
			}
		}
		for _, banned := range []string{"Claim-time", "includes this Runner's own platform", "snapshot"} {
			if strings.Contains(got, banned) {
				t.Errorf("nativeOptions(%v) must not say %q: %s", platforms, banned, got)
			}
		}
	}
}
// later cv_wait in the same run: the refreshed inventory and its confirmation
// are the one effective inventory, so the second handoff is judged from the
// same evidence without another live query (#1128).
func TestEnvironmentRecheckCarriesOutcomeToNativeWait(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/recheck-carry"
	j.Platforms = []string{runtime.GOOS + "/" + runtime.GOARCH}
	j.PriorPR.ID = "47"
	target := "windows/amd64"
	if runtime.GOOS == "windows" {
		target = "darwin/arm64"
	}
	// The live inventory excludes the handoff target; the third prompt (after
	// the needs_input recheck note and the rejected cv_wait) must already show
	// the confirmed absence, and the handoff must be rejected with no second
	// live query.
	sink := &inventorySink{memSink: &memSink{repo: repo}, target: j.Platforms[0]}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 3 ]; then grep -q 'does not include `+target+`' "$d.in-$n.md" || exit 75; fi`, []string{
		`{"name":"cv_needs_input","arguments":{"summary":"move acceptance?"}}`,
		`{"name":"cv_wait","arguments":{"platform":"` + target + `","summary":"requires authorized desktop"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"the ` + target + ` environment is missing; how should the untested items be handled?"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	// The run ends when the follow-up question is posted: reaching the ask at
	// all proves the carry-over cv_wait was rejected (the run never settled a
	// handoff) and the rejection note reached the next prompt (the scripted
	// grep at n=3 would otherwise fail the model call).
	assertAsked(t, sink.memSink, got, err, "the "+target+" environment is missing; how should the untested items be handled?")
	if sink.reads != 1 {
		t.Fatalf("live inventory reads: %d", sink.reads)
	}
	if got.Status != "" || got.Wait != nil {
		t.Fatalf("carry-over cv_wait must be rejected without a wait result: %+v", got)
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
	platforms := []string{runtime.GOOS + "/" + runtime.GOARCH}
	got, note := tm.nativeWait(t.Context(), op, platforms, true)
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
	// Unknown inventory: the live query never ran or failed, and neither the
	// cached nor the refreshed inventory includes the target.
	got, note = tm.nativeWait(t.Context(), op, nil, false)
	if got.Status != "" || got.Wait != nil {
		t.Fatalf("unknown inventory must be rejected, got %+v", got)
	}
	if !strings.Contains(note, "is unknown") || strings.Contains(note, "does not include "+target) {
		t.Errorf("unknown-inventory note conflates absence with unknown availability: %s", note)
	}
	if strings.Contains(note, "the next cv_wait") {
		t.Errorf("unknown-inventory note must not promise another query: %s", note)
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

// failingInventorySink reports a live discovery failure: the refresh
// outcome is unknown, not absence.
type failingInventorySink struct {
	*memSink
	reads int
}

func (s *failingInventorySink) RunnerPlatforms(context.Context) ([]string, error) {
	s.reads++
	return nil, context.DeadlineExceeded
}

// Through the production Run entry: a failed live refresh rejects the
// platform handoff as unknown availability (never as absence), while a
// cached positive inventory releases the handoff without any discovery
// query at all, because the Server rechecks the platform at settlement.
func TestEnvironmentRecheckUnknownAndCachedPositive(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	target := "linux/amd64"
	if runtime.GOOS == "linux" {
		target = "darwin/arm64"
	}
	// Failed discovery: the note says availability is unknown.
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/unknown"
	j.Platforms = []string{runtime.GOOS + "/" + runtime.GOARCH}
	j.PriorPR.ID = "39"
	sink := &failingInventorySink{memSink: &memSink{repo: repo}}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 2 ]; then grep -q 'Platform availability for `+target+` is unknown' "$d.in-2.md" || exit 75; if grep -q 'does not include' "$d.in-2.md"; then exit 75; fi; fi`, []string{
		`{"name":"cv_wait","arguments":{"platform":"` + target + `","summary":"requires authorized desktop"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"availability could not be confirmed; how should the untested items be handled?"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	assertAsked(t, sink.memSink, got, err, "availability could not be confirmed; how should the untested items be handled?")
	if sink.reads != 1 || got.Status != "" || got.Wait != nil {
		t.Fatalf("failed discovery: reads %d, result %+v %v", sink.reads, got, err)
	}

	// Cached positive inventory: no query runs and the handoff releases.
	j2 := baseJob(repo)
	j2.Base = headSHA(t, repo)
	j2.Branch = "clickvibe/cached"
	j2.Platforms = []string{target}
	j2.PriorPR.ID = "39"
	sink2 := &failingInventorySink{memSink: &memSink{repo: repo}}
	// A distinct model name keeps the invocation counter separate: reusing
	// "lead" would resume at turn 3 of the first script and never emit the
	// cv_wait call.
	lead2 := fakeModelIn(t, bin, "lead-cached", "", []string{
		`{"name":"cv_wait","arguments":{"platform":"` + target + `","summary":"native model login"}}`})
	got2, err := Run(t.Context(), j2, p.Models{Lead: lead2, TimeoutSeconds: 15}, dir, sink2)
	if err != nil || got2.Status != "wait" || got2.Wait == nil || got2.Wait.Platform != target || sink2.reads != 0 || sink2.hasEvent("asked", "") {
		t.Fatalf("cached positive: result %+v %v reads %d", got2, err, sink2.reads)
	}
}

func TestEnvironmentRecheckRetainsHumanDecision(t *testing.T) {
	// teamBehaviorFixture yields the existing sandbox stand-in when nested
	// sandbox-exec is denied; parallelFixture alone would make the scripted
	// model fail with "sandbox_apply: Operation not permitted".
	repo, bin, dir := teamBehaviorFixture(t)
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
