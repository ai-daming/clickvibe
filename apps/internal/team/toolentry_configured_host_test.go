//go:build darwin || linux

package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
