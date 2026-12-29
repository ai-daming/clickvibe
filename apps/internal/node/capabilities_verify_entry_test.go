package node

// Entry/platform-verify probe tests. Mock boundary: the probe runs the real
// native verification execution path (execprep preparation, verified
// managed environment, sandbox wrapper) against a throwaway scratch
// directory — no candidate checkout, no claim, no hosted fetch, no receipt,
// no dependency install. What is proven here is the launch path's own
// behavior on this host; a sandbox/preparation refusal in a constrained
// environment degrades to unknown/probe-failed by contract.

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProbeVerifyEntryRunsTheRealNoop(t *testing.T) {
	state, reason := probeVerifyEntryState(t.Context())
	switch state {
	case p.CapabilityReady:
		if reason != "" {
			t.Fatalf("ready must carry no reason, got %q", reason)
		}
	case p.CapabilityUnavailable:
		if reason != "" {
			t.Fatalf("unavailable must carry no reason, got %q", reason)
		}
	case p.CapabilityUnknown:
		if reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("inconclusive probe must stay unknown/probe-failed, got %q/%q", state, reason)
		}
		t.Logf("entry probe inconclusive on this host (sandbox/preparation refused): recorded honestly as unknown")
	default:
		t.Fatalf("impossible state %q", state)
	}
	if err := (p.RunnerCapabilities{Entries: []p.EntryCapability{{ID: "platform-verify", State: state, Reason: reason}}}).Validate(); err != nil {
		t.Fatalf("probe result must be wire-valid: %v", err)
	}
}

func TestVerifyEntryCapabilityMemoizesPerTTL(t *testing.T) {
	c := NewClient("http://unused.invalid", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	first := c.verifyEntryCapability(t.Context())
	if first.ID != "platform-verify" {
		t.Fatalf("wrong entry id %q", first.ID)
	}
	// A memoized observation is reused until the TTL elapses: no second
	// probe process between two immediate calls, so the heartbeat loop
	// never launches one per beat.
	second := c.verifyEntryCapability(t.Context())
	if second != first {
		t.Fatalf("memo broken: %+v vs %+v", first, second)
	}
	// Expiry forces a re-probe and refreshes the memo timestamp.
	c.capProbeAt = c.capProbeAt.Add(-verifyEntryProbeTTL - 1)
	third := c.verifyEntryCapability(t.Context())
	if third != first {
		t.Fatalf("re-probe drifted: %+v vs %+v", first, third)
	}
}

func TestProbeCapabilitiesCarriesEntryObservation(t *testing.T) {
	c := NewClient("http://unused.invalid", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	caps := c.probeCapabilitiesCached(t.Context())
	if err := caps.Validate(); err != nil {
		t.Fatalf("capability block invalid: %v", err)
	}
	if len(caps.Entries) != 1 || caps.Entries[0].ID != "platform-verify" {
		t.Fatalf("entries: %+v", caps.Entries)
	}
	if caps.Entries[0].State == p.CapabilityReady && caps.Entries[0].Reason != "" {
		t.Fatalf("ready entry carries a reason: %+v", caps.Entries[0])
	}
}
