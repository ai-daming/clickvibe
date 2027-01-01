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
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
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
	if len(res.Selections) != 1 || res.Selections[0].Entry != firstNode {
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

// TestDevToolConfiguredCandidatesBothOrders pins the configured
// development tool through the shared strategy in both orders: a
// boundary-refused first candidate falls through to the usable second, and
// a usable first is selected without needing the second; every refused
// candidate's phase and cause is recorded.
func TestDevToolConfiguredCandidatesBothOrders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "unusable")
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	unusable := filepath.Join(base, "unusable-tools")
	good, goodMake := candidateMakeDir(t, base, "good-tools")
	writeRealScript(t, filepath.Join(unusable, "make"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'GNU Make 4.3'; fi\n")

	// Bad first, good second: the second candidate wins.
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{unusable, good})
	res, err := tk.preparePlanToolchain(context.Background(), []string{"make", "all"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("the usable configured make must win after the boundary refusal: %v", err)
	}
	defer res.Close()
	if res.Launch[0] != goodMake {
		t.Fatalf("launch = %v, want the second configured candidate %q", res.Launch, goodMake)
	}

	// Good first, unusable second: the first wins without the second.
	good2, good2Make := candidateMakeDir(t, base, "good-tools-2")
	unusable2 := filepath.Join(base, "unusable-tools-2")
	writeRealScript(t, filepath.Join(unusable2, "make"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'GNU Make 4.3'; fi\n")
	tk2, wt2, tmp2 := unitToolchainTeamWithDirs(t, "", []string{good2, unusable2})
	res2, err := tk2.preparePlanToolchain(context.Background(), []string{"make", "all"}, wt2, tmp2, []string{"TMPDIR=" + tmp2}, nil, nil, nil)
	if err != nil {
		t.Fatalf("the usable first candidate must win without the second: %v", err)
	}
	defer res2.Close()
	if res2.Launch[0] != good2Make {
		t.Fatalf("launch = %v, want the first configured candidate %q", res2.Launch, good2Make)
	}

	// Every candidate refused: pre-start failure naming both phases and
	// causes.
	tk3, wt3, tmp3 := unitToolchainTeamWithDirs(t, "", []string{unusable, unusable2})
	_, err = tk3.preparePlanToolchain(context.Background(), []string{"make", "all"}, wt3, tmp3, []string{"TMPDIR=" + tmp3}, nil, nil, nil)
	if err == nil {
		t.Fatal("every candidate refused must fail the command pre-start")
	}
	if n := strings.Count(err.Error(), "sandbox refused the marked program"); n != 2 {
		t.Fatalf("refusal must record both candidates' causes, got %d: %v", n, err)
	}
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
	broken, _ := candidateNodeDir(t, base, "broken-tools", "v20.18.0")

	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		release := fakeRelease(t, root, spec)
		return &provision.Installation{Dir: release}, nil
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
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

	// Unchanged fallback without any configured directory: the managed
	// release decides.
	sel := selectEntry("no snapshot")
	if sel.Source != execprep.SourceManaged || sel.Release == "" {
		t.Fatalf("no-snapshot selection = %+v, want the managed release fallback", sel)
	}

	// Publication: the configured directory decides ahead of the managed
	// supply.
	publish(1, configured)
	sel = selectEntry("published")
	if sel.Source != execprep.SourceHost || sel.Entry != configuredNode {
		t.Fatalf("published selection = %+v, want the configured host node %q", sel, configuredNode)
	}

	// Update with a broken entry ahead of the usable one: the usable one
	// wins.
	publish(2, broken, configured)
	sel = selectEntry("updated")
	if sel.Source != execprep.SourceHost || sel.Entry != configuredNode {
		t.Fatalf("updated selection = %+v, want the usable configured node %q", sel, configuredNode)
	}

	// Removal: the unchanged managed fallback decides again.
	publish(3)
	sel = selectEntry("removed")
	if sel.Source != execprep.SourceManaged || sel.Release == "" {
		t.Fatalf("removed selection = %+v, want the managed release fallback", sel)
	}
}

// TestMemberLaunchConfiguredDevToolLeadsPath launches a member through the
// real product entry with a locally controlled model CLI stand-in (the
// only replaced part): the configured development tool the frozen
// directories carry is verified through the shared strategy, its exact
// entry travels as the read grant, and the member resolves it ahead of the
// ambient PATH.
func TestMemberLaunchConfiguredDevToolLeadsPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	makeDir, makeBin := candidateMakeDir(t, base, "buildtools")

	tm, sink := cv1164Team(t, filepath.Join(t.TempDir(), "tools"))
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 1, Dirs: []string{makeDir}}
	bin := cv1164ModelCLI(t, "echo \"make=$(command -v make)\"\nmake --version\n")
	wt := t.TempDir()
	if err := cv1164Run(t, tm, "w1", bin, wt); err != nil {
		t.Fatalf("real member launch: %v; notes: %v", err, cv1164Notes(sink))
	}
	report := cv1164Report(t, tm, "w1")
	if !strings.Contains(report, "make="+makeBin) {
		t.Fatalf("member did not resolve the configured make: report:\n%s", report)
	}
	if !strings.Contains(report, "GNU Make 4.3 ("+makeBin+")") {
		t.Fatalf("member did not run the configured make: report:\n%s", report)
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
	reqs := []*devToolRequirement{
		{name: "cmake", binDir: dirA, entry: filepath.Join(dirA, "cmake")},
		{name: "make", binDir: dirB, entry: filepath.Join(dirB, "make")},
	}
	stage, err := stageDevToolBin(reqs, tmp)
	if err != nil {
		t.Fatal(err)
	}
	if stage != "" {
		t.Fatalf("no mutual shadowing must stage nothing, got %q", stage)
	}

	// A also carries make: A's make could shadow B's selected make on a
	// plain directory PATH, so the selected entries are staged.
	writeRealScript(t, filepath.Join(dirA, "make"), "#!/bin/sh\n")
	stage, err = stageDevToolBin(reqs, tmp)
	if err != nil {
		t.Fatal(err)
	}
	if stage == "" {
		t.Fatal("a selected directory carrying the other tool's name must stage the entries")
	}
	for name, want := range map[string]string{"make": reqs[1].entry, "cmake": reqs[0].entry} {
		got, err := os.Readlink(filepath.Join(stage, name))
		if err != nil {
			t.Fatalf("staged %s: %v", name, err)
		}
		if got != want {
			t.Fatalf("staged %s links to %q, want the selected entry %q", name, got, want)
		}
	}
}

// TestMemberShellResolvesSelectedEntriesAcrossShadowedDirs drives the real
// member entry (#1198): A's make is refused by the real boundary and B's
// make is selected, while A's cmake is selected. A shell string inside the
// member must resolve make to B's selected entry — never A's refused one
// just because A also holds the selected cmake — and cmake to A's entry.
func TestMemberShellResolvesSelectedEntriesAcrossShadowedDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "broken-make")
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	dirA := filepath.Join(base, "dir-a")
	brokenMake := filepath.Join(dirA, "make")
	writeRealScript(t, brokenMake, "#!/bin/sh\nexit 3\n")
	cmakeBin := filepath.Join(dirA, "cmake")
	writeRealScript(t, cmakeBin, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo \"cmake version 3.29 ($0)\"; fi\n")
	_, makeBin := candidateMakeDir(t, base, "dir-b")

	tm, sink := cv1164Team(t, filepath.Join(t.TempDir(), "tools"))
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 1, Dirs: []string{dirA, filepath.Dir(makeBin)}}
	bin := cv1164ModelCLI(t, "echo \"make=$(command -v make)\"\nmake --version\necho \"cmake=$(command -v cmake)\"\ncmake --version\n")
	wt := t.TempDir()
	if err := cv1164Run(t, tm, "w1", bin, wt); err != nil {
		t.Fatalf("real member launch: %v; notes: %v", err, cv1164Notes(sink))
	}
	report := cv1164Report(t, tm, "w1")
	t.Logf("member launch report (shadowed dirs):\n%s", report)
	if strings.Contains(report, brokenMake) {
		t.Fatalf("the shell resolved the refused A make; report:\n%s", report)
	}
	if !strings.Contains(report, "GNU Make 4.3") {
		t.Fatalf("the shell must actually run the selected make; report:\n%s", report)
	}
	// The staged entries are the isolation: each command name resolves
	// through one symlink to exactly the entry the shared candidate strategy
	// verified — B's make, never A's refused one beside A's selected cmake.
	stage := filepath.Join(tm.dir, "tmp", "w1", "devtool-bin")
	for name, want := range map[string]string{"make": makeBin, "cmake": cmakeBin} {
		got, err := os.Readlink(filepath.Join(stage, name))
		if err != nil {
			t.Fatalf("staged %s: %v", name, err)
		}
		if got != want {
			t.Fatalf("staged %s links to %q, want the selected entry %q", name, got, want)
		}
	}
	if !strings.Contains(report, "cmake version 3.29") {
		t.Fatalf("the shell must actually run the selected cmake; report:\n%s", report)
	}
}
