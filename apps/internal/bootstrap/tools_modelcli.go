// Selected model CLI check and preparation for the init entry.
//
// The customer's own CLI (codex, claude or pi) on the ambient PATH is reused
// after an operational probe. Otherwise the pinned official npm package is
// installed with the resolved Node.js's own npm under
// <Root>/managed/model-cli/<name> — a plain prefix install: no global
// install, no elevation, no PATH mutation, and the bin directory is
// reported through CheckResult.Resolved only. npm verifies the registry's
// published integrity of every package it unpacks, so no unverified code
// runs. An interrupted install is simply re-run: npm's prefix install is
// idempotent, and the bin shim only exists after a completed install.

package bootstrap

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)


// modelCLIInstallTimeout bounds one npm prefix install.
const modelCLIInstallTimeout = 10 * time.Minute

// pinnedModelCLIPackages maps each supported model CLI to the pinned
// official npm package it is prepared from. A pinned version keeps a
// re-run reproducible; bumping the pin is a deliberate change, exactly
// like the managed Node.js default release.
var pinnedModelCLIPackages = map[string]string{
	"codex":  "@openai/codex@0.180.0",
	"claude": "@anthropic-ai/claude-code@2.1.358",
	"pi":     "@earendil-works/pi-coding-agent@1.12.0",
}

// managedModelCLIRoot returns the managed install prefix directory for a
// model CLI under the chosen install root.
func managedModelCLIRoot(root, name string) string {
	return filepath.Join(root, "managed", "model-cli", name)
}

// probeModelCLI reports name as ready when exe answers --version. A
// non-empty runtimeDir is added to the probe command's own PATH only, so a
// managed launcher can resolve its Node.js runtime; the ambient
// environment is never changed.
func probeModelCLI(ctx context.Context, comp Component, name, exe, runtimeDir string) CheckResult {
	line, err := probe(ctx, exe, runtimeDir, "--version")
	if err != nil {
		return failedResult(comp,
			fmt.Sprintf("model CLI %s at %s is present but not usable: %v", name, exe, err),
			fmt.Sprintf("remove or repair that %s install and re-run this entry", name))
	}
	return readyResult(comp, fmt.Sprintf("model CLI %s reported %q at %s", name, line, exe), filepath.Dir(exe))
}

// checkModelCLI probes the selected CLI on the ambient PATH and, failing
// that, the managed prefix install under the root.
func checkModelCLI(ctx context.Context, req Request) CheckResult {
	const comp = CompModelCLI
	name, err := selectedModelCLI(req.Context)
	if err != nil {
		return failedResult(comp, err.Error(), "re-run this entry and select a supported model CLI")
	}
	if exe, ok := lookupOnPath(name); ok {
		return probeModelCLI(ctx, comp, name, exe, "")
	}
	if req.Context != nil && req.Context.Root != "" && hostGOOS != "windows" {
		if exe, ok := lookupInDir(name, filepath.Join(managedModelCLIRoot(req.Context.Root, name), "bin")); ok {
			return probeModelCLI(ctx, comp, name, exe, managedCLIRuntimeDir(ctx, req.Context))
		}
	}
	pkg := pinnedModelCLIPackages[name]
	return missingResult(comp,
		fmt.Sprintf("model CLI %s was not found on PATH and is not installed under the root's managed directory", name),
		fmt.Sprintf("re-run this entry to install %s (pinned) into the managed directory under the install root using the resolved Node.js runtime, or install %s yourself and re-run", pkg, name))
}

// managedCLIRuntimeDir resolves the Node.js bin directory a managed model
// CLI launcher needs on its own PATH (host runtime first, then the managed
// release). Empty means no runtime was found: the probe then reports the
// launcher as not usable with the runtime recovery hint.
func managedCLIRuntimeDir(ctx context.Context, bctx *Context) string {
	_, bin, _, _ := resolveNode(ctx, bctx)
	return bin
}

// selectedModelCLI returns the sanitized selection from the durable choices.
func selectedModelCLI(bctx *Context) (string, error) {
	if bctx == nil {
		return "", fmt.Errorf("no model CLI selection recorded")
	}
	name, err := SanitizeModelCLI(bctx.Choices.ModelCLI)
	if err != nil {
		return "", err
	}
	if _, ok := pinnedModelCLIPackages[name]; !ok {
		return "", fmt.Errorf("model CLI %q has no supported official package in this build", name)
	}
	return name, nil
}

// modelCLIInstall installs one pinned package into its managed prefix with
// the resolved Node.js's npm. It is a variable only so tests can replace it;
// production always uses installModelCLI.
var modelCLIInstall = installModelCLI

// prepareModelCLI installs the selected CLI when its check reported missing.
func prepareModelCLI(ctx context.Context, req Request) CheckResult {
	const comp = CompModelCLI
	name, err := selectedModelCLI(req.Context)
	if err != nil {
		return failedResult(comp, err.Error(), "re-run this entry and select a supported model CLI")
	}
	bctx := req.Context
	if bctx == nil || bctx.Root == "" {
		return failedResult(comp, "no confirmed install root", "re-run this entry and confirm the install directory first")
	}
	detail, nodeBin, ok, hint := resolveNode(ctx, bctx)
	if !ok {
		return failedResult(comp,
			"no usable Node.js runtime to run npm for "+name+": "+detail,
			hint+" Then re-run this entry to install "+name+".")
	}
	prefix := managedModelCLIRoot(bctx.Root, name)
	if err := modelCLIInstall(ctx, nodeBin, prefix, pinnedModelCLIPackages[name]); err != nil {
		return failedResult(comp,
			fmt.Sprintf("installing %s into %s failed: %v", name, prefix, err),
			"check network access to the npm registry and free writable space under "+bctx.Root+", then re-run this entry; an interrupted install is simply re-run")
	}
	bin := filepath.Join(prefix, "bin")
	exe, found := lookupInDir(name, bin)
	if !found {
		return failedResult(comp,
			fmt.Sprintf("%s was installed into %s but no launcher appeared in %s", name, prefix, bin),
			"re-run this entry; if it still fails, remove " + prefix + " and let the entry prepare it again")
	}
	if hostGOOS == "windows" {
		// Windows npm shims are .cmd launchers; verifying one needs the
		// command interpreter, and the customer's desktop session supplies
		// the real launch environment. The install itself completed.
		return readyResult(comp,
			fmt.Sprintf("model CLI %s installed into %s (launcher %s)", name, prefix, exe),
			bin)
	}
	return probeModelCLI(ctx, comp, name, exe, nodeBin)
}

// installModelCLI runs `<node> <npm-cli.js> install --prefix <prefix>` for
// pkg. The npm CLI is located relative to the resolved Node.js bin
// directory (the layout of the official nodejs.org distribution and of the
// standard Windows installer alike). The command is bounded and inherits
// the caller's cancellation, so an interrupted run stops npm without
// leaving a half-published bin shim.
func installModelCLI(ctx context.Context, nodeBin, prefix, pkg string) error {
	npmCli, err := findNPMCLI(nodeBin)
	if err != nil {
		return err
	}
	ictx, cancel := context.WithTimeout(ctx, modelCLIInstallTimeout)
	defer cancel()
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", prefix, err)
	}
	cmd := exec.CommandContext(ictx, filepath.Join(nodeBin, nodeExeName()), npmArgs(npmCli, prefix, pkg)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if line := firstLine(string(out)); line != "" {
			return fmt.Errorf("%s", line)
		}
		if ictx.Err() != nil {
			return fmt.Errorf("npm install was interrupted or timed out: %w", ictx.Err())
		}
		return err
	}
	return nil
}

// npmArgs builds the install argv: a global install with an explicit
// prefix. The prefix is always the entry's own managed directory, so the
// "global" scope never touches the system npm prefix; it is what makes npm
// create the bin launcher shim inside the prefix instead of only .bin
// links. Split out so the platform launcher wrapper (Windows) can wrap it
// as one unit.
func npmArgs(npmCli, prefix, pkg string) []string {
	return []string{npmCli, "install", "--prefix", prefix, "--global", "--no-audit", "--no-fund", "--loglevel=error", pkg}
}

// findNPMCLI locates npm's CLI entry relative to the Node.js bin directory.
func findNPMCLI(nodeBin string) (string, error) {
	candidates := []string{
		filepath.Join(nodeBin, "..", "lib", "node_modules", "npm", "bin", "npm-cli.js"), // unix distribution
		filepath.Join(nodeBin, "..", "node_modules", "npm", "bin", "npm-cli.js"),       // windows installer layout
		filepath.Join(nodeBin, "node_modules", "npm", "bin", "npm-cli.js"),
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("no npm CLI found next to the Node.js runtime at %s", nodeBin)
}

// nodeExeName is the Node.js binary file name on this host.
func nodeExeName() string {
	if hostGOOS == "windows" {
		return "node.exe"
	}
	return "node"
}
