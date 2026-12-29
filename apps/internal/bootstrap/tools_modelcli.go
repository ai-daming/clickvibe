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
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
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

// npmWorkDirName is the isolated work root inside a staging prefix. It is
// removed after audit and before atomic publication.
const npmWorkDirName = ".clickvibe-npm-work"

// npmIsolation names the isolated directories/config files for one npm run.
type npmIsolation struct {
	Root         string
	Home         string
	Tmp          string
	Cwd          string
	UserConfig   string
	GlobalConfig string
	Cache        string
}

// prepareNPMIsolation creates a neutral home/config/cache/cwd under root so
// no user, global or project npm configuration or cache can influence the
// install.
func prepareNPMIsolation(root, nodeBin string) (npmIsolation, []string, error) {
	iso := npmIsolation{
		Root:         root,
		Home:         filepath.Join(root, "home"),
		Tmp:          filepath.Join(root, "tmp"),
		Cwd:          filepath.Join(root, "cwd"),
		UserConfig:   filepath.Join(root, "home", "user.npmrc"),
		GlobalConfig: filepath.Join(root, "home", "global.npmrc"),
		Cache:        filepath.Join(root, "cache"),
	}
	for _, d := range []string{iso.Home, iso.Tmp, iso.Cwd, iso.Cache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return npmIsolation{}, nil, fmt.Errorf("prepare isolated npm directory %s: %w", d, err)
		}
	}
	for _, f := range []string{iso.UserConfig, iso.GlobalConfig} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			return npmIsolation{}, nil, fmt.Errorf("prepare empty npm config %s: %w", f, err)
		}
	}
	pathDirs := []string{nodeBin}
	if hostGOOS == "windows" {
		if sr := os.Getenv("SystemRoot"); sr != "" {
			pathDirs = append(pathDirs, filepath.Join(sr, "System32"))
		}
	} else {
		pathDirs = append(pathDirs, "/usr/bin", "/bin")
	}
	env := procenv.BaseEnv(os.Environ(), pathDirs)
	overrides := []string{
		"HOME=" + iso.Home,
		"USERPROFILE=" + iso.Home,
		"TMPDIR=" + iso.Tmp,
		"TEMP=" + iso.Tmp,
		"TMP=" + iso.Tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(iso.Home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(iso.Home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(iso.Home, ".local", "state"),
		"XDG_DATA_HOME=" + filepath.Join(iso.Home, ".local", "share"),
		"NPM_CONFIG_USERCONFIG=" + iso.UserConfig,
		"npm_config_userconfig=" + iso.UserConfig,
		"NPM_CONFIG_GLOBALCONFIG=" + iso.GlobalConfig,
		"npm_config_globalconfig=" + iso.GlobalConfig,
		"NPM_CONFIG_CACHE=" + iso.Cache,
		"npm_config_cache=" + iso.Cache,
		"NPM_CONFIG_REGISTRY=" + officialNPMRegistry,
		"npm_config_registry=" + officialNPMRegistry,
		"NPM_CONFIG_UPDATE_NOTIFIER=false",
		"npm_config_update_notifier=false",
		"NO_UPDATE_NOTIFIER=1",
	}
	// BaseEnv never carries these keys, so appending the overrides gives
	// exactly-one semantics without an ambient duplicate winning.
	env = append(env, overrides...)
	return iso, env, nil
}

// installModelCLI runs the resolved Node.js's own npm CLI to install pkg
// into the staging prefix with isolated configuration and the official
// registry pinned. It leaves the isolated work root for the caller's audit
// and returns its cache directory.
func installModelCLI(ctx context.Context, nodeBin, prefix, pkg string) (npmInstallResult, error) {
	npmCli, err := findNPMCLI(nodeBin)
	if err != nil {
		return npmInstallResult{}, err
	}
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		return npmInstallResult{}, fmt.Errorf("create %s: %w", prefix, err)
	}
	workRoot := filepath.Join(prefix, npmWorkDirName)
	iso, env, err := prepareNPMIsolation(workRoot, nodeBin)
	if err != nil {
		return npmInstallResult{}, err
	}
	ictx, cancel := context.WithTimeout(ctx, modelCLIInstallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ictx, filepath.Join(nodeBin, nodeExeName()), npmArgs(npmCli, prefix, iso, pkg)...)
	cmd.Dir = iso.Cwd
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if line := firstLine(out.String()); line != "" {
			return npmInstallResult{}, fmt.Errorf("%s", line)
		}
		if ictx.Err() != nil {
			return npmInstallResult{}, fmt.Errorf("npm install was interrupted or timed out: %w", ictx.Err())
		}
		return npmInstallResult{}, err
	}
	return npmInstallResult{CacheDir: iso.Cache}, nil
}

// npmArgs builds the install argv: a global install with an explicit
// prefix, the official registry pinned, strict TLS and the isolated empty
// user/global configs and cache. Config flags are passed explicitly on the
// command line so no environment or config file can redirect the source.
func npmArgs(npmCli, prefix string, iso npmIsolation, pkg string) []string {
	return []string{
		npmCli, "install",
		"--prefix", prefix,
		"--global",
		"--registry=" + officialNPMRegistry,
		"--strict-ssl=true",
		"--userconfig", iso.UserConfig,
		"--globalconfig", iso.GlobalConfig,
		"--cache", iso.Cache,
		"--no-audit", "--no-fund", "--loglevel=error",
		"--fetch-retries=2", "--fetch-retry-mintimeout=1000", "--fetch-retry-maxtimeout=10000",
		pkg,
	}
}

// findNPMCLI locates npm's CLI entry relative to the Node.js bin directory.
func findNPMCLI(nodeBin string) (string, error) {
	candidates := []string{
		filepath.Join(nodeBin, "..", "lib", "node_modules", "npm", "bin", "npm-cli.js"), // unix distribution
		filepath.Join(nodeBin, "..", "node_modules", "npm", "bin", "npm-cli.js"),        // windows installer layout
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

// verifyModelCLIInstall checks the staged installed package version and the
// npm cache integrity records for the official registry before publication.
func verifyModelCLIInstall(prefix string, pin modelCLIPin, cacheDir string) error {
	pkgDir := filepath.Join(modelCLINodeModulesDir(prefix, hostGOOS), filepath.FromSlash(pin.Package))
	data, err := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	if err != nil {
		return fmt.Errorf("read installed %s package.json: %w", pin.Package, err)
	}
	var installed struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &installed); err != nil {
		return fmt.Errorf("parse installed %s package.json: %w", pin.Package, err)
	}
	if installed.Name != pin.Package || installed.Version != pin.Version {
		return fmt.Errorf("installed package is %s@%s, expected pinned %s@%s", installed.Name, installed.Version, pin.Package, pin.Version)
	}
	return verifyNPMAuditCache(cacheDir, pin.tarballURL(), pin.Integrity)
}

// verifyNPMAuditCache verifies the isolated npm cache: every recorded
// request-cache URL must be HTTPS on the official registry, every cached
// tarball's content must match its recorded integrity, and the pinned
// top-level tarball URL must be recorded with exactly the pinned integrity.
func verifyNPMAuditCache(cacheDir, targetURL, wantIntegrity string) error {
	if !strings.HasPrefix(wantIntegrity, "sha512-") {
		return fmt.Errorf("pinned integrity %q is not a sha512 entry", wantIntegrity)
	}
	indexDir := filepath.Join(cacheDir, "_cacache", "index-v5")
	if fi, err := os.Stat(indexDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("npm cache has no readable integrity index at %s", indexDir)
	}
	foundTarget := false
	tarballs := 0
	err := filepath.WalkDir(indexDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		entries, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read npm cache index %s: %w", p, err)
		}
		for _, line := range strings.Split(string(entries), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			_, payload, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			var rec struct {
				Key       string `json:"key"`
				Integrity string `json:"integrity"`
				Metadata  struct {
					URL string `json:"url"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal([]byte(payload), &rec); err != nil {
				continue
			}
			if !strings.HasPrefix(rec.Key, "make-fetch-happen:request-cache:") {
				continue
			}
			rawURL := strings.TrimPrefix(rec.Key, "make-fetch-happen:request-cache:")
			u, perr := url.Parse(rawURL)
			if perr != nil || u.Scheme != "https" || u.Hostname() != "registry.npmjs.org" {
				return fmt.Errorf("npm contacted non-official source %s", boundText(rawURL))
			}
			if rec.Metadata.URL != "" && rec.Metadata.URL != rawURL {
				return fmt.Errorf("npm cache metadata URL %s does not match key %s", boundText(rec.Metadata.URL), boundText(rawURL))
			}
			if strings.HasSuffix(strings.ToLower(u.Path), ".tgz") || rawURL == targetURL {
				if rec.Integrity == "" {
					return fmt.Errorf("npm cache entry for %s has no integrity", boundText(rawURL))
				}
				if err := verifyCacheContent(cacheDir, rec.Integrity); err != nil {
					return fmt.Errorf("npm cache tarball %s failed integrity verification: %w", boundText(rawURL), err)
				}
				tarballs++
				if rawURL == targetURL {
					if rec.Integrity != wantIntegrity {
						return fmt.Errorf("npm resolved %s with integrity %q, expected pinned %q", pinLabel(rawURL), rec.Integrity, wantIntegrity)
					}
					foundTarget = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if tarballs == 0 || !foundTarget {
		return fmt.Errorf("npm cache has no verified record for pinned %s", pinLabel(targetURL))
	}
	return nil
}

func pinLabel(rawURL string) string { return boundText(rawURL) }

// verifyCacheContent decodes an SRI integrity entry and hashes the
// corresponding cacache content file, refusing missing, malformed or
// mismatched content.
func verifyCacheContent(cacheDir, integrity string) error {
	algo, b64, ok := strings.Cut(integrity, "-")
	if !ok || b64 == "" {
		return fmt.Errorf("malformed integrity %q", boundText(integrity))
	}
	want, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("malformed integrity digest: %w", err)
	}
	var newHash func() hash.Hash
	switch algo {
	case "sha512":
		newHash = sha512.New
	case "sha256":
		newHash = sha256.New
	case "sha1":
		newHash = sha1.New
	default:
		return fmt.Errorf("unsupported integrity algorithm %q", boundText(algo))
	}
	if len(want) != newHash().Size() {
		return fmt.Errorf("integrity digest length %d does not match %s", len(want), algo)
	}
	hexDigest := hex.EncodeToString(want)
	contentPath := filepath.Join(cacheDir, "_cacache", "content-v2", algo,
		hexDigest[:2], hexDigest[2:4], hexDigest[4:])
	f, err := os.Open(contentPath)
	if err != nil {
		return fmt.Errorf("open cached content: %w", err)
	}
	defer f.Close()
	h := newHash()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash cached content: %w", err)
	}
	if !bytes.Equal(h.Sum(nil), want) {
		return fmt.Errorf("cached content does not match its recorded %s integrity", algo)
	}
	return nil
}

// modelCLIStagingPrefix names one staging directory under the model-cli
// parent; the suffix is os.MkdirTemp's random digits.
const modelCLIStagingPrefix = ".staging-"

// cleanModelCLIStaging removes leftover staging and replaced directories
// of exactly this CLI left by an interrupted earlier preparation. It runs
// under the per-CLI lock.
func cleanModelCLIStaging(parent, name string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		for _, pref := range []string{modelCLIStagingPrefix + name + "-", ".replaced-" + name + "-"} {
			rest, ok := strings.CutPrefix(e.Name(), pref)
			if !ok || !isAllDigits(rest) {
				continue
			}
			if err := forceRemoveAll(filepath.Join(parent, e.Name())); err != nil {
				return fmt.Errorf("remove %s: %w", e.Name(), err)
			}
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// forceRemoveAll removes a tree even when parts are read-only (npm can
// leave read-only files from packages), making directories writable first.
func forceRemoveAll(path string) error {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil // never follow a symlink to chmod its target
		}
		// Clear read-only on every non-symlink entry: Unix needs writable
		// parent directories to unlink children, and Windows also refuses
		// to delete files carrying the read-only attribute.
		_ = os.Chmod(p, 0o700)
		return nil
	})
	return os.RemoveAll(path)
}
