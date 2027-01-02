package node

// Real platform-verification entry runs on this host: an actual Go
// compile+run of the candidate through the managed preparation/sandbox, and
// a real explicitly configured `npm ci` from a controlled local registry
// followed by the real configured `npm test` — no inferred restore, with
// the receipt carrying the selected toolchain facts per configured command.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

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

// TestPlatformVerifyRealNPMCiThenTestFromLocalRegistry drives the real
// production entry — executePlatformVerify — against a fresh candidate with
// one locked dependency served by a controlled local registry: the project
// explicitly configures `npm ci` ahead of `npm test`, nothing infers a
// restore, and the receipt carries each configured command's real outcome
// plus the selected toolchain facts.
func TestPlatformVerifyRealNPMCiThenTestFromLocalRegistry(t *testing.T) {
	requireRealVerifySandbox(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no host node distribution for the real run")
	}
	nodeBinDir, err := filepath.EvalSymlinks(filepath.Dir(node))
	if err != nil {
		t.Fatal(err)
	}
	// Restrict the ambient PATH to the real node distribution plus the
	// system dirs npm's script shell needs, so the selection is
	// deterministic and unrelated ambient launchers stay out of the lookup.
	t.Setenv("PATH", strings.Join([]string{nodeBinDir, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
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

	files := map[string]string{
		"package.json": `{"name":"real-restore-probe","version":"1.0.0","dependencies":{"realreg":"^1.0.0"},"scripts":{"test":"node test.js"}}` + "\n",
		"test.js":      "const m = require('realreg');\nif (m.hello !== 'world') { process.exit(7); }\nconsole.log('real-npm-test-ok');\n",
		"package-lock.json": fmt.Sprintf(`{
"lockfileVersion":3,
"packages":{
 "":{"name":"real-restore-probe","version":"1.0.0","dependencies":{"realreg":"^1.0.0"}},
 "node_modules/realreg":{"version":"1.0.0","resolved":%q,"integrity":%q}
}
}`+"\n", srv.URL+"/realreg/-/realreg-1.0.0.tgz", integrity),
	}
	f, req := newVerifyFixtureFiles(t, "issue-npm-real-ci-test", files)
	// The distribution is this run's configured development-tool directory:
	// it joins the attempt's controlled PATH and travels to the sandbox as a
	// trusted read grant, so a split install's launcher payload stays
	// reachable without any writable widening.
	f.client.toolchainPaths = []string{nodeBinDir}
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "npm-ci", Argv: []string{"npm", "ci"}},
		{Name: "npm-test", Argv: []string{"npm", "test"}},
	}
	// The expectation below is derived independently of the selection and
	// rendering code under test, from a concrete host probe and the approved
	// default release. Host-only preparation (#1222): a compatible host
	// distribution serves both commands; an incompatible one is a typed
	// missing prerequisite and nothing downloads.
	target := execprep.DefaultVersion(toolenv.Node)
	hostActual := execprep.ProbeVersion(t.Context(), filepath.Join(nodeBinDir, "node"), "node", toolenv.Node)
	r, work := runVerifyAttemptDirect(t, f, req, "")
	if hostActual == "" || !execprep.DefaultCompatible(hostActual, target) {
		if r.Outcome != p.PlatformVerifyUntested {
			t.Fatalf("host node %q cannot serve the default release %s, want an untested receipt: %+v", hostActual, target, r)
		}
		for _, res := range r.Commands {
			if res.Outcome != p.PlatformVerifyUntested || !res.StartedAt.IsZero() || !res.EndedAt.IsZero() || res.ExitCode != nil {
				t.Fatalf("a command the host-only preparation cannot supply must stay unstarted untested: %+v", res)
			}
			if !strings.Contains(res.Cause, verifyMissingPrefix) {
				t.Fatalf("missing-prerequisite cause lost its typed prefix: %q", res.Cause)
			}
		}
		return
	}
	if r.Outcome != p.PlatformVerifyPassed || len(r.Commands) != 2 {
		t.Fatalf("explicit ci then test should pass: %+v", r)
	}
	ci, testCmd := r.Commands[0], r.Commands[1]
	if ci.Outcome != p.PlatformVerifyPassed || ci.ExitCode == nil || *ci.ExitCode != 0 ||
		testCmd.Outcome != p.PlatformVerifyPassed || testCmd.ExitCode == nil || *testCmd.ExitCode != 0 {
		t.Fatalf("both configured commands must keep their real passed exits: %+v / %+v", ci, testCmd)
	}
	if strings.Join(ci.Argv, "\x00") != "npm\x00ci" || strings.Join(testCmd.Argv, "\x00") != "npm\x00test" {
		t.Fatalf("receipt recorded a rewritten argv: %v / %v", ci.Argv, testCmd.Argv)
	}
	if ci.StartedAt.IsZero() || testCmd.StartedAt.Before(ci.StartedAt) {
		t.Fatalf("configured commands must run in request order with real windows: %+v / %+v", ci, testCmd)
	}
	if _, err := os.Stat(filepath.Join(work, "node_modules", "realreg", "index.js")); err != nil {
		t.Fatalf("the explicit ci did not materialize the locked dependency: %v", err)
	}
	if ci.Restore != nil || testCmd.Restore != nil {
		t.Fatalf("no platform-planned restore may appear on explicitly prepared commands: %+v / %+v", ci.Restore, testCmd.Restore)
	}
	if len(r.Gaps) != 0 {
		t.Fatalf("successful explicit preparation must not add gaps: %v", r.Gaps)
	}
	wantEntry, entryErr := procenv.ExecutableLookup("npm", []string{nodeBinDir})
	if entryErr != nil {
		t.Fatalf("host node distribution %s has no companion npm beside it: %v", nodeBinDir, entryErr)
	}
	hostNPM := probeHostNPMVersion(t, nodeBinDir)
	for _, res := range []p.PlatformVerifyCommandResult{ci, testCmd} {
		if len(res.Tools) != 1 || res.Tools[0].Tool != "node" {
			t.Fatalf("receipt tool evidence is not exactly the node selection: %+v", res.Tools)
		}
		got := res.Tools[0]
		if got.Source != execprep.SourceHost {
			t.Fatalf("compatible host node %s (%s) was not reused: %+v", nodeBinDir, hostActual, got)
		}
		if got.Version != hostActual || got.Actual != hostActual || got.NPM != hostNPM {
			t.Fatalf("host selection lost its concrete version facts: got %+v want version/actual %s npm %s", got, hostActual, hostNPM)
		}
		if got.Entry != wantEntry {
			t.Fatalf("host selection entry is not the companion npm %s: %+v", wantEntry, got)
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
