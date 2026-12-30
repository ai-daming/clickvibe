package node

// Issue #1082 wave: the Runner's side of the custom-path push/retest
// contract, riding the dedicated heartbeat-paths route. An old Server
// answers the new route with the definitive 404 (nothing stored), so the
// Runner falls back to the #1064 heartbeat-capabilities route and finally
// the legacy heartbeat, stripping the new top-level fields — with the same
// short retry backoff as the capability route, so a Server upgraded
// mid-lifecycle is picked up without a restart. A failure whose outcome is
// unknown — transport errors, 5xx, timeouts — is never rewritten: the next
// beat simply tries again.
//
// The new route carries PathsSupport and RemotePaths; the fallback routes
// never do. When there is no valid pushed configuration (nothing received,
// or the latest pass has not probed the current revision yet) RemotePaths
// is omitted — nothing is echoed that the Runner has not really probed.
//
// A received configuration is applied only when its revision is strictly
// newer than the current one: a Server resends the same configuration, so
// an equal revision never re-probes, and a lagging resend can never
// overwrite a newer revision. Each new revision asynchronously triggers one
// real probe pass — merged with nothing, indexed separately from the local
// runner.json declarations — and asks for a prompt beat when it completes;
// a pass that outlives its revision is discarded instead of overwriting a
// newer one. An empty Paths list removes every pushed path (the remote
// report for that revision is empty); the local declarations keep their own
// CustomPaths list untouched. Results carry only logical observations: the
// configured path itself and every credential stay on the Runner.

import (
	"context"
	"os"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pathsProbeResult is one completed remote probe pass for one revision,
// published atomically; a beat reports it only while its revision is still
// the current expected one.
type pathsProbeResult struct {
	revision int64
	results  []p.PathObservation
}

// pathsSnapshot is the snapshot for the heartbeat-paths route: the support
// marker is always declared, and RemotePaths carries the probed results of
// exactly the current revision when a completed pass exists. No valid
// configuration — or a current revision still being probed — reports no
// RemotePaths at all.
func (c *Client) pathsSnapshot(snap p.RunnerSnapshot) p.RunnerSnapshot {
	snap.PathsSupport = p.PathPushSupportV1
	cfg := c.pathsCfg.Load()
	res := c.pathsProbe.Load()
	if cfg != nil && cfg.Revision >= 1 && res != nil && res.revision == cfg.Revision {
		snap.RemotePaths = &p.RemotePathReport{Revision: cfg.Revision, Results: res.results}
	}
	return snap
}

// applyExpectedConfig installs one validated downlink. A strictly newer
// revision replaces the current configuration and starts one asynchronous
// probe pass. An equal revision with identical paths — the Server resending
// the same configuration, a duplicate beat — is a no-op, so the resend
// never re-probes and never loops; the probe already in flight or already
// reported under that revision stays authoritative. An equal revision with
// different paths is an authoritative replacement: the published results of
// that revision are withdrawn and re-probed whole. An older revision — a
// lagging Server — is always a no-op that can never overwrite a newer
// configuration. After a Runner restart the first downlink of the current
// revision therefore re-probes exactly once and reports once; a resend
// while that report is in flight changes nothing.
func (c *Client) applyExpectedConfig(next *p.ExpectedPathConfig) {
	if next == nil {
		return
	}
	if err := next.Validate(); err != nil {
		// A malformed downlink is a Server-side defect, not something the
		// Runner can repair: ignore it and keep the current configuration.
		c.bgLog.Warn("heartbeat-paths", "err", err)
		return
	}
	for {
		prev := c.pathsCfg.Load()
		if prev != nil && next.Revision < prev.Revision {
			return
		}
		if prev != nil && next.Revision == prev.Revision {
			if sameExpectedPaths(prev, next) {
				return // the resend of a configuration already owned here
			}
			// Authoritative replacement of the same revision: the published
			// observations no longer match what the Server expects probed.
			c.pathsProbe.Store(nil)
		}
		if c.pathsCfg.CompareAndSwap(prev, next) {
			break
		}
	}
	c.startPathsProbe(next)
}

// sameExpectedPaths reports whether two configurations of the same
// revision carry identical pushed paths.
func sameExpectedPaths(a, b *p.ExpectedPathConfig) bool {
	if len(a.Paths) != len(b.Paths) {
		return false
	}
	for i := range a.Paths {
		if a.Paths[i] != b.Paths[i] {
			return false
		}
	}
	return true
}

// startPathsProbe probes one revision's pushed paths on its own goroutine
// and publishes the result only while that revision is still current; the
// completed pass then asks for a prompt beat so the report lands without
// waiting the full interval. A pass that outlives its revision — a newer
// configuration arrived meanwhile — is discarded whole.
func (c *Client) startPathsProbe(cfg *p.ExpectedPathConfig) {
	go func() {
		home, _ := os.UserHomeDir()
		attempt, cancel := context.WithTimeout(context.Background(), cliProbeTotalBound)
		defer cancel()
		results := probeExpectedPaths(attempt, cfg.Paths, home)
		if cur := c.pathsCfg.Load(); cur == nil || cur.Revision != cfg.Revision {
			return // a newer revision owns the report now
		}
		c.pathsProbe.Store(&pathsProbeResult{revision: cfg.Revision, results: results})
		c.nudgeBeat()
	}()
}

// probeExpectedPaths probes the pushed paths of one configuration, each
// observation correlated by its (kind, index) position in the validated,
// contiguous downlink. Toolchain and CLI declarations go through the same
// bounded, read-only #1079 probes as the local declarations; the two kinds
// stay two independent result lists' entries and never echo the path.
func probeExpectedPaths(ctx context.Context, expected []p.ExpectedPath, home string) []p.PathObservation {
	var tcDecls, cliDecls []string
	for _, e := range expected {
		switch e.Kind {
		case p.PathKindToolchain:
			tcDecls = append(tcDecls, e.Path)
		case p.PathKindCLI:
			cliDecls = append(cliDecls, e.Path)
		}
	}
	// Non-nil even when nothing is pushed: an empty list's removal report
	// is a valid empty result set, never a nil list.
	out := make([]p.PathObservation, 0, len(expected))
	out = append(out, probeToolchainDecls(ctx, tcDecls, home)...)
	out = append(out, probeCLIDecls(ctx, cliDecls, home)...)
	return out
}

// nudgeBeat asks for one prompt report, coalescing concurrent requests;
// the beat loop reads it without ever blocking a probe.
func (c *Client) nudgeBeat() {
	select {
	case c.beatNow <- struct{}{}:
	default:
	}
}

// pathsRouteRetryArms records an older Server's definitive 404 on the
// heartbeat-paths route and arms the shared short upgrade backoff.
func (c *Client) pathsRouteRetryArms() {
	c.pathsRouteUnsupported.Store(true)
	c.pathsRouteRetryAt.Store(time.Now().Add(capsRouteRetryBackoff).UnixNano())
}
