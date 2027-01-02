package node

// Liveness reporting: an independent loop posts a RunnerSnapshot to
// /api/v1/exec/heartbeat — first immediately, then one per interval. It
// reuses the client's single-shot send (wait=false), so every failure — an
// old Server's 404, a stuck Server — stays one bounded, sanitized attempt
// that never affects claiming or renewal. The active sample comes from
// Serve's atomic; this loop never probes the .team locks itself. once mode
// has no claim loop and never registers.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"runtime/debug"
	"sync/atomic"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	heartbeatInterval = 10 * time.Second // the contract's cadence
	heartbeatTimeout  = 3 * time.Second  // each attempt's own bound
)

// RunnerID is the opaque node identity, shared with the Server so a
// colocated install can be recognised by id alone (never by path).: the 16 lower hex chars of
// SHA256(hostname+NUL+runtime) — stable across restarts of one runtime,
// distinct across hosts and runtime roots.
func RunnerID(runtime string) string {
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(host + "\x00" + runtime))
	return hex.EncodeToString(sum[:8])
}

// runnerVersion follows the contract's order: the build's VCS short
// revision, else the module version, else dev.
func runnerVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 7 {
			return s.Value[:7]
		}
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	return "dev"
}

// reportLoop beats until ctx is done. The identity fields are fixed once by
// Serve; every beat reads Serve's latest active sample, probes the Runner's
// real capability state (#1064, bounded and side-effect-free) and logs one
// line per failure episode.
func reportLoop(ctx context.Context, c *Client, base p.RunnerSnapshot, active *atomic.Int64) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	logged := false
	for {
		snap := base
		snap.Active = int(active.Load())
		// #1064: a fresh bounded probe every beat; a failed observation
		// degrades inside the block to unknown with its fixed reason and
		// never fabricates ready. The probe can never panic its way past a
		// beat.
		snap.Capabilities = c.probeCapabilitiesCached(ctx)
		if state := c.serviceProbe.Load(); state != nil {
			snap.Capabilities.TaskServices = *state
		}
		attempt, cancel := context.WithTimeout(ctx, heartbeatTimeout)
		err := c.sendHeartbeat(attempt, snap)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if c.reportFault != nil {
			c.reportFault("heartbeat", err)
		}
		if err != nil {
			if !logged {
				c.bgLog.Warn("heartbeat", "err", err)
				logged = true
			}
		} else {
			logged = false
		}
		select {
		case <-ctx.Done():
			return
		case <-c.beatNow: // a completed path probe reports without waiting the interval
		case <-ticker.C:
		}
	}
}
