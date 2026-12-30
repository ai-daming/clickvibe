//go:build linux || darwin

package integration

// Acceptance harness for Issue #1023 service consumption: the startup
// commands emitted by the init entry must let the real service entry points
// use the verified resolved tool directories without editing global PATH,
// config or process-wide shell state. Linux and macOS shell commands are
// exercised by launching the real compiled service binaries; the sandbox
// case additionally proves the resolved model CLI and Node runtime survive
// the controlled PATH and the Runner's filesystem isolation.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func shQuoteForTest(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func startupCommandFor(t *testing.T, title string, root string, choices bootstrap.Choices, results []bootstrap.CheckResult) string {
	t.Helper()
	var buf bytes.Buffer
	bootstrap.WriteStartupCommands(&buf, root, choices, results)
	text := buf.String()
	marker := "\n" + title + ":\n"
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatalf("startup command block for %s missing:\n%s", title, text)
	}
	rest := text[i+len(marker):]
	if j := strings.IndexByte(rest, '\n'); j >= 0 {
		rest = rest[:j]
	}
	if !strings.Contains(rest, "exec ./bin/") {
		t.Fatalf("unexpected %s startup command: %q\nfull:\n%s", title, rest, text)
	}
	return rest
}

func buildServiceBinary(t *testing.T, out, pkg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, outBytes)
	}
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestInitStartupServerUsesResolvedGit launches the real clickvibe-server
// through the exact startup command emitted by bootstrap.WriteStartupCommands.
// The install root contains spaces/quotes so command quoting is exercised end
// to end, and git resolves only through the verified resolved bin directory
// prepended to that service process's PATH (the wrapper logs and delegates).
func TestInitStartupServerUsesResolvedGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX startup command; PowerShell rendering is unit-tested in bootstrap")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	root := filepath.Join(t.TempDir(), "cv demo 'quoted' $dir")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	buildServiceBinary(t, filepath.Join(root, "bin", "clickvibe-server"), "../cmd/clickvibe-server")

	project := repo(t)
	markerDir := t.TempDir()
	gitMarker := filepath.Join(markerDir, "git-used.log")
	gitDir := filepath.Join(root, "tools", "git's bin")
	writeExecutable(t, filepath.Join(gitDir, "git"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+shQuoteForTest(gitMarker)+"\nexec "+shQuoteForTest(realGit)+" \"$@\"\n")

	cfg := map[string]any{
		"listen":   "127.0.0.1:0",
		"admin":    "admin",
		"data_dir": filepath.Join(root, "data"),
		"board":    false,
		"projects": []map[string]any{{
			"name": project.Name, "kind": "local", "path": project.Path, "base": project.Base,
			"checks": project.Checks,
		}},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "server.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	results := []bootstrap.CheckResult{
		{Component: bootstrap.CompPlatform, Status: bootstrap.StatusReady, Detail: runtime.GOOS + "/" + runtime.GOARCH},
		{Component: bootstrap.CompRoot, Status: bootstrap.StatusReady, Detail: root},
		{Component: bootstrap.CompSpace, Status: bootstrap.StatusReady, Detail: "ok"},
		{Component: bootstrap.CompGit, Status: bootstrap.StatusReady, Detail: "git", Resolved: gitDir},
		{Component: bootstrap.CompCLIRuntime, Status: bootstrap.StatusNotApplicable},
		{Component: bootstrap.CompModelCLI, Status: bootstrap.StatusNotApplicable},
		{Component: bootstrap.CompIsolation, Status: bootstrap.StatusNotApplicable},
		{Component: bootstrap.CompHostingTool, Status: bootstrap.StatusNotApplicable},
	}
	choices := bootstrap.Choices{Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal}
	cmdline := startupCommandFor(t, "Server", root, choices, results)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", cmdline)
	// Deliberately give the service a PATH with no wrapper: the emitted
	// command must prepend the verified resolved dir itself.
	cmd.Env = []string{
		"CV_SERVER_TOKEN=startup-secret",
		"PATH=/usr/bin:/bin",
		"HOME=" + t.TempDir(),
	}
	var diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &diag, &diag
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server command: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	stopGroup := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-waited
		}
		for i := 0; i < 50; i++ {
			if err := syscall.Kill(-cmd.Process.Pid, 0); err != nil {
				return
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			time.Sleep(20 * time.Millisecond)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	var logData []byte
	for time.Now().Before(deadline) {
		logData, _ = os.ReadFile(gitMarker)
		if len(logData) > 0 {
			break
		}
		select {
		case err := <-waited:
			t.Fatalf("server exited before using resolved git: %v\ncmd: %s\noutput:\n%s", err, cmdline, diag.String())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if len(logData) == 0 {
		stopGroup()
		t.Fatalf("server did not invoke resolved git within 10s\ncmd: %s\noutput:\n%s", cmdline, diag.String())
	}
	if !strings.Contains(string(logData), "check-ref-format") {
		t.Fatalf("resolved git was invoked without the project base validation: %q", logData)
	}
	// Stop the server without waiting for its normal long-lived loop.
	stopGroup()
}

// TestInitStartupRunnerConsumesResolvedModelAndNode launches the real
// clickvibe-runner through the emitted startup command with a service-scoped
// PATH of verified directories. A bare model command resolves only from the
// resolved model-cli bin dir; its env-node shebang resolves node only from
// the resolved cli-runtime dir placed after it; decoy commands earlier in the
// ambient PATH must never run. The model executes inside the Runner's Linux
// bwrap sandbox and reports the observed PATH, which proves both controlled
// PATH construction and sandbox carry-through, plus that a write outside the
// worktree still fails.
func TestInitStartupRunnerConsumesResolvedModelAndNode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("exercises the Linux bwrap sandbox; other platforms remain documented unverified")
	}
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skipf("bubblewrap unavailable: %v", err)
	}
	probe := exec.Command("/usr/bin/bwrap", "--ro-bind", "/", "/", "--unshare-pid", "--proc", "/proc", "--dev", "/dev", "--", "/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("bubblewrap unavailable in this environment: %v: %s", err, out)
	}
	realNode, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node unavailable to back the configured runtime wrapper: %v", err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git unavailable: %v", err)
	}

	root := filepath.Join(t.TempDir(), "cv demo 'runner' $dir")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// The Runner's hidden team process is deliberately detached from the
	// polling parent (it keeps working across a Runner replacement), so the
	// harness stops any process still naming this test's unique root before
	// TempDir cleanup.
	t.Cleanup(func() { killProcessesNaming(t, root) })
	buildServiceBinary(t, filepath.Join(root, "bin", "clickvibe-runner"), "../cmd/clickvibe-runner")

	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if _, err := desk.Create(ctx, project.Name, "init startup consumption", "verify resolved paths reach the runner", "init-startup"); err != nil {
		t.Fatal(err)
	}
	httpd := httptest.NewServer(desk.Handler("startup-secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	type markerReport struct {
		File    string `json:"file"`
		Exec    string `json:"exec"`
		Path    string `json:"path"`
		Wrapper string `json:"wrapper"`
		Blocked bool   `json:"blocked"`
	}
	markers := make(chan markerReport, 1)
	markerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rep markerReport
		if err := json.NewDecoder(r.Body).Decode(&rep); err == nil {
			select {
			case markers <- rep:
			default:
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer markerSrv.Close()

	modelDir := filepath.Join(root, "tools", "model bin")
	runtimeDir := filepath.Join(root, "tools", "node bin")
	gitDir := filepath.Join(root, "tools", "git bin")
	gitMarker := filepath.Join(root, "git-used.log")
	decoyMarker := filepath.Join(root, "decoy-used.log")

	// The backing node binary must live inside the resolved runtime dir:
	// the model runs inside the Runner's bwrap sandbox, and exec'ing the
	// host node by its absolute path would read outside the authorized
	// tree. The node binary is self-contained (standard library compiled
	// in), so a dereferenced copy inside the resolved dir delegates fully.
	realNodePath, err := filepath.EvalSymlinks(realNode)
	if err != nil {
		t.Fatalf("resolve real node path: %v", err)
	}
	backingNode := filepath.Join(runtimeDir, "node-real")
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(realNodePath); err != nil {
		t.Fatalf("read backing node %s: %v", realNodePath, err)
	} else if err := os.WriteFile(backingNode, data, 0o755); err != nil {
		t.Fatalf("copy backing node: %v", err)
	}
	// Node runtime wrapper: answers the compatibility probe like the
	// default managed release, logs real model execution, and delegates
	// to the authorized backing binary inside the resolved dir.
	writeExecutable(t, filepath.Join(runtimeDir, "node"), "#!/bin/sh\n"+
		"if [ \"$1\" = \"--version\" ]; then echo v26.13.0; exit 0; fi\n"+
		"export RESOLVED_NODE_WRAPPER=used\n"+
		"exec "+shQuoteForTest(backingNode)+" \"$@\"\n")
	// Git wrapper logs and delegates (runner's claim fetch uses service PATH).
	writeExecutable(t, filepath.Join(gitDir, "git"), "#!/bin/sh\n"+
		"printf '%s\\n' \"$*\" >> "+shQuoteForTest(gitMarker)+"\n"+
		"exec "+shQuoteForTest(realGit)+" \"$@\"\n")

	probePath := filepath.Join(archive, "write-probe.txt")
	script := "#!/usr/bin/env node\n" +
		"const fs = require('fs');\n" +
		"const http = require('http');\n" +
		"let blocked = false;\n" +
		"try { fs.writeFileSync(" + mustJSON(t, probePath) + ", 'x'); } catch (e) { blocked = true; }\n" +
		"const body = JSON.stringify({file: __filename, exec: process.execPath, path: process.env.PATH || '', wrapper: process.env.RESOLVED_NODE_WRAPPER || '', blocked});\n" +
		"const req = http.request(" + mustJSON(t, markerSrv.URL) + ", {method: 'POST', headers: {'Content-Type': 'application/json'}}, res => {\n" +
		"  res.resume(); res.on('end', () => process.exit(0));\n" +
		"});\n" +
		"req.on('error', e => { console.error(String(e)); process.exit(2); });\n" +
		"req.end(body);\n"
	writeExecutable(t, filepath.Join(modelDir, "resolved-model"), script)

	// Decoys in the ambient PATH prove the verified resolved dirs precede it.
	decoyDir := filepath.Join(root, "decoy bin")
	writeExecutable(t, filepath.Join(decoyDir, "resolved-model"), "#!/bin/sh\nprintf 'model\\n' >> "+shQuoteForTest(decoyMarker)+"\nexit 99\n")
	writeExecutable(t, filepath.Join(decoyDir, "node"), "#!/bin/sh\nprintf 'node\\n' >> "+shQuoteForTest(decoyMarker)+"\nexit 98\n")
	writeExecutable(t, filepath.Join(decoyDir, "git"), "#!/bin/sh\nprintf 'git\\n' >> "+shQuoteForTest(decoyMarker)+"\nexit 97\n")

	runtimeDirAbs, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := node.Config{
		Name:         "init-startup-window",
		Server:       httpd.URL,
		Runtime:      filepath.Join(runtimeDirAbs, "runtime"),
		Capacity:     1,
		PollSeconds:  1,
		GoBuildCache: filepath.Join(runtimeDirAbs, "go-cache"),
		Models:       p.Models{Lead: []string{"resolved-model"}, Worker: []string{"resolved-model"}, Reviewer: []string{"resolved-model"}, MaxWorkers: 1, TimeoutSeconds: 15},
	}
	cfgData, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runner.json"), cfgData, 0o644); err != nil {
		t.Fatal(err)
	}

	results := []bootstrap.CheckResult{
		{Component: bootstrap.CompPlatform, Status: bootstrap.StatusReady, Detail: runtime.GOOS + "/" + runtime.GOARCH},
		{Component: bootstrap.CompRoot, Status: bootstrap.StatusReady, Detail: root},
		{Component: bootstrap.CompSpace, Status: bootstrap.StatusReady, Detail: "ok"},
		{Component: bootstrap.CompCLIRuntime, Status: bootstrap.StatusReady, Detail: "node", Resolved: runtimeDir},
		{Component: bootstrap.CompModelCLI, Status: bootstrap.StatusReady, Detail: "resolved-model", Resolved: modelDir},
		{Component: bootstrap.CompGit, Status: bootstrap.StatusReady, Detail: "git", Resolved: gitDir},
		{Component: bootstrap.CompIsolation, Status: bootstrap.StatusReady, Detail: "bwrap", Resolved: "/usr/bin"},
		{Component: bootstrap.CompHostingTool, Status: bootstrap.StatusNotApplicable},
	}
	choices := bootstrap.Choices{Mode: bootstrap.ModeJoin, Services: bootstrap.JoinServices, ModelCLI: "codex"}
	cmdline := startupCommandFor(t, "Runner", root, choices, results)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	cmd := exec.CommandContext(runCtx, "sh", "-c", cmdline)
	// Ambient PATH starts with decoys and omits the real node location; only
	// the emitted resolved directories can satisfy the model and runtime.
	cmd.Env = []string{
		"CV_SERVER_TOKEN=startup-secret",
		"PATH=" + decoyDir + ":/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
	}
	var diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &diag, &diag
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start runner command: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	stopGroup := func() {
		// The Runner parent may have spawned the hidden team child in the
		// same process group; stop the whole group so no fixture survives.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-waited
		}
		for i := 0; i < 100; i++ {
			if err := syscall.Kill(-cmd.Process.Pid, 0); err != nil {
				return
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			time.Sleep(20 * time.Millisecond)
		}
	}

	var report markerReport
	select {
	case report = <-markers:
	case err := <-waited:
		stopGroup()
		t.Fatalf("runner exited before the resolved model executed: %v\ncmd: %s\noutput:\n%s", err, cmdline, diag.String())
	case <-time.After(20 * time.Second):
		stopGroup()
		t.Fatalf("runner did not execute the resolved model within 20s\ncmd: %s\noutput:\n%s", cmdline, diag.String())
	}
	// Stop the runner and its team child now that the real model path has
	// been observed.
	stopGroup()

	if !strings.HasPrefix(report.File, modelDir) {
		t.Fatalf("model launcher file = %q, want under resolved model dir %q", report.File, modelDir)
	}
	pathDirs := filepath.SplitList(report.Path)
	wantPrefix := []string{modelDir, runtimeDir, gitDir}
	if len(pathDirs) < len(wantPrefix) {
		t.Fatalf("sandboxed model PATH = %#v, want prefix %#v", pathDirs, wantPrefix)
	}
	for i, want := range wantPrefix {
		if filepath.Clean(pathDirs[i]) != filepath.Clean(want) {
			t.Fatalf("sandboxed model PATH[%d] = %q, want %q (full %#v)", i, pathDirs[i], want, pathDirs)
		}
	}
	if report.Wrapper != "used" {
		t.Fatalf("resolved runtime node was not used (wrapper=%q)", report.Wrapper)
	}
	if data, _ := os.ReadFile(gitMarker); len(data) == 0 {
		t.Fatalf("runner did not use resolved git through the service PATH\noutput:\n%s", diag.String())
	}
	if _, err := os.Stat(decoyMarker); err == nil {
		t.Fatalf("ambient decoy command ran despite verified resolved dirs: %s", decoyMarker)
	}
	if !report.Blocked {
		t.Fatalf("model write outside the writable worktree succeeded; sandbox did not carry through")
	}
}

func killProcessesNaming(t *testing.T, needle string) {
	t.Helper()
	for attempt := 0; attempt < 100; attempt++ {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return
		}
		found := false
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == os.Getpid() {
				continue
			}
			data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
			if err != nil || !bytes.Contains(data, []byte(needle)) {
				continue
			}
			found = true
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if !found {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
