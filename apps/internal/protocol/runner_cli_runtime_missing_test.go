package protocol

// Issue #1132: the runtime-missing reason contract — allowlist coverage
// for CLI tools and their sandbox sub-observations, and the bounded
// transport degrade toward Servers whose support is unproven.

import (
	"reflect"
	"testing"
)

func TestRuntimeMissingReasonIsWireValid(t *testing.T) {
	if !ValidCLIUnavailableReason(CLIReasonRuntimeMissing) {
		t.Fatal("runtime-missing must be a wire-valid unavailable reason")
	}
	if !ValidObservationState(ObservationUnavailable) {
		t.Fatal("sanity: unavailable must stay valid")
	}
	// The allowlist covers the CLI observation and the sandbox
	// sub-observation alike — they share one validation contract.
	obs := CLIToolObservation{Name: CLIToolPi, State: ObservationUnavailable,
		Reason:  CLIReasonRuntimeMissing,
		Sandbox: &SandboxObservation{State: ObservationUnavailable, Reason: CLIReasonRuntimeMissing}}
	if err := obs.validate(); err != nil {
		t.Fatalf("runtime-missing observation must validate: %v", err)
	}
	path := PathObservation{Kind: PathKindCLI, Index: 0, State: ObservationUnavailable, Reason: CLIReasonRuntimeMissing}
	if err := path.Validate(); err != nil {
		t.Fatalf("runtime-missing path observation must validate: %v", err)
	}
	if err := (CLIToolObservation{Name: CLIToolPi, State: ObservationUnavailable, Reason: "no-such-runtime"}).validate(); err == nil {
		t.Fatal("an unknown reason must stay refused")
	}
	if err := (CLIToolObservation{Name: CLIToolPi, State: ObservationUnavailable, Reason: "/usr/bin/node missing"}).validate(); err == nil {
		t.Fatal("a free-form reason with a path must stay refused")
	}
	if !reflect.DeepEqual(CLIProbeReasons()[len(CLIProbeReasons())-1], CLIReasonRuntimeMissing) {
		t.Fatalf("CLIProbeReasons must enumerate runtime-missing: %v", CLIProbeReasons())
	}
}

func TestDegradeRuntimeMissingReason(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{CLIReasonRuntimeMissing, CLIReasonSandboxRefused},
		{CLIReasonNotFound, CLIReasonNotFound},
		{CLIReasonSandboxRefused, CLIReasonSandboxRefused},
		{CLIReasonTimeout, CLIReasonTimeout},
		{"", ""},
		{"free text", "free text"},
	} {
		if got := DegradeRuntimeMissingReason(tc.in); got != tc.want {
			t.Fatalf("DegradeRuntimeMissingReason(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func runtimeMissingCapsFixture() *RunnerCapabilities {
	return &RunnerCapabilities{
		CLITools: []CLIToolObservation{
			{Name: CLIToolPi, State: ObservationAvailable},
			{Name: CLIToolCodex, State: ObservationUnavailable, Reason: CLIReasonRuntimeMissing,
				Sandbox: &SandboxObservation{State: ObservationUnavailable, Reason: CLIReasonRuntimeMissing}},
			{Name: CLIToolClaude, State: ObservationUnavailable, Reason: CLIReasonNotFound,
				Sandbox: &SandboxObservation{State: ObservationUnavailable, Reason: CLIReasonSandboxRefused}},
		},
		CustomPaths: []PathObservation{
			{Kind: PathKindCLI, Index: 0, State: ObservationUnavailable, Reason: CLIReasonRuntimeMissing},
			{Kind: PathKindToolchain, Index: 0, State: ObservationUnavailable, Reason: CLIReasonPathInvalid},
		},
	}
}

func TestDegradeRuntimeMissingCapabilitiesRewritesOnlyRuntimeMissing(t *testing.T) {
	in := runtimeMissingCapsFixture()
	got := DegradeRuntimeMissingCapabilities(in)
	if got == in {
		t.Fatal("a block with runtime-missing must be copied, not rewritten in place")
	}
	// Every runtime-missing occurrence degraded, in both blocks.
	for _, o := range got.CLITools {
		if o.Reason == CLIReasonRuntimeMissing || (o.Sandbox != nil && o.Sandbox.Reason == CLIReasonRuntimeMissing) {
			t.Fatalf("degraded block still carries runtime-missing: %+v", o)
		}
	}
	for _, o := range got.CustomPaths {
		if o.Reason == CLIReasonRuntimeMissing {
			t.Fatalf("degraded block still carries runtime-missing on a path: %+v", o)
		}
	}
	if got.CLITools[2].Reason != CLIReasonNotFound || got.CLITools[2].Sandbox.Reason != CLIReasonSandboxRefused {
		t.Fatalf("non-runtime-missing reasons must be kept exactly: %+v", got.CLITools[2])
	}
	if got.CustomPaths[1].Reason != CLIReasonPathInvalid {
		t.Fatalf("non-runtime-missing path reason must be kept: %+v", got.CustomPaths[1])
	}
	if got.CLITools[0].State != ObservationAvailable || got.CLITools[0].Reason != "" {
		t.Fatalf("available observations must survive untouched: %+v", got.CLITools[0])
	}
	// The input is byte-for-byte intact: the published probe result never
	// changes behind the transport's back.
	if in.CLITools[1].Reason != CLIReasonRuntimeMissing ||
		in.CLITools[1].Sandbox.Reason != CLIReasonRuntimeMissing ||
		in.CustomPaths[0].Reason != CLIReasonRuntimeMissing {
		t.Fatalf("input mutated: %+v / %+v", in.CLITools[1], in.CustomPaths[0])
	}
	// The degraded block still passes the full wire validation.
	if err := got.Validate(); err != nil {
		t.Fatalf("degraded block must stay wire-valid: %v", err)
	}
	// No aliasing: mutating the degraded block must not touch the input.
	got.CLITools[1].Reason = "x"
	if in.CLITools[1].Reason != CLIReasonRuntimeMissing {
		t.Fatal("degraded block aliases the input's CLI tools")
	}
}

func TestDegradeRuntimeMissingCapabilitiesNoCopyWithoutOccurrence(t *testing.T) {
	in := runtimeMissingCapsFixture()
	in.CLITools[1].Reason = CLIReasonNotFound
	in.CLITools[1].Sandbox.Reason = CLIReasonSandboxRefused
	in.CustomPaths[0].Reason = CLIReasonTimeout
	got := DegradeRuntimeMissingCapabilities(in)
	if got != in {
		t.Fatal("a block without runtime-missing must be returned as-is, no copy")
	}
	if DegradeRuntimeMissingCapabilities(nil) != nil {
		t.Fatal("nil must stay nil")
	}
}

func TestHeartbeatPathsResponseValidate(t *testing.T) {
	if err := (&HeartbeatPathsResponse{}).Validate(); err != nil {
		t.Fatalf("empty response must validate: %v", err)
	}
	if err := (&HeartbeatPathsResponse{CLIReasonSupport: CLIREasonsSupportRuntimeMissing}).Validate(); err != nil {
		t.Fatalf("declared marker must validate: %v", err)
	}
	if err := (&HeartbeatPathsResponse{CLIReasonSupport: "future-marker"}).Validate(); err == nil {
		t.Fatal("an unknown support marker must be refused")
	}
	var nilResp *HeartbeatPathsResponse
	if err := nilResp.Validate(); err == nil {
		t.Fatal("nil response must be refused")
	}
}
