package node

// Issue #1132: the transport side of the runtime-missing reason contract.
// CLIReasonRuntimeMissing is a new fixed unavailable reason; an old Server
// decodes the capability block strictly and rejects the whole beat when it
// sees it. The negotiation therefore rides the one downlink both sides of
// the path contract already share — the heartbeat-paths response:
//
//   - A Server that accepts runtime-missing declares
//     cli_reason_support = "runtime-missing-v1" on every heartbeat-paths
//     answer. The Runner stores that proof and reports the real reason on
//     every route afterwards.
//   - Until that proof exists — the Runner's first beat, a reconnect (a
//     new Client starts unproven), an old Server's definitive 404 on the
//     route, or a definitive answer without the marker (a downgraded
//     Server) — every uplink snapshot degrades runtime-missing to the
//     conservative sandbox-refused, so an old Server keeps accepting the
//     beat and the reported state stays "unavailable", never silently
//     available.
//
// The rewrite is bounded and definite: it happens once per beat, on the
// snapshot copy, from the fixed enum — never a retry loop and never a
// re-send of a beat that already went out. A transport-level unknown
// outcome (network error, 5xx, timeout) changes neither the proof nor the
// degradation decision; the next beat simply re-decides from the current
// proof and the Server's next answer.

import (
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cliReasonsSnapshot returns the snapshot as it may travel right now:
// while the Server's runtime-missing support is unproven, the capability
// block and the remote path report are rewritten to the pre-#1132
// vocabulary through the protocol's shared degrade contract. The input
// snapshot — and the published probe pass behind it — is never modified.
func (c *Client) cliReasonsSnapshot(snap p.RunnerSnapshot) p.RunnerSnapshot {
	if c.cliReasonSupport.Load() {
		return snap
	}
	snap.Capabilities = p.DegradeRuntimeMissingCapabilities(snap.Capabilities)
	if snap.RemotePaths != nil {
		snap.RemotePaths = degradeRemotePathReasons(snap.RemotePaths)
	}
	return snap
}

// degradeRemotePathReasons returns a copy of the report with every
// runtime-missing path reason degraded to sandbox-refused; a report
// without the reason is returned unchanged. The published pass's results
// slice is never mutated in place.
func degradeRemotePathReasons(report *p.RemotePathReport) *p.RemotePathReport {
	need := false
	for _, o := range report.Results {
		if o.Reason == p.CLIReasonRuntimeMissing {
			need = true
			break
		}
	}
	if !need {
		return report
	}
	out := *report
	out.Results = make([]p.PathObservation, len(report.Results))
	for i, o := range report.Results {
		o.Reason = p.DegradeRuntimeMissingReason(o.Reason)
		out.Results[i] = o
	}
	return &out
}

// cliReasonsProof updates the support proof from one heartbeat-paths
// response. Only a definitive Server answer — success, or an explicit
// typed refusal — counts: a marker-bearing answer proves support, any
// other definitive answer (including the old Server's definitive 404,
// whose empty body carries no marker) withdraws it. An unknown outcome
// leaves the proof exactly as it was.
func (c *Client) cliReasonsProof(down *p.HeartbeatPathsResponse, definitive bool) {
	if !definitive {
		return
	}
	if down == nil {
		c.cliReasonSupport.Store(false)
		return
	}
	if err := down.Validate(); err != nil {
		// A malformed downlink is a Server-side defect; support stays
		// unproven and the current beat's degradation decision stands.
		c.bgLog.Warn("heartbeat-paths", "err", err)
		c.cliReasonSupport.Store(false)
		return
	}
	c.cliReasonSupport.Store(down.CLIReasonSupport == p.CLIREasonsSupportRuntimeMissing)
}
