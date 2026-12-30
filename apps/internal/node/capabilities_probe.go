package node

// Issue #1064: the Runner's default, real-time, side-effect-free capability
// probe. Every reported fact comes from a bounded, same-identity observation
// of the real native CLI the Runner's Team launch is configured to run;
// nothing here reads identity files, calls a network service, writes any
// file, or infers availability from history.
//
// Observation rule: only a configured, safely identifiable native CLI is
// observed, through the CLI's own login-status query (`codex login status`)
// run with the exact argv[0] the Team launch would run — the same binary,
// the same inherited environment and therefore the same identity and
// configuration selection. The query is read-only and side-effect-free: it
// never logs in, refreshes, or sends a model request, its output never
// leaves the probe process, and only an explicit logged-in or explicit
// not-logged-in conclusion is trusted. A launch failure, an abnormal exit,
// an unknown output, a probe that cannot be attributed to this Runner's own
// configured command, or a timeout all report unknown with the fixed
// probe-failed reason.
//
// Coverage boundary (recorded for review): this build observes codex, the
// one provider whose CLI both documents a login-status query and carries
// reliably parseable conclusions. Claude has no native auth-status query
// this build can reliably parse, so it reports unknown with the fixed
// probe-unsupported reason; Zhipu's own login rides the configured CLI per
// model and has no independent observer, so it is omitted from the report
// (absent = unknown, never ready). The Intake entry is hosted by the Server
// process and cannot be attributed to this Runner from inside the node, so
// Intake always reports unknown with the fixed probe-unsupported reason.
// Untrusted wrappers are never queried: only the configured Team launch
// argv itself qualifies, and only when its command identity is the real
// native CLI.

import (
	"context"
	"runtime"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// capabilityProbeTimeout bounds one whole base probe pass. The status
// query carries its own tighter bound; this exists to keep a pathological
// pass from stalling the heartbeat loop, and a timeout degrades the
// affected observation to unknown with probe-failed, never to a guess.
const capabilityProbeTimeout = 2 * time.Second

// probeCapabilities observes this Runner's capability state once. It never
// returns nil: a wholly failed pass still yields a valid block whose
// observations degrade to unknown with their fixed reasons.
func (c *Client) probeCapabilities(ctx context.Context) *p.RunnerCapabilities {
	caps := c.probeBaseCapabilities(ctx)
	caps.Entries = []p.EntryCapability{c.verifyEntryCapability(ctx)}
	return caps
}

// probeBaseCapabilities observes everything without the entry probe.
func (c *Client) probeBaseCapabilities(ctx context.Context) *p.RunnerCapabilities {
	ctx, cancel := context.WithTimeout(ctx, capabilityProbeTimeout)
	defer cancel()
	caps := &p.RunnerCapabilities{}
	if plat, ok := p.ParseRunnerPlatform(p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}.String()); ok {
		caps.Platform = &plat
	}
	caps.ModelLogins = c.probeModelLogins(ctx)
	caps.Intake = &p.IntakeCapability{State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported}
	// #1079: the AI CLI and custom path blocks come from the latest
	// completed probe pass, read atomically — never probed inline, so a
	// slow CLI or filesystem cannot delay this beat. A pass still running
	// (or one that has not concluded yet) leaves the blocks omitted.
	if r := c.cliProbe.Load(); r != nil {
		caps.CLITools = r.tools
		caps.ModelCatalog = r.models
		caps.CustomPaths = r.paths
	}
	// #1082: the completed remote pass of the current pushed revision also
	// feeds the CLI blocks — a remote-only CLI (anything the local pass did
	// not observe available) updates CLITools and ModelCatalog with its
	// full availability/auth/model state, while the local CustomPaths and
	// the remote RemotePaths lists keep their own independent indexes.
	c.mergeRemoteCLIState(caps)
	return caps
}

// probeCapabilitiesCached is the heartbeat path: base observations fresh
// every beat, the platform-verify entry memoized per TTL.
func (c *Client) probeCapabilitiesCached(ctx context.Context) *p.RunnerCapabilities {
	caps := c.probeBaseCapabilities(ctx)
	caps.Entries = []p.EntryCapability{c.verifyEntryCapability(ctx)}
	return caps
}

// probeModelLogins observes every model this Runner is configured to run
// and this build can safely observe. Providers without a configured native
// CLI stay unknown — never ready, never unavailable — and providers this
// build cannot observe at all report unknown with the fixed
// probe-unsupported reason.
func (c *Client) probeModelLogins(ctx context.Context) []p.ModelLoginCapability {
	obs := []p.ModelLoginCapability{
		{ID: "openai", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported},
		{ID: "anthropic", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported},
	}
	argv, ok := c.configuredCodexArgv()
	if !ok {
		// No configured native codex command: there is no real CLI this
		// Runner could query, so openai stays unknown/probe-unsupported.
		return obs
	}
	obs[0] = probeCodexLogin(ctx, argv)
	return obs
}
