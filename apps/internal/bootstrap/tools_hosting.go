// Hosting client (gh) check and preparation for the init entry, used only
// when the customer selected GitHub project hosting.
//
// The customer's own gh on the ambient PATH is reused after an operational
// probe. Otherwise the pinned official GitHub CLI release is prepared
// through Issue #1019's shared verified supply into the managed toolchain
// cache: official origin only (github.com/cli/cli, redirects restricted to
// the official release asset hosts), the published SHA-256 checksum
// document verified before extraction, staged extraction and executable
// probe before atomic publication, per-release locking and interrupted-run
// cleanup. The Linux release is a tar.gz; macOS and Windows are official
// ZIPs (the Windows archive is flat with bin/gh.exe). On Windows and macOS
// the executable bit from the archive is preserved, so the published
// bin/ holds a runnable gh/gh.exe. The resolved bin directory is reported
// through CheckResult.Resolved only; nothing outside the install root is
// touched and no privilege is used.

package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// ghSpec is the pinned official GitHub CLI release prepared when the host
// has no usable gh of its own.
var ghSpec = toolenv.Spec{Tool: toolenv.GH, Version: provision.GHPinnedVersion}

// managedGHRelease returns the managed gh release directory under the
// root's tool cache for the target platform.
func managedGHRelease(root, goos, goarch string) string {
	return toolenv.Dir(installToolCache(root).Path, ghSpec, goos, goarch)
}

// managedGHBinDir returns the executable directory of a managed gh release.
func managedGHBinDir(release string) string { return toolenv.BinDir(release) }

// checkHostingTool probes gh on the ambient PATH, then the published
// managed release under the root.
func checkHostingTool(ctx context.Context, req Request) CheckResult {
	const comp = CompHostingTool
	hostExe, hostFound := lookupOnPath("gh")
	var hostErr string
	if hostFound {
		r := probeGH(ctx, comp, hostExe)
		if r.Status == StatusReady {
			return r
		}
		hostErr = r.Detail
	}
	if req.Context != nil && req.Context.Root != "" {
		if r, ok := managedGHResult(ctx, req.Context); ok {
			return r
		}
	}
	if hostFound {
		return failedResult(comp, hostErr,
			"remove or repair that gh install ("+ghRecoveryHint()+"), then re-run this entry to re-check")
	}
	return missingResult(comp,
		"the hosting client gh was not found on PATH and no published managed release exists under the install root (required by GitHub project hosting)",
		ghRecoveryHint())
}

// managedGHResult probes a published managed gh release under the root.
// ok=false means no release directory exists; an invalid or broken managed
// release is a failed result, never ready.
func managedGHResult(ctx context.Context, bctx *Context) (CheckResult, bool) {
	const comp = CompHostingTool
	release := managedGHRelease(bctx.Root, hostGOOS, hostGOARCH)
	if _, err := os.Stat(release); err != nil {
		return CheckResult{}, false
	}
	if err := toolenv.Validate(release, ghSpec, hostGOOS, hostGOARCH); err != nil {
		return failedResult(comp,
			"managed gh release at "+release+" is not a valid published release: "+err.Error(),
			"remove "+release+" and re-run this entry to prepare it again"), true
	}
	bin := managedGHBinDir(release)
	exe, ok := lookupLauncher("gh", bin, hostGOOS)
	if !ok {
		return failedResult(comp,
			"managed gh release at "+release+" has no gh executable in "+bin,
			"remove "+release+" and re-run this entry to prepare it again"), true
	}
	return probeGH(ctx, comp, exe), true
}

// ghRecoveryHint names the official source/preparation and the recheck.
func ghRecoveryHint() string {
	return fmt.Sprintf("re-run this entry and accept preparation to download the official GitHub CLI %s release from github.com/cli/cli, verify its published SHA-256, and place gh in the managed cache under the install root; or install gh yourself from cli.github.com and re-run", provision.GHPinnedVersion)
}

// probeGH verifies exe actually answers "gh version".
func probeGH(ctx context.Context, comp Component, exe string) CheckResult {
	line, err := probe(ctx, exe, "", "--version")
	if err != nil {
		return failedResult(comp,
			"gh at "+exe+" is present but not usable: "+err.Error(),
			"remove or repair that gh install and re-run this entry")
	}
	if !strings.HasPrefix(line, "gh version ") {
		return failedResult(comp,
			"gh at "+exe+" reported "+line+" instead of a gh version",
			"remove or repair that gh install and re-run this entry")
	}
	return readyResult(comp, line+" at "+exe, filepath.Dir(exe))
}

// prepareHostingTool downloads, verifies, extracts, probes and publishes
// the pinned gh release through the shared #1019 supply. Idempotent (an
// existing published release is validated and probed) and resumable
// (provision cleans stale staging under the per-release lock).
func prepareHostingTool(ctx context.Context, req Request) CheckResult {
	const comp = CompHostingTool
	bctx := req.Context
	if bctx == nil || bctx.Root == "" {
		return failedResult(comp, "no confirmed install root", "re-run this entry and confirm the install directory first")
	}
	inst, err := provisionGH(ctx, installToolCache(bctx.Root), ghSpec)
	if err != nil {
		return failedResult(comp,
			"preparing the official GitHub CLI "+provision.GHPinnedVersion+" release failed: "+err.Error(),
			"check network access to github.com and free space under "+bctx.Root+", remove any damaged release named in the detail, then re-run to resume")
	}
	exe, ok := lookupLauncher("gh", managedGHBinDir(inst.Dir), hostGOOS)
	if !ok {
		_ = inst.Close()
		return failedResult(comp,
			"official gh release at "+inst.Dir+" has no gh executable in "+managedGHBinDir(inst.Dir),
			"re-run this entry to re-check the release; if it still fails, remove "+inst.Dir+" and let the entry prepare it again")
	}
	r := probeGH(ctx, comp, exe)
	closeErr := inst.Close()
	if r.Status != StatusReady {
		return r
	}
	if closeErr != nil {
		return failedResult(comp,
			"gh release published but its cache lease could not be released: "+closeErr.Error(),
			"re-run this entry to re-check the release")
	}
	return r
}
