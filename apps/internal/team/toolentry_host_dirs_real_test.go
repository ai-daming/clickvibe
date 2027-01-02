//go:build darwin || linux

package team

// Real-host acceptance for #1198 (gated, like the real provision tests):
// a genuinely installed, non-Java development tool (Node.js) is selected
// from a configured development-tool directory and actually runs inside
// the real sandbox boundary that formal checks and every member launch
// use. Gated behind CV_TOOLENTRY_REAL_HOST=1 because it requires a real
// node installation on the host; without the gate it reports skipped, so
// unexecuted stays visibly unexecuted.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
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
	// The real-host fixture verifies candidates through the actual
	// platform boundary, not the unit fixtures' direct probe.
	useRealSandboxProbe(t)
	// The default ambient PATH of this run is a distinguished empty
	// directory: a PATH hit could never supply node here, so every
	// assertion below proves the configured directory was the source.
	t.Setenv("PATH", emptyHostPath(t))
	// The configured directory leads selection ahead of whatever PATH the
	// run composes: the frozen snapshot names the real node's directory.
	nodeDir := filepath.Dir(real)
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{nodeDir})
	tk.sink = &memSink{}

	// The shared selection itself: the real configured entry is launched,
	// verified by the real sandboxed candidate probe before acceptance.
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("configured-directory node selection failed: %v", err)
	}
	defer closeFn()
	if launch[0] != real {
		t.Fatalf("launch entry = %q, want the real host node %q", launch[0], real)
	}

	// The formal-check entry, inside the real sandbox boundary: the exact
	// real node runs and reports its real exec path and version — the
	// executed file is the configured directory's file, not a PATH hit.
	res, err := tk.runCheckEvidence(context.Background(), []string{"node", "-e", "console.log('node-ok='+process.version+' exec='+process.execPath)"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("real configured-directory check failed: %v\n%s", err, res)
	}
	if !strings.Contains(res, "node-ok="+version) || !strings.Contains(res, "exec="+real) {
		t.Fatalf("check output missing node-ok=%s exec=%s:\n%s", version, real, res)
	}

	// The shared member entry every role launches through (Lead, Worker,
	// Reviewer and any custom member run assembleMemberToolchains over the
	// same frozen snapshot): the declared Node.js family resolves to the
	// same configured real node, with its directory leading PATH.
	writeTextFile(t, filepath.Join(wt, ".node-version"), version+"\n", 0o644)
	asm := tk.assembleMemberToolchains(context.Background(), wt, tmp, []string{"TMPDIR=" + tmp})
	defer asm.close()
	if len(asm.selections) != 1 {
		t.Fatalf("member assembly selections = %+v, want exactly the declared Node.js family", asm.selections)
	}
	sel := asm.selections[0]
	if sel.Tool != toolenv.Node || sel.Source != "host" || sel.Entry != real {
		t.Fatalf("member selection = %+v, want host node %q", sel, real)
	}
	pathAdd := ""
	for _, a := range asm.additions {
		if strings.HasPrefix(a, "PATH=") {
			pathAdd = a
		}
	}
	if !strings.HasPrefix(pathAdd, "PATH="+nodeDir+string(os.PathListSeparator)) {
		t.Fatalf("member additions PATH = %q, want the configured directory leading", pathAdd)
	}
	t.Logf("real configured-directory node evidence (check, then shared member entry):\n%s\nselections=%+v additions=%v", res, asm.selections, asm.additions)
}
