package team

// Toolchain execution entry tests (#1019 wave 2). Every provisioning test
// runs against an overridden provisionAcquire seam; the real download entry
// is exercised only by TestToolchainRealProvision, gated behind
// CV_TOOLENTRY_REAL_PROVISION=1 because it performs official-source
// downloads and needs the integrated supply wave.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// fakeHostBin writes a fake executable that reports the given version.
func fakeHostBin(t *testing.T, dir, name, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	arg := "version"
	if name == "node" {
		arg = "--version"
	}
	script := "#!/bin/sh\nif [ \"$1\" = \"" + arg + "\" ]; then echo " + version + "; fi\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// fakeRelease builds a published release directory for spec with a manifest
// and an executable entry binary, as the supply wave would publish.
func fakeRelease(t *testing.T, root string, spec toolenv.Spec) string {
	t.Helper()
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := "go"
	if spec.Tool == toolenv.Node {
		bin = "node"
	}
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), bin), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func toolEnvLookup(env []string, key string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

func TestToolchainFamilies(t *testing.T) {
	cases := []struct {
		argv []string
		want []toolenv.Tool
	}{
		{[]string{"go", "test", "./..."}, []toolenv.Tool{toolenv.Go}},
		{[]string{"gofmt", "-l", "."}, []toolenv.Tool{toolenv.Go}},
		{[]string{"node", "script.js"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"npm", "install"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"npx", "vitest"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"make", "check"}, nil},
		{[]string{"sh", "-c", "go test"}, nil}, // only the explicit argv entry counts
		{[]string{"go.exe", "version"}, []toolenv.Tool{toolenv.Go}},
		{nil, nil},
	}
	for _, tc := range cases {
		got := toolchainFamilies(tc.argv)
		if len(got) != len(tc.want) {
			t.Fatalf("toolchainFamilies(%v) = %v, want %v", tc.argv, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("toolchainFamilies(%v) = %v, want %v", tc.argv, got, tc.want)
			}
		}
	}
}

func TestToolchainHostPreferred(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	fakeHostBin(t, binDir, "go", "go version go1.22.0 linux/amd64")
	t.Setenv("PATH", binDir)
	t.Setenv(ToolEnvGoVersion, "")
	acquired := false
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("must not provision when a host toolchain exists")
	}
	defer func() { provisionAcquire = saved }()

	tk := &team{dir: t.TempDir()}
	add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test", "./..."}, filepath.Join(tk.dir, "tmp", "@checks"), []string{"TMPDIR=" + filepath.Join(tk.dir, "tmp", "@checks")})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if acquired {
		t.Fatal("a compatible host toolchain must never trigger provisioning")
	}
	if v, ok := toolEnvLookup(add, "GOTOOLCHAIN"); !ok || v != "local" {
		t.Fatalf("go commands must pin GOTOOLCHAIN=local, got %v", add)
	}
	if _, ok := toolEnvLookup(add, "PATH"); ok {
		t.Fatalf("the host toolchain keeps the host PATH, got %v", add)
	}
}

func TestToolchainNodeHostNoAdditions(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	fakeHostBin(t, binDir, "node", "v26.13.1")
	t.Setenv("PATH", binDir)
	tk := &team{dir: t.TempDir()}
	add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "script.js"}, filepath.Join(tk.dir, "tmp", "@checks"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if len(add) != 0 {
		t.Fatalf("a compatible host node must leave the environment untouched, got %v", add)
	}
}

func TestToolchainHostVersionProbeSelects(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	fakeHostBin(t, binDir, "go", "go version go1.22.0 linux/amd64")
	t.Setenv("PATH", binDir)
	t.Setenv(ToolEnvGoVersion, "1.27.4")

	cachePath := filepath.Join(t.TempDir(), "go-build")
	release := fakeRelease(t, filepath.Join(cachePath, "..", "tools"), toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"})
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec.Tool != toolenv.Go || spec.Version != "1.27.4" {
			return nil, errors.New("unexpected spec")
		}
		return &provision.Installation{Dir: release}, nil
	}
	defer func() { provisionAcquire = saved }()

	tk := &team{dir: t.TempDir(), cachePath: cachePath}
	add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "build", "./..."}, filepath.Join(tk.dir, "tmp", "@checks"), []string{"TMPDIR=" + filepath.Join(tk.dir, "tmp", "@checks")})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	path, ok := toolEnvLookup(add, "PATH")
	if !ok || !strings.HasPrefix(path, filepath.Join(release, "bin")+string(os.PathListSeparator)) {
		t.Fatalf("the provisioned release must lead PATH, got %q (%v)", path, add)
	}
	if v, ok := toolEnvLookup(add, "GOTOOLCHAIN"); !ok || v != "local" {
		t.Fatalf("provisioned go must pin GOTOOLCHAIN=local, got %v", add)
	}
	home, ok := toolEnvLookup(add, "HOME")
	if !ok || !strings.HasPrefix(home, filepath.Join(tk.dir, "tmp", "@checks")) {
		t.Fatalf("provisioned runs need a task-private HOME under the member tmp, got %q (%v)", home, add)
	}
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
		t.Fatalf("the private home must exist: %v", err)
	}
	// The writable set of the composed env must not cover the release dir.
	for _, w := range writableDirs(append([]string{"TMPDIR=" + filepath.Join(tk.dir, "tmp", "@checks")}, add...)) {
		if containsPath(w, release) || containsPath(release, w) {
			t.Fatalf("writable %s covers the release %s", w, release)
		}
	}
}

func TestToolchainNoHostNoVersionFailsFast(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	t.Setenv(ToolEnvGoVersion, "")
	t.Setenv(ToolEnvNodeVersion, "")
	acquired := false
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("must not download without an explicit version")
	}
	defer func() { provisionAcquire = saved }()

	tk := &team{dir: t.TempDir(), cachePath: filepath.Join(t.TempDir(), "go-build")}
	for _, tc := range []struct {
		argv []string
		varn string
	}{
		{[]string{"go", "test"}, ToolEnvGoVersion},
		{[]string{"npm", "ci"}, ToolEnvNodeVersion},
	} {
		add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, filepath.Join(tk.dir, "tmp", "@checks"), nil)
		if err == nil {
			closeFn()
			t.Fatalf("%v: expected a fail-fast prerequisite error", tc.argv)
		}
		if !strings.Contains(err.Error(), tc.varn) {
			t.Fatalf("%v: error must name the explicit-version variable %s, got %v", tc.argv, tc.varn, err)
		}
		if acquired {
			t.Fatalf("%v: nothing may be downloaded without an explicit version", tc.argv)
		}
		_ = add
	}
}

func TestToolchainNoManagedCacheFails(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	t.Setenv(ToolEnvGoVersion, "1.27.4")
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, errors.New("must not provision without a managed tool cache")
	}
	defer func() { provisionAcquire = saved }()
	tk := &team{dir: t.TempDir()}
	_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, filepath.Join(tk.dir, "tmp", "@checks"), nil)
	if err == nil {
		closeFn()
		t.Fatal("expected an error when no managed tool cache is configured")
	}
	if !strings.Contains(err.Error(), "managed tool cache") {
		t.Fatalf("error must state the missing prerequisite, got %v", err)
	}
}

func TestToolchainAcquireFailureReports(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	t.Setenv(ToolEnvGoVersion, "1.27.4")
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, errors.New("checksum mismatch for go1.27.4")
	}
	defer func() { provisionAcquire = saved }()
	tk := &team{dir: t.TempDir(), cachePath: filepath.Join(t.TempDir(), "go-build")}
	_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, filepath.Join(tk.dir, "tmp", "@checks"), nil)
	closeFn()
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("the acquisition failure must surface its cause, got %v", err)
	}
}

func TestToolchainReleaseWriteRefused(t *testing.T) {
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := filepath.Join(base, "tools")
	release := fakeRelease(t, root, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"})

	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	t.Setenv(ToolEnvNodeVersion, "22.14.0")
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if layout.Path != root {
			return nil, errors.New("unexpected layout")
		}
		return &provision.Installation{Dir: release}, nil
	}
	defer func() { provisionAcquire = saved }()

	tk := &team{dir: t.TempDir(), cachePath: cachePath}
	// The whole shared cache root is accidentally task-writable: refuse.
	env := []string{"TMPDIR=" + root, "HOME=" + filepath.Join(tk.dir, "tmp", "@checks")}
	_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, filepath.Join(tk.dir, "tmp", "@checks"), env)
	closeFn()
	if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
		t.Fatalf("an accidentally writable shared cache root must be refused, got %v", err)
	}
	// A writable directory inside the release is equally refused.
	env2 := []string{"TMPDIR=" + filepath.Join(tk.dir, "tmp", "@checks"), "npm_config_cache=" + filepath.Join(release, "writable")}
	_, closeFn2, err2 := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, filepath.Join(tk.dir, "tmp", "@checks"), env2)
	closeFn2()
	if err2 == nil || !strings.Contains(err2.Error(), "covers the managed release") {
		t.Fatalf("a writable path inside the release must be refused, got %v", err2)
	}
	// Normal member tmp is fine.
	env3 := []string{"TMPDIR=" + filepath.Join(tk.dir, "tmp", "@checks")}
	add, closeFn3, err3 := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, filepath.Join(tk.dir, "tmp", "@checks"), env3)
	defer closeFn3()
	if err3 != nil {
		t.Fatalf("a normal private tmp must be accepted, got %v", err3)
	}
	path, _ := toolEnvLookup(add, "PATH")
	if !strings.HasPrefix(path, filepath.Join(release, "bin")) {
		t.Fatalf("release bin must lead PATH, got %q", path)
	}
}

func TestToolchainUnrelatedCommandUntouched(t *testing.T) {
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, errors.New("unrelated commands must never provision")
	}
	defer func() { provisionAcquire = saved }()
	tk := &team{dir: t.TempDir()}
	for _, argv := range [][]string{{"make", "check"}, {"pytest"}, {"cargo", "build"}} {
		add, closeFn, err := tk.toolchainEnv(context.Background(), argv, filepath.Join(tk.dir, "tmp", "@checks"), nil)
		closeFn()
		if err != nil || len(add) != 0 {
			t.Fatalf("%v: unrelated command must be untouched, got %v, %v", argv, add, err)
		}
	}
}

// execEnv runs a binary with PATH set to the given value plus the system
// essentials, returning trimmed stdout.
func execEnv(pathValue, bin string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "PATH="+pathValue)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// TestToolchainRealProvision exercises the real execution entry end to end
// with the integrated supply wave: official downloads, published releases,
// real Go compile and Node execution. It is skipped by default because it
// downloads; run with CV_TOOLENTRY_REAL_PROVISION=1 to record acceptance
// evidence (go test ./internal/team/ -run TestToolchainRealProvision -v).
func TestToolchainRealProvision(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_PROVISION") != "1" {
		t.Skip("real official-source download acceptance; set CV_TOOLENTRY_REAL_PROVISION=1 to run")
	}
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	tk := &team{dir: filepath.Join(base, "team"), cachePath: cachePath}
	tmp := filepath.Join(tk.dir, "tmp", "@checks")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv(ToolEnvGoVersion, "1.27.4")
	t.Setenv(ToolEnvNodeVersion, "22.14.0")
	env := []string{"TMPDIR=" + tmp}
	add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "version"}, tmp, env)
	if err != nil {
		t.Fatalf("go provisioning failed: %v", err)
	}
	full := append(append([]string{}, env...), add...)
	goBin, _ := toolEnvLookup(full, "PATH")
	out, err := execEnv(goBin, "go", "version")
	if err != nil || !strings.Contains(out, "go1.27.4") {
		t.Fatalf("provisioned go must report the requested version: %q, %v", out, err)
	}
	closeFn()

	add, closeFn, err = tk.toolchainEnv(context.Background(), []string{"node", "--version"}, tmp, env)
	if err != nil {
		t.Fatalf("node provisioning failed: %v", err)
	}
	full = append(append([]string{}, env...), add...)
	nodePath, _ := toolEnvLookup(full, "PATH")
	out, err = execEnv(nodePath, "node", "--version")
	if err != nil || !strings.Contains(out, "v22.14.0") {
		t.Fatalf("provisioned node must report the requested version: %q, %v", out, err)
	}
	script := filepath.Join(tmp, "hello.js")
	if err := os.WriteFile(script, []byte("console.log('clickvibe-tool-entry');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = execEnv(nodePath, "node", script)
	if err != nil || !strings.Contains(out, "clickvibe-tool-entry") {
		t.Fatalf("provisioned node must execute a script: %q, %v", out, err)
	}
	closeFn()
}

// TestToolchainSandboxDeniesReleaseWrite runs the composed toolchain
// environment through the real platform sandbox (bubblewrap on Linux) and
// proves the task cannot write the managed release directory or its
// renameable ancestors, while its own workdir and private HOME stay
// writable. Skipped where the platform sandbox is unavailable; the real
// acceptance wave runs this on the unified candidate.
func TestToolchainSandboxDeniesReleaseWrite(t *testing.T) {
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := filepath.Join(base, "tools")
	spec := toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}
	release := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(release), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"/usr/bin/touch \"$1\" >/dev/null 2>&1 && echo release_write=ok || echo release_write=denied\n" +
		"/usr/bin/touch \"$2\" >/dev/null 2>&1 && echo ancestor_write=ok || echo ancestor_write=denied\n" +
		"/usr/bin/touch sandbox-ok >/dev/null 2>&1 && echo workdir_write=ok || echo workdir_write=denied\n" +
		"echo home=$HOME\n"
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(release), "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(release, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	t.Setenv(ToolEnvGoVersion, "1.27.4")
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, s toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: release}, nil
	}
	defer func() { provisionAcquire = saved }()

	tk := &team{dir: filepath.Join(base, "team"), cachePath: cachePath}
	tmp := filepath.Join(tk.dir, "tmp", "@checks")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(tk.dir, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{"TMPDIR=" + tmp}
	add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "version"}, tmp, env)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	// Compose as an isolated task environment: no ambient TMPDIR/HOME/PATH
	// may leak in and re-grant an ancestor of the release as writable.
	var ambient []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "TMPDIR", "HOME", "PATH", "GOTOOLCHAIN":
			continue
		}
		ambient = append(ambient, kv)
	}
	full := append(overrideEnv(append(append(ambient, "TMPDIR="+tmp), env...), add), add...)

	bargv, err := sandboxArgv([]string{filepath.Join(toolenv.BinDir(release), "go"), filepath.Join(release, "tamper"), filepath.Join(root, "tamper")}, wt, writableDirs(full))
	if err != nil {
		if strings.Contains(err.Error(), "sandbox unsupported") {
			t.Skip("platform sandbox unavailable")
		}
		t.Fatal(err)
	}
	sbox := exec.Command(bargv[0], bargv[1:]...)
	sbox.Dir = wt
	sbox.Env = full
	out, err := sbox.Output()
	if err != nil {
		t.Fatalf("sandboxed toolchain run failed: %v\n%s", err, out)
	}
	text := string(out)
	if !strings.Contains(text, "release_write=denied") {
		t.Fatalf("the task must not write the release directory, got:\n%s", text)
	}
	if !strings.Contains(text, "ancestor_write=denied") {
		t.Fatalf("the task must not write the release's renameable ancestor, got:\n%s", text)
	}
	if !strings.Contains(text, "home="+toolEnvPrivateHome(tmp)) {
		t.Fatalf("the run must see the task-private HOME, got:\n%s", text)
	}
	if !strings.Contains(text, "workdir_write=ok") {
		t.Fatalf("the workdir must stay writable inside the sandbox, got:\n%s", text)
	}
}
