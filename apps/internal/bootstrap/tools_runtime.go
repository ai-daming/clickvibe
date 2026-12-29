// Managed CLI runtime (Node.js) check and preparation for the init entry.
//
// The host's own Node.js is reused whenever it is actually usable (a real
// version probe, and the shared compatibility rule: same major, not lower
// than the managed default). Otherwise the official nodejs.org distribution
// is prepared into the install root's managed toolchain cache — the exact
// gocache layout the runner already manages, so Issue #1019's verified
// official-source supply (checksum before extraction, version and platform
// probed before publication, per-release locking, read-only published
// releases, interrupted-preparation recovery) applies unchanged. On Windows
// the official zip is normalized into the release's bin/ directory so the
// same executable/bin contract holds on every platform.
//
// The resolved bin directory is reported through CheckResult.Resolved only;
// the ambient PATH is never modified. Re-entry validates the published
// manifest and probes the managed executable before reporting ready.

package bootstrap

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// installToolCache returns the managed toolchain cache layout under the
// chosen install root: gocache.ToolsLayout(<Root>/go-build) places the
// cache at <Root>/tools with the managed marker, which keeps it out of the
// customer's personal caches and inside the root the customer confirmed.
func installToolCache(root string) gocache.Layout {
	return gocache.ToolsLayout(filepath.Join(root, "go-build"))
}

// nodeSpec is the managed Node.js release the entry prepares.
var nodeSpec = toolenv.Spec{Tool: toolenv.Node, Version: execprep.DefaultNodeVersion}

// managedNodeRelease returns the managed Node.js release directory under
// the root's tool cache for the target platform.
func managedNodeRelease(root, goos, goarch string) string {
	return toolenv.Dir(installToolCache(root).Path, nodeSpec, goos, goarch)
}

// resolveNode finds a usable Node.js runtime for this run: the host's own
// node on PATH first (actually probed, shared compatibility rule), then the
// managed release under the root's tool cache (manifest validated and its
// executable actually probed before use). Both carry the bin directory
// they resolved.
func resolveNode(ctx context.Context, bctx *Context) (string, string, bool) {
	if exe, ok := lookupOnPath("node"); ok {
		if v := execprep.ProbeVersion(ctx, exe, "node", toolenv.Node); execprep.DefaultCompatible(v, nodeSpec.Version) {
			return "host Node.js " + v + " at " + exe, filepath.Dir(exe), true
		}
	}
	if bctx != nil && bctx.Root != "" {
		release := managedNodeRelease(bctx.Root, hostGOOS, hostGOARCH)
		if err := toolenv.Validate(release, nodeSpec, hostGOOS, hostGOARCH); err == nil {
			bin := toolenv.BinDir(release)
			if exe, ok := lookupLauncher("node", bin, hostGOOS); ok {
				if v := execprep.ProbeVersion(ctx, exe, "node", toolenv.Node); v == strings.TrimPrefix(nodeSpec.Version, "v") {
					return "managed Node.js " + v + " at " + exe, bin, true
				}
			}
		}
	}
	return "no usable Node.js runtime: the host has no compatible node on PATH and no verified managed release exists under the root tool cache", "", false
}

// nodeRuntimeHint names the preparation or manual install and the recheck.
func nodeRuntimeHint() string {
	ext := "tar.gz"
	if hostGOOS == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("re-run this entry and accept preparation to download the official Node.js %s %s distribution from nodejs.org into the managed cache under the install root (verified against nodejs.org's SHASUMS256.txt before use), or install Node.js yourself and re-run", nodeSpec.Version, ext)
}

// checkCLIRuntime reports the live Node.js state without preparing anything.
func checkCLIRuntime(ctx context.Context, req Request) CheckResult {
	const comp = CompCLIRuntime
	detail, bin, ok := resolveNode(ctx, req.Context)
	if ok {
		return readyResult(comp, detail, bin)
	}
	return missingResult(comp, detail, nodeRuntimeHint())
}

// prepareCLIRuntime prepares the managed Node.js release. It is idempotent
// (provision reuses the published release) and resumable (provision cleans
// interrupted staging under the per-release lock), and it probes the
// resulting executable before reporting ready.
func prepareCLIRuntime(ctx context.Context, req Request) CheckResult {
	const comp = CompCLIRuntime
	bctx := req.Context
	if bctx == nil || bctx.Root == "" {
		return failedResult(comp, "no confirmed install root", "re-run this entry and confirm the install directory first")
	}
	inst, err := provisionNode(ctx, installToolCache(bctx.Root), nodeSpec)
	if err != nil {
		return failedResult(comp,
			"preparing the official Node.js "+nodeSpec.Version+" release failed: "+err.Error(),
			"check network access to nodejs.org and free space under "+bctx.Root+", remove any damaged release named in the detail, then re-run to resume")
	}
	bin := toolenv.BinDir(inst.Dir)
	exe, ok := lookupLauncher("node", bin, hostGOOS)
	if !ok {
		_ = inst.Close()
		return failedResult(comp,
			"official Node.js release at "+inst.Dir+" has no node executable in "+bin,
			"re-run this entry to re-check the release; if it still fails, remove "+inst.Dir+" and let the entry prepare it again")
	}
	v := execprep.ProbeVersion(ctx, exe, "node", toolenv.Node)
	closeErr := inst.Close()
	if v != strings.TrimPrefix(nodeSpec.Version, "v") {
		return failedResult(comp,
			"prepared node at "+exe+" did not answer with the pinned version "+nodeSpec.Version,
			"re-run this entry; an interrupted preparation resumes without losing anything")
	}
	if closeErr != nil {
		return failedResult(comp,
			"Node.js release published but its cache lease could not be released: "+closeErr.Error(),
			"re-run this entry to re-check the release")
	}
	return readyResult(comp,
		"official Node.js "+v+" release prepared and verified at "+inst.Dir+" ("+exe+")",
		bin)
}
