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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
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
			t.Logf("managed tool cache cleanup: %v", err)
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

	scratch, env, toolPath := verifyTestEnv(t, work)
	cache, closeCache := verifyToolCache(filepath.Join(readOnlyCacheRoot(t), "go-build"), work, scratch)
	defer closeCache()
	cmd := p.PlatformVerifyCommand{
		Name: "npm-test",
		Argv: []string{"npm", "test"},
	}
	// The selected toolchain is deterministic per host, not always the host
	// entry: a host whose node/npm cannot satisfy the derived requirement
	// is correctly supplied from a provisioned managed release instead.
	// The expectation is therefore resolved through the very same
	// production selection path (requirement derivation plus preparation)
	// before the command runs, and the receipt must carry exactly that
	// selection — never a hard-coded source.
	entry := verifyEntryFor(cmd.Argv)
	requirement, err := execprep.Resolve(t.Context(), work, entry)
	if err != nil {
		t.Fatalf("resolve toolchain requirement: %v", err)
	}
	extra := team.CheckEntryFamilies(t.Context(), work, entry)
	expectedPrepared, err := prepareVerifyCommand(t.Context(), work, scratch, env, cmd.Argv, requirement, extra, cache)
	if err != nil {
		t.Fatalf("prepare expected toolchain: %v", err)
	}
	expectedTools := verifyToolEvidence(expectedPrepared)
	expectedPrepared.Close()
	if len(expectedTools) == 0 || expectedTools[0].Tool != "node" {
		t.Fatalf("production selection did not supply node for npm-test: %+v", expectedTools)
	}
	if expectedTools[0].Source != execprep.SourceHost && expectedTools[0].Source != execprep.SourceManaged {
		t.Fatalf("production selection named an unknown source: %+v", expectedTools[0])
	}
	if !filepath.IsAbs(expectedTools[0].Entry) {
		t.Fatalf("production selection entry is not absolute: %+v", expectedTools[0])
	}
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
	if len(res.Tools) != len(expectedTools) {
		t.Fatalf("receipt tool evidence count differs from the production selection: receipt %+v expected %+v", res.Tools, expectedTools)
	}
	for i, want := range expectedTools {
		got := res.Tools[i]
		if got.Tool != want.Tool || got.Version != want.Version || got.Actual != want.Actual ||
			got.NPM != want.NPM || got.Source != want.Source || got.Entry != want.Entry {
			t.Fatalf("receipt tool evidence %d differs from the deterministic production selection: got %+v want %+v", i, got, want)
		}
	}
	if res.Tools[0].Source == execprep.SourceManaged {
		if res.Tools[0].Version == "" || res.Tools[0].Actual == "" || res.Tools[0].NPM == "" {
			t.Fatalf("managed selection lost its release version facts: %+v", res.Tools[0])
		}
	} else if res.Tools[0].Actual == "" {
		t.Fatalf("host selection lost its probed actual version: %+v", res.Tools[0])
	}
}
