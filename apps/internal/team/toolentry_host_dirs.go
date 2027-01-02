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
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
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

// toolchainCandidatePath reports the launch-effective PATH the shared
// candidate strategy's PATH fallback searches: an explicit PATH already
// composed for this run — including an explicitly emptied one — otherwise
// the host PATH. The same rule the shared execprep preparation applies.
func toolchainCandidatePath(env []string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "PATH" {
			return v
		}
	}
	return os.Getenv("PATH")
}

// toolchainHostCandidates returns the absolute host binaries to consider
// for one tool, in the shared candidate strategy's selection order: the
// frozen development-tool directories first, in the snapshot's precedence
// order, then the launch-effective controlled PATH (an explicit PATH
// already composed for this run, otherwise the host PATH, filtered through
// procenv.ControlledPath — never the raw ambient process PATH, the same
// authorized-directory rule the shared execprep preparation applies). An
// absent snapshot yields exactly the PATH candidates, so the behavior
// without a snapshot is unchanged. Every candidate still goes through the
// same probe, compatibility rule and sibling check; the first usable one
// wins and an incompatible or unprovable one falls through.
func toolchainHostCandidates(dirs []string, probeBin, wt string, env []string) []string {
	var out []string
	for _, dir := range dirs {
		if p, ok := toolchainDirExecutable(dir, probeBin); ok {
			out = append(out, p)
		}
	}
	for _, dir := range procenv.ControlledPath(wt, nil, filepath.SplitList(toolchainCandidatePath(env))) {
		if p, ok := toolchainDirExecutable(dir, probeBin); ok {
			out = append(out, p)
		}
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

// configuredManagedFamilies detects a configured family without treating a
// companion launcher as a standalone tool or an independent runtime.
func configuredManagedFamilies(dirs []string) map[toolenv.Tool]bool {
	families := map[toolenv.Tool]bool{}
	for _, family := range memberResolutionOrder {
		names := managedFamilyEntries(family)
		for _, dir := range dirs {
			for _, name := range names {
				if _, found := toolchainDirExecutable(dir, name); found {
					families[family] = true
					break
				}
			}
			if families[family] {
				break
			}
		}
	}
	return families
}

func managedFamilyEntries(family toolenv.Tool) []string {
	if family == toolenv.JDK {
		return []string{"java", "javac"}
	}
	return append([]string{planEntryForFamily(family)}, memberToolCompanions(family)...)
}

func memberToolCompanions(family toolenv.Tool) []string {
	switch family {
	case toolenv.Go:
		return []string{"gofmt"}
	case toolenv.Node:
		return []string{"npm", "npx", "corepack"}
	}
	return nil
}
