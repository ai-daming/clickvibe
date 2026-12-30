package node

// Issue #1064: the heartbeat's capability route and the Team's lightweight
// online-capability query. The capability heartbeat posts the probed block
// on its own route; an older Server's definitive "no such route" answer
// (HTTP 404 — nothing was stored) puts this Runner on the legacy heartbeat,
// stripped of the capabilities block, until a short backoff elapses and the
// new route is retried — a Server upgraded mid-lifecycle is picked up
// without a restart. A failure whose outcome is unknown — transport errors,
// 5xx, timeouts — is never rewritten: the next beat simply tries again.

import (
	"context"
	"net/http"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// capsRouteRetryBackoff is how long a definitive old-Server 404 keeps the
// capability heartbeat on the legacy route before the new route is tried
// again. Short against a Runner's lifetime, long against upgrade churn.
const capsRouteRetryBackoff = 2 * time.Minute

// sendHeartbeat beats once: the #1082 heartbeat-paths route first, the
// #1064 capabilities route second, the legacy heartbeat only while an
// older Server's definitive "no such route" answer (HTTP 404 — nothing
// was stored) is fresh. Each fallback is not permanent: after
// capsRouteRetryBackoff the refused route is retried, so a Server
// upgraded mid-lifecycle starts receiving the newer fields again without
// a Runner restart. A failure whose outcome is unknown — transport
// errors, 5xx, timeouts — is never rewritten and never touches the route
// state: the next beat simply tries again. The fallback routes carry the
// new path-push fields stripped (an old Server decodes strictly); the
// paths route decodes the optional expected_paths downlink and applies it
// before any failure is returned, so a configuration received on a beat
// is never lost to that beat's own transport noise.
func (c *Client) sendHeartbeat(ctx context.Context, snap p.RunnerSnapshot) error {
	// #1132: the transport degrades the runtime-missing reason for as long
	// as this Server has not proven the extended vocabulary; the proof is
	// refreshed from each definitive heartbeat-paths answer below.
	snap = c.cliReasonsSnapshot(snap)
	if c.pathsRouteUnsupported.Load() && time.Now().UnixNano() >= c.pathsRouteRetryAt.Load() {
		// Backoff elapsed: optimistically return to the paths route. A
		// still-old Server answers with the same definitive 404 and the
		// fallback re-arms below with a fresh backoff.
		c.pathsRouteUnsupported.Store(false)
	}
	if !c.pathsRouteUnsupported.Load() {
		var down p.HeartbeatPathsResponse
		err := c.send(ctx, "heartbeat-paths", c.pathsSnapshot(snap), &down, false)
		c.applyExpectedConfig(down.ExpectedPaths)
		if failure, ok := err.(*serverFailure); ok && failure.status == http.StatusNotFound {
			// The Server answered and explicitly refused the route before
			// storing anything, so repeating the beat on the capabilities
			// route is a bounded, definite rewrite — the only kind there is.
			c.pathsRouteRetryArms()
			// The definitive answer carries no reason-support marker: the
			// proof is withdrawn and the degradation decision stays. The
			// fallback routes below must then travel on the freshly
			// unproven state — the snapshot composed at the top of this
			// beat predates the withdrawal, so an already-proven beat
			// would otherwise carry runtime-missing to a strict old Server
			// on its capabilities/legacy fallback.
			c.cliReasonsProof(nil, true)
			snap = c.cliReasonsSnapshot(snap)
		} else {
			// Only a definitive answer — success, or a 4xx refusal where the
			// Server answered and kept nothing — moves the support proof; a
			// transport-level unknown outcome (5xx, timeout, network error)
			// never does.
			definitive := err == nil
			if failure, ok := err.(*serverFailure); ok && failure.WriteRejected() {
				definitive = true
			}
			c.cliReasonsProof(&down, definitive)
			return err
		}
	}
	if c.capsRouteUnsupported.Load() && time.Now().UnixNano() >= c.capsRouteRetryAt.Load() {
		c.capsRouteUnsupported.Store(false)
	}
	if c.capsRouteUnsupported.Load() {
		return c.send(ctx, "heartbeat", legacySnapshot(snap), nil, false)
	}
	err := c.send(ctx, "heartbeat-capabilities", capsSnapshot(snap), nil, false)
	if failure, ok := err.(*serverFailure); ok && failure.status == http.StatusNotFound {
		c.capsRouteUnsupported.Store(true)
		c.capsRouteRetryAt.Store(time.Now().Add(capsRouteRetryBackoff).UnixNano())
		return c.send(ctx, "heartbeat", legacySnapshot(snap), nil, false)
	}
	return err
}

// legacySnapshot strips the capability block and the #1082 path-push
// legacySnapshot strips the capability block and the #1082 path-push
// fields for the legacy heartbeat route, whose strict decoder never knew
// either.
func legacySnapshot(snap p.RunnerSnapshot) p.RunnerSnapshot {
	snap.Capabilities = nil
	snap.PathsSupport = ""
	snap.RemotePaths = nil
	return snap
}

// capsSnapshot strips only the #1082 path-push fields — the new top-level
// snapshot fields — for the #1064 capabilities route, whose strict decoder
// predates them; the capability block itself is kept.
func capsSnapshot(snap p.RunnerSnapshot) p.RunnerSnapshot {
	snap.PathsSupport = ""
	snap.RemotePaths = nil
	return snap
}

// CurrentRunnerID reports this Runner's own identity: the same opaque ID the
// heartbeat and claim headers carry. It exists so the Team can pick its own
// entry out of RunnerCapabilities' view without ever deriving identity from
// host names or paths.
func (c *Client) CurrentRunnerID() string { return c.runnerID }

// RunnerCapabilities asks the Server (with the claim's authorization) for
// the online capability view of every currently online Runner. An older
// Server answers 404: that error stays the caller's signal that the view is
// unknown — it is never mapped to an empty, all-unavailable or ready list.
// The returned view is validated locally, so a malformed Server answer is a
// typed error, never silently trusted facts.
func (c *Client) RunnerCapabilities(ctx context.Context) (p.OnlineCapabilityFacts, error) {
	var facts p.OnlineCapabilityFacts
	if err := c.post(ctx, "runner-capabilities", nil, &facts); err != nil {
		return p.OnlineCapabilityFacts{}, err
	}
	if err := facts.Validate(); err != nil {
		return p.OnlineCapabilityFacts{}, err
	}
	return facts, nil
}
