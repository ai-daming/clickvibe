package node

import (
	"os"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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
