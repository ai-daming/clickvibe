//go:build darwin || linux

package team

// The shared candidate strategy acceptance (#1198 wave 3): the formal
// checks and every role launch decide their tool selection through one
// ordered candidate strategy — the frozen development-tool directories in
// precedence order, then the launch-effective controlled PATH — with every
// candidate verified by the same probe, compatibility rule and real
// sandbox launch, a refused candidate falling through to the next one, and
// the recorded causes naming what failed where. The tests keep the raw
// command output and the recorded causes as evidence.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"encoding/json"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// candidateNodeDir writes one configured directory carrying a fake node
// with the given version and returns the directory and the entry path.
func candidateNodeDir(t *testing.T, base, name, version string) (string, string) {
	t.Helper()
	dir := filepath.Join(base, name)
	node := filepath.Join(dir, "node")
	writeRealScript(t, node, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo "+version+"; fi\n")
	return dir, node
}

// TestFormalCheckAndRoleShareCandidateOrder pins the one candidate
// strategy across the two entry surfaces: the formal-check Go/Node path
// (the shared execprep preparation) and the role command entry resolve the
// same ordered candidates and select the same file.
func TestFormalCheckAndRoleShareCandidateOrder(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	// Frozen precedence order: the first configured directory wins over a
	// later compatible one; the third is incompatible and must lose to the
	// compatible first regardless of position.
	first, firstNode := candidateNodeDir(t, base, "first-tools", "v"+execprep.DefaultNodeVersion)
	_, oldNode := candidateNodeDir(t, base, "old-tools", "v20.18.0")

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{first, filepath.Dir(oldNode)})

	// The formal-check Go/Node path (the shared execprep preparation with
	// the candidate seams).
	res, err := tk.prepareToolchain(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("formal-check path preparation failed: %v", err)
	}
	defer res.Close()
	canonical, err := filepath.EvalSymlinks(firstNode)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Selections) != 1 || res.Selections[0].Entry != canonical {
		t.Fatalf("formal-check path selection = %+v, want the first configured candidate %q", res.Selections, firstNode)
	}

	// The role command entry selects the same file through the same
	// strategy.
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("role path preparation failed: %v", err)
	}
	defer closeFn()
	if launch[0] != firstNode {
		t.Fatalf("role path launch = %q, want the same first configured candidate %q", launch[0], firstNode)
	}
}

// TestFormalCheckConfigFirstIncompatibleFallsToNext drives the real formal
// check entry: the first configured candidate is incompatible, the second
// is compatible, and the check runs the second candidate's binary inside
// the real boundary — with its raw output kept as evidence.
func TestFormalCheckConfigFirstIncompatibleFallsToNext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	old, _ := candidateNodeDir(t, base, "old-tools", "v20.18.0")
	cur, _ := candidateNodeDir(t, base, "cur-tools", "v"+execprep.DefaultNodeVersion)

	tk, wt, _ := unitToolchainTeamWithDirs(t, "", []string{old, cur})
	sink := &memSink{}
	sink.artifactRoot = t.TempDir()
	tk.sink = sink
	res, err := tk.runCheckEvidence(context.Background(), []string{"node", "--version"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("formal check with an incompatible first configured candidate: %v", err)
	}
	if !strings.Contains(res, execprep.DefaultNodeVersion) || !strings.Contains(res, "v"+execprep.DefaultNodeVersion) {
		t.Fatalf("check output missing the second candidate's version:\n%s", res)
	}
	if strings.Contains(res, "v20.18.0") {
		t.Fatalf("check output shows the refused first candidate:\n%s", res)
	}
	t.Logf("formal check raw output (second configured candidate):\n%s", res)
}

// TestConfiguredDirsUpdateAndRemovalFollowSnapshot pins the frozen
// snapshot as the one effective state: a configured directory is selected
// once published, a broken later entry falls through to the usable one,
// and a removal returns the selection to the unchanged managed fallback.
func TestConfiguredDirsUpdateAndRemovalFollowSnapshot(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	configured, configuredNode := candidateNodeDir(t, base, "configured-tools", "v"+execprep.DefaultNodeVersion)
	canonicalConfiguredNode, err := filepath.EvalSymlinks(configuredNode)
	if err != nil {
		t.Fatal(err)
	}

	broken, _ := candidateNodeDir(t, base, "broken-tools", "")

	// The controlled PATH fallback: a usable host node no configured
	// directory carries. Host-only preparation (#1222) has no managed
	// fallback to race against it.
	fallbackBin := filepath.Join(base, "fallback-bin")
	fakeHostBin(t, fallbackBin, "node", "v"+execprep.DefaultNodeVersion)
	t.Setenv("PATH", fallbackBin)
	tk, wt, tmp := unitToolchainTeam(t, "")
	publish := func(rev int64, dirs ...string) {
		t.Helper()
		body, err := json.Marshal(&p.ToolchainDirs{Revision: rev, Dirs: dirs})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(tk.dir), ToolchainDirsFile), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	selectEntry := func(stage string) execprep.Selection {
		t.Helper()
		res, err := tk.prepareToolchain(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: preparation failed: %v", stage, err)
		}
		defer res.Close()
		if len(res.Selections) != 1 {
			t.Fatalf("%s: selections = %+v, want one", stage, res.Selections)
		}
		return res.Selections[0]
	}

	// Unchanged fallback without any configured directory: the controlled
	// PATH decides.
	sel := selectEntry("no snapshot")
	if sel.Source != execprep.SourceHost {
		t.Fatalf("no-snapshot selection = %+v, want the controlled PATH host fallback", sel)
	}
	if want, _ := filepath.Abs(filepath.Join(fallbackBin, "node")); sel.Entry != want {
		t.Fatalf("no-snapshot entry = %q, want the fallback host node %q", sel.Entry, want)
	}

	// Publication: the configured directory decides ahead of the managed
	// supply.
	publish(1, configured)
	sel = selectEntry("published")
	if sel.Source != execprep.SourceHost || sel.Entry != canonicalConfiguredNode {
		t.Fatalf("published selection = %+v, want the configured host node %q", sel, configuredNode)
	}

	// Update with a broken entry ahead of the usable one: the usable one
	// wins.
	publish(2, broken, configured)
	sel = selectEntry("updated")
	if sel.Source != execprep.SourceHost || sel.Entry != canonicalConfiguredNode {
		t.Fatalf("updated selection = %+v, want the usable configured node %q", sel, configuredNode)
	}

	// Removal: the unchanged controlled PATH fallback decides again.
	publish(3)
	sel = selectEntry("removed")
	if sel.Source != execprep.SourceHost {
		t.Fatalf("removed selection = %+v, want the controlled PATH host fallback", sel)
	}
	if want, _ := filepath.Abs(filepath.Join(fallbackBin, "node")); sel.Entry != want {
		t.Fatalf("removed entry = %q, want the fallback host node %q", sel.Entry, want)
	}
}

// TestMemberLaunchConfiguredDevToolLeadsPath uses the real member launch with a local model fixture.
func TestMemberLaunchConfiguredDevToolLeadsPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	toolDir := filepath.Join(base, "buildtools")
	entry := filepath.Join(toolDir, "univtool")
	writeRealScript(t, entry, "#!/bin/sh\necho \"univtool-ok args=$*\"\n")
	entry, err := filepath.EvalSymlinks(entry)
	if err != nil {
		t.Fatal(err)
	}

	tm, sink := cvSessionTeam(t, nil)
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 1, Dirs: []string{toolDir}}
	bin := cvSessionModelCLI(t, "echo \"tool=$(command -v univtool)\"\nunivtool member-build\n")
	wt := t.TempDir()
	if err := cvSessionRun(t, tm, "w1", bin, wt); err != nil {
		t.Fatalf("real member launch: %v; notes: %v", err, cvSessionNotes(sink))
	}
	report := cvSessionReport(t, tm, "w1")
	if !strings.Contains(report, "tool="+entry) {
		t.Fatalf("member did not resolve the configured tool: report:\n%s", report)
	}
	if !strings.Contains(report, "univtool-ok args=member-build") {
		t.Fatalf("member did not run the configured tool: report:\n%s", report)
	}
	t.Logf("member launch report (configured dev tool):\n%s", report)
}

// candidateMakeDir writes one configured directory carrying a fake make
// that reports its own path, and returns the directory and the entry path.
func candidateMakeDir(t *testing.T, base, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(base, name)
	make := filepath.Join(dir, "make")
	writeRealScript(t, make, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo \"GNU Make 4.3 ($0)\"; fi\n")
	return dir, make
}

// TestStageDevToolBinOnlyOnMutualShadowing pins the staging rule: two
// selected entries in different directories stage a bin directory of
// symlinks only when one selected directory also carries the other tool's
// name — the one shape a directory order cannot express — and the common
// case creates nothing.
func TestStageDevToolBinOnlyOnMutualShadowing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the staging is a Unix symlink directory")
	}
	base := t.TempDir()
	tmp := filepath.Join(base, "tmp")
	dirA := filepath.Join(base, "dir-a")
	dirB := filepath.Join(base, "dir-b")
	writeRealScript(t, filepath.Join(dirA, "cmake"), "#!/bin/sh\n")
	writeRealScript(t, filepath.Join(dirB, "make"), "#!/bin/sh\n")

	// cmake selected from A, make selected from B: no directory carries the
	// other tool's name, so the plain directory PATH already expresses the
	// selection and no staging directory is created.
	entries := []string{filepath.Join(dirA, "cmake"), filepath.Join(dirB, "make")}
	stage, err := stageToolEntries(entries, []string{dirA, dirB}, tmp, false)
	if err != nil {
		t.Fatal(err)
	}
	if stage != "" {
		t.Fatalf("no mutual shadowing must stage nothing, got %q", stage)
	}

	// A also carries make: A's make could shadow B's selected make on a
	// plain directory PATH, so the selected entries are staged.
	writeRealScript(t, filepath.Join(dirA, "make"), "#!/bin/sh\n")
	stage, err = stageToolEntries(entries, []string{dirA, dirB}, tmp, false)
	if err != nil {
		t.Fatal(err)
	}
	if stage == "" {
		t.Fatal("a selected directory carrying the other tool's name must stage the entries")
	}
	for name, want := range map[string]string{"make": entries[1], "cmake": entries[0]} {
		got, err := os.Readlink(filepath.Join(stage, name))
		if err != nil {
			t.Fatalf("staged %s: %v", name, err)
		}
		if got != want {
			t.Fatalf("staged %s links to %q, want the selected entry %q", name, got, want)
		}
	}
}

// TestMemberShellUsesConfiguredDirectoryOrder proves that a shell sees
// the configured precedence for each executable it finds.
func TestMemberShellUsesConfiguredDirectoryOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	dirA := filepath.Join(base, "dir-a")
	dirB := filepath.Join(base, "dir-b")
	writeRealScript(t, filepath.Join(dirA, "make"), "#!/bin/sh\necho from-first-make\n")
	writeRealScript(t, filepath.Join(dirB, "make"), "#!/bin/sh\necho from-second-make\n")
	writeRealScript(t, filepath.Join(dirB, "cmake"), "#!/bin/sh\necho from-second-cmake\n")
	tm, sink := cvSessionTeam(t, nil)
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 1, Dirs: []string{dirA, dirB}}
	bin := cvSessionModelCLI(t, "make all\ncmake build")
	if err := cvSessionRun(t, tm, "w1", bin, t.TempDir()); err != nil {
		t.Fatalf("real member launch: %v; notes: %v", err, cvSessionNotes(sink))
	}
	report := cvSessionReport(t, tm, "w1")
	if !strings.Contains(report, "from-first-make") || strings.Contains(report, "from-second-make") ||
		!strings.Contains(report, "from-second-cmake") {
		t.Fatalf("shell did not follow configured PATH order:\n%s", report)
	}
}
