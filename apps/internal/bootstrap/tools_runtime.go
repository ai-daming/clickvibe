// Managed CLI runtime (Node.js) check and preparation for the init entry.
//
// The host's own Node.js is reused whenever it is actually usable (a real
// version probe, and the shared compatibility rule: same major, not lower
// than the managed default). Otherwise the official nodejs.org distribution
// is prepared into the install root's managed toolchain cache — the exact
// gocache layout the runner already manages, so Issue #1019's verified
// official-source supply (checksum before extraction, version and platform
// probed before publication, per-release locking, read-only published
// releases, interrupted-preparation recovery) applies unchanged.
//
// The resolved bin directory is reported through CheckResult.Resolved only;
// the ambient PATH is never modified. On Windows, provision does not yet
// prepare Node.js, so the hook reports the concrete limitation and the
// nodejs.org recovery action instead of pretending.

package bootstrap

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// provisionNode is the #1019 supply entry. It is a variable only so tests
// can replace it; production always uses provision.Acquire.
var provisionNode = provision.Acquire

// installToolCache returns the managed toolchain cache layout under the
// chosen install root: gocache.ToolsLayout(<Root>/go-build) places the
// cache at <Root>/tools with the managed marker, which keeps it out of the
// customer's personal caches and inside the root the customer confirmed.
func installToolCache(root string) gocache.Layout {
	return gocache.ToolsLayout(filepath.Join(root, "go-build"))
}

// nodeSpec is the managed Node.js release the entry prepares.
var nodeSpec = toolenv.Spec{Tool: toolenv.Node, Version: execprep.DefaultNodeVersion}

// resolveNode finds a usable Node.js runtime for this run: the host's own
// node on PATH first (actually probed, shared compatibility rule), then the
// managed release under the root's tool cache (validated as a published
// release before use). Both carry the bin directory they resolved.
func resolveNode(ctx context.Context, bctx *Context) (string, string, bool, string) {
	if exe, ok := lookupOnPath("node"); ok {
		if v := execprep.ProbeVersion(ctx, exe, "node", toolenv.Node); execprep.DefaultCompatible(v, nodeSpec.Version) {
			return "host Node.js " + v + " at " + exe, filepath.Dir(exe), true, ""
		}
	}
	if bctx != nil && bctx.Root != "" {
		layout := installToolCache(bctx.Root)
		release := toolenv.HostDir(layout.Path, nodeSpec)
		if err := toolenv.Validate(release, nodeSpec, runtime.GOOS, runtime.GOARCH); err == nil {
			bin := toolenv.BinDir(release)
			return "managed Node.js " + nodeSpec.Version + " release at " + release, bin, true, ""
		}
	}
	return "", "", false, ""
}

// checkCLIRuntime reports the live Node.js state without preparing anything.
func checkCLIRuntime(ctx context.Context, req Request) CheckResult {
	const comp = CompCLIRuntime
	detail, bin, ok, _ := resolveNode(ctx, req.Context)
	if ok {
		return readyResult(comp, detail, bin)
	}
	return missingResult(comp,
		fmt.Sprintf("no usable Node.js runtime: the host has no node on PATH that satisfies the %s compatibility rule, and no managed release under the root tool cache", nodeSpec.Version),
		fmt.Sprintf("re-run this entry to prepare the official Node.js %s distribution from nodejs.org into the managed cache under the install root (verified against nodejs.org's published checksum before use), or install Node.js yourself and re-run", nodeSpec.Version))
}

// prepareCLIRuntime prepares the managed Node.js release. It is idempotent
// (provision reuses the published release) and resumable (provision cleans
// interrupted staging under the per-release lock).
func prepareCLIRuntime(ctx context.Context, req Request) CheckResult {
	const comp = CompCLIRuntime
	if hostGOOS == "windows" {
		return failedResult(comp,
			fmt.Sprintf("managed Node.js preparation is not implemented for Windows in this build (requested release %s)", nodeSpec.Version),
			"install Node.js from https://nodejs.org yourself (the installer may ask for approval; this entry never installs it for you), then re-run this entry")
	}
	bctx := req.Context
	if bctx == nil || bctx.Root == "" {
		return failedResult(comp, "no confirmed install root", "re-run this entry and confirm the install directory first")
	}
	inst, err := provisionNode(ctx, installToolCache(bctx.Root), nodeSpec)
	if err != nil {
		return failedResult(comp,
			"preparing the official Node.js "+nodeSpec.Version+" release failed: "+err.Error(),
			"check network access to nodejs.org and free writable space under "+bctx.Root+", then re-run this entry; an interrupted preparation resumes without losing anything")
	}
	bin := toolenv.BinDir(inst.Dir)
	if err := inst.Close(); err != nil {
		return failedResult(comp, "Node.js release published but its cache lease could not be released: "+err.Error(),
			"re-run this entry to re-check the release")
	}
	return readyResult(comp,
		"official Node.js "+nodeSpec.Version+" release prepared and verified at "+inst.Dir,
		bin)
}
