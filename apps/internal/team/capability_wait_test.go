package team

// The capability-targeted cv_wait (#1064): the ordinary platform wait with
// one optional capability requirement, whose reason carries the live
// online capability view. Every diagnosable conclusion — a matching
// Runner, an explicit network-wide absence, an unknown view, a failed
// query, an older client — returns the wait itself and never spins the
// idle loop; only unmet handoff preconditions refuse with a note.

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// capabilitySink is the fake Sink extension standing in for the Runner
// client's claim-scoped POST exec/runner-capabilities interface.
type capabilitySink struct {
	*memSink
	facts   p.OnlineCapabilityFacts
	err     error
	queries int
	self    string
}

func (s *capabilitySink) RunnerCapabilities(context.Context) (p.OnlineCapabilityFacts, error) {
	s.queries++
	return s.facts, s.err
}

func (s *capabilitySink) CurrentRunnerID() string { return s.self }

func loginRunner(id, provider, state, reason string) p.OnlineRunnerCapabilities {
	return p.OnlineRunnerCapabilities{ID: id, Capabilities: &p.RunnerCapabilities{
		ModelLogins: []p.ModelLoginCapability{{ID: provider, State: state, Reason: reason}}}}
}

// loginRunnerOn is loginRunner with an explicitly reported platform: the
// shape the Server's online view carries once the effective claim platform
// is passed through with the capability block.
func loginRunnerOn(id, provider, state, reason, platform string) p.OnlineRunnerCapabilities {
	r := loginRunner(id, provider, state, reason)
	pp, _ := p.ParseRunnerPlatform(platform)
	r.Capabilities.Platform = &pp
	return r
}

func curPlatform() string { return runtime.GOOS + "/" + runtime.GOARCH }

func capabilityOperation(kind, id string) operation {
	return operation{Summary: "requires the " + id + " model login",
		Capability: &p.CapabilityRequirement{Kind: kind, ID: id}}
}

// A capability wait without an explicit platform stays platform-open:
// WaitFailure.Platform stays empty so the Server can flow to a capable
// Runner on any platform that passes the normal gates.
func TestCapabilityWaitFlowsToReadySamePlatformRunner(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	cur := curPlatform()
	tm.job.Platforms = []string{cur}
	sink := &capabilitySink{memSink: &memSink{}, self: "rqself",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("rqself", "zhipu", p.CapabilityUnavailable, ""),
			loginRunner("rqalt", "zhipu", p.CapabilityReady, ""),
			{ID: "rqother"}, // capabilities unreported: unknown, but the match stands
		}}}
	tm.sink = sink
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if note != "" {
		t.Fatalf("refused: %s", note)
	}
	if got.Status != "wait" || got.Wait == nil {
		t.Fatalf("want wait, got %+v", got)
	}
	if got.Wait.Stage != p.WaitStagePlatform || got.Wait.Platform != "" {
		t.Fatalf("want platform-open wait, got %+v", got.Wait)
	}
	if got.Wait.Capability == nil || got.Wait.Capability.Kind != p.CapabilityKindModelLogin || got.Wait.Capability.ID != "zhipu" {
		t.Fatalf("capability requirement lost: %+v", got.Wait.Capability)
	}
	if !strings.Contains(got.Wait.Reason, "1 online Runner(s) currently report this capability ready") || !strings.Contains(got.Wait.Reason, "ready") {
		t.Fatalf("reason does not report the measured ready Runner: %q", got.Wait.Reason)
	}
	if strings.Contains(got.Wait.Reason, "rq") {
		t.Fatalf("ready Runner IDs leaked into the public reason: %q", got.Wait.Reason)
	}
	if sink.queries != 1 {
		t.Fatalf("queries: %d", sink.queries)
	}
	if strings.Contains(got.Summary, "pvclaim01") {
		t.Fatal("claim leaked into wait reason")
	}
}

// With an explicit platform, a ready Runner online on another platform is
// reported as currently online but excluded by the filter — never as a
// confirmed absence.
func TestCapabilityWaitPlatformNarrowingReportsOnlineElsewhere(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	other := "linux/amd64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		other = "darwin/arm64"
	}
	far := loginRunner("rqfar", "zhipu", p.CapabilityReady, "")
	plat, _ := p.ParseRunnerPlatform(other)
	far.Capabilities.Platform = &plat
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "rqself",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{far}}}
	op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
	op.Platform = curPlatform()
	got, note := tm.capabilityWait(t.Context(), op)
	if note != "" || got.Wait == nil {
		t.Fatalf("got %+v note %q", got, note)
	}
	if got.Wait.Platform != curPlatform() {
		t.Fatalf("explicit platform lost: %+v", got.Wait)
	}
	if !strings.Contains(got.Wait.Reason, "other platforms") || strings.Contains(got.Wait.Reason, "cannot resolve") {
		t.Fatalf("narrowed filter misreported as absence: %q", got.Wait.Reason)
	}
	// The same facts without the narrowing are a measured match.
	op.Platform = ""
	got, _ = tm.capabilityWait(t.Context(), op)
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "1 online Runner(s) currently report this capability ready") || strings.Contains(got.Wait.Reason, "rqfar") {
		t.Fatalf("platform-open match missed the ready Runner or leaked its ID: %q", got.Wait.Reason)
	}
}

// A verified absence is scoped by an explicit platform narrowing; only the
// unqualified wait may state the fleet-wide gap, and only when the caller's
// own Runner is also known unavailable.
func TestCapabilityWaitVerifiedAbsenceScoping(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "rqself",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunnerOn("rqself", "zhipu", p.CapabilityUnavailable, "", curPlatform()),
			loginRunnerOn("rqone", "zhipu", p.CapabilityUnavailable, "", curPlatform()),
		}}}
	op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
	op.Platform = curPlatform()
	got, _ := tm.capabilityWait(t.Context(), op)
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, curPlatform()) || strings.Contains(got.Wait.Reason, "whole network") || strings.Contains(got.Wait.Reason, "including this one") {
		t.Fatalf("narrowed absence misstated: %q", got.Wait.Reason)
	}
	if !strings.Contains(got.Wait.Reason, "all 2 known Runner(s)") {
		t.Fatalf("narrowed absence does not count the current Runner: %q", got.Wait.Reason)
	}
	op.Platform = ""
	got, _ = tm.capabilityWait(t.Context(), op)
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "all 2 online Runner(s) (including this one) report this capability unavailable") || !strings.Contains(got.Wait.Reason, "reassignment cannot resolve") {
		t.Fatalf("unqualified confirmed absence misstated: %q", got.Wait.Reason)
	}
	// A verified empty online list does not include the caller's own
	// Runner, so its state is unknown and whole-fleet absence cannot be
	// claimed.
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur", facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{}}}
	got, _ = tm.capabilityWait(t.Context(), op)
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") || strings.Contains(got.Wait.Reason, "cannot resolve") || strings.Contains(got.Wait.Reason, "no Runner is currently online") {
		t.Fatalf("empty view without the current Runner misstated: %q", got.Wait.Reason)
	}
}

// With an explicit platform filter, only a Runner whose platform is known
// to match informs the target platform's conclusion. A ready Runner whose
// platform was never reported is unknown — never counted as satisfying
// the filter — and another platform's unavailable state is excluded from
// the target platform's absence judgment instead of being merged into it.
func TestCapabilityWaitPlatformFilterKeepsUnknownPlatformAndOtherPlatformsOutOfTarget(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	target := curPlatform()
	other := "linux/amd64"
	if target == other {
		other = "darwin/arm64"
	}
	t.Run("unreported platform is not counted as matching the filter", func(t *testing.T) {
		tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
			facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", target),
				loginRunner("noplat", "zhipu", p.CapabilityReady, ""), // platform unreported
			}}}
		op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
		op.Platform = target
		got, _ := tm.capabilityWait(t.Context(), op)
		if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") {
			t.Fatalf("unreported-platform ready Runner counted as matching the filter: %+v", got.Wait)
		}
		if strings.Contains(got.Wait.Reason, "cannot resolve") || strings.Contains(got.Wait.Reason, "currently report this capability ready") {
			t.Fatalf("unreported platform misstated: %q", got.Wait.Reason)
		}
	})
	t.Run("another platform's unavailable state stays out of the target judgment", func(t *testing.T) {
		tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
			facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", target),
				loginRunnerOn("elsewhere", "zhipu", p.CapabilityUnavailable, "", other),
			}}}
		op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
		op.Platform = target
		got, _ := tm.capabilityWait(t.Context(), op)
		if got.Wait == nil || !strings.Contains(got.Wait.Reason, "all 1 known Runner(s)") || !strings.Contains(got.Wait.Reason, target) {
			t.Fatalf("other-platform unavailability merged into the target absence: %q", got.Wait.Reason)
		}
		if strings.Contains(got.Wait.Reason, "all 2") {
			t.Fatalf("other-platform Runner counted into the filtered absence: %q", got.Wait.Reason)
		}
	})
	t.Run("unknown-platform unavailable keeps the conclusion unknown", func(t *testing.T) {
		tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
			facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", target),
				loginRunnerOn("known", "zhipu", p.CapabilityUnavailable, "", target),
				loginRunner("noplat", "zhipu", p.CapabilityUnavailable, ""), // platform unknown
			}}}
		op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
		op.Platform = target
		got, _ := tm.capabilityWait(t.Context(), op)
		if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") || !strings.Contains(got.Wait.Reason, "2 report unavailable, 1 unknown") {
			t.Fatalf("platform-unknown unavailability treated as target absence: %q", got.Wait.Reason)
		}
		if strings.Contains(got.Wait.Reason, "cannot resolve") {
			t.Fatalf("platform-unknown Runner allowed a scoped absence claim: %q", got.Wait.Reason)
		}
	})
	t.Run("this Runner's unavailability on another platform stays unknown", func(t *testing.T) {
		tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
			facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", curPlatform()),
			}}}
		op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
		op.Platform = other
		got, _ := tm.capabilityWait(t.Context(), op)
		if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") || strings.Contains(got.Wait.Reason, "cannot resolve") {
			t.Fatalf("own other-platform unavailability merged into the filtered absence: %q", got.Wait.Reason)
		}
	})
}

// An unqualified no-match with any unknown status says only that no
// *verified* matching Runner is online — never a fleet-wide absence.
func TestCapabilityWaitUnqualifiedNoMatchStaysUnverified(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("a", "zhipu", p.CapabilityUnavailable, ""),
			{ID: "old"},
		}}}
	got, _ := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") {
		t.Fatalf("no-verified wording missing: %q", got.Wait.Reason)
	}
	if strings.Contains(got.Wait.Reason, "cannot resolve") || strings.Contains(got.Wait.Reason, "whole network") {
		t.Fatalf("unknown status let the reason claim absence: %q", got.Wait.Reason)
	}
}

// Only an explicit unavailable from every online Runner — including the
// caller's own — may state a network-wide absence, and even then the result
// is the wait itself, so the run releases with the named gap instead of
// spinning the idle loop.
func TestCapabilityWaitStatesVerifiedNetworkWideAbsence(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	sink := &capabilitySink{memSink: &memSink{}, self: "rqself",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("rqself", "zhipu", p.CapabilityUnavailable, ""),
			loginRunner("rqone", "zhipu", p.CapabilityUnavailable, ""),
			loginRunner("rqtwo", "zhipu", p.CapabilityUnavailable, ""),
		}}}
	tm.sink = sink
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if note != "" || got.Status != "wait" || got.Wait == nil {
		t.Fatalf("got %+v, note %q", got, note)
	}
	if !strings.Contains(got.Wait.Reason, "all 3 online Runner(s) (including this one) report this capability unavailable") || !strings.Contains(got.Wait.Reason, "cannot resolve") {
		t.Fatalf("reason does not state the verified absence: %q", got.Wait.Reason)
	}
	if strings.Contains(got.Wait.Reason, "rq") {
		t.Fatalf("Runner IDs leaked into the public reason: %q", got.Wait.Reason)
	}
}

// A query failure keeps its bounded diagnostic, claims no absence and
// still returns the wait: the run never falls into the 3× idle abort.
func TestCapabilityWaitQueryFailureStaysUnknown(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	sink := &capabilitySink{memSink: &memSink{}, err: errors.New("HTTP 503 upstream unavailable: secret-token=abc123")}
	tm.sink = sink
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if note != "" || got.Status != "wait" || got.Wait == nil {
		t.Fatalf("got %+v, note %q", got, note)
	}
	if !strings.Contains(got.Wait.Reason, "unknown") {
		t.Fatalf("reason does not keep the unknown conclusion: %q", got.Wait.Reason)
	}
	if strings.Contains(got.Wait.Reason, "secret-token") {
		t.Fatal("raw error text leaked into the wait reason")
	}
	if strings.Contains(got.Wait.Reason, "network-wide absence") {
		t.Fatal("failed query claimed network-wide absence")
	}
}

// An older Runner client without the interface keeps the ordinary wait
// behavior and reports the view as unknown — never absence.
func TestCapabilityWaitWithoutClientInterfaceStaysUnknown(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &memSink{}
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindEntry, "intake"))
	if note != "" || got.Status != "wait" || got.Wait == nil {
		t.Fatalf("got %+v, note %q", got, note)
	}
	if !strings.Contains(got.Wait.Reason, "unknown") || strings.Contains(got.Wait.Reason, "report this capability unavailable") {
		t.Fatalf("reason misstates the old-client view: %q", got.Wait.Reason)
	}
	if got.Wait.Capability == nil || got.Wait.Capability.Kind != p.CapabilityKindEntry || got.Wait.Capability.ID != "intake" {
		t.Fatalf("entry requirement lost: %+v", got.Wait.Capability)
	}
}

// An older Server answers with a nil Runners list: unknown, and the two
// nil vs empty states are never conflated.
func TestCapabilityWaitOldServerAndView(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	old := &capabilitySink{memSink: &memSink{}} // Runners nil
	tm.sink = old
	got, _ := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "older Server") {
		t.Fatalf("old-server view misread: %+v", got.Wait)
	}
	empty := &capabilitySink{memSink: &memSink{}, self: "cur", facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{}}}
	tm.sink = empty
	got, _ = tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") || strings.Contains(got.Wait.Reason, "older Server") || strings.Contains(got.Wait.Reason, "cannot resolve") {
		t.Fatalf("empty view misread: %+v", got.Wait)
	}
}

// Malformed view content reads as unknown, never as absence.
func TestCapabilityWaitMalformedViewStaysUnknown(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}, facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		loginRunner("a", "bad id!", p.CapabilityReady, ""),
	}}}
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if note != "" || got.Wait == nil || !strings.Contains(got.Wait.Reason, "malformed") {
		t.Fatalf("got %+v note %q", got, note)
	}
}

// Mixed known-absent and unknown runners may not claim absence.
func TestCapabilityWaitUnknownRunnerBlocksAbsenceClaim(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}, facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		loginRunner("a", "zhipu", p.CapabilityUnavailable, ""),
		{ID: "old"}, // older Runner: capability unknown
	}}}
	got, _ := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if got.Wait == nil || strings.Contains(got.Wait.Reason, "cannot resolve") {
		t.Fatalf("unknown runner let the reason claim absence: %q", got.Wait.Reason)
	}
}

// The caller's own Runner is never a handoff target. When it already
// reports the required capability ready for an unqualified requirement,
// the wait refuses with a concrete reply to use this Runner (or narrow to
// another platform) instead of recording a false no-fleet-match wait.
func TestCapabilityWaitCurrentRunnerReadyRefusesUnqualifiedWait(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("cur", "zhipu", p.CapabilityReady, ""),
			loginRunner("a", "zhipu", p.CapabilityUnavailable, ""),
		}}}
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if note == "" || !strings.Contains(note, "use this Runner") || !strings.Contains(note, "additional platform") {
		t.Fatalf("current-runner readiness did not give a concrete reply: result %+v note %q", got, note)
	}
	if got.Status != "" || got.Wait != nil {
		t.Fatalf("refusal recorded a wait: %+v", got)
	}
	// The same refusal applies when an explicit filter names this Runner's
	// own platform.
	op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
	op.Platform = curPlatform()
	if _, note := tm.capabilityWait(t.Context(), op); note == "" || !strings.Contains(note, "use this Runner") {
		t.Fatalf("current-platform filter did not refuse: %q", note)
	}
}

// Under an explicit filter that excludes this Runner's platform, its own
// readiness is reported with the other-platform view rather than as a
// handoff target or as a verified absence.
func TestCapabilityWaitCurrentRunnerReadyOnOtherPlatform(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	other := "linux/amd64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		other = "darwin/arm64"
	}
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "rqself",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("rqself", "zhipu", p.CapabilityReady, ""),
		}}}
	op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
	op.Platform = other
	got, note := tm.capabilityWait(t.Context(), op)
	if note != "" || got.Wait == nil {
		t.Fatalf("got %+v note %q", got, note)
	}
	if !strings.Contains(got.Wait.Reason, "other platforms") || strings.Contains(got.Wait.Reason, "cannot resolve") || strings.Contains(got.Wait.Reason, "rqself") {
		t.Fatalf("current runner's other-platform readiness misstated: %q", got.Wait.Reason)
	}
}

// The current Runner is part of the fleet-wide absence judgment: when its
// state is unknown (unreported or missing from the view) it prevents
// claiming whole-fleet absence.
func TestCapabilityWaitCurrentRunnerUnknownBlocksAbsence(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("a", "zhipu", p.CapabilityUnavailable, ""),
			{ID: "cur"}, // current Runner reports no capability block: unknown
		}}}
	got, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if note != "" || got.Wait == nil {
		t.Fatalf("got %+v note %q", got, note)
	}
	if !strings.Contains(got.Wait.Reason, "no verified matching Runner") || !strings.Contains(got.Wait.Reason, "1 unknown") || strings.Contains(got.Wait.Reason, "cannot resolve") {
		t.Fatalf("unknown current Runner allowed an absence claim: %q", got.Wait.Reason)
	}
	// Missing from the view altogether is equally unknown.
	tm.sink = &capabilitySink{memSink: &memSink{}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("a", "zhipu", p.CapabilityUnavailable, ""),
		}}}
	got, _ = tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu"))
	if got.Wait == nil || !strings.Contains(got.Wait.Reason, "no verified matching Runner") || !strings.Contains(got.Wait.Reason, "1 unknown") || strings.Contains(got.Wait.Reason, "cannot resolve") {
		t.Fatalf("missing current Runner allowed an absence claim: %q", got.Wait.Reason)
	}
}

// Invalid requirement or missing summary refuse with an actionable note;
// the ordinary platform wait is untouched.
func TestCapabilityWaitRefusals(t *testing.T) {
	tm, _, _ := pvFixture(t)
	tm.base = tm.pvHead
	tm.sink = &capabilitySink{memSink: &memSink{}}
	if _, note := tm.capabilityWait(t.Context(), operation{Summary: "x", Capability: &p.CapabilityRequirement{Kind: "kind", ID: "zhipu"}}); note == "" {
		t.Fatal("invalid kind accepted")
	}
	if _, note := tm.capabilityWait(t.Context(), operation{Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindModelLogin, ID: "zhipu"}}); note == "" {
		t.Fatal("missing summary accepted")
	}
	op := capabilityOperation(p.CapabilityKindModelLogin, "zhipu")
	op.Platform = "not a platform"
	if _, note := tm.capabilityWait(t.Context(), op); note == "" {
		t.Fatal("invalid platform accepted")
	}
	// An unmet handoff precondition still refuses: active work blocks the
	// handoff exactly as the plain platform wait does.
	tm.active = 1
	if _, note := tm.capabilityWait(t.Context(), capabilityOperation(p.CapabilityKindModelLogin, "zhipu")); note == "" {
		t.Fatal("active work did not block the capability handoff")
	}
}

// The ordinary no-argument wait and the plain platform wait keep their
// exact existing behavior alongside the new capability path.
func TestCapabilityWaitLeavesOrdinaryWaitsUntouched(t *testing.T) {
	tm, _, _ := pvFixture(t)
	target := "linux/amd64"
	if runtime.GOOS == "linux" {
		target = "darwin/arm64"
	}
	tm.job.Platforms = []string{target}
	tm.base = tm.pvHead
	op := operation{Platform: target, Summary: "test login " + tm.job.Claim}
	got, note := tm.nativeWait(t.Context(), op, tm.job.Platforms, false)
	if note != "" || got.Status != "wait" || got.Wait == nil || got.Wait.Capability != nil {
		t.Fatalf("platform wait changed: %+v note %q", got, note)
	}
}

// End to end through the Lead's real cv_wait entry: one capability wait
// releases the run with the wait result carrying the requirement and the
// live view, with no idle-loop abort even though no worker is active.
func TestCapabilityWaitEndToEndThroughRun(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/capability"
	cur := curPlatform()
	j.Platforms = []string{cur}
	j.PriorPR.ID = "47"
	sink := &capabilitySink{memSink: &memSink{repo: repo}, self: "cur",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
			loginRunner("cur", "zhipu", p.CapabilityUnavailable, ""),
			loginRunner("alt", "zhipu", p.CapabilityReady, ""),
		}}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{"capability":{"kind":"model-login","id":"zhipu"},"summary":"needs the zhipu model login for acceptance"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	if err != nil || got.Status != "wait" || got.Wait == nil {
		t.Fatalf("result %+v %v", got, err)
	}
	if got.Wait.Capability == nil || got.Wait.Capability.Kind != "model-login" || got.Wait.Capability.ID != "zhipu" {
		t.Fatalf("capability not carried: %+v", got.Wait)
	}
	if got.Wait.Stage != p.WaitStagePlatform || got.Wait.Platform != "" {
		t.Fatalf("want platform-open wait, got %+v", got.Wait)
	}
	// One live query for the work-start context note plus one for the
	// wait's own view.
	if sink.queries != 2 {
		t.Fatalf("live queries: %d", sink.queries)
	}
}

// The end-to-end no-match siblings: each scenario runs the Lead's real
// cv_wait exactly once through the real Run entry and ends the run with
// the concrete, bounded gap in the wait reason — no idle-loop abort and no
// plain-text spin — while the requirement and platform stay on the durable
// wait for the Server's queue.
func TestCapabilityWaitEndToEndNoMatchThroughRun(t *testing.T) {
	other := "linux/amd64"
	cur := curPlatform()
	if cur == other {
		other = "darwin/arm64"
	}
	scenarios := []struct {
		name string
		// The runners reported in the live view; "cur" is always present.
		runners []p.OnlineRunnerCapabilities
		// Optional explicit platform filter for the cv_wait call.
		platform string
		wantIn   []string // substrings required in the wait reason
		wantOut  []string // substrings that must not appear
	}{
		{
			name: "scoped-absence-same-platform",
			runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", cur),
				loginRunnerOn("alt", "zhipu", p.CapabilityUnavailable, "", cur),
			},
			platform: cur,
			wantIn:   []string{"no Runner for platform " + cur, "all 2 known Runner(s)", "unavailable"},
			wantOut:  []string{"currently report this capability ready", "unknown"},
		},
		{
			name: "explicit-platform-excludes-ready-elsewhere",
			runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", cur),
				loginRunnerOn("alt", "zhipu", p.CapabilityReady, "", other),
			},
			platform: cur,
			wantIn:   []string{"ready on other platforms", "the platform filter " + cur + " currently excludes them"},
			wantOut:  []string{"cannot resolve", "no Runner for platform " + cur},
		},
		{
			name: "fleet-wide-unavailable-no-match",
			runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", cur),
				loginRunnerOn("alt", "zhipu", p.CapabilityUnavailable, "", cur),
			},
			wantIn:  []string{"all 2 online Runner(s) (including this one) report this capability unavailable", "reassignment cannot resolve this gap"},
			wantOut: []string{"currently report this capability ready", "unknown"},
		},
		{
			name: "unknown-field-boundary-stays-unknown",
			runners: []p.OnlineRunnerCapabilities{
				loginRunnerOn("cur", "zhipu", p.CapabilityUnavailable, "", cur),
				{ID: "quiet"}, // unreported capability block: unknown
			},
			wantIn:  []string{"no verified matching Runner", "1 unknown"},
			wantOut: []string{"cannot resolve", "currently report this capability ready"},
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			repo, bin, dir := teamBehaviorFixture(t)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/capability-" + sc.name
			j.Platforms = []string{cur}
			j.PriorPR.ID = "48"
			sink := &capabilitySink{memSink: &memSink{repo: repo}, self: "cur",
				facts: p.OnlineCapabilityFacts{Runners: sc.runners}}
			call := `{"name":"cv_wait","arguments":{"capability":{"kind":"model-login","id":"zhipu"},"summary":"needs the zhipu model login for acceptance"`
			if sc.platform != "" {
				call += `,"platform":"` + sc.platform + `"`
			}
			call += `}}`
			lead := fakeModelIn(t, bin, "lead", "", []string{call})
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			got, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
			if err != nil || got.Status != "wait" || got.Wait == nil {
				t.Fatalf("result %+v %v", got, err)
			}
			if got.Wait.Capability == nil || got.Wait.Capability.Kind != "model-login" || got.Wait.Capability.ID != "zhipu" {
				t.Fatalf("capability not carried: %+v", got.Wait)
			}
			if got.Wait.Stage != p.WaitStagePlatform || got.Wait.Platform != sc.platform {
				t.Fatalf("wait platform mismatch: %+v", got.Wait)
			}
			for _, want := range sc.wantIn {
				if !strings.Contains(got.Wait.Reason, want) {
					t.Errorf("reason misses %q: %s", want, got.Wait.Reason)
				}
			}
			for _, banned := range sc.wantOut {
				if strings.Contains(got.Wait.Reason, banned) {
					t.Errorf("reason must not contain %q: %s", banned, got.Wait.Reason)
				}
			}
			// One live query for the work-start note plus one for the
			// wait's own view: the run ended after a single cv_wait.
			if sink.queries != 2 {
				t.Errorf("live queries: %d", sink.queries)
			}
		})
	}
}

// The retired entry/platform-verify empty probe (#1187) is refused before
// the handoff gates and the live fact query: even when the handoff
// preconditions are unmet and an old Runner reports the entry ready, the
// note is the direct cv_platform_verify instruction, no live query runs
// and no durable wait is recorded. An empty summary still gets the same
// refusal, not the generic argument error.
func TestCapabilityWaitRefusesLegacyPlatformVerifyBeforeGates(t *testing.T) {
	tm, _, _ := pvFixture(t)
	cur := curPlatform()
	old := loginRunnerOn("rqold", "zhipu", p.CapabilityUnavailable, "", cur)
	pp, _ := p.ParseRunnerPlatform(cur)
	old.Capabilities.Entries = []p.EntryCapability{{ID: "platform-verify", State: p.CapabilityReady}}
	sink := &capabilitySink{memSink: &memSink{}, self: "rqself",
		facts: p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{old}}}
	tm.sink = sink
	op := capabilityOperation(p.CapabilityKindEntry, "platform-verify")
	got, note := tm.capabilityWait(t.Context(), op)
	if got.Wait != nil || got.Status != "" {
		t.Fatalf("durable wait recorded for the retired entry: %+v", got)
	}
	if !strings.Contains(note, "retired") || !strings.Contains(note, "cv_platform_verify") {
		t.Fatalf("refusal must direct the Lead to cv_platform_verify, got: %s", note)
	}
	if strings.Contains(note, "already reports") || strings.Contains(note, "architecture") || strings.Contains(note, "amd64") || strings.Contains(note, "arm64") {
		t.Fatalf("refusal must not suggest this Runner or an alternative architecture: %s", note)
	}
	if sink.queries != 0 {
		t.Fatalf("live fact query ran for the retired entry: %d", sink.queries)
	}
	// An empty summary is still the legacy refusal, not the argument error.
	got, note = tm.capabilityWait(t.Context(), operation{
		Capability: &p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "platform-verify"}})
	if !strings.Contains(note, "cv_platform_verify") {
		t.Fatalf("empty summary must keep the legacy refusal, got: %s", note)
	}
	if got.Wait != nil {
		t.Fatalf("durable wait recorded: %+v", got)
	}
	if sink.queries != 0 {
		t.Fatalf("live fact query ran: %d", sink.queries)
	}
	_ = pp
}
