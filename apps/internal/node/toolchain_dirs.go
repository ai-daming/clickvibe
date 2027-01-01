package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Issue #1198 wave 1: the Runner→Team development-tool directory contract.
// The Team's tool selection (later waves) consumes the development-tool
// directories currently in effect for this installation. This file is the
// one source of that snapshot: the console's currently pushed toolchain
// entries first, in their pushed order, then the Runner's own
// toolchain_paths declarations, in configured order.
//
// The snapshot is data only. It reuses the shared probe path resolution
// (#1079 ResolveDeclaredPath) against the Runner's home, so both sources
// keep their existing accepted declaration forms; it never depends on the
// asynchronous probe's results — an unprobed or probed-unavailable
// directory still appears, and an unresolvable declaration contributes
// nothing (the probe reports its own reason separately). AI CLI paths
// (PathKindCLI) stay fully independent and never enter this snapshot.
//
// Precedence is this wave's stated choice — no earlier rule combined the
// two sources into one ordered list, the probe reports them as two
// separately indexed lists. Console entries first, local entries after,
// keeps the console's authoritative order stable when a local declaration
// is edited, and a console clear removes only console entries: the local
// declarations keep applying unchanged.

// toolchainDirsSnapshot freezes one immutable snapshot from one pushed
// configuration (nil or pre-configuration keeps local declarations only)
// and the Runner's local declarations. The returned value owns its slices;
// later configuration changes never mutate a snapshot already handed out.
func toolchainDirsSnapshot(cfg Config, pushed *p.ExpectedPathConfig, home string) *p.ToolchainDirs {
	snap := &p.ToolchainDirs{}
	if pushed != nil && pushed.Revision >= 1 {
		snap.Revision = pushed.Revision
		for _, e := range pushed.Paths {
			if e.Kind != p.PathKindToolchain {
				continue
			}
			snap.Dirs = appendResolvedDir(snap.Dirs, e.Path, home)
		}
	}
	for _, decl := range cfg.ToolchainPaths {
		snap.Dirs = appendResolvedDir(snap.Dirs, decl, home)
	}
	return snap
}

// appendResolvedDir resolves one declaration against home and appends it;
// an unresolvable declaration contributes nothing.
func appendResolvedDir(dirs []string, decl, home string) []string {
	resolved, err := ResolveDeclaredPath(decl, home)
	if err != nil {
		return dirs
	}
	return append(dirs, resolved)
}

// toolchainDirs reads the snapshot for one claim dispatch: the live pushed
// configuration exactly as the heartbeat last installed it, and the
// Runner's local declarations. Called at dispatch time, so a
// newly-started Team always reads the latest revision.
func (c *Client) toolchainDirs(cfg Config) *p.ToolchainDirs {
	home, _ := os.UserHomeDir()
	return toolchainDirsSnapshot(cfg, c.pathsCfg.Load(), home)
}

// publishToolchainDirs writes the Runner's current effective snapshot —
// the pushed configuration exactly as the heartbeat last installed it,
// plus the Runner's local declarations — to the shared Runner→Team live
// source (team.ToolchainDirsFile in the runtime root, the parent of every
// claim directory). Every active Team reads it at each new execution, so
// a downlink update or clear applies to the executions after it without a
// restart.
//
// The write is atomic: the body is spooled to a temporary file in the same
// directory and renamed over the target, so a Team's read always sees one
// whole publication — never a truncated mix. A publication failure keeps
// the previous file in place and marks pathsPublishDirty: the same
// revision's resend, or any later beat, republishes until it succeeds. The
// Team applies every whole, successful read as its current state — there
// is no revision gate on the read side — so a failed publication never
// leaves a since-revoked list in effect indefinitely. The runtime root is
// Runner-owned spool space outside the member workspace and outside the
// sandbox's writable set: a workspace cannot forge this file to gain
// extra sandbox access.
func (c *Client) publishToolchainDirs() {
	c.pathsMu.Lock()
	defer c.pathsMu.Unlock()
	c.publishToolchainDirsLocked()
}

// publishToolchainDirsLocked is the single effective boundary of the
// Runner→Team live source: the caller holds pathsMu, so an install and its
// publication are one ordered step and two publications can never
// interleave. Each publication captures the configuration installed last
// under the same lock, so an older capture can never rename over a newer
// one and the file always holds the snapshot of the newest installed
// configuration. A publication failure keeps the previous file in place
// and marks pathsPublishDirty: the same revision's resend, or any later
// beat, republishes until it succeeds.
func (c *Client) publishToolchainDirsLocked() {
	home, _ := os.UserHomeDir()
	snap := toolchainDirsSnapshot(Config{ToolchainPaths: c.toolchainPaths}, c.pathsCfg.Load(), home)
	path := filepath.Join(c.dir, team.ToolchainDirsFile)
	b, err := json.Marshal(snap)
	if err != nil {
		c.pathsPublishDirty.Store(true)
		c.bgLog.Warn("toolchain-dirs publish", "err", err)
		return
	}
	tmp, err := os.CreateTemp(c.dir, "."+team.ToolchainDirsFile+"-*")
	if err != nil {
		c.pathsPublishDirty.Store(true)
		c.bgLog.Warn("toolchain-dirs publish", "err", err)
		return
	}
	name := tmp.Name()
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(name)
		c.pathsPublishDirty.Store(true)
		c.bgLog.Warn("toolchain-dirs publish", "err", errors.Join(werr, cerr))
		return
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		c.pathsPublishDirty.Store(true)
		c.bgLog.Warn("toolchain-dirs publish", "err", err)
		return
	}
	c.pathsPublishDirty.Store(false)
}
