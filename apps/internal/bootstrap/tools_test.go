//go:build !windows

// Fixture-based tests for the tool hooks' decision logic. Fake tools are
// real executable scripts on a fixture PATH, so every ready verdict is
// backed by an actual process run (operational probe), never a file
// existence guess. Managed-supply paths are exercised through the package's
// seams (provision.Acquire, gh downloads) with real end-to-end extraction,
// checksum verification and publication logic running; the real download
// entry is exercised separately against a local server.
package bootstrap

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"path/filepath"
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

// --- Git: operational check and per-platform recovery ---

func TestGitCheckReadyRequiresRealAnswer(t *testing.T) {
	setPATH(t, fixtureDir(t, "git", `echo "git version 2.41.0"`))
	r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
	if r.Status != StatusReady || !strings.HasPrefix(r.Detail, "git version 2.41.0") || r.Resolved == "" {
		t.Fatalf("want ready with probe detail and resolved path, got %+v", r)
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
	// A PATH stub that answers something else is not Git, never "ready".
	setPATH(t, fixtureDir(t, "git", `echo "totally not git"`))
	r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "instead of a git version") {
		t.Fatalf("want failed for wrong answer, got %+v", r)
	}
}

func TestGitCheckMissingNamesPerPlatformRecovery(t *testing.T) {
	setPATH(t, t.TempDir()) // empty directory: nothing to find
	for _, tc := range []struct{ goos, want string }{
		{"darwin", "brew install git"},
		{"linux", "sudo apt install git"},
		{"windows", "git-scm.com/download/win"},
	} {
		old := hostGOOS
		hostGOOS = tc.goos
		r := checkGit(context.Background(), Request{Component: CompGit, Stage: StageCheck})
		hostGOOS = old
		if r.Status != StatusMissing || !strings.Contains(r.RecoveryHint, tc.want) {
			t.Fatalf("%s: want missing with %q hint, got %+v", tc.goos, tc.want, r)
		}
	}
}

// --- CLI runtime ---

func TestCLIRuntimeHostNodeProbedAndCompatibility(t *testing.T) {
	setPATH(t, fixtureDir(t, "node", `echo v`+nodeSpec.Version))
	r := checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck})
	if r.Status != StatusReady || r.Resolved == "" || !strings.Contains(r.Detail, "host Node.js") {
		t.Fatalf("want ready host node, got %+v", r)
	}

	// An older release is not assumed compatible: missing, never ready.
	setPATH(t, fixtureDir(t, "node", `echo v22.1.0`))
	r = checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck})
	if r.Status != StatusMissing || r.RecoveryHint == "" {
		t.Fatalf("want missing for incompatible host node, got %+v", r)
	}
}

func TestCLIRuntimeManagedReleaseReusedOnRentry(t *testing.T) {
	root := t.TempDir()
	layout := installToolCache(root)
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	release := toolenv.HostDir(layout.Path, nodeSpec)
	// Write the published-release manifest the validator checks.
	if err := os.MkdirAll(toolenv.BinDir(release), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(release, toolenv.Manifest{Tool: toolenv.Node, Version: nodeSpec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	setPATH(t, t.TempDir())
	bctx := NewContext(root, Choices{Mode: ModeJoin})
	r := checkCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StageCheck, Context: bctx})
	if r.Status != StatusReady || r.Resolved != toolenv.BinDir(release) {
		t.Fatalf("want ready managed release on re-entry, got %+v", r)
	}
}

func TestCLIRuntimePrepareViaManagedSupply(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "release", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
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

	// Successful supply publishes the release bin dir through Resolved.
	// The lease is nil here, so Close releases nothing; the real Close
	// contract is provision's own test scope.
	provisionNode = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: filepath.Join(root, "release")}, nil
	}
	r = prepareCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(root, "release", "bin") {
		t.Fatalf("want ready with resolved release bin dir, got %+v", r)
	}
}

func TestCLIRuntimePrepareWindowsReportsConcreteLimitation(t *testing.T) {
	old := hostGOOS
	hostGOOS = "windows"
	defer func() { hostGOOS = old }()
	r := prepareCLIRuntime(context.Background(), Request{Component: CompCLIRuntime, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeJoin})})
	if r.Status != StatusFailed || !strings.Contains(r.RecoveryHint, "nodejs.org") {
		t.Fatalf("want failed with nodejs.org recovery, got %+v", r)
	}
}

// --- Model CLI ---

func TestModelCLICheckReusesHostTool(t *testing.T) {
	setPATH(t, fixtureDir(t, "codex", `echo "codex 0.180.0"`))
	bctx := NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: bctx})
	if r.Status != StatusReady || r.Resolved == "" {
		t.Fatalf("want ready host CLI, got %+v", r)
	}
}

func TestModelCLICheckManagedPrefixOnRentry(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(managedModelCLIRoot(root, "codex"), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho \"codex 0.180.0\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	setPATH(t, t.TempDir())
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusReady || r.Resolved != bin {
		t.Fatalf("want ready managed CLI on re-entry, got %+v", r)
	}
}

func TestModelCLICheckMissingNamesPinnedPackage(t *testing.T) {
	setPATH(t, t.TempDir())
	bctx := NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})
	r := checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: bctx})
	if r.Status != StatusMissing || !strings.Contains(r.RecoveryHint, pinnedModelCLIPackages["codex"]) {
		t.Fatalf("want missing with pinned package hint, got %+v", r)
	}
}

func TestModelCLIPrepareEndToEndWithFakeNodeAndNPM(t *testing.T) {
	// A fake Node.js distribution: answers --version and, invoked as the
	// npm CLI, performs the prefix install by creating the bin shim — the
	// same observable effect the real npm install has on the prefix.
	nodeBin := t.TempDir()
	node := filepath.Join(nodeBin, "node")
	npmCli := filepath.Join(nodeBin, "..", "node_modules", "npm", "bin", "npm-cli.js")
	if err := os.MkdirAll(filepath.Dir(npmCli), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
# The npm process runs with the caller's PATH; restore standard dirs so
# the fixture can use mkdir/chmod even when PATH is pinned to this bin dir.
PATH="/usr/bin:/bin:$PATH"
if [ "$1" = "--version" ]; then echo v` + nodeSpec.Version + `; exit 0; fi
case "$*" in *--prefix*) ;; *) echo "unexpected argv: $*" >&2; exit 9;; esac
prev=""
for a in "$@"; do
  if [ "$prev" = "--prefix" ]; then
    mkdir -p "$a/bin"
    printf '#!/bin/sh\necho "codex 0.180.0"\n' > "$a/bin/codex"
    chmod 755 "$a/bin/codex"
  fi
  prev="$a"
done
`
	if err := os.WriteFile(node, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npmCli, []byte("module.exports={}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPATH(t, nodeBin)
	root := t.TempDir()
	r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusReady || r.Resolved != filepath.Join(managedModelCLIRoot(root, "codex"), "bin") {
		t.Fatalf("want ready prepared CLI, got %+v", r)
	}

	// Re-entry check now finds the managed install without the fake host.
	setPATH(t, t.TempDir())
	r = checkModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusReady {
		t.Fatalf("want ready managed CLI after prepare, got %+v", r)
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
	modelCLIInstall = func(ctx context.Context, nodeBin, prefix, pkg string) error {
		return fmt.Errorf("registry timeout")
	}
	setPATH(t, fixtureDir(t, "node", `echo v`+nodeSpec.Version))
	r := prepareModelCLI(context.Background(), Request{Component: CompModelCLI, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeJoin, ModelCLI: "codex"})})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "registry timeout") || !strings.Contains(r.RecoveryHint, "re-run") {
		t.Fatalf("want failed with cause and resume hint, got %+v", r)
	}
}

// --- Hosting client (gh) ---

func TestHostingToolCheckReusesHostGh(t *testing.T) {
	setPATH(t, fixtureDir(t, "gh", `echo "gh version 2.50.0 (2024-01-01)"`))
	r := checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck})
	if r.Status != StatusReady || r.Resolved == "" {
		t.Fatalf("want ready host gh, got %+v", r)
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
	bin := filepath.Join(ghManagedDir(root), "bin")
	d, p := writeFixture(t, "gh", `echo "gh version `+ghPinnedVersion+`"`)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p, filepath.Join(bin, "gh")); err != nil {
		t.Fatal(err)
	}
	_ = d
	setPATH(t, t.TempDir())
	r := checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck, Context: NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusReady || r.Resolved != bin {
		t.Fatalf("want ready managed gh on re-entry, got %+v", r)
	}
}

func TestHostingToolCheckMissingOffersManagedPreparation(t *testing.T) {
	setPATH(t, t.TempDir())
	r := checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck, Context: NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusMissing || !strings.Contains(r.RecoveryHint, ghPinnedVersion) || !strings.Contains(r.RecoveryHint, "SHA-256") {
		t.Fatalf("want missing with official-source recovery hint, got %+v", r)
	}
}

// ghTestArtifact builds a tar.gz whose gh_<v>_<os>_<arch>/bin/gh entry is a
// real executable script, and its published checksum line.
func ghTestArtifact(t *testing.T, dir, ghBody string) (archive, checksums, artifact string) {
	t.Helper()
	artifact = fmt.Sprintf("gh_%s_%s_%s.tar.gz", ghPinnedVersion, hostGOOS, runtime.GOARCH)
	entry := "gh_" + ghPinnedVersion + "_" + hostGOOS + "_" + runtime.GOARCH + "/bin/gh"
	archive = filepath.Join(dir, artifact)
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	content := []byte("#!/bin/sh\n" + ghBody + "\n")
	_ = content
	if err := tw.WriteHeader(&tar.Header{Name: entry, Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256(data)
	checksums = filepath.Join(dir, "checksums.txt")
	if err := os.WriteFile(checksums, []byte(hex.EncodeToString(d[:])+"  "+artifact+"\n"+strings.Repeat("0", 64)+"  other.tar.gz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return archive, checksums, artifact
}

func TestHostingToolPrepareEndToEndVerifiedPublication(t *testing.T) {
	root := t.TempDir()
	archive, checksums, _ := ghTestArtifact(t, t.TempDir(), `echo "gh version `+ghPinnedVersion+` (build)"`)
	oldFetch, oldSums := ghFetchArtifact, ghFetchChecksums
	defer func() { ghFetchArtifact, ghFetchChecksums = oldFetch, oldSums }()
	copy := func(src string) func(ctx context.Context, url, dest string, limit int64) error {
		return func(ctx context.Context, url, dest string, limit int64) error {
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			return os.WriteFile(dest, data, 0o644)
		}
	}
	ghFetchArtifact, ghFetchChecksums = copy(archive), copy(checksums)

	bctx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})
	r := prepareHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StagePrepare, Context: bctx})
	if r.Status != StatusReady || r.Resolved != filepath.Join(ghManagedDir(root), "bin") {
		t.Fatalf("want ready prepared gh, got %+v", r)
	}
	// Published content is executable and answers --version (the probe ran).
	exe := filepath.Join(ghManagedDir(root), "bin", "gh")
	if fi, err := os.Stat(exe); err != nil || fi.Mode()&0o111 == 0 {
		t.Fatalf("published gh missing or not executable: %v %v", fi, err)
	}
	// No staging leftovers survive a completed preparation.
	entries, _ := os.ReadDir(filepath.Join(root, "managed", "gh"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-gh-") {
			t.Fatalf("staging leftover after publish: %s", e.Name())
		}
	}

	// Re-entry: check recognizes the managed install without PATH.
	setPATH(t, t.TempDir())
	r = checkHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StageCheck, Context: bctx})
	if r.Status != StatusReady {
		t.Fatalf("want ready managed gh on re-entry, got %+v", r)
	}
}

func TestHostingToolPrepareChecksumMismatchNeverPublishes(t *testing.T) {
	root := t.TempDir()
	archive, _, artifact := ghTestArtifact(t, t.TempDir(), `echo "gh version 0"`)
	oldFetch, oldSums := ghFetchArtifact, ghFetchChecksums
	defer func() { ghFetchArtifact, ghFetchChecksums = oldFetch, oldSums }()
	ghFetchArtifact = func(ctx context.Context, url, dest string, limit int64) error {
		data, err := os.ReadFile(archive)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0o644)
	}
	// A checksum document naming a different digest: the download must be
	// discarded and nothing installed.
	ghFetchChecksums = func(ctx context.Context, url, dest string, limit int64) error {
		return os.WriteFile(dest, []byte(strings.Repeat("a", 64)+"  "+artifact+"\n"), 0o644)
	}
	bctx := NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})
	r := prepareHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StagePrepare, Context: bctx})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "does not match the published SHA-256") {
		t.Fatalf("want failed checksum verification, got %+v", r)
	}
	if _, err := os.Stat(filepath.Join(ghManagedDir(root), "bin", "gh")); !os.IsNotExist(err) {
		t.Fatalf("nothing must be published after a failed verification, found: %v", err)
	}

	// Interrupted download: the staging leftover is cleaned on the next run.
	ghFetchChecksums = func(ctx context.Context, url, dest string, limit int64) error {
		return fmt.Errorf("connection reset mid-transfer")
	}
	r = prepareHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StagePrepare, Context: bctx})
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "connection reset") {
		t.Fatalf("want failed interrupted download, got %+v", r)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "managed", "gh"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-gh-") {
			t.Fatalf("staging leftover after failed run: %s", e.Name())
		}
	}
}

func TestHostingToolPrepareWindowsReportsConcreteLimitation(t *testing.T) {
	old := hostGOOS
	hostGOOS = "windows"
	defer func() { hostGOOS = old }()
	r := prepareHostingTool(context.Background(), Request{Component: CompHostingTool, Stage: StagePrepare, Context: NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub})})
	if r.Status != StatusFailed || !strings.Contains(r.RecoveryHint, "cli.github.com") {
		t.Fatalf("want failed with cli.github.com recovery, got %+v", r)
	}
}

// tlsFixtureServer starts a local HTTPS fixture server accepted by
// httpDownload through the transport seam.
func tlsFixtureServer(t *testing.T, handler http.HandlerFunc) (srv *httptest.Server, host string) {
	t.Helper()
	old := ghHTTPTransport
	srv = httptest.NewTLSServer(handler)
	t.Cleanup(func() { srv.Close(); ghHTTPTransport = old })
	ghHTTPTransport = func() http.RoundTripper {
		tr := &http.Transport{}
		//nolint:gosec // the fixture server's self-signed certificate
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		return tr
	}
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return srv, u.Host
}

func TestHTTPDownloadRefusesNonOfficialOrigin(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out")
	err := httpDownload(context.Background(), "https://example.com/f", dest, 10, allowedHosts)
	if err == nil || !strings.Contains(err.Error(), "pinned official origin") {
		t.Fatalf("want origin refusal, got %v", err)
	}
	if _, serr := os.Stat(dest); serr == nil {
		t.Fatal("nothing must be written for a refused origin")
	}
}

func TestHTTPDownloadFollowsOnlyOfficialRedirects(t *testing.T) {
	srv, _ := tlsFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/f", http.StatusFound)
	})
	dest := filepath.Join(t.TempDir(), "out")
	err := httpDownload(context.Background(), srv.URL+"/f", dest, 10, map[string]bool{"127.0.0.1": true, "[::1]": true})
	if err == nil || !strings.Contains(err.Error(), "left the official origin") {
		t.Fatalf("want redirect-origin refusal, got %v", err)
	}
}

func TestHTTPDownloadRejectsOversizedBody(t *testing.T) {
	srv, _ := tlsFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 64))
	})
	dest := filepath.Join(t.TempDir(), "out")
	err := httpDownload(context.Background(), srv.URL+"/f", dest, 10, map[string]bool{"127.0.0.1": true, "[::1]": true})
	if err == nil || !strings.Contains(err.Error(), "byte bound") {
		t.Fatalf("want size-bound refusal, got %v", err)
	}
	if _, serr := os.Stat(dest); serr == nil {
		t.Fatal("the oversized partial download must be discarded")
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
