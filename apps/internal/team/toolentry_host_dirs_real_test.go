//go:build darwin || linux

package team

// Real-host acceptance for #1198 wave 2 (gated, like the real provision
// tests): a genuinely installed, non-Java development tool (Node.js) is
// selected from a configured development-tool directory and actually runs
// inside the real sandbox boundary that formal checks use. Gated behind
// CV_TOOLENTRY_REAL_HOST=1 because it requires a real node installation on
// the host; without the gate it reports skipped, so unexecuted stays
// visibly unexecuted.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostDirsRealNodeFromConfiguredDir(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_HOST") != "1" {
		t.Skip("CV_TOOLENTRY_REAL_HOST=1 not set; the real-host configured-directory path was not executed here")
	}
	real, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_HOST=1 requires a real host node: %v", err)
	}
	if real, err = filepath.Abs(real); err != nil {
		t.Fatal(err)
	}
	versionOut, err := exec.Command(real, "--version").Output()
	if err != nil {
		t.Fatalf("host node --version: %v", err)
	}
	version := strings.TrimSpace(string(versionOut))
	if !strings.HasPrefix(version, "v") {
		t.Fatalf("host node reported %q", version)
	}

	clearToolchainTestEnv(t)
	// The configured directory leads selection ahead of whatever PATH the
	// run composes: the frozen snapshot names the real node's directory.
	nodeDir := filepath.Dir(real)
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{nodeDir})

	// The shared selection itself: the real configured entry is launched.
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("configured-directory node selection failed: %v", err)
	}
	defer closeFn()
	if launch[0] != real {
		t.Fatalf("launch entry = %q, want the real host node %q", launch[0], real)
	}

	// The formal-check entry, inside the real sandbox boundary: the exact
	// real node runs and reports its real version.
	res, err := tk.runCheckEvidence(context.Background(), []string{"node", "-e", "console.log('node-ok='+process.version)"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("real configured-directory check failed: %v\n%s", err, res)
	}
	if !strings.Contains(res, "node-ok="+version) {
		t.Fatalf("check output missing node-ok=%s:\n%s", version, res)
	}
	t.Logf("real configured-directory node evidence:\n%s", res)
}
