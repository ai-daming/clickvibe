//go:build !windows

// Fixture-based tests for the tool hooks' decision logic. Fake tools are
// real executable scripts on a fixture PATH, so every ready verdict is
// backed by an actual process run (operational probe), never a file
// existence guess. Managed-supply paths are exercised through the package's
// seams (#1019 provision.Acquire) with real release validation, staging and
// probe logic running; shared official-source policy, ZIP extraction and
// live network downloads are covered by the provision package tests.
package bootstrap

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// writeFixture writes an executable script into a fresh directory usable as
// a PATH entry.
func writeFixture(t *testing.T, name, body string) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

func fixtureDir(t *testing.T, name, body string) string {
	d, _ := writeFixture(t, name, body)
	return d
}

func setPATH(t *testing.T, dirs ...string) {
	t.Helper()
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
}

func statusOf(t *testing.T, results []CheckResult, comp Component) CheckResult {
	t.Helper()
	for _, r := range results {
		if r.Component == comp {
			return r
		}
	}
	t.Fatalf("no result for %s", comp)
	return CheckResult{}
}

func withHost(t *testing.T, goos, goarch string) {
	t.Helper()
	oldOS, oldArch := hostGOOS, hostGOARCH
	if goos != "" {
		hostGOOS = goos
	}
	if goarch != "" {
		hostGOARCH = goarch
	}
	t.Cleanup(func() { hostGOOS, hostGOARCH = oldOS, oldArch })
}

func writeToolRelease(t *testing.T, root string, spec toolenv.Spec, goos, goarch, relExe, script string) (release, exe string) {
	t.Helper()
	release = toolenv.Dir(installToolCache(root).Path, spec, goos, goarch)
	exe = filepath.Join(release, relExe)
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(release, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: goos, Arch: goarch}); err != nil {
		t.Fatal(err)
	}
	return release, exe
}

// --- Git: operational check, managed MinGit and per-platform recovery ---

func TestGitCheckReadyRequiresRealAnswer(t *testing.T) {
	gitDir := fixtureDir(t, "git", `echo "git version 2.41.0"`)
	setPATH(t, gitDir)
	r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
	if r.Status != StatusReady || !strings.HasPrefix(r.Detail, "git version 2.41.0") || r.Resolved != gitDir {
		t.Fatalf("want ready with probe detail and bin dir %s, got %+v", gitDir, r)
	}
}

func TestGitCheckPresentButNotUsable(t *testing.T) {
	setPATH(t, fixtureDir(t, "git", `echo broken >&2; exit 1`))
	r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
	if r.Status != StatusFailed || r.RecoveryHint == "" || !strings.Contains(r.Detail, "not usable") {
		t.Fatalf("want failed with recovery hint, got %+v", r)
	}
}

func TestGitCheckWrongAnswerIsFailed(t *testing.T) {
	setPATH(t, fixtureDir(t, "git", `echo "totally not git"`))
	r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "instead of a git version") {
		t.Fatalf("want failed for wrong answer, got %+v", r)
	}
}

func TestGitCheckMissingNamesExactOSActionAndRecheck(t *testing.T) {
	setPATH(t, t.TempDir()) // empty directory: nothing to find
	for _, tc := range []struct{ goos, want, want2 string }{
		{"darwin", "xcode-select --install", "re-run this entry to re-check"},
		{"linux", "sudo apt-get update && sudo apt-get install -y git", "re-run this entry to re-check"},
		{"windows", "MinGit " + provision.GitPinnedVersion, "portable ZIP"},
	} {
		withHost(t, tc.goos, "")
		r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
		if r.Status != StatusMissing || !strings.Contains(r.RecoveryHint, tc.want) || !strings.Contains(r.RecoveryHint, tc.want2) {
			t.Fatalf("%s: want missing with %q and %q hint, got %+v", tc.goos, tc.want, tc.want2, r)
		}
	}
}

func TestGitPrepareNonWindowsNamesOSActionWithoutWriting(t *testing.T) {
	for _, tc := range []struct{ goos, want string }{
		{"darwin", "xcode-select --install"},
		{"linux", "sudo apt-get update && sudo apt-get install -y git"},
	} {
		withHost(t, tc.goos, "")
		root := t.TempDir()
		r := prepareGit(context.Background(), Request{Component: CompGit, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeNew})})
		if r.Status != StatusFailed || !strings.Contains(r.RecoveryHint, tc.want) || !strings.Contains(r.RecoveryHint, "re-run this entry to re-check") {
			t.Fatalf("%s: want explicit OS action + recheck, got %+v", tc.goos, r)
		}
		if _, err := os.Stat(filepath.Join(root, "tools")); !os.IsNotExist(err) {
			t.Fatalf("%s: system Git preparation must not write under root: %v", tc.goos, err)
		}
	}
}

func TestGitPrepareWindowsManagedMinGitProbedAndReused(t *testing.T) {
	withHost(t, "windows", "amd64")
	root := t.TempDir()
	release, _ := writeToolRelease(t, root, gitSpec, "windows", "amd64", filepath.Join("cmd", "git.exe"),
		`echo "git version `+provision.GitPinnedVersion+`"`)
	old := provisionGit
	defer func() { provisionGit = old }()
	provisionGit = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec.Tool != toolenv.Git || spec.Version != provision.GitPinnedVersion {
			return nil, fmt.Errorf("unexpected spec %+v", spec)
		}
		return &provision.Installation{Dir: release}, nil
	}
	r := prepareGit(context.Background(), Request{Component: CompGit, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeNew})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(release, "cmd") || !strings.Contains(r.Detail, "git version "+provision.GitPinnedVersion) {
		t.Fatalf("want ready managed MinGit with cmd bin dir, got %+v", r)
	}

	// Re-entry with a blank PATH recognizes and probes the managed release.
	setPATH(t, t.TempDir())
	r = checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeNew})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(release, "cmd") {
		t.Fatalf("want ready managed MinGit on re-entry, got %+v", r)
	}
}

func TestGitPrepareWindowsSupplyFailureKeepsCause(t *testing.T) {
	withHost(t, "windows", "amd64")
	old := provisionGit
	defer func() { provisionGit = old }()
	provisionGit = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, fmt.Errorf("dial github.com: connection refused")
	}
	r := prepareGit(context.Background(), Request{Component: CompGit, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeNew})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "connection refused") || !strings.Contains(r.RecoveryHint, "github.com") || !strings.Contains(r.RecoveryHint, "re-run") {
		t.Fatalf("want failed with cause and resume hint, got %+v", r)
	}
}

// --- CLI runtime ---

func TestCLIRuntimeHostNodeProbedAndCompatibility(t *testing.T) {
	nodeDir := fixtureDir(t, "node", `echo v`+nodeSpec.Version)
	setPATH(t, nodeDir)
	r := checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck})
	if r.Status != StatusReady || r.Resolved != nodeDir || !strings.Contains(r.Detail, "host Node.js") {
		t.Fatalf("want ready host node with bin dir, got %+v", r)
	}

	// An older release is not assumed compatible: missing, never ready.
	setPATH(t, fixtureDir(t, "node", `echo v22.1.0`))
	r = checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck})
	if r.Status != StatusMissing || r.RecoveryHint == "" {
		t.Fatalf("want missing for incompatible host node, got %+v", r)
	}
}

func TestCLIRuntimeManagedReleaseRequiresRealProbeOnReentry(t *testing.T) {
	root := t.TempDir()
	release, exe := writeToolRelease(t, root, nodeSpec, runtime.GOOS, runtime.GOARCH, filepath.Join("bin", "node"),
		`if [ "$1" = "--version" ]; then echo v`+nodeSpec.Version+`; exit 0; fi; exit 1`)
	setPATH(t, t.TempDir())
	bctx := NewContext(root, Choices{Mode: ModeJoin})
	r := checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck, Context: bctx})
	if r.Status != StatusReady || r.Resolved != toolenv.BinDir(release) || !strings.Contains(r.Detail, exe) {
		t.Fatalf("want ready managed release after real probe on re-entry, got %+v", r)
	}

	// A manifest without a usable executable is not ready: no
	// file-existence-only ready verdict.
	root2 := t.TempDir()
	release2 := managedNodeRelease(root2, runtime.GOOS, runtime.GOARCH)
	if err := os.MkdirAll(toolenv.BinDir(release2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(release2, toolenv.Manifest{Tool: toolenv.Node, Version: nodeSpec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	r = checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck, Context: NewContext(root2, Choices{Mode: ModeJoin})})
	if r.Status == StatusReady {
		t.Fatalf("manifest without executable must not be ready, got %+v", r)
	}
}

func TestCLIRuntimeManagedWindowsNodePathProbed(t *testing.T) {
	withHost(t, "windows", "amd64")
	root := t.TempDir()
	release, exe := writeToolRelease(t, root, nodeSpec, "windows", "amd64", filepath.Join("bin", "node.exe"),
		`if [ "$1" = "--version" ]; then echo v`+nodeSpec.Version+`; exit 0; fi; exit 1`)
	setPATH(t, t.TempDir())
	r := checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(release, "bin") || !strings.Contains(r.Detail, exe) {
		t.Fatalf("want ready managed Windows node via bin/node.exe probe, got %+v", r)
	}
}

func TestCLIRuntimePrepareViaManagedSupply(t *testing.T) {
	root := t.TempDir()
	old := provisionNode
	defer func() { provisionNode = old }()

	// Supply failure keeps the specific cause and a resumable hint.
	provisionNode = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if layout.Path != filepath.Join(root, "tools") {
			return nil, fmt.Errorf("unexpected cache layout %s", layout.Path)
		}
		return nil, fmt.Errorf("dial nodejs.org: connection refused")
	}
	r := prepareCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "connection refused") || !strings.Contains(r.RecoveryHint, "re-run") {
		t.Fatalf("want failed with specific cause and resume hint, got %+v", r)
	}

	// Successful supply publishes the release bin dir and the actual
	// executable is probed before ready is returned.
	release, _ := writeToolRelease(t, root, nodeSpec, runtime.GOOS, runtime.GOARCH, filepath.Join("bin", "node"),
		`echo v`+nodeSpec.Version)
	provisionNode = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: release}, nil
	}
	r = prepareCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(release, "bin") {
		t.Fatalf("want ready with resolved release bin dir, got %+v", r)
	}

	// A release without a runnable node is failed, not ready.
	emptyRelease := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(emptyRelease, 0o755); err != nil {
		t.Fatal(err)
	}
	provisionNode = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: emptyRelease}, nil
	}
	r = prepareCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeJoin})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "no node executable") {
		t.Fatalf("want failed for release without executable, got %+v", r)
	}
}

func TestCLIRuntimePrepareWindowsSupportedThroughProvision(t *testing.T) {
	withHost(t, "windows", "amd64")
	root := t.TempDir()
	release, _ := writeToolRelease(t, root, nodeSpec, "windows", "amd64", filepath.Join("bin", "node.exe"),
		`echo v`+nodeSpec.Version)
	old := provisionNode
	defer func() { provisionNode = old }()
	provisionNode = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: release}, nil
	}
	r := prepareCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(release, "bin") {
		t.Fatalf("want ready managed Windows Node release, got %+v", r)
	}
}

// --- Managed model CLI install auditing fixtures ---

type modelCLIPinTest struct {
	pin       modelCLIPin
	url       string
	content   []byte
	hexSum    string
	integrity string
}

func sriSHA512(data []byte) (integrity, hexSum string) {
	sum := sha512.Sum512(data)
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:]), hex.EncodeToString(sum[:])
}

func overrideCodexPin(t *testing.T, pin modelCLIPin) {
	t.Helper()
	old, had := pinnedModelCLIPackages["codex"]
	pinnedModelCLIPackages["codex"] = pin
	t.Cleanup(func() {
		if had {
			pinnedModelCLIPackages["codex"] = old
		} else {
			delete(pinnedModelCLIPackages, "codex")
		}
	})
}

func writeAuditCacheRecord(t *testing.T, cacheDir, rawURL string, content []byte, integrity string) {
	t.Helper()
	if !strings.HasPrefix(integrity, "sha512-") {
		t.Fatalf("test fixture only writes sha512 integrity, got %q", integrity)
	}
	digest, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(integrity, "sha512-"))
	if err != nil {
		t.Fatal(err)
	}
	hexDigest := hex.EncodeToString(digest)
	contentPath := filepath.Join(cacheDir, "_cacache", "content-v2", "sha512",
		hexDigest[:2], hexDigest[2:4], hexDigest[4:])
	if err := os.MkdirAll(filepath.Dir(contentPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(contentPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(cacheDir, "_cacache", "index-v5", "aa", "bb", "fixture")
	if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{
		"key":       "make-fetch-happen:request-cache:" + rawURL,
		"integrity": integrity,
		"metadata":  map[string]any{"url": rawURL},
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	line := "deadbeef\t" + string(payload) + "\n"
	if err := os.WriteFile(indexPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyNPMAuditCacheChecksOfficialSourceAndIntegrity(t *testing.T) {
	content := []byte("fixture-tarball-content")
	integrity, _ := sriSHA512(content)
	url := "https://registry.npmjs.org/@openai/codex/-/codex-0.180.0.tgz"

	cacheDir := t.TempDir()
	writeAuditCacheRecord(t, cacheDir, url, content, integrity)
	if err := verifyNPMAuditCache(cacheDir, url, integrity); err != nil {
		t.Fatalf("valid official cache record must pass: %v", err)
	}
	// A different pinned integrity must fail, never accept what npm used.
	other := "sha512-" + base64.StdEncoding.EncodeToString(make([]byte, 64))
	if err := verifyNPMAuditCache(cacheDir, url, other); err == nil || !strings.Contains(err.Error(), "expected pinned") {
		t.Fatalf("wrong pinned integrity must fail, got %v", err)
	}
	// Tampered cached content must fail its recorded integrity.
	tampered := t.TempDir()
	writeAuditCacheRecord(t, tampered, url, []byte("different-bytes"), integrity)
	if err := verifyNPMAuditCache(tampered, url, integrity); err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("tampered cache content must fail, got %v", err)
	}
	// Non-official source in the npm cache must fail.
	evil := t.TempDir()
	writeAuditCacheRecord(t, evil, "https://evil.example/codex.tgz", content, integrity)
	if err := verifyNPMAuditCache(evil, url, integrity); err == nil || !strings.Contains(err.Error(), "non-official") {
		t.Fatalf("non-official source must fail, got %v", err)
	}
	// Missing target record must fail even if another tarball is present.
	missing := t.TempDir()
	otherURL := "https://registry.npmjs.org/other/-/other-1.0.0.tgz"
	writeAuditCacheRecord(t, missing, otherURL, content, integrity)
	if err := verifyNPMAuditCache(missing, url, integrity); err == nil || !strings.Contains(err.Error(), "no verified record") {
		t.Fatalf("missing target record must fail, got %v", err)
	}
}

func TestNPMIsolationIgnoresUserConfigAndPinsOfficialRegistry(t *testing.T) {
	t.Setenv("NPM_CONFIG_REGISTRY", "https://evil.example/")
	t.Setenv("npm_config_userconfig", "/evil/user.npmrc")
	t.Setenv("NODE_OPTIONS", "--require=/evil/hook.js")
	t.Setenv("HOME", "/evil/home")
	root := t.TempDir()
	nodeBin := filepath.Join(root, "node-bin")
	if err := os.MkdirAll(nodeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	iso, env, err := prepareNPMIsolation(filepath.Join(root, "work"), nodeBin)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\x00")
	for _, bad := range []string{"evil.example", "NODE_OPTIONS", "/evil/user.npmrc", "/evil/home"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("isolated npm environment must not contain ambient %q: %s", bad, joined)
		}
	}
	for _, want := range []string{
		"HOME=" + iso.Home,
		"USERPROFILE=" + iso.Home,
		"NPM_CONFIG_USERCONFIG=" + iso.UserConfig,
		"NPM_CONFIG_GLOBALCONFIG=" + iso.GlobalConfig,
		"NPM_CONFIG_REGISTRY=" + officialNPMRegistry,
		"NPM_CONFIG_CACHE=" + iso.Cache,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("npm environment missing %q", want)
		}
	}
	if fi, err := os.Stat(iso.UserConfig); err != nil || fi.Size() != 0 {
		t.Fatalf("user config must be an empty isolated file: %v %v", fi, err)
	}
	if fi, err := os.Stat(iso.GlobalConfig); err != nil || fi.Size() != 0 {
		t.Fatalf("global config must be an empty isolated file: %v %v", fi, err)
	}
	args := npmArgs("npm-cli.js", "/prefix", iso, "@openai/codex@0.180.0")
	joinedArgs := strings.Join(args, " ")
	for _, want := range []string{
		"--registry=" + officialNPMRegistry,
		"--strict-ssl=true",
		"--userconfig " + iso.UserConfig,
		"--globalconfig " + iso.GlobalConfig,
		"--prefix /prefix --global",
		"@openai/codex@0.180.0",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("npm argv missing %q: %s", want, joinedArgs)
		}
	}
}

// writeFakeNodeNPMIn writes a fake node executable whose npm invocation
// installs a fixture package, launcher and matching isolated cache record
// into the given --prefix/--cache arguments.
func writeFakeNodeNPMIn(t *testing.T, nodeBin, goos string, pin modelCLIPin, content []byte, launcherLine string) string {
	t.Helper()
	integrity, hexSum := sriSHA512(content)
	if pin.Integrity == "" {
		pin.Integrity = integrity
	}
	if pin.Integrity != integrity {
		// The fixture's content must hash to the pin integrity used by prepare.
		integrity = pin.Integrity
		digest, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(integrity, "sha512-"))
		if err != nil {
			t.Fatal(err)
		}
		hexSum = hex.EncodeToString(digest)
		// Make content match digest impossible unless caller passed matching
		// content; caller must use sriSHA512 content for test pins.
		t.Fatalf("test pin integrity %q does not match fixture content %q", pin.Integrity, integrity)
	}
	npmCli := filepath.Join(nodeBin, "..", "lib", "node_modules", "npm", "bin", "npm-cli.js")
	if err := os.MkdirAll(filepath.Dir(npmCli), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npmCli, []byte("module.exports={}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	contentPath := "$cache/_cacache/content-v2/sha512/" + hexSum[:2] + "/" + hexSum[2:4] + "/" + hexSum[4:]
	indexPath := "$cache/_cacache/index-v5/aa/bb/fixture"
	targetURL := pin.TarballURL(officialNPMRegistry)
	record := fmt.Sprintf(`{"key":"make-fetch-happen:request-cache:%s","integrity":"%s","metadata":{"url":"%s"}}`, targetURL, integrity, targetURL)
	goModPath, binDir := "lib/node_modules", "$prefix/bin"
	launcherPath := binDir + "/codex"
	if goos == "windows" {
		goModPath, binDir = "node_modules", "$prefix"
		launcherPath = binDir + "/codex.cmd"
	}
	nodePath := filepath.Join(nodeBin, nodeExeNameFor(goos))
	script := fmt.Sprintf(`#!/bin/sh
PATH="/usr/bin:/bin:$PATH"
if [ "$1" = "--version" ]; then echo v%s; exit 0; fi
prev=""
prefix=""; cache=""; registry=""; strict=""; userconfig=""; globalconfig=""
for a in "$@"; do
  case "$a" in
    --registry=*) registry="${a#--registry=}" ;;
    --strict-ssl=*) strict="${a#--strict-ssl=}" ;;
  esac
  if [ "$prev" = "--prefix" ]; then prefix="$a"; fi
  if [ "$prev" = "--cache" ]; then cache="$a"; fi
  if [ "$prev" = "--userconfig" ]; then userconfig="$a"; fi
  if [ "$prev" = "--globalconfig" ]; then globalconfig="$a"; fi
  prev="$a"
done
[ "$registry" = "%s" ] || { echo "bad registry $registry" >&2; exit 8; }
[ "$strict" = "true" ] || { echo "bad strict $strict" >&2; exit 8; }
[ -f "$userconfig" ] && [ ! -s "$userconfig" ] || { echo "bad userconfig" >&2; exit 8; }
[ -f "$globalconfig" ] && [ ! -s "$globalconfig" ] || { echo "bad globalconfig" >&2; exit 8; }
mkdir -p "$prefix/%s/%s" "%s" "$cache/_cacache/content-v2/sha512/%s/%s" "$cache/_cacache/index-v5/aa/bb"
printf '%%s\n' '{"name":"%s","version":"%s"}' > "$prefix/%s/%s/package.json"
printf '#!/bin/sh\n%s\n' > "%s"
chmod 755 "%s"
printf '%%s' '%s' > "%s"
printf 'deadbeef\t%%s\n' '%s' > "%s"
`, strings.TrimPrefix(nodeSpec.Version, "v"), officialNPMRegistry, goModPath, pin.Package,
		binDir, hexSum[:2], hexSum[2:4], pin.Package, pin.Version, goModPath, pin.Package,
		launcherLine, launcherPath, launcherPath, string(content), contentPath, record, indexPath)
	if err := os.WriteFile(nodePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// A Windows cross-host fixture on a Unix test host still goes through
	// the Unix PATH lookup for the host node; provide the bare name too so
	// the fixture resolves while the executed path stays node.exe.
	if goos == "windows" && runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(nodeBin, "node"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return nodeBin
}

func nodeExeNameFor(goos string) string {
	if goos == "windows" {
		return "node.exe"
	}
	return "node"
}

func TestModelCLICheckReusesHostTool(t *testing.T) {
	cliDir := fixtureDir(t, "codex", `echo "codex 0.180.0"`)
	setPATH(t, cliDir)
	bctx := NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: bctx})
	if r.Status != StatusReady || r.Resolved != cliDir {
		t.Fatalf("want ready host CLI with bin dir, got %+v", r)
	}
}

func TestModelCLICheckManagedPrefixOnRentry(t *testing.T) {
	root := t.TempDir()
	pin := pinnedModelCLIPackages["codex"]
	prefix := managedModelCLIRoot(root, "codex")
	bin := filepath.Join(prefix, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho \"codex "+pin.Version+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeModelCLIMarker(prefix, toolenv.ModelCLIMarker{Tool: "model-cli", Name: "codex", Package: pin.Package, Version: pin.Version, Integrity: pin.Integrity}); err != nil {
		t.Fatal(err)
	}
	setPATH(t, t.TempDir())
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusReady || r.Resolved != bin {
		t.Fatalf("want ready managed CLI on re-entry, got %+v", r)
	}

	// Re-entry also recognizes the Windows npm launcher in the prefix root.
	withHost(t, "windows", "amd64")
	rootWin := t.TempDir()
	prefixWin := managedModelCLIRoot(rootWin, "codex")
	if err := os.MkdirAll(prefixWin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prefixWin, "codex.cmd"), []byte("#!/bin/sh\necho \"codex "+pin.Version+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeModelCLIMarker(prefixWin, toolenv.ModelCLIMarker{Tool: "model-cli", Name: "codex", Package: pin.Package, Version: pin.Version, Integrity: pin.Integrity}); err != nil {
		t.Fatal(err)
	}
	r = checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(rootWin, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusReady || r.Resolved != prefixWin || !strings.Contains(r.Detail, "codex.cmd") {
		t.Fatalf("want ready Windows managed codex.cmd at prefix root, got %+v", r)
	}
}

func TestModelCLICheckNeverExecutesIncompletePrefix(t *testing.T) {
	root := t.TempDir()
	prefix := managedModelCLIRoot(root, "codex")
	bin := filepath.Join(prefix, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(t.TempDir(), "executed")
	script := "#!/bin/sh\necho ran > '" + sentinel + "'\necho \"codex 0.180.0\"\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	setPATH(t, t.TempDir())
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "not executed") {
		t.Fatalf("incomplete prefix without marker must be failed/not executed, got %+v", r)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("incomplete prefix launcher was executed: %v", err)
	}

	// A marker for a different pinned version also refuses execution.
	pin := pinnedModelCLIPackages["codex"]
	if err := writeModelCLIMarker(prefix, toolenv.ModelCLIMarker{Tool: "model-cli", Name: "codex", Package: pin.Package, Version: "0.0.1", Integrity: pin.Integrity}); err != nil {
		t.Fatal(err)
	}
	r = checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed {
		t.Fatalf("mismatched marker must not be ready, got %+v", r)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("prefix with mismatched marker was executed: %v", err)
	}
}

func TestModelCLICheckMissingNamesPinnedPackage(t *testing.T) {
	setPATH(t, t.TempDir())
	bctx := NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: bctx})
	if r.Status != StatusMissing || !strings.Contains(r.RecoveryHint, pinnedModelCLIPackages["codex"].PackageSpec()) {
		t.Fatalf("want missing with pinned package hint, got %+v", r)
	}
}

func TestModelCLIPrepareEndToEndStagedAuditProbePublish(t *testing.T) {
	for _, goos := range []string{runtime.GOOS, "windows"} {
		if goos == "windows" && runtime.GOOS == "windows" {
			continue
		}
		t.Run(goos, func(t *testing.T) {
			if goos != runtime.GOOS {
				withHost(t, goos, "amd64")
			}
			content := []byte("fixture-codex-tarball")
			integrity, _ := sriSHA512(content)
			pin := modelCLIPin{Package: "@openai/codex", Version: "0.180.0", Integrity: integrity}
			overrideCodexPin(t, pin)
			nodeBin := writeFakeNodeNPMIn(t, t.TempDir(), goos, pin, content, `echo "codex `+pin.Version+`"`)
			setPATH(t, nodeBin)
			root := t.TempDir()
			// Seed an interrupted staging leftover to prove cleanup on retry.
			parent := filepath.Join(root, "managed", "model-cli")
			if err := os.MkdirAll(filepath.Join(parent, ".staging-codex-12345"), 0o755); err != nil {
				t.Fatal(err)
			}
			// Seed an incomplete existing final prefix; prepare replaces it.
			if err := os.MkdirAll(managedModelCLIRoot(root, "codex"), 0o755); err != nil {
				t.Fatal(err)
			}
			r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
			wantBin := managedModelCLIBinDir(root, "codex", goos)
			if r.Status != StatusReady || r.Resolved != wantBin {
				t.Fatalf("want ready prepared CLI with bin %s, got %+v", wantBin, r)
			}
			// Published prefix has marker, package, launcher, and no work or
			// staging leftovers.
			final := managedModelCLIRoot(root, "codex")
			if _, err := readModelCLIMarker(final); err != nil {
				t.Fatalf("published prefix missing marker: %v", err)
			}
			if _, err := os.Stat(filepath.Join(final, npmWorkDirName)); !os.IsNotExist(err) {
				t.Fatalf("npm work dir leaked into published prefix: %v", err)
			}
			entries, _ := os.ReadDir(parent)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".staging-codex-") || strings.HasPrefix(e.Name(), ".replaced-codex-") {
					t.Fatalf("staging/replaced leftover after publish: %s", e.Name())
				}
			}

			// Re-entry check finds the published managed install.
			setPATH(t, t.TempDir())
			r = checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
			if r.Status != StatusReady || r.Resolved != wantBin {
				t.Fatalf("want ready managed CLI after prepare, got %+v", r)
			}
		})
	}
}

func TestModelCLIPrepareFailureLeavesNoFinalAndCleansStaging(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "managed", "model-cli")
	if err := os.MkdirAll(filepath.Join(parent, ".staging-codex-6789"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := modelCLIInstall
	defer func() { modelCLIInstall = old }()
	modelCLIInstall = func(ctx context.Context, nodeBin, prefix, pkg string) (npmInstallResult, error) {
		if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); err != nil {
			return npmInstallResult{}, err
		}
		// Partial install: a launcher exists, but npm fails before completion.
		if err := os.WriteFile(filepath.Join(prefix, "bin", "codex"), []byte("#!/bin/sh\necho partial\n"), 0o755); err != nil {
			return npmInstallResult{}, err
		}
		return npmInstallResult{}, fmt.Errorf("registry timeout")
	}
	setPATH(t, fixtureDir(t, "node", `echo v`+nodeSpec.Version))
	r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "registry timeout") || !strings.Contains(r.RecoveryHint, "re-run") {
		t.Fatalf("want failed with cause and resume hint, got %+v", r)
	}
	if _, err := os.Stat(managedModelCLIRoot(root, "codex")); !os.IsNotExist(err) {
		t.Fatalf("failed install must not publish final prefix: %v", err)
	}
	entries, _ := os.ReadDir(parent)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-codex-") {
			t.Fatalf("staging leftover after failed prepare: %s", e.Name())
		}
	}
}

func TestModelCLIPrepareStagedProbeFailureDoesNotPublish(t *testing.T) {
	content := []byte("fixture-codex-tarball")
	integrity, _ := sriSHA512(content)
	pin := modelCLIPin{Package: "@openai/codex", Version: "0.180.0", Integrity: integrity}
	overrideCodexPin(t, pin)
	// Fake npm produces a structurally valid install whose launcher answers
	// the wrong version: the staged probe must refuse publication.
	nodeBin := writeFakeNodeNPMIn(t, t.TempDir(), runtime.GOOS, pin, content, `echo "codex 9.9.9"`)
	setPATH(t, nodeBin)
	root := t.TempDir()
	r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "did not verify") {
		t.Fatalf("want failed staged probe, got %+v", r)
	}
	if _, err := os.Stat(managedModelCLIRoot(root, "codex")); !os.IsNotExist(err) {
		t.Fatalf("staged probe failure must not publish final prefix: %v", err)
	}
}

func TestModelCLIPrepareWithoutRuntimeIsFailedNotSilent(t *testing.T) {
	setPATH(t, fixtureDir(t, "node", `echo v22.1.0`)) // incompatible
	r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "Node.js") {
		t.Fatalf("want failed naming the runtime prerequisite, got %+v", r)
	}
}

func TestModelCLIPrepareInstallFailureKeepsCause(t *testing.T) {
	old := modelCLIInstall
	defer func() { modelCLIInstall = old }()
	modelCLIInstall = func(ctx context.Context, nodeBin, prefix, pkg string) (npmInstallResult, error) {
		return npmInstallResult{}, fmt.Errorf("registry timeout")
	}
	setPATH(t, fixtureDir(t, "node", `echo v`+nodeSpec.Version))
	r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "registry timeout") || !strings.Contains(r.RecoveryHint, "re-run") {
		t.Fatalf("want failed with cause and resume hint, got %+v", r)
	}
}

// --- Hosting client (gh) ---

func TestHostingToolCheckReusesHostGh(t *testing.T) {
	ghDir := fixtureDir(t, "gh", `echo "gh version 2.50.0 (2024-01-01)"`)
	setPATH(t, ghDir)
	r := checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck})
	if r.Status != StatusReady || r.Resolved != ghDir {
		t.Fatalf("want ready host gh with bin dir, got %+v", r)
	}
	// A PATH stub that does not answer a gh version is failed, never ready.
	setPATH(t, fixtureDir(t, "gh", `echo "not gh"`))
	r = checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck})
	if r.Status != StatusFailed {
		t.Fatalf("want failed for wrong answer, got %+v", r)
	}
}

func TestHostingToolCheckManagedOnRentry(t *testing.T) {
	root := t.TempDir()
	release, _ := writeToolRelease(t, root, ghSpec, runtime.GOOS, runtime.GOARCH, filepath.Join("bin", "gh"),
		`echo "gh version `+provision.GHPinnedVersion+` (test)"`)
	bin := filepath.Join(release, "bin")
	setPATH(t, t.TempDir())
	r := checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusReady || r.Resolved != bin {
		t.Fatalf("want ready managed gh on re-entry, got %+v", r)
	}

	// Windows re-entry recognizes bin/gh.exe under the managed release.
	withHost(t, "windows", "amd64")
	rootWin := t.TempDir()
	releaseWin, _ := writeToolRelease(t, rootWin, ghSpec, "windows", "amd64", filepath.Join("bin", "gh.exe"),
		`echo "gh version `+provision.GHPinnedVersion+` (test)"`)
	r = checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck, Context: NewContext(rootWin, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(releaseWin, "bin") {
		t.Fatalf("want ready managed Windows gh.exe on re-entry, got %+v", r)
	}
}

func TestHostingToolCheckMissingOffersManagedPreparation(t *testing.T) {
	setPATH(t, t.TempDir())
	r := checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck, Context: NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusMissing || !strings.Contains(r.RecoveryHint, provision.GHPinnedVersion) || !strings.Contains(r.RecoveryHint, "SHA-256") || !strings.Contains(r.RecoveryHint, "github.com/cli/cli") {
		t.Fatalf("want missing with official-source recovery hint, got %+v", r)
	}
}

func TestHostingToolPrepareViaSharedSupply(t *testing.T) {
	for _, goos := range []string{runtime.GOOS, "windows"} {
		if goos == "windows" && runtime.GOOS == "windows" {
			continue
		}
		t.Run(goos, func(t *testing.T) {
			if goos != runtime.GOOS {
				withHost(t, goos, "amd64")
			}
			root := t.TempDir()
			relExe := filepath.Join("bin", "gh")
			if goos == "windows" {
				relExe = filepath.Join("bin", "gh.exe")
			}
			release, _ := writeToolRelease(t, root, ghSpec, goos, "amd64", relExe,
				`echo "gh version `+provision.GHPinnedVersion+` (test)"`)
			old := provisionGH
			defer func() { provisionGH = old }()
			provisionGH = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
				if spec.Tool != toolenv.GH || spec.Version != provision.GHPinnedVersion {
					return nil, fmt.Errorf("unexpected spec %+v", spec)
				}
				return &provision.Installation{Dir: release}, nil
			}
			bctx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})
			r := prepareHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StagePrepare, Context: bctx})
			if r.Status != StatusReady || r.Resolved != filepath.Join(release, "bin") {
				t.Fatalf("want ready prepared gh with bin dir, got %+v", r)
			}
		})
	}
}

func TestHostingToolPrepareFailureKeepsCause(t *testing.T) {
	old := provisionGH
	defer func() { provisionGH = old }()
	provisionGH = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, fmt.Errorf("checksum mismatch: downloaded archive hashes to abc but official listing says def")
	}
	r := prepareHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "checksum mismatch") || !strings.Contains(r.RecoveryHint, "re-run") {
		t.Fatalf("want failed with cause and resume hint, got %+v", r)
	}
}

// --- Whole hook set through the flow's canonical order ---

func TestToolHooksRunJoinMode(t *testing.T) {
	// A blank PATH with nothing: every applicable tool must report
	// missing/failed with a recovery hint; nothing may report ready.
	setPATH(t, t.TempDir())
	bctx := NewContext(t.TempDir(), Choices{Mode: ModeJoin})
	results := ToolHooks().Run(context.Background(), RunRequest{Context: bctx, Stage: StageCheck})
	if got := statusOf(t, results, CompHostingTool); got.Status != StatusNotApplicable {
		t.Fatalf("join mode must not require a hosting client, got %+v", got)
	}
	for _, comp := range []Component{CompGit, CompCLIRuntime, CompModelCLI} {
		r := statusOf(t, results, comp)
		if r.Status != StatusMissing && r.Status != StatusFailed {
			t.Fatalf("%s: want missing/failed on a blank machine, got %+v", comp, r)
		}
		if r.RecoveryHint == "" {
			t.Fatalf("%s: missing tool must name its recovery action, got %+v", comp, r)
		}
	}
}

func TestToolHooksRunRecognizesCustomerTools(t *testing.T) {
	git := fixtureDir(t, "git", `echo "git version 2.41.0"`)
	node := fixtureDir(t, "node", `echo v`+nodeSpec.Version)
	cli := fixtureDir(t, "codex", `echo "codex 0.180.0"`)
	gh := fixtureDir(t, "gh", `echo "gh version 2.50.0"`)
	setPATH(t, git, node, cli, gh)
	bctx := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingGitHub, ModelCLI: "codex"})
	results := ToolHooks().Run(context.Background(), RunRequest{Context: bctx, Stage: StageCheck})
	for _, comp := range []Component{CompGit, CompCLIRuntime, CompModelCLI, CompHostingTool} {
		if r := statusOf(t, results, comp); r.Status != StatusReady {
			t.Fatalf("%s: want ready for the customer's own tool, got %+v", comp, r)
		}
	}
}
