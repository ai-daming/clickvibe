//go:build !windows

// Native live acceptance for the init tool hooks. It is skipped unless
// explicitly requested:
//
//	CV_INIT_LIVE=1 go test ./internal/bootstrap -run TestLiveInitTools -v
//
// It exercises real official downloads/verification/extraction/publication
// and launches the published binaries; it is never part of the normal
// hermetic suite.
package bootstrap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func TestLiveInitToolsManagedSupplyAndReentry(t *testing.T) {
	if os.Getenv("CV_INIT_LIVE") != "1" {
		t.Skip("live init-tool acceptance requires CV_INIT_LIVE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	root, err := os.MkdirTemp("", "cv-init-live-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forceRemoveAll(root) })
	blank := t.TempDir()

	// Host reuse evidence on the real host PATH.
	hostCtx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub, ModelCLI: "pi"})
	for _, comp := range []Component{CompGit, CompCLIRuntime, CompModelCLI, CompHostingTool} {
		req := Request{Component: comp, Stage: StageCheck, Context: hostCtx}
		var r CheckResult
		switch comp {
		case CompGit:
			r = checkGit(ctx, req)
		case CompCLIRuntime:
			r = checkCLIRuntime(ctx, req)
		case CompModelCLI:
			r = checkModelCLI(ctx, req)
		case CompHostingTool:
			r = checkHostingTool(ctx, req)
		}
		t.Logf("LIVE HOST CHECK %s status=%s detail=%q resolved=%q hint=%q", comp, r.Status, r.Detail, r.Resolved, r.RecoveryHint)
	}

	// Managed supply with an empty PATH: Node, gh and the model CLI must
	// all be prepared into the root and actually launch.
	t.Setenv("PATH", blank)
	bctx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingGitHub, ModelCLI: "pi"})
	nodeRes := prepareCLIRuntime(ctx, Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: bctx})
	t.Logf("LIVE PREPARE cli-runtime status=%s detail=%q resolved=%q hint=%q", nodeRes.Status, nodeRes.Detail, nodeRes.Resolved, nodeRes.RecoveryHint)
	if nodeRes.Status != StatusReady {
		t.Fatalf("managed node preparation did not reach ready: %+v", nodeRes)
	}
	nodeExe := filepath.Join(nodeRes.Resolved, "node")
	if out, err := launchProbe(nodeExe); err != nil {
		t.Fatalf("launch prepared node: %v", err)
	} else {
		t.Logf("LIVE LAUNCH managed node --version: %q", strings.TrimSpace(out))
	}

	ghRes := prepareHostingTool(ctx, Request{Component: CompHostingTool, Stage: StagePrepare, Context: bctx})
	t.Logf("LIVE PREPARE hosting-tool status=%s detail=%q resolved=%q hint=%q", ghRes.Status, ghRes.Detail, ghRes.Resolved, ghRes.RecoveryHint)
	if ghRes.Status != StatusReady {
		t.Fatalf("managed gh preparation did not reach ready: %+v", ghRes)
	}
	ghExe := filepath.Join(ghRes.Resolved, "gh")
	if out, err := launchProbe(ghExe); err != nil {
		t.Fatalf("launch prepared gh: %v", err)
	} else {
		first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		t.Logf("LIVE LAUNCH managed gh --version: %q (pinned %s)", first, provision.GHPinnedVersion)
	}

	cliRes := prepareModelCLI(ctx, Request{Component: CompModelCLI, Stage: StagePrepare, Context: bctx})
	t.Logf("LIVE PREPARE model-cli status=%s detail=%q resolved=%q hint=%q", cliRes.Status, cliRes.Detail, cliRes.Resolved, cliRes.RecoveryHint)
	if cliRes.Status != StatusReady {
		t.Fatalf("managed model CLI preparation did not reach ready: %+v", cliRes)
	}
	cliExe := filepath.Join(cliRes.Resolved, "pi")
	out, err := launchProbeWithPath(cliExe, nodeRes.Resolved)
	if err != nil {
		t.Fatalf("launch prepared pi: %v", err)
	}
	t.Logf("LIVE LAUNCH managed pi --version: %q", strings.TrimSpace(out))

	// Re-entry with a blank PATH recognizes the published installs after
	// manifest/marker validation and live executable probes.
	setPATH(t, blank)
	for _, comp := range []Component{CompGit, CompCLIRuntime, CompModelCLI, CompHostingTool} {
		req := Request{Component: comp, Stage: StageCheck, Context: bctx}
		var r CheckResult
		switch comp {
		case CompGit:
			r = checkGit(ctx, req)
		case CompCLIRuntime:
			r = checkCLIRuntime(ctx, req)
		case CompModelCLI:
			r = checkModelCLI(ctx, req)
		case CompHostingTool:
			r = checkHostingTool(ctx, req)
		}
		t.Logf("LIVE REENTRY CHECK %s status=%s detail=%q resolved=%q hint=%q", comp, r.Status, r.Detail, r.Resolved, r.RecoveryHint)
	}

	// The macOS/Linux Git recovery names the exact OS action and recheck.
	gitMissing := checkGit(ctx, Request{Component: CompGit, Stage: StageCheck})
	t.Logf("LIVE GIT MISSING status=%s detail=%q hint=%q", gitMissing.Status, gitMissing.Detail, gitMissing.RecoveryHint)
}

func launchProbe(exe string) (string, error) {
	cmd := exec.Command(exe, "--version")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func launchProbeWithPath(exe, extraBin string) (string, error) {
	cmd := exec.Command(exe, "--version")
	cmd.Env = append(os.Environ(), "PATH="+extraBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}
