//go:build darwin || linux

package team

// The configured development-tool preparation fixtures (#1198): a command
// naming a supported toolenv.DevTools entry that the run's frozen
// directories carry is prepared through the same frozen precedence and
// sandboxed probe as the managed families; a name outside the
// authoritative list or a tool no configured directory carries runs
// untouched, exactly as before.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func TestDevToolFromConfiguredDirIsPreparedAndSelected(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "\x00never-matches\x00")
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	dir := filepath.Join(base, "buildtools")
	make := filepath.Join(dir, "make")
	writeRealScript(t, make, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'GNU Make 4.3'; else exit 0; fi\n")
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})

	res, err := tk.preparePlanToolchain(context.Background(), []string{"make", "all"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("configured make preparation failed: %v", err)
	}
	defer res.Close()
	if want := make; len(res.Launch) == 0 || res.Launch[0] != want {
		t.Fatalf("launch = %v, want the configured %q pinned", res.Launch, want)
	}
	// A bare pinned entry needs no PATH addition of its own (the same rule
	// as a pinned host managed family); a shell string resolves through
	// PATH, so there the configured directory leads.
	if pathAdd := pathAddition(res.Additions); pathAdd != "" {
		t.Fatalf("pinned bare entry must not add PATH, got %q", pathAdd)
	}
	shellRes, err := tk.preparePlanToolchain(context.Background(), []string{"sh", "-c", "cd . && make all"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("shell make preparation failed: %v", err)
	}
	defer shellRes.Close()
	if want := "PATH=" + dir + string(os.PathListSeparator); !strings.HasPrefix(pathAddition(shellRes.Additions), want) {
		t.Fatalf("shell additions PATH = %q, want the configured directory leading", pathAddition(shellRes.Additions))
	}
	if len(res.Selections) != 1 {
		t.Fatalf("selections = %+v, want exactly the configured make", res.Selections)
	}
	sel := res.Selections[0]
	if sel.Tool != toolenv.Tool("make") || sel.Source != execprep.SourceHost || sel.Entry != make || sel.ActualVersion != "GNU Make 4.3" {
		t.Fatalf("selection = %+v, want host make %q with the probed actual version", sel, make)
	}
}

func TestDevToolOutsideAuthoritativeListOrConfigRunsUntouched(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "\x00never-matches\x00")
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	dir := filepath.Join(base, "buildtools")
	// The configured directory carries make but not the unknown command.
	writeRealScript(t, filepath.Join(dir, "make"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'GNU Make 4.3'; fi\n")
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})

	// A command word outside the authoritative list is never prepared.
	res, err := tk.preparePlanToolchain(context.Background(), []string{"gotool", "run"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("unknown command word must run untouched: %v", err)
	}
	defer res.Close()
	if strings.Join(res.Launch, "\x00") != "gotool\x00run" || len(res.Selections) != 0 || len(res.Additions) != 0 {
		t.Fatalf("unknown command word was rewritten: launch=%v selections=%v additions=%v", res.Launch, res.Selections, res.Additions)
	}

	// A supported tool no configured directory carries runs untouched too.
	res2, err := tk.preparePlanToolchain(context.Background(), []string{"cmake", ".."}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("unconfigured supported tool must run untouched: %v", err)
	}
	defer res2.Close()
	if strings.Join(res2.Launch, "\x00") != "cmake\x00.." || len(res2.Selections) != 0 {
		t.Fatalf("unconfigured supported tool was rewritten: launch=%v selections=%v", res2.Launch, res2.Selections)
	}
}

func TestDevToolUnusableConfiguredCandidateFailsPreStartWithCause(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "buildtools")
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	dir := filepath.Join(base, "buildtools")
	writeRealScript(t, filepath.Join(dir, "make"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'GNU Make 4.3'; fi\n")
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})
	res, err := tk.preparePlanToolchain(context.Background(), []string{"make", "all"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	defer func() {
		if res.Close != nil {
			res.Close()
		}
	}()
	if err == nil {
		t.Fatal("a configured candidate the real sandbox refuses must fail the command pre-start")
	}
	for _, want := range []string{"make", "sandbox launch", "sandbox refused the marked program"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("pre-start refusal must record the %q phase/cause, got: %v", want, err)
		}
	}
}

// TestMemberToolchainSharedEntryAcrossRolesAndCustomMembers pins the shared
// member entry (#1164): Lead, Worker, Reviewer and any custom member — an
// existing specialist or a newly configured one — launch through the same
// assembleMemberToolchains over the same frozen snapshot, so the declared
// families resolve identically regardless of the member's id or role.
func TestMemberToolchainSharedEntryAcrossRolesAndCustomMembers(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	dir := filepath.Join(base, "tools")
	nodeBin := filepath.Join(dir, "node")
	writeRealScript(t, nodeBin, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; fi\n")
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	t.Setenv("PATH", emptyHostPath(t))

	for _, id := range []string{"lead", "w1", "reviewer", "pi", "risk"} {
		asm := tk.assembleMemberToolchains(context.Background(), wt, tmp, []string{"TMPDIR=" + tmp})
		asm.close()
		if len(asm.selections) != 1 {
			t.Fatalf("member %s selections = %+v, want exactly the declared Node.js family", id, asm.selections)
		}
		sel := asm.selections[0]
		if sel.Tool != toolenv.Node || sel.Source != "host" || sel.Entry != nodeBin {
			t.Fatalf("member %s selection = %+v, want host node %q", id, sel, nodeBin)
		}
	}
}

// TestDevToolsRealMakeFromConfiguredDir is the gated real-host acceptance
// for the configured development-tool preparation: a genuinely installed
// make (/usr/bin/make on this host) is selected from a configured
// development-tool directory and actually runs inside the real sandbox
// boundary, beyond the managed families.
func TestDevToolsRealMakeFromConfiguredDir(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_HOST") != "1" {
		t.Skip("CV_TOOLENTRY_REAL_HOST=1 not set; the real-host development-tool path was not executed here")
	}
	real, err := exec.LookPath("make")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_HOST=1 requires a real host make: %v", err)
	}
	if real, err = filepath.Abs(real); err != nil {
		t.Fatal(err)
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{filepath.Dir(real)})
	res, err := tk.preparePlanToolchain(context.Background(), []string{"make", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err != nil {
		t.Fatalf("real configured make preparation failed: %v", err)
	}
	defer res.Close()
	if res.Launch[0] != real {
		t.Fatalf("launch = %v, want the real host make %q", res.Launch, real)
	}
	if len(res.Selections) != 1 || res.Selections[0].Entry != real || res.Selections[0].ActualVersion == "" {
		t.Fatalf("selections = %+v, want the real host make with a probed version", res.Selections)
	}
	t.Logf("real configured-directory make evidence: selections=%+v launch=%v", res.Selections, res.Launch)
}
