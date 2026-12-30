package server

// Issue #1132: the runtime-missing reason over real HTTP — the new Server
// declares its support in every heartbeat-paths answer, accepts a snapshot
// that reports runtime-missing on its CLI tools, their sandbox
// sub-observations and its custom paths, and keeps the reason flowing
// through the runtime capability diagnostic with no host path or free text.

import (
	"net/http"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestHeartbeatPathsRuntimeMissingSupport1132(t *testing.T) {
	s, _, h := pathTestServer(t)
	id := "0123456789abcdef"
	if w := pathHeartbeat(t, h, id, "2026-12-20T00:05:00Z"); w.Code != http.StatusOK {
		t.Fatalf("register heartbeat: %d (%s)", w.Code, w.Body.String())
	}

	// The support marker rides every real heartbeat-paths answer.
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: mustTime(t, "2026-12-20T00:05:00Z"), PathsSupport: p.PathPushSupportV1}
	resp := decodeHeartbeatPathsResponse(t, pathExecPost(t, h, "heartbeat-paths", id, snap))
	if resp.CLIReasonSupport != p.CLIREasonsSupportRuntimeMissing {
		t.Fatalf("heartbeat-paths support marker = %q, want %q", resp.CLIReasonSupport, p.CLIREasonsSupportRuntimeMissing)
	}

	// A snapshot reporting runtime-missing on the CLI tool, its sandbox
	// sub-observation and a custom path is accepted (HTTP 200) — the
	// reason allowlist covers all three.
	snap.Capabilities = &p.RunnerCapabilities{
		CLITools: []p.CLIToolObservation{{
			Name: p.CLIToolPi, State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing,
			Sandbox: &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing},
		}},
		CustomPaths: []p.PathObservation{{Kind: p.PathKindCLI, Index: 0, State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing}},
	}
	if w := pathExecPost(t, h, "heartbeat-paths", id, snap); w.Code != http.StatusOK {
		t.Fatalf("runtime-missing capability beat: %d (%s)", w.Code, w.Body.String())
	}
	if w := pathExecPost(t, h, "heartbeat-capabilities", id, snap); w.Code != http.StatusOK {
		t.Fatalf("runtime-missing capabilities beat: %d (%s)", w.Code, w.Body.String())
	}

	// The stored reason flows through the online capability view and the
	// runtime capability diagnostic as the fixed redacted token — never
	// free text, never a host path.
	facts := s.onlineCapabilityFacts()
	var found *p.CLIToolObservation
	for i := range facts.Runners {
		if facts.Runners[i].ID != id || facts.Runners[i].Capabilities == nil {
			continue
		}
		for j := range facts.Runners[i].Capabilities.CLITools {
			if facts.Runners[i].Capabilities.CLITools[j].Name == p.CLIToolPi {
				obs := facts.Runners[i].Capabilities.CLITools[j]
				found = &obs
			}
		}
	}
	if found == nil || found.Reason != p.CLIReasonRuntimeMissing {
		t.Fatalf("stored CLI observation = %+v, want the runtime-missing reason kept", found)
	}
	_, cause := runtimeCapabilityReasonText(found.Reason, "")
	if cause != p.CLIReasonRuntimeMissing {
		t.Fatalf("diagnostic cause = %q, want the fixed runtime-missing token", cause)
	}

	// The old vocabulary keeps working unchanged: sandbox-refused still
	// validates and stores.
	snap.Capabilities.CLITools[0].Reason = p.CLIReasonSandboxRefused
	if w := pathExecPost(t, h, "heartbeat-paths", id, snap); w.Code != http.StatusOK {
		t.Fatalf("sandbox-refused beat after the change: %d (%s)", w.Code, w.Body.String())
	}
}
