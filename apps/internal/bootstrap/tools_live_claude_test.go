//go:build !windows

// Native live acceptance for the claude model CLI preparation (#1023).
// Skipped unless explicitly requested:
//
//	CV_INIT_LIVE=1 CV_INIT_LIVE_CLAUDE=1 go test ./internal/bootstrap -run TestLiveInitToolsClaude -v
//
// It exercises the real official npm download/verification/install/publication
// for @anthropic-ai/claude-code and launches the published launcher; it is
// never part of the normal hermetic suite and performs no authentication or
// model calls (only a --version probe).
package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveInitToolsClaude(t *testing.T) {
	if os.Getenv("CV_INIT_LIVE") != "1" || os.Getenv("CV_INIT_LIVE_CLAUDE") != "1" {
		t.Skip("live claude acceptance requires CV_INIT_LIVE=1 and CV_INIT_LIVE_CLAUDE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	root, err := os.MkdirTemp("", "cv-init-live-claude-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forceRemoveAll(root) })
	blank := t.TempDir()

	// Host PATH reuse check first (read-only probe on the real host).
	hostCtx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub, ModelCLI: "claude"})
	hr := checkModelCLI(ctx, Request{Component: CompModelCLI, Stage: StageCheck, Context: hostCtx})
	t.Logf("LIVE HOST CHECK model-cli(claude) status=%s detail=%q resolved=%q hint=%q", hr.Status, hr.Detail, hr.Resolved, hr.RecoveryHint)

	// Missing-CLI preparation with an empty PATH: managed Node first, then
	// the pinned claude package installed into the managed prefix.
	t.Setenv("PATH", blank)
	bctx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingGitHub, ModelCLI: "claude"})
	nodeRes := prepareCLIRuntime(ctx, Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: bctx})
	t.Logf("LIVE PREPARE cli-runtime status=%s detail=%q resolved=%q", nodeRes.Status, nodeRes.Detail, nodeRes.Resolved)
	if nodeRes.Status != StatusReady {
		t.Fatalf("managed node preparation did not reach ready: %+v", nodeRes)
	}
	cliRes := prepareModelCLI(ctx, Request{Component: CompModelCLI, Stage: StagePrepare, Context: bctx})
	t.Logf("LIVE PREPARE model-cli(claude) status=%s detail=%q resolved=%q hint=%q", cliRes.Status, cliRes.Detail, cliRes.Resolved, cliRes.RecoveryHint)
	if cliRes.Status != StatusReady {
		t.Fatalf("managed claude preparation did not reach ready: %+v", cliRes)
	}
	out, err := launchProbeWithPath(filepath.Join(cliRes.Resolved, "claude"), nodeRes.Resolved)
	if err != nil {
		t.Fatalf("launch prepared claude --version: %v", err)
	}
	t.Logf("LIVE LAUNCH managed claude --version: %q", strings.TrimSpace(out))

	// Re-entry with a blank PATH recognizes the published install via
	// marker/manifest validation and a live executable probe; no download.
	setPATH(t, blank)
	for _, comp := range []Component{CompCLIRuntime, CompModelCLI} {
		req := Request{Component: comp, Stage: StageCheck, Context: bctx}
		var r CheckResult
		if comp == CompCLIRuntime {
			r = checkCLIRuntime(ctx, req)
		} else {
			r = checkModelCLI(ctx, req)
		}
		t.Logf("LIVE REENTRY CHECK %s status=%s detail=%q resolved=%q hint=%q", comp, r.Status, r.Detail, r.Resolved, r.RecoveryHint)
		if r.Status != StatusReady {
			t.Fatalf("re-entry check %s not ready: %+v", comp, r)
		}
	}
}
