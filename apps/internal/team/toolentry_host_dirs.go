package team

// Issue #1198 wave 2: consumption of the frozen development-tool directory
// snapshot. The Runner hands every Team its effective development-tool
// directories (Job.ToolchainDirs: the console's pushed entries first, in
// pushed order, then the Runner's local toolchain_paths declarations, in
// configured order; AI CLI paths never appear in the snapshot). This file
// is the consumption point of the shared tool selection used by every
// member launch and every formal check: a host tool is looked up in the
// configured directories first, in that precedence order, and only when no
// configured directory carries it does the ambient PATH decide. A newer
// claim carries a newer snapshot, so a newly-started Team always selects
// under the latest effective configuration; an update or clear of the
// pushed entries changes only those entries and never the local ones.
//
// The lookup grants nothing by itself: the selected entry travels through
// the ordinary resolution (probe, compatibility rule, sibling check) and
// reaches the sandbox only as the same minimal read grant any other host
// selection gets — the exact entry file, or the resolved JDK home for a
// host JDK. No configured directory is ever opened to the sandbox as a
// whole, and role permissions are untouched.

import (
	"os"
	"os/exec"
	"path/filepath"
)

// toolchainDirExecutable returns the absolute path of one executable the
// configured directory offers, or ok=false when it does not carry one: a
// missing, non-file or non-executable match never counts as a candidate.
func toolchainDirExecutable(dir, name string) (string, bool) {
	p := filepath.Join(dir, name+exeSuffix())
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return "", false
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return p, true
}

// toolchainHostCandidates returns the absolute host binaries to consider
// for one tool, in selection order: the frozen development-tool directories
// first, in the snapshot's precedence order, then the ambient PATH
// selection. An absent snapshot yields exactly the PATH candidate, so the
// behavior without a snapshot is unchanged. Every candidate still goes
// through the same probe, compatibility rule and sibling check; the first
// usable one wins and an incompatible or unprovable one falls through.
func toolchainHostCandidates(dirs []string, probeBin string) []string {
	var out []string
	for _, dir := range dirs {
		if p, ok := toolchainDirExecutable(dir, probeBin); ok {
			out = append(out, p)
		}
	}
	if host, err := exec.LookPath(probeBin); err == nil {
		if abs, absErr := filepath.Abs(host); absErr == nil {
			host = abs
		}
		out = append(out, host)
	}
	return out
}

// toolchainDirJavaCandidates returns the java executables the frozen
// development-tool directories offer, in the snapshot's precedence order.
// The caller probes every candidate under the effective environment through
// the same bounded JDK candidate flow as any other host source.
func toolchainDirJavaCandidates(dirs []string) []string {
	var out []string
	for _, dir := range dirs {
		if p, ok := toolchainDirExecutable(dir, "java"); ok {
			out = append(out, p)
		}
	}
	return out
}
