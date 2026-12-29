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

// sendHeartbeat beats once: capabilities route first, legacy heartbeat
// only while an older Server's definitive "no such route" answer (HTTP
// 404 — nothing was stored) is fresh. The fallback is not permanent: after
// capsRouteRetryBackoff the capabilities route is retried, so a Server
// upgraded mid-lifecycle starts receiving the capabilities block again
// without a Runner restart. A failure whose outcome is unknown — transport
// errors, 5xx, timeouts — is never rewritten and never touches the route
// state: the next beat simply tries again.
func (c *Client) sendHeartbeat(ctx context.Context, snap p.RunnerSnapshot) error {
	if c.capsRouteUnsupported.Load() && time.Now().UnixNano() >= c.capsRouteRetryAt.Load() {
		// Backoff elapsed: optimistically return to the capabilities
		// route. A still-old Server answers with the same definitive 404
		// and the fallback re-arms below with a fresh backoff.
		c.capsRouteUnsupported.Store(false)
	}
	if c.capsRouteUnsupported.Load() {
		return c.send(ctx, "heartbeat", legacySnapshot(snap), nil, false)
	}
	err := c.send(ctx, "heartbeat-capabilities", snap, nil, false)
	if failure, ok := err.(*serverFailure); ok && failure.status == http.StatusNotFound {
		// The Server answered and explicitly refused the route before
		// storing anything, so repeating the beat on the legacy route is
		// a bounded, definite rewrite — the only kind there is. The
		// refusal re-arms the short backoff instead of closing the new
		// route for the Runner's lifetime.
		c.capsRouteUnsupported.Store(true)
		c.capsRouteRetryAt.Store(time.Now().Add(capsRouteRetryBackoff).UnixNano())
		return c.send(ctx, "heartbeat", legacySnapshot(snap), nil, false)
	}
	return err
}

// legacySnapshot strips the capability block for the legacy heartbeat route.
func legacySnapshot(snap p.RunnerSnapshot) p.RunnerSnapshot {
	snap.Capabilities = nil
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
