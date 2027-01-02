package team

// Tests for the Lead work-start capability context note (#1064): the
// deterministic bounded rendering, the unknown-first failure paths
// (query failure, old client, old Server), the once-per-run injection
// into the Lead's first prompt through the real Run entry, and the real
// platform-verify entry flowing through the existing cv_wait.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func ctxRunner(id, platform string, logins []p.ModelLoginCapability) p.OnlineRunnerCapabilities {
	cap := &p.RunnerCapabilities{ModelLogins: logins}
	if platform != "" {
		pp, _ := p.ParseRunnerPlatform(platform)
		cap.Platform = &pp
	}
	return p.OnlineRunnerCapabilities{ID: id, Capabilities: cap}
}

// The normal view names the current Runner's own state, the other online
// platforms and the known ready model logins, with sorted deterministic
// enumeration, explicit truncation markers and no Runner IDs anywhere.
func TestCapabilityContextTextCategories(t *testing.T) {
	cur := curPlatform()
	other := "linux/amd64"
	if cur == other {
		other = "darwin/arm64"
	}
	facts := p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		ctxRunner("self", cur, []p.ModelLoginCapability{
			{ID: "zhipu", State: p.CapabilityReady},
			{ID: "openai", State: p.CapabilityUnavailable},
		}),
		ctxRunner("alt-1", other, []p.ModelLoginCapability{{ID: "zhipu", State: p.CapabilityReady}}),
		{ID: "quiet"}, // unreported: unknown, never absence
	}}
	got := capabilityContextText(facts, "self", cur)
	for _, want := range []string{
		"3 online Runner(s) visible",
		"platform " + cur,
		"ready model login(s): zhipu",
		"entry intake: unknown",
		"Other online platform(s): " + other,
		"Model login(s) reported ready elsewhere: zhipu",
		"1 online Runner(s) did not report capabilities (unknown)",
		"never absence",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("note misses %q:\n%s", want, got)
		}
	}
	for _, banned := range []string{"self", "alt-1", "quiet", "probe-failed", "/home/", "token"} {
		if strings.Contains(got, banned) {
			t.Errorf("note leaks %q:\n%s", banned, got)
		}
	}
}

// Enumeration is bounded: past the cap the note truncates with an
// explicit marker instead of listing the whole fleet.
func TestCapabilityContextTextTruncates(t *testing.T) {
	cur := curPlatform()
	logins := make([]p.ModelLoginCapability, 0, capabilityContextMaxIDs+2)
	for i := 0; i < capabilityContextMaxIDs+2; i++ {
		logins = append(logins, p.ModelLoginCapability{ID: fmt.Sprintf("login-%02d", i), State: p.CapabilityReady})
	}
	facts := p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{ctxRunner("self", cur, logins)}}
	got := capabilityContextText(facts, "self", cur)
	if !strings.Contains(got, fmt.Sprintf("… +%d more (truncated)", 2)) {
		t.Errorf("truncation marker missing:\n%s", got)
	}
	if strings.Contains(got, fmt.Sprintf("login-%02d", capabilityContextMaxIDs)) {
		t.Errorf("list exceeded the bound:\n%s", got)
	}
}

// Query failure, malformed view and an older Server all render the fixed
// unknown wording with no diagnostic echo, no IDs and no absence claim.
func TestCapabilityContextUnknownPaths(t *testing.T) {
	tm, _, _ := pvFixture(t)
	sink := &capabilitySink{memSink: &memSink{}, self: "self",
		err: context.DeadlineExceeded}
	tm.sink = sink
	got := tm.capabilityContextNote(t.Context())
	if !strings.Contains(got, "the live capability query failed") || !strings.Contains(got, "unknown") {
		t.Errorf("failure wording wrong: %s", got)
	}
	if strings.Contains(got, "DeadlineExceeded") || strings.Contains(got, "self") {
		t.Errorf("note leaks the diagnostic or IDs: %s", got)
	}
	sink.err = nil
	tm.capabilityContextDone = false       // the once-per-run guard: reset for the next path
	sink.facts = p.OnlineCapabilityFacts{} // Runners=nil: older Server
	if got := tm.capabilityContextNote(t.Context()); !strings.Contains(got, "unknown") || !strings.Contains(got, "never absence") && !strings.Contains(got, "Do not infer") {
		t.Errorf("old-Server wording wrong: %s", got)
	}
}

// A client without the capability interface injects nothing: the note is
// "" and the ordinary lead turn proceeds unchanged.
func TestCapabilityContextWithoutClientInterface(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.sink = &memSink{}
	if got := tm.capabilityContextNote(t.Context()); got != "" {
		t.Fatalf("old client injected a note: %s", got)
	}
}

// The note fires exactly once per run, into the Lead's first prompt,
// through the real Run entry; the second Lead turn sees no second query
// and no duplicated note.
func TestCapabilityContextReachesFirstLeadPromptOnly(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/capctx"
	j.Platforms = []string{curPlatform()}
	sink := &capabilitySink{memSink: &memSink{repo: repo}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			ctxRunner("cur", curPlatform(), []p.ModelLoginCapability{{ID: "zhipu", State: p.CapabilityUnavailable}}),
			ctxRunner("alt", "linux/amd64", []p.ModelLoginCapability{{ID: "zhipu", State: p.CapabilityReady}}),
		}}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_talk","arguments":{"to":"all","message":"status note"}}`,
		`{"name":"cv_talk","arguments":{"to":"all","message":"second status note"}}`,
		`{"name":"cv_wait","arguments":{"capability":{"kind":"model-login","id":"zhipu"},"summary":"needs the zhipu login elsewhere"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	if err != nil || got.Status != "wait" || got.Wait == nil {
		t.Fatalf("run: %v result %+v", err, got)
	}
	// Exactly two live queries: the work-start note plus the final
	// capability wait's own. A per-turn re-injection would push this
	// count higher.
	if sink.queries != 2 {
		t.Fatalf("live queries: %d, want the work-start one plus the wait's own", sink.queries)
	}
	first, ok := leadModelIn(sink.memSink, 1)
	if !ok || !strings.Contains(first, "Online capability context at work start") || !strings.Contains(first, "Model login(s) reported ready elsewhere: zhipu") {
		t.Errorf("first Lead prompt lacks the capability note (len %d):\n%s", len(first), first)
	}
	if strings.Count(first, "Online capability context at work start") != 1 {
		t.Errorf("note duplicated in the first prompt:\n%.400s", first)
	}
	second, ok := leadModelIn(sink.memSink, 2)
	if !ok {
		t.Fatal("no second Lead prompt")
	}
	if strings.Contains(second, "Online capability context at work start") {
		t.Errorf("second Lead prompt repeats the note:\n%.400s", second)
	}
}

// The retired entry/platform-verify empty probe (#1187): the real tool
// path refuses the cv_wait call with a direct instruction to use the
// actual cv_platform_verify tool, and no durable wait is recorded.
func TestCapabilityWaitRealEntryPlatformVerifyRefused(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/capentry"
	cur := curPlatform()
	j.Platforms = []string{cur}
	sink := &capabilitySink{memSink: &memSink{repo: repo}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			ctxRunner("cur", cur, nil),
		}}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{"capability":{"kind":"entry","id":"platform-verify"},"summary":"needs a real platform-verify entry on another Runner"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	if err == nil {
		t.Fatalf("legacy cv_wait must not resolve into a wait, got %+v", got)
	}
	if got.Wait != nil {
		t.Fatalf("durable wait recorded for the retired entry: %+v", got)
	}
	// The real path must abort the idle loop instead of returning a wait;
	// the exact refusal wording is pinned by the direct unit test.
	if !strings.Contains(err.Error(), "cv_wait") {
		t.Errorf("expected the idle-loop abort after repeated refusals, got: %v", err)
	}
}

// The retired entry/platform-verify empty probe (#1187): an old Runner's
// reported readiness is hidden from the Lead context on both sides — this
// Runner and elsewhere — while model login and Intake behavior stay
// unchanged, and the shared matcher reads the old entry as unknown.
func TestCapabilityContextFinalProtocolEntries(t *testing.T) {
	cur := curPlatform()
	entryCap := func(state, reason string) *p.RunnerCapabilities {
		pp, _ := p.ParseRunnerPlatform(cur)
		return &p.RunnerCapabilities{Platform: &pp,
			Entries:     []p.EntryCapability{{ID: "platform-verify", State: state, Reason: reason}},
			ModelLogins: []p.ModelLoginCapability{{ID: "zhipu", State: p.CapabilityReady}},
			Intake:      &p.IntakeCapability{State: p.CapabilityReady}}
	}
	legacy := entryCap(p.CapabilityReady, "")
	legacy.Intake = &p.IntakeCapability{State: p.CapabilityReady}
	facts := p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		{ID: "self", Capabilities: legacy},
		{ID: "alt", Capabilities: entryCap(p.CapabilityReady, "")},
	}}
	got := capabilityContextText(facts, "self", cur)
	if strings.Contains(got, "platform-verify") {
		t.Errorf("old reported platform-verify readiness must stay hidden:\n%s", got)
	}
	if !strings.Contains(got, "ready entry(ies): intake") {
		t.Errorf("Intake ready must still be shown for this Runner:\n%s", got)
	}
	if !strings.Contains(got, "Entry(ies) reported ready elsewhere: intake") {
		t.Errorf("Intake ready elsewhere must still be shown:\n%s", got)
	}
	if !strings.Contains(got, "ready model login(s): zhipu") {
		t.Errorf("model login readiness must stay unchanged:\n%s", got)
	}
	// The shared matcher keeps the retired entry unknown — never ready —
	// while other capabilities keep their explicit reports.
	req := &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "platform-verify"}
	if got := runnerCapabilityState(legacy, req); got != p.CapabilityUnknown {
		t.Errorf("shared matcher: legacy platform-verify %q, want unknown", got)
	}
	if got := runnerCapabilityState(legacy, &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "intake"}); got != p.CapabilityReady {
		t.Errorf("intake must keep its explicit report via the shared matcher: %q", got)
	}
	if got := runnerCapabilityState(legacy, &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "zhipu"}); got != p.CapabilityReady {
		t.Errorf("model login must keep its explicit report via the shared matcher: %q", got)
	}
}

// Intake follows the same verified-fact rule as every other capability:
// an explicit ready folds into the ready-entry lists, an explicit
// unavailable is stated as such, and unreported or probed-unknown stays
// unknown — for this Runner and for the fleet view. The default Runner
// does not observe Intake, so its own state remains unknown unless it
// actually reported one.
func TestCapabilityContextIntakeFollowsVerifiedFacts(t *testing.T) {
	cur := curPlatform()
	intakeCap := func(state string) *p.RunnerCapabilities {
		pp, _ := p.ParseRunnerPlatform(cur)
		cap := &p.RunnerCapabilities{Platform: &pp}
		if state != "" {
			cap.Intake = &p.IntakeCapability{State: state}
		}
		return cap
	}
	// This Runner reports Intake ready; another Runner reports it ready too.
	facts := p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		{ID: "self", Capabilities: intakeCap(p.CapabilityReady)},
		{ID: "alt", Capabilities: intakeCap(p.CapabilityReady)},
	}}
	got := capabilityContextText(facts, "self", cur)
	if !strings.Contains(got, "ready entry(ies): intake") || !strings.Contains(got, "Entry(ies) reported ready elsewhere: intake") {
		t.Errorf("reported ready intake missing from the note:\n%s", got)
	}
	if strings.Contains(got, "entry intake: unknown") {
		t.Errorf("explicit ready intake rendered unknown:\n%s", got)
	}
	// This Runner reports Intake unavailable; another reports unavailable too.
	facts = p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		{ID: "self", Capabilities: intakeCap(p.CapabilityUnavailable)},
		{ID: "alt", Capabilities: intakeCap(p.CapabilityUnavailable)},
	}}
	got = capabilityContextText(facts, "self", cur)
	if !strings.Contains(got, "entry intake: unavailable") || !strings.Contains(got, "Entry intake reported unavailable elsewhere: 1 Runner(s)") {
		t.Errorf("explicit unavailable intake misstated:\n%s", got)
	}
	if strings.Contains(got, "ready elsewhere: intake") {
		t.Errorf("unavailable intake rendered ready:\n%s", got)
	}
	// Unreported stays unknown on both sides — never absence, never a
	// reported unavailable count.
	facts = p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		{ID: "self", Capabilities: intakeCap("")},
		{ID: "alt", Capabilities: intakeCap("")},
	}}
	got = capabilityContextText(facts, "self", cur)
	if !strings.Contains(got, "entry intake: unknown") || strings.Contains(got, "unavailable elsewhere") {
		t.Errorf("unreported intake must stay unknown:\n%s", got)
	}
	// A probed-unknown Intake (the probe ran but could not conclude) stays
	// unknown, on both sides.
	facts = p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		{ID: "self", Capabilities: &p.RunnerCapabilities{Intake: &p.IntakeCapability{State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}}},
		{ID: "alt", Capabilities: &p.RunnerCapabilities{Intake: &p.IntakeCapability{State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported}}},
	}}
	got = capabilityContextText(facts, "self", cur)
	if !strings.Contains(got, "entry intake: unknown") || strings.Contains(got, "unavailable") {
		t.Errorf("probed-unknown intake misstated:\n%s", got)
	}
}
