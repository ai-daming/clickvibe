//go:build linux || darwin

package integration

// Default-entry acceptance harness for Issue #1026: the compiled
// clickvibe-init entry runs without arguments through its shipped component
// hooks and EntryAuthorization. The only substitution is a local model CLI
// shim used to exercise the real role tool probe transport without any paid
// provider call; Git, the sandbox, the HTTP Server handler and the repository
// are the real components. Live GitHub authorization and a paid model provider
// are outside this harness.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
)

func initEntryEnv(t *testing.T, pathOverride string, extra ...string) ([]string, string) {
	t.Helper()
	home := t.TempDir()
	tmp := t.TempDir()
	path := os.Getenv("PATH")
	if pathOverride != "" {
		path = pathOverride
	}
	env := []string{
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"PATH=" + path,
		"LANG=C",
		"GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"),
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}
	return append(env, extra...), home
}

func runDefaultInitEntry(t *testing.T, bin, dir string, env []string, input string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(input)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("default init entry timed out\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	}
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("run default init entry: %v", err)
		}
		code = exit.ExitCode()
	}
	return code, out.String(), errOut.String()
}

// writeNodeShim installs a hermetic Node.js version shim under dir. The
// #1023 runtime rule reuses the host's own node on PATH only when a real
// probe reports the same major version as the managed default, so the
// hosted CI image's Node.js release (outside the test's control) would
// otherwise stop the compiled entry at the cli-runtime gate before any
// Server verification. The shim answers exactly the documented version
// probe and refuses every other invocation, so it can never silently
// execute a real script.
func writeNodeShim(t *testing.T, dir string) {
	t.Helper()
	shim := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "v` + execprep.DefaultNodeVersion + `"
  exit 0
fi
echo "unexpected node invocation: $*" >&2
exit 1
`
	writeExecutable(t, filepath.Join(dir, "node"), shim)
}

func buildDefaultInitEntry(t *testing.T, root string) string {
	t.Helper()
	bin := filepath.Join(root, "bin", "clickvibe-init")
	buildServiceBinary(t, bin, "../cmd/clickvibe-init")
	return bin
}

// snapshotTree hashes every regular file under root (path, mode and content),
// so a retry that writes, deletes or changes any repository/Server file is
// visible even when the file size is unchanged.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		out[rel] = info.Mode().String() + ":" + hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

func requireUnchangedTree(t *testing.T, label, root string, before map[string]string) {
	t.Helper()
	after := snapshotTree(t, root)
	for path, want := range before {
		if got, ok := after[path]; !ok || got != want {
			t.Fatalf("%s: %s changed during init retry (before=%q after=%q present=%v)", label, path, want, got, ok)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Fatalf("%s: %s was created during init retry", label, path)
		}
	}
}

// TestDefaultInitEntryNewServerConfigAwaitsFirstImport runs the compiled
// no-argument entry on the initial-ready path for a new Server-only local
// installation with real Git. It prepares the zero-project server.json,
// verifies repository read/pull with the actual service Git, keeps write
// permission unknown, leaves optional Intake unselected/absent, does not
// start the Server, and withholds the Server start command until the first
// repository is imported. The post-ready import conversation (#1028) previews
// the adoption scope and asks about an optional trial issue and explicit
// adoption; this run explicitly declines every prompt, so nothing is adopted
// or written and the entry reports needs-action instead of starting anything.
func TestDefaultInitEntryNewServerConfigAwaitsFirstImport(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	project := repo(t)
	headBefore := git(t, project.Path, "rev-parse", "HEAD")
	statusBefore := git(t, project.Path, "status", "--porcelain")
	root := t.TempDir()
	bin := buildDefaultInitEntry(t, root)

	// install root, new mode, Server yes, Runner no, Intake no, local hosting,
	// first repository path, decline repo-local commit identity; then in the
	// post-ready import conversation decline the trial issue and decline the
	// adoption confirmation so no project is registered and nothing starts.
	input := "\n\n\nn\n\n\n" + project.Path + "\nn\nn\nn\n"
	env, home := initEntryEnv(t, "")
	code, out, errOut := runDefaultInitEntry(t, bin, root, env, input)
	if code != 4 {
		t.Fatalf("new-install entry exit = %d, want 4 (needs-action after declining adoption)\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, want := range []string{
		"Service authorization is ready.",
		"read and pull verified",
		"write permission is intentionally not probed and stays unknown",
		"scaffold prepared",
		"import the first repository before the Server can start",
		"First repository import preview",
		"Take over through a single trial issue first?",
		"Adopt this project with exactly the scope above?",
		"the previewed adoption scope was not confirmed; nothing was changed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("new-install output missing %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{"Start the selected services", "exec ./bin/clickvibe-server", "exec ./bin/clickvibe-runner", "exec ./bin/clickvibe-intake"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("new-install output advertised %q without a startable service:\n%s", forbidden, out)
		}
	}
	serverDoc, err := os.ReadFile(filepath.Join(root, "server.json"))
	if err != nil {
		t.Fatalf("server.json not prepared: %v", err)
	}
	if !strings.Contains(string(serverDoc), `"projects": []`) {
		t.Fatalf("server.json should stay a zero-project scaffold (adoption declined; no import in this Issue):\n%s", serverDoc)
	}
	for _, name := range []string{"runner.json", "intake.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("unselected %s was written", name)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "data")); !os.IsNotExist(err) {
		t.Fatalf("Server data directory was created; the entry must not start a service")
	}
	if _, err := os.Stat(filepath.Join(home, ".gitconfig")); !os.IsNotExist(err) {
		t.Fatalf("global Git configuration was written: %v", err)
	}
	if got := git(t, project.Path, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("project HEAD changed: %s -> %s", headBefore, got)
	}
	if got := git(t, project.Path, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("project files changed: %q -> %q", statusBefore, got)
	}
}

// TestDefaultInitEntryJoinServerRejectsWrongTokenAndRetriesReadOnly runs the
// compiled no-argument entry in join mode against an authentic ClickVibe
// Server handler backed by a temporary local project/issue fixture. A wrong
// execution token leaves valid runner.json in place, skips the billable role
// checks, and exits needs-action; the right token on retry reuses the same
// configuration, verifies the Server counts and the role tool channel through
// the real probe transport (local shim CLI), and emits only the Runner start
// command. Across both runs only the read-only verify endpoint is requested:
// no claim, heartbeat, registration or repository/Server file write happens.
func TestDefaultInitEntryJoinServerRejectsWrongTokenAndRetriesReadOnly(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("curl unavailable for the local model CLI shim: %v", err)
	}
	project := repo(t)
	archive := t.TempDir()
	desk, host := open(t, project, archive)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	fixtureIssue, err := desk.Create(ctx, project.Name, "Init delivery fixture", "temporary issue for read-only verification", "init-delivery-1026")
	if err != nil {
		t.Fatal(err)
	}

	const rightToken = "init-delivery-right-token-value"
	const wrongToken = "init-delivery-wrong-token-value"
	var mu sync.Mutex
	var requests []string
	baseHandler := desk.Handler(rightToken, "admin", "init-admin-password", http.NotFoundHandler())
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(handler)
	defer httpd.Close()

	root := t.TempDir()
	bin := buildDefaultInitEntry(t, root)
	shimDir := t.TempDir()
	shim := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "pi 0.13.0"; exit 0; fi
for v in CV_SERVER_TOKEN CV_ADMIN_PASSWORD CV_INTAKE_TOKEN; do
  eval "val=\${$v:-}"
  if [ -n "$val" ]; then echo "credential $v reached the role process" >&2; exit 41; fi
done
cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"probe.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo "completed"
`
	writeExecutable(t, filepath.Join(shimDir, "pi"), shim)
	writeNodeShim(t, shimDir)
	pathWithShim := shimDir + ":" + os.Getenv("PATH")

	archiveBefore := snapshotTree(t, archive)
	projectBefore := snapshotTree(t, project.Path)
	headBefore := git(t, project.Path, "rev-parse", "HEAD")
	statusBefore := git(t, project.Path, "status", "--porcelain")
	issuesBefore, err := host.List(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Join mode, pi model CLI, existing Server address, documented pi role
	// defaults confirmed. Wrong token stops before any billable role call.
	wrongInput := "\n2\n3\n" + httpd.URL + "\n\n"
	wrongEnv, _ := initEntryEnv(t, pathWithShim,
		"CV_SERVER_TOKEN="+wrongToken,
		"CV_ADMIN_PASSWORD=init-admin-password",
		"CV_INTAKE_TOKEN=init-intake-token")
	code, out, errOut := runDefaultInitEntry(t, bin, root, wrongEnv, wrongInput)
	if code != 4 {
		t.Fatalf("wrong-token entry exit = %d, want 4\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, want := range []string{
		"rejected the CV_SERVER_TOKEN identity",
		"paid role tool verification skipped",
		"no billable model call was started",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("wrong-token output missing %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{
		wrongToken, rightToken, "Billable model calls", "Start the selected services", "exec ./bin/clickvibe-runner",
	} {
		if strings.Contains(out, forbidden) || strings.Contains(errOut, forbidden) {
			t.Fatalf("wrong-token output leaked/advertised %q\nstdout:\n%s\nstderr:\n%s", forbidden, out, errOut)
		}
	}
	runnerPath := filepath.Join(root, "runner.json")
	runnerAfterWrong, err := os.ReadFile(runnerPath)
	if err != nil {
		t.Fatalf("valid runner.json was not kept after wrong-token failure: %v", err)
	}
	for _, name := range []string{"server.json", "intake.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("join mode wrote %s", name)
		}
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	if len(gotRequests) != 1 || gotRequests[0] != "GET /api/v1/exec/verify" {
		t.Fatalf("wrong-token requests = %v, want only the read-only verify GET", gotRequests)
	}
	requireUnchangedTree(t, "server archive after wrong token", archive, archiveBefore)
	requireUnchangedTree(t, "project after wrong token", project.Path, projectBefore)

	// Retry with the right token: reuses saved choices and runner.json,
	// verifies the existing Server scope, asks billing confirmation, and runs
	// the three role tool probes through the local shim.
	rightEnv, _ := initEntryEnv(t, pathWithShim,
		"CV_SERVER_TOKEN="+rightToken,
		"CV_ADMIN_PASSWORD=init-admin-password",
		"CV_INTAKE_TOKEN=init-intake-token")
	// install root, re-check choices, keep existing runner connection, confirm
	// the billable probe batch.
	rightInput := "\n\n\ny\n"
	code, out, errOut = runDefaultInitEntry(t, bin, root, rightEnv, rightInput)
	if code != 0 {
		t.Fatalf("right-token retry exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, want := range []string{
		"existing Server verified",
		"1 project(s)",
		"1 issue(s)",
		"runner.json ready",
		"Billable model calls",
		"purpose:",
		"cost source:",
		"runner/lead",
		"runner/worker",
		"runner/reviewer",
		"verified tool channel",
		"Service authorization is ready.",
		"Start the selected services",
		"exec ./bin/clickvibe-runner -config runner.json",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("right-token output missing %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{
		rightToken, wrongToken, "exec ./bin/clickvibe-server", "exec ./bin/clickvibe-intake", "Intake:",
	} {
		if strings.Contains(out, forbidden) || strings.Contains(errOut, forbidden) {
			t.Fatalf("right-token output leaked/advertised %q\nstdout:\n%s\nstderr:\n%s", forbidden, out, errOut)
		}
	}
	runnerAfterRight, err := os.ReadFile(runnerPath)
	if err != nil {
		t.Fatalf("read runner.json after retry: %v", err)
	}
	if !bytes.Equal(runnerAfterWrong, runnerAfterRight) {
		t.Fatalf("re-entry rewrote existing valid runner.json")
	}
	mu.Lock()
	gotRequests = append([]string(nil), requests...)
	mu.Unlock()
	if len(gotRequests) != 2 || gotRequests[0] != "GET /api/v1/exec/verify" || gotRequests[1] != "GET /api/v1/exec/verify" {
		t.Fatalf("retry requests = %v, want exactly two read-only verify GETs", gotRequests)
	}
	issuesAfter, err := host.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(issuesAfter) != len(issuesBefore) || len(issuesAfter) != 1 || issuesAfter[0].ID != fixtureIssue.ID {
		t.Fatalf("issue count/identity changed on retry: before=%d after=%d", len(issuesBefore), len(issuesAfter))
	}
	if got := git(t, project.Path, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("project HEAD changed on retry: %s -> %s", headBefore, got)
	}
	if got := git(t, project.Path, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("project files changed on retry: %q -> %q", statusBefore, got)
	}
	requireUnchangedTree(t, "server archive after retry", archive, archiveBefore)
	requireUnchangedTree(t, "project after retry", project.Path, projectBefore)
}
