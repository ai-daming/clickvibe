//go:build darwin || linux

package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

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
	ctx, env, err := tk.prepareToolchainEnv(context.Background(), wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := runSandboxed(t, ctx, []string{"make", "--version"}, wt, env, nil)
	if err != nil || !strings.Contains(out, "Make") {
		t.Fatalf("real make failed inside the sandbox: %v, output %q", err, out)
	}
}
