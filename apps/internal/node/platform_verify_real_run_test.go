package node

// Real platform-verification entry runs on this Linux runner: an actual Go
// compile+run of the candidate through the managed preparation/sandbox, and
// a real `npm ci --ignore-scripts` locked restore from a controlled local
// registry followed by the real `npm test` — with the receipt carrying the
// selected toolchain facts and the separate restore outcome.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// readOnlyCacheRoot creates a managed tool cache root with its own cleanup:
// a production-provisioned release is tightened to 0444/0555 and a plain
// os.RemoveAll cannot unlink entries of a 0555 directory, so the cleanup
// makes every directory writable top-down first (the same forceRemoveAll
// order provision itself uses). The root lives outside t.TempDir because
// the testing package's own RemoveAll cleanup would otherwise fail after a
// test that acquired a real release.
func readOnlyCacheRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "cv-verify-cache-")
	if err != nil {
		t.Fatalf("managed tool cache root: %v", err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("managed tool cache cleanup: %v", err)
		}
	})
	return root
}

func TestPlatformVerifyRealGoRunInCandidate(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module realprobe\n\ngo 1.22\n")
	write("main.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() {\n\tfmt.Println(\"real-go-run-ok\", os.Getenv(\"GOVERSION\"))\n\tif err := os.WriteFile(\"out.txt\", []byte(\"ran\"), 0o600); err != nil {\n\t\tfmt.Fprintln(os.Stderr, err)\n\t\tos.Exit(3)\n\t}\n}\n")
	scratch, env, toolPath := verifyTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "go-run",
		Argv: []string{"go", "run", "main.go"},
	}, nil, 2*time.Minute)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("real go run did not pass: %+v", res)
	}
	if res.StartedAt.IsZero() || !res.EndedAt.After(res.StartedAt) {
		t.Fatalf("real go run lost its execution window: %+v", res)
	}
	data, err := os.ReadFile(filepath.Join(work, "out.txt"))
	if err != nil || string(data) != "ran" {
		t.Fatalf("the real compiled binary did not run inside the candidate checkout: %v %q", err, data)
	}
	if len(res.Tools) != 1 || res.Tools[0].Tool != "go" || res.Tools[0].Source != "host" ||
		!strings.Contains(res.Tools[0].Actual, "1.27") || !filepath.IsAbs(res.Tools[0].Entry) {
		t.Fatalf("real go run lost the selected toolchain evidence: %+v", res.Tools)
	}
}

// realRegistryTar builds the published package tarball and its lockfile
// integrity, served by a controlled local httptest registry.
func realRegistryTar(t *testing.T) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	entry := func(name, content string) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	entry("package/package.json", `{"name":"realreg","version":"1.0.0","main":"index.js"}`+"\n")
	entry("package/index.js", "module.exports = { hello: 'world' };\n")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum512(buf.Bytes())
	return buf.Bytes(), "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
}

func TestPlatformVerifyRealNPMRestoreAndTestFromLocalRegistry(t *testing.T) {
	requireRealVerifySandbox(t)
	// Leave the selected runtime visible to npm's package script while
	// keeping unrelated ambient directories out of libuv's shell lookup.
	if node, err := exec.LookPath("node"); err == nil {
		t.Setenv("PATH", strings.Join([]string{filepath.Dir(node), "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	}
	tarball, integrity := realRegistryTar(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/realreg/-/realreg-1.0.0.tgz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(tarball)
	}))
	defer srv.Close()

	work := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", `{"name":"real-restore-probe","version":"1.0.0","dependencies":{"realreg":"^1.0.0"},"scripts":{"test":"node test.js"}}`+"\n")
	write("test.js", "const m = require('realreg');\nif (m.hello !== 'world') { process.exit(7); }\nconsole.log('real-npm-test-ok');\n")
	write("package-lock.json", fmt.Sprintf(`{
"lockfileVersion":3,
"packages":{
 "":{"name":"real-restore-probe","version":"1.0.0","dependencies":{"realreg":"^1.0.0"}},
 "node_modules/realreg":{"version":"1.0.0","resolved":%q,"integrity":%q}
}
}`+"\n", srv.URL+"/realreg/-/realreg-1.0.0.tgz", integrity))

	if runtime.GOOS == "darwin" {
		// Exercise the managed Node distribution. A split Homebrew install
		// needs libraries outside the platform sandbox's host entry grant.
		t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	}
	scratch, env, toolPath := verifyTestEnv(t, work)
	cacheRoot := readOnlyCacheRoot(t)
	cache, closeCache := verifyToolCache(filepath.Join(cacheRoot, "go-build"), work, scratch)
	defer closeCache()
	cmd := p.PlatformVerifyCommand{
		Name: "npm-test",
		Argv: []string{"npm", "test"},
	}
	// The selected toolchain is deterministic per host, not always the host
	// entry: a host whose node/npm cannot satisfy the derived requirement
	// is correctly supplied from a provisioned managed release instead.
	// The expectation below is derived independently of the selection and
	// rendering code under test, from concrete host probes and the approved
	// default release, so the single production entry — the real run that
	// follows, against the still-cold test cache — is the only code path
	// that ever provisions or prepares anything here.
	hostNode, hostErr := procenv.ExecutableLookup("node", toolPath)
	hostActual, hostNPM := "", ""
	if hostErr == nil {
		if abs, absErr := filepath.Abs(hostNode); absErr == nil {
			hostNode = abs
		}
		hostActual = execprep.ProbeVersion(t.Context(), hostNode, "node", toolenv.Node)
		if hostActual != "" {
			hostNPM = probeHostNPMVersion(t, filepath.Dir(hostNode))
		}
	}
	target := execprep.DefaultVersion(toolenv.Node)
	hostUsable := hostActual != "" && execprep.DefaultCompatible(hostActual, target)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, cmd, cache, 3*time.Minute)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("real npm restore+test did not pass: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(work, "node_modules", "realreg", "index.js")); err != nil {
		t.Fatalf("the real restore did not materialize the locked dependency: %v", err)
	}
	if res.Restore == nil || res.Restore.Outcome != p.PlatformVerifyPassed ||
		res.Restore.ExitCode == nil || *res.Restore.ExitCode != 0 ||
		strings.Join(res.Restore.Argv, "\x00") != "npm\x00ci\x00--ignore-scripts" ||
		res.Restore.StartedAt.IsZero() || !res.Restore.EndedAt.Before(res.StartedAt) {
		t.Fatalf("real restore evidence missing or out of order: %+v command window %v..%v", res.Restore, res.StartedAt, res.EndedAt)
	}
	if len(res.Tools) != 1 || res.Tools[0].Tool != "node" {
		t.Fatalf("receipt tool evidence is not exactly the node selection: %+v", res.Tools)
	}
	got := res.Tools[0]
	if hostUsable {
		wantEntry, entryErr := procenv.ExecutableLookup("npm", []string{filepath.Dir(hostNode)})
		if entryErr != nil {
			t.Fatalf("host node %s has no companion npm beside it: %v", hostNode, entryErr)
		}
		if got.Source != execprep.SourceHost {
			t.Fatalf("compatible host node %s (%s) was not reused: %+v", hostNode, hostActual, got)
		}
		if got.Version != target || got.Actual != hostActual || got.NPM != hostNPM {
			t.Fatalf("host selection lost its concrete version facts: got %+v want version %s actual %s npm %s", got, target, hostActual, hostNPM)
		}
		if got.Entry != wantEntry {
			t.Fatalf("host selection entry is not the companion npm %s: %+v", wantEntry, got)
		}
	} else {
		if got.Source != execprep.SourceManaged {
			t.Fatalf("host node %s (actual %q) cannot satisfy the default release %s, but the selection did not provision: %+v", hostNode, hostActual, target, got)
		}
		if got.Version != target {
			t.Fatalf("managed selection did not use the default release %s: %+v", target, got)
		}
		if got.Actual == "" || got.NPM == "" {
			t.Fatalf("managed selection lost its release version facts: %+v", got)
		}
		if !filepath.IsAbs(got.Entry) || !verifyContains(cacheRoot, got.Entry) || filepath.Base(filepath.Dir(got.Entry)) != "bin" {
			t.Fatalf("managed selection entry is not the provisioned release's bin npm under %s: %+v", cacheRoot, got)
		}
	}
}

// probeHostNPMVersion measures one host node distribution's bundled npm the
// way the evidence must report it: the real `npm --version` output.
func probeHostNPMVersion(t *testing.T, nodeBinDir string) string {
	t.Helper()
	npm, err := procenv.ExecutableLookup("npm", []string{nodeBinDir})
	if err != nil {
		t.Fatalf("host node distribution at %s has no npm beside it: %v", nodeBinDir, err)
	}
	cmd := exec.Command(npm, "--version")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "PATH="+nodeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("probe host npm %s: %v", npm, err)
	}
	return strings.TrimSpace(string(out))
}
