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
// overwrite a newer revision. The Server never reuses a revision, so an
// equal revision with different content is a Server-side defect and is
// fixed-rejected: the current configuration and its published results stay
// exactly as they are. Each new revision asynchronously triggers one real
// probe pass — indexed separately from the local runner.json declarations
// — and asks for a prompt beat when it completes; a pass that outlives its
// revision is discarded instead of overwriting a newer one. An empty Paths
// list removes every pushed path (the remote report for that revision is
// empty); the local declarations keep their own CustomPaths list untouched.
// A completed remote pass also feeds the heartbeat capability block: a
// CLI that only the pushed paths resolve (anything the local pass did not
// observe available) updates the reported CLITools and ModelCatalog with
// its full availability/auth/model state — the Runner never reports a
// pushed executable path without the CLI→model state behind it. Results
// carry only logical observations: the configured path itself and every
// credential stay on the Runner.

import (
	"context"
	"errors"
	"os"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pathsProbeResult is one completed remote probe pass for one revision,
// published atomically; a beat reports it only while its revision is still
// the current expected one. Beyond the per-path observations, tools and
// models carry the full per-CLI state the pushed CLI paths resolved to, so
// the heartbeat capability block can update the CLI→model state of a CLI
// only the pushed paths provide.
type pathsProbeResult struct {
	revision int64
	results  []p.PathObservation
	tools    []p.CLIToolObservation
	models   []p.CLIModels
}

// The prompt report and the capability merge read the published pass only
// while its revision is still the current expected one, so configuration
// and results stay atomically associated: a beat never reports — and never
// merges — a pass for a revision the Runner no longer owns.
func (c *Client) currentPathsProbe() *pathsProbeResult {
	cfg := c.pathsCfg.Load()
	res := c.pathsProbe.Load()
	if cfg != nil && cfg.Revision >= 1 && res != nil && res.revision == cfg.Revision {
		return res
	}
	return nil
}

// pathsSnapshot is the snapshot for the heartbeat-paths route: the support
// marker is always declared, and RemotePaths carries the probed results of
// exactly the current revision when a completed pass exists. No valid
// configuration — or a current revision still being probed — reports no
// RemotePaths at all.
func (c *Client) pathsSnapshot(snap p.RunnerSnapshot) p.RunnerSnapshot {
	snap.PathsSupport = p.PathPushSupportV1
	if cfg := c.pathsCfg.Load(); cfg != nil && cfg.Revision >= 1 {
		if res := c.currentPathsProbe(); res != nil {
			snap.RemotePaths = &p.RemotePathReport{Revision: cfg.Revision, Results: res.results}
		}
	}
	return snap
}

// applyExpectedConfig installs one validated downlink. A strictly newer
// revision replaces the current configuration and starts one asynchronous
// probe pass. An equal revision is strictly idempotent: identical paths —
// the Server resending the same configuration, a duplicate beat — are a
// no-op, so the resend never re-probes and never loops; different content
// under the current revision is a Server-side defect (the Server never
// reuses a revision) and is fixed-rejected, keeping the current
// configuration and its published results exactly as they are. An older
// revision — a lagging Server — is always a no-op that can never overwrite
// a newer configuration. After a Runner restart the first downlink of the
// current revision therefore re-probes exactly once and reports once; a
// resend while that report is in flight changes nothing.
func (c *Client) applyExpectedConfig(next *p.ExpectedPathConfig) {
	if next == nil {
		// A beat without a downlink is still a chance to repair a failed
		// publication of the current configuration.
		c.repairToolchainDirsPublish()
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
				// The resend of a configuration already owned here: still a
				// chance to repair a failed publication of this revision.
				c.repairToolchainDirsPublish()
				return
			}
			// Content conflict under a non-reusable revision: reject whole
			// and keep the current configuration and its published results
			// atomically associated.
			c.bgLog.Warn("heartbeat-paths", "err", errors.New("revision content conflict rejected"))
			return
		}
		// Installation holds pathsMu, and the live publication of the
		// installed revision happens under the same lock: install and
		// publish are one ordered step, so a publish can never interleave
		// with another install's publish and an older capture can never
		// rename over a newer one (the single effective boundary).
		c.pathsMu.Lock()
		if !c.pathsCfg.CompareAndSwap(prev, next) {
			c.pathsMu.Unlock()
			continue
		}
		c.publishToolchainDirsLocked()
		c.pathsMu.Unlock()
		break
	}
	// #1198 wave 2: the installed revision — an update or a clear — becomes
	// the Teams' live source at once, so every new execution inside an
	// active Team reads it from its next consumption entry onward. A
	// publication failure marks pathsPublishDirty, keeping the previous
	// file until a later beat or the owned revision's resend repairs it.
	c.startPathsProbe(next)
}

// repairToolchainDirsPublish republishes the currently installed
// configuration when the last live publication failed. It takes pathsMu
// like every publication, so it lands in the same single effective
// boundary and can never interleave with a concurrent install.
func (c *Client) repairToolchainDirsPublish() {
	if !c.pathsPublishDirty.Load() {
		return
	}
	c.publishToolchainDirs()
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
// configuration arrived meanwhile — is discarded whole. The publish's
// liveness check and store are one step under pathsMu, so a pass paused
// after an older revision's comparison can never resume and overwrite a
// newer pass's result: its stale revision would shadow the current one
// forever and never be re-probed.
func (c *Client) startPathsProbe(cfg *p.ExpectedPathConfig) {
	go func() {
		home, _ := os.UserHomeDir()
		attempt, cancel := context.WithTimeout(context.Background(), cliProbeTotalBound)
		defer cancel()
		results := probeExpectedPaths(attempt, cfg.Paths, home)
		if c.publishPathsProbe(cfg, results) {
			c.nudgeBeat()
		}
	}()
}

// publishPathsProbe is one atomic step under pathsMu: a completed pass's
// result is stored only while its revision is still the installed one, and
// installation of a newer revision cannot interleave with the decision.
func (c *Client) publishPathsProbe(cfg *p.ExpectedPathConfig, results pathsProbeResult) bool {
	results.revision = cfg.Revision
	c.pathsMu.Lock()
	defer c.pathsMu.Unlock()
	if cur := c.pathsCfg.Load(); cur == nil || cur.Revision != cfg.Revision {
		return false
	}
	c.pathsProbe.Store(&results)
	return true
}

// probeExpectedPaths probes the pushed paths of one configuration, each
// observation correlated by its (kind, index) position in the validated,
// contiguous downlink, and additionally derives the full per-CLI state
// (availability, sandboxed version, auth, model list) for every trusted AI
// CLI the pushed CLI paths resolve to. Toolchain and CLI declarations go
// through the same bounded, read-only #1079 probes as the local
// declarations; the two kinds stay two independent result lists' entries
// and never echo the path.
func probeExpectedPaths(ctx context.Context, expected []p.ExpectedPath, home string) pathsProbeResult {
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
	out := pathsProbeResult{results: make([]p.PathObservation, 0, len(expected))}
	out.results = append(out.results, probeToolchainDecls(ctx, tcDecls, home, nil)...)

	plans := planCLIDecls(cliDecls, home)
	exexe := map[string]bool{}
	for _, pl := range plans {
		for _, c := range pl.execs {
			exexe[c.exe] = true
		}
	}
	// The pushed toolchain directories ride the probe PATH exactly like the
	// local ones: a pushed CLI and its dev-tool version runs keep working
	// when they reach for a tool installed in another pushed directory.
	versionProbes := probeExecutables(ctx, exexe, resolvedToolchainDirs(tcDecls, home))
	out.results = append(out.results, cliPathObservations(plans, versionProbes)...)

	// Per-CLI tool observations, first pushed declaration wins, in the
	// protocol's fixed CLI order. A CLI the pushed paths name gets the
	// same full observation the local pass assembles — sandboxed version
	// plus the auth/model metadata hook — so the capability block can
	// carry its CLI→model state, never just a resolved executable.
	targets := map[string]string{}
	for _, pl := range plans {
		for _, c := range pl.execs {
			if _, set := targets[c.cli]; !set {
				targets[c.cli] = c.exe
			}
		}
	}
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		exe, ok := targets[name]
		if !ok {
			continue // the pushed paths do not name this CLI: nothing to add
		}
		obs := p.CLIToolObservation{Name: name}
		if vp := versionProbes[exe]; vp != nil {
			obs.State, obs.Reason, obs.Version, obs.Sandbox = vp.state, vp.reason, vp.version, vp.sandbox
		} else {
			obs.State, obs.Reason = p.ObservationUnknown, p.CapabilityReasonProbeFailed
		}
		// No locally configured selector applies: pushed paths are not the
		// runner.json model launch argvs, so the hook uses its own
		// documented defaults and degrades to unknown/empty on failure.
		auth, models := probeCLIModelMetadata(ctx, name, exe)
		obs.Auth = auth
		out.tools = append(out.tools, obs)
		if m := sanitizeModelNames(models); len(m) > 0 {
			out.models = append(out.models, p.CLIModels{CLI: name, Models: m})
		}
	}
	return out
}

// mergeRemoteCLIState folds the completed remote pass of the current
// revision into the heartbeat capability block. Local path priority holds:
// a CLI the local pass observed available keeps its local observation and
// local model catalog; every other CLI — a remote-only CLI the local paths
// never resolved — is updated from the remote pass, so the block the
// Server receives carries the pushed CLI's full CLI→model state instead of
// a stale local not-found. The two path lists stay independent: the local
// CustomPaths list and the remote RemotePaths report keep their own
// (kind, index) indexes. When the pushed list is removed the remote
// contribution disappears with it, because the merge reads only the
// completed pass of the current revision.
func (c *Client) mergeRemoteCLIState(caps *p.RunnerCapabilities) {
	res := c.currentPathsProbe()
	if res == nil || (len(res.tools) == 0 && len(res.models) == 0) {
		return
	}
	// The local blocks are the published pass's own backing slices: work on
	// private copies so a merge never mutates the published result in place.
	if len(caps.CLITools) > 0 {
		tools := append(make([]p.CLIToolObservation, 0, len(caps.CLITools)+len(res.tools)), caps.CLITools...)
		caps.CLITools = tools
	}
	if len(caps.ModelCatalog) > 0 {
		models := append(make([]p.CLIModels, 0, len(caps.ModelCatalog)+len(res.models)), caps.ModelCatalog...)
		caps.ModelCatalog = models
	}
	// Decide once per name, before any mutation: the local pass's own
	// observation for a CLI it observed available wins; every other CLI the
	// remote pass resolved is remote-won.
	remoteWins := map[string]bool{}
	for _, t := range res.tools {
		local := false
		for _, l := range caps.CLITools {
			if l.Name == t.Name && l.State == p.ObservationAvailable {
				local = true // local path priority
				break
			}
		}
		remoteWins[t.Name] = !local
	}
	for _, t := range res.tools {
		if !remoteWins[t.Name] {
			continue
		}
		replaced := false
		for i := range caps.CLITools {
			if caps.CLITools[i].Name == t.Name {
				caps.CLITools[i] = t
				replaced = true
				break
			}
		}
		if !replaced {
			caps.CLITools = append(caps.CLITools, t)
		}
	}
	for _, m := range res.models {
		if !remoteWins[m.CLI] {
			continue
		}
		replaced := false
		for i := range caps.ModelCatalog {
			if caps.ModelCatalog[i].CLI == m.CLI {
				caps.ModelCatalog[i] = m
				replaced = true
				break
			}
		}
		if !replaced {
			caps.ModelCatalog = append(caps.ModelCatalog, m)
		}
	}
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
