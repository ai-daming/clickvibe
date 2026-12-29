// Selected model CLI check and preparation for the init entry.
//
// The customer's own CLI (codex, claude or pi) on the ambient PATH is reused
// after an operational probe. Otherwise the pinned official npm package is
// installed with the resolved Node.js's own npm under
// <Root>/managed/model-cli/<name> — a plain prefix install: no global
// install, no elevation, no PATH mutation, and the bin directory is
// reported through CheckResult.Resolved only.
//
// The install is audited and atomic:
//
//   - npm runs with an isolated HOME/config/cache/cwd under the staging
//     directory, an empty user and global config, the official registry
//     pinned by flag (https://registry.npmjs.org/) and strict TLS; ambient
//     npm_config_*, NODE_OPTIONS and user/project .npmrc cannot influence it.
//   - The top-level pinned package integrity and every cached registry
//     tarball's integrity are verified against the npm cache content before
//     publication, and the installed package.json version must match the pin.
//   - The package is installed into a private staging prefix, its launcher is
//     actually probed (the pinned version must answer), a completion marker
//     is written, and only then is the prefix published atomically by rename.
//     Re-entry never executes a prefix without the matching marker, and an
//     interrupted run leaves only staging that the next prepare removes
//     under the per-prefix lock.

package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// modelCLIInstallTimeout bounds one npm prefix install attempt.
const modelCLIInstallTimeout = 10 * time.Minute

// modelCLILockWait bounds waiting for a concurrent preparer of the same CLI.
const modelCLILockWait = 5 * time.Minute

// officialNPMRegistry is the single official npm registry source. It is
// pinned by CLI flag and isolated from user/global/project configuration.
const officialNPMRegistry = "https://registry.npmjs.org/"

// modelCLIPin is one pinned official npm package and the published
// integrity of its top-level tarball.
type modelCLIPin struct {
	Package   string
	Version   string
	Integrity string
}

func (p modelCLIPin) packageSpec() string { return p.Package + "@" + p.Version }

// tarballURL is the deterministic official registry tarball URL for the pin.
func (p modelCLIPin) tarballURL() string {
	base := p.Package
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return officialNPMRegistry + p.Package + "/-/" + base + "-" + p.Version + ".tgz"
}

// pinnedModelCLIPackages maps each supported model CLI to the pinned
// official npm package it is prepared from. The integrity is the registry's
// published top-level dist.integrity (sha512); bumping a pin updates both.
var pinnedModelCLIPackages = map[string]modelCLIPin{
	"codex": {
		Package:   "@openai/codex",
		Version:   "0.180.0",
		Integrity: "sha512-zzTQhaseqFwVMeOSQmZEsNfdB/WfNwntpu2AQ9LBpolgdCPJswsdPSbjqT4e4jzrUjM/bcNyCtzoVEfk3UUNXA==",
	},
	"claude": {
		Package:   "@anthropic-ai/claude-code",
		Version:   "2.1.358",
		Integrity: "sha512-vOhjx8df1dHH0dG1bIX7ww+xQaYmbZYbAgwHYNZzLPq78/iDfGthO9tBUbtu2sSuLacgtzAUTRrjlXWq/KfX6A==",
	},
	"pi": {
		Package:   "@earendil-works/pi-coding-agent",
		Version:   "1.12.0",
		Integrity: "sha512-DI7YaoRnLoudJD1Foj+eN1aqTuXowMkM8Biix+IAstlSNPOMSdcESqQO8/YGLenf/JZOBzt5Cgc4FZs+ZANtXQ==",
	},
}

// modelCLIMarkerName is the completion record written into a managed
// prefix before atomic publication. A prefix without a matching record is
// never executed or treated as ready.
const modelCLIMarkerName = "clickvibe-model-cli.json"

type modelCLIMarker struct {
	Tool      string `json:"tool"`
	Name      string `json:"name"`
	Package   string `json:"package"`
	Version   string `json:"version"`
	Integrity string `json:"integrity"`
}

// managedModelCLIRoot returns the managed install prefix directory for a
// model CLI under the chosen install root.
func managedModelCLIRoot(root, name string) string {
	return filepath.Join(root, "managed", "model-cli", name)
}

// modelCLIPrefixBinDir returns the directory holding the npm launcher shim
// for a prefix: bin/ on Unix, the prefix root itself on Windows (npm puts
// <name>.cmd/.ps1 directly in the global prefix on Windows).
func modelCLIPrefixBinDir(prefix, goos string) string {
	if goos == "windows" {
		return prefix
	}
	return filepath.Join(prefix, "bin")
}

// modelCLINodeModulesDir returns the node_modules directory of a global
// npm prefix on goos.
func modelCLINodeModulesDir(prefix, goos string) string {
	if goos == "windows" {
		return filepath.Join(prefix, "node_modules")
	}
	return filepath.Join(prefix, "lib", "node_modules")
}

// managedModelCLIBinDir returns the Resolved bin directory for a managed
// model CLI prefix on goos.
func managedModelCLIBinDir(root, name, goos string) string {
	return modelCLIPrefixBinDir(managedModelCLIRoot(root, name), goos)
}

// probeModelCLI reports name as ready when exe answers --version. A
// non-empty runtimeDir is added to the probe command's own PATH only, so a
// managed launcher can resolve its Node.js runtime; the ambient
// environment is never changed. A non-empty expectedVersion requires the
// pinned version to appear in the answer (managed installs).
func probeModelCLI(ctx context.Context, comp Component, name, exe, runtimeDir, expectedVersion string) CheckResult {
	line, err := probe(ctx, exe, runtimeDir, "--version")
	if err != nil {
		return failedResult(comp,
			fmt.Sprintf("model CLI %s at %s is present but not usable: %v", name, exe, err),
			fmt.Sprintf("remove or repair that %s install and re-run this entry", name))
	}
	if expectedVersion != "" && !strings.Contains(line, expectedVersion) {
		return failedResult(comp,
			fmt.Sprintf("model CLI %s at %s reported %q instead of the pinned version %s", name, exe, line, expectedVersion),
			fmt.Sprintf("re-run this entry and accept preparation to replace the managed %s install", name))
	}
	return readyResult(comp, fmt.Sprintf("model CLI %s reported %q at %s", name, line, exe), filepath.Dir(exe))
}

// readModelCLIMarker reads the completion record of a managed prefix.
func readModelCLIMarker(prefix string) (modelCLIMarker, error) {
	data, err := os.ReadFile(filepath.Join(prefix, modelCLIMarkerName))
	if err != nil {
		return modelCLIMarker{}, err
	}
	var m modelCLIMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return modelCLIMarker{}, fmt.Errorf("parse %s: %w", modelCLIMarkerName, err)
	}
	return m, nil
}

// writeModelCLIMarker writes the completion record into the staged prefix
// (atomic temp+rename inside the prefix) before publication.
func writeModelCLIMarker(prefix string, m modelCLIMarker) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := filepath.Join(prefix, "."+modelCLIMarkerName+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write model-cli completion record: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(prefix, modelCLIMarkerName)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("publish model-cli completion record: %w", err)
	}
	return nil
}

func markerMatchesPin(m modelCLIMarker, name string, pin modelCLIPin) bool {
	return m.Tool == "model-cli" && m.Name == name && m.Package == pin.Package &&
		m.Version == pin.Version && m.Integrity == pin.Integrity
}

// checkModelCLI probes the selected CLI on the ambient PATH and, failing
// that, the managed published prefix under the root. A prefix without the
// matching completion marker is reported failed and is never executed.
func checkModelCLI(ctx context.Context, req Request) CheckResult {
	const comp = CompModelCLI
	name, err := selectedModelCLI(req.Context)
	if err != nil {
		return failedResult(comp, err.Error(), "re-run this entry and select a supported model CLI")
	}
	pin := pinnedModelCLIPackages[name]
	var hostResult *CheckResult
	if exe, ok := lookupOnPath(name); ok {
		r := probeModelCLI(ctx, comp, name, exe, "", "")
		if r.Status == StatusReady {
			return r
		}
		hostResult = &r
	}
	if req.Context != nil && req.Context.Root != "" {
		prefix := managedModelCLIRoot(req.Context.Root, name)
		fi, statErr := os.Lstat(prefix)
		if statErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return failedResult(comp,
					"not executed: managed model-cli path "+prefix+" is not a real directory",
					"remove "+prefix+" and re-run this entry to prepare it again")
			}
			marker, merr := readModelCLIMarker(prefix)
			if merr != nil || !markerMatchesPin(marker, name, pin) {
				return failedResult(comp,
					"not executed: managed model-cli directory "+prefix+" has no matching completion record (incomplete install or different pinned version)",
					"re-run this entry and accept preparation to replace "+prefix)
			}
			bin := modelCLIPrefixBinDir(prefix, hostGOOS)
			exe, ok := lookupLauncher(name, bin, hostGOOS)
			if !ok {
				return failedResult(comp,
					"managed "+name+" completion record exists at "+prefix+" but no "+name+" launcher was found in "+bin,
					"re-run this entry and accept preparation to replace "+prefix)
			}
			return probeModelCLI(ctx, comp, name, exe, managedCLIRuntimeDir(ctx, req.Context), pin.Version)
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			return failedResult(comp,
				"cannot inspect managed model-cli directory "+prefix+": "+statErr.Error(),
				"check permissions on "+prefix+", then re-run this entry")
		}
	}
	if hostResult != nil {
		return *hostResult
	}
	return missingResult(comp,
		fmt.Sprintf("model CLI %s was not found on PATH and is not installed under the root's managed directory", name),
		fmt.Sprintf("re-run this entry and accept preparation to install %s (pinned, official registry.npmjs.org, staged and probed) into the managed directory under the install root using the resolved Node.js runtime, or install %s yourself and re-run", pin.packageSpec(), name))
}

// managedCLIRuntimeDir resolves the Node.js bin directory a managed model
// CLI launcher needs on its own PATH (host runtime first, then the managed
// release). Empty means no runtime was found.
func managedCLIRuntimeDir(ctx context.Context, bctx *Context) string {
	_, bin, _ := resolveNode(ctx, bctx)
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

// npmInstallResult carries where the isolated npm cache landed so the
// staged install can be integrity-audited before publication.
type npmInstallResult struct {
	CacheDir string
}

// modelCLIInstall installs one pinned package into its managed staging
// prefix with the resolved Node.js's npm. It is a variable only so tests
// can replace it; production always uses installModelCLI.
var modelCLIInstall = installModelCLI

// prepareModelCLI stages, audits, probes and atomically publishes the
// selected CLI when its check reported missing or failed.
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
	pin := pinnedModelCLIPackages[name]
	_, nodeBin, ok := resolveNode(ctx, bctx)
	if !ok {
		return failedResult(comp,
			"no usable Node.js runtime to run npm for "+name,
			nodeRuntimeHint()+" Then re-run this entry to install "+name+".")
	}
	parent := filepath.Join(bctx.Root, "managed", "model-cli")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return failedResult(comp, "cannot create managed model-cli directory "+parent+": "+err.Error(),
			"check free writable space and permissions under "+bctx.Root+", then re-run this entry")
	}
	lock, err := acquireFileLock(ctx, filepath.Join(parent, name+".lock"), modelCLILockWait)
	if err != nil {
		return failedResult(comp, "cannot lock managed model-cli preparation: "+err.Error(),
			"close any other initialization run and re-run this entry")
	}
	defer lock.Close()
	if err := cleanModelCLIStaging(parent, name); err != nil {
		return failedResult(comp, "cannot clean interrupted model-cli staging: "+err.Error(),
			"check permissions under "+parent+", then re-run this entry")
	}
	staging, err := os.MkdirTemp(parent, modelCLIStagingPrefix+name+"-")
	if err != nil {
		return failedResult(comp, "cannot create model-cli staging directory: "+err.Error(),
			"check free writable space under "+bctx.Root+", then re-run this entry")
	}
	defer forceRemoveAll(staging)

	res, err := modelCLIInstall(ctx, nodeBin, staging, pin.packageSpec())
	if err != nil {
		return failedResult(comp,
			fmt.Sprintf("installing %s into %s failed: %v", name, staging, err),
			"check network access to "+officialNPMRegistry+" and free writable space under "+bctx.Root+", then re-run this entry; an interrupted install leaves only staging and is cleaned up on retry")
	}
	if err := verifyModelCLIInstall(staging, pin, res.CacheDir); err != nil {
		return failedResult(comp,
			fmt.Sprintf("verifying the staged %s install against %s failed: %v", name, officialNPMRegistry, err),
			"check network access to "+officialNPMRegistry+", then re-run this entry; nothing was published")
	}
	if err := os.RemoveAll(filepath.Join(staging, npmWorkDirName)); err != nil {
		return failedResult(comp,
			"cannot remove the staged npm work directory: "+err.Error(),
			"check permissions under "+parent+", then re-run this entry")
	}
	stageBin := modelCLIPrefixBinDir(staging, hostGOOS)
	stageExe, ok := lookupLauncher(name, stageBin, hostGOOS)
	if !ok {
		return failedResult(comp,
			fmt.Sprintf("%s was installed into the staging prefix but no launcher appeared in %s", name, stageBin),
			"re-run this entry; nothing was published")
	}
	if r := probeModelCLI(ctx, comp, name, stageExe, nodeBin, pin.Version); r.Status != StatusReady {
		return failedResult(comp,
			"the staged "+name+" launcher did not verify: "+r.Detail,
			"check network access to "+officialNPMRegistry+" and free writable space under "+bctx.Root+", then re-run this entry; nothing was published")
	}
	marker := modelCLIMarker{Tool: "model-cli", Name: name, Package: pin.Package, Version: pin.Version, Integrity: pin.Integrity}
	if err := writeModelCLIMarker(staging, marker); err != nil {
		return failedResult(comp, err.Error(), "check permissions under "+parent+", then re-run this entry; nothing was published")
	}
	final := managedModelCLIRoot(bctx.Root, name)
	replaced := ""
	if _, lerr := os.Lstat(final); lerr == nil {
		trash, terr := os.MkdirTemp(parent, ".replaced-"+name+"-")
		if terr != nil {
			return failedResult(comp, "cannot prepare replacement of "+final+": "+terr.Error(), "check permissions under "+parent+", then re-run this entry")
		}
		if rerr := os.Remove(trash); rerr != nil {
			return failedResult(comp, "cannot prepare replacement of "+final+": "+rerr.Error(), "check permissions under "+parent+", then re-run this entry")
		}
		if rerr := os.Rename(final, trash); rerr != nil {
			return failedResult(comp, "cannot move the existing managed prefix "+final+" aside: "+rerr.Error(), "close anything using "+final+" and re-run this entry")
		}
		replaced = trash
	} else if !os.IsNotExist(lerr) {
		return failedResult(comp, "cannot inspect "+final+": "+lerr.Error(), "check permissions under "+parent+", then re-run this entry")
	}
	if err := os.Rename(staging, final); err != nil {
		if replaced != "" {
			_ = os.Rename(replaced, final)
		}
		return failedResult(comp, "cannot publish managed model-cli prefix "+final+": "+err.Error(),
			"close anything using "+final+" and re-run this entry; nothing was published")
	}
	if replaced != "" {
		_ = forceRemoveAll(replaced)
	}
	finalBin := modelCLIPrefixBinDir(final, hostGOOS)
	finalExe, ok := lookupLauncher(name, finalBin, hostGOOS)
	if !ok {
		return failedResult(comp,
			fmt.Sprintf("%s was published at %s but no launcher appeared in %s", name, final, finalBin),
			"re-run this entry; if it still fails, remove "+final+" and let the entry prepare it again")
	}
	r := probeModelCLI(ctx, comp, name, finalExe, nodeBin, pin.Version)
	if r.Status != StatusReady {
		return failedResult(comp,
			"the published "+name+" launcher did not verify: "+r.Detail,
			"re-run this entry; if it still fails, remove "+final+" and let the entry prepare it again")
	}
	return readyResult(comp,
		fmt.Sprintf("model CLI %s %s installed and verified at %s", name, pin.Version, finalExe),
		finalBin)
}
