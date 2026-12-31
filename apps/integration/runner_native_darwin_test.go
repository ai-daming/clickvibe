//go:build darwin

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

const (
	nativeToken    = "native-acceptance-fixture"
	nativeReport   = "native sandbox report"
	nativeOriginal = "native model stdout fixture\n"
	nativeKeep     = "keep this fixture"
	nativeHeld     = "111111111111111111111111111111111111111111111111"
	nativeFresh    = "222222222222222222222222222222222222222222222222"
)

func TestRunnerNativeExit(t *testing.T) {
	if os.Getenv("CV_ACCEPT_RUNNER_NATIVE") != "1" {
		t.Skip("set CV_ACCEPT_RUNNER_NATIVE=1 in a non-nested macOS terminal")
	}
	probe, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, "/usr/bin/sandbox-exec", "-p", "(version 1) (allow default)", "/usr/bin/true").CombinedOutput()
	if err != nil {
		t.Fatalf("native sandbox preflight failed; acceptance scenarios untested: %v: %s", err, out)
	}

	build, cancelBuild := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancelBuild()
	binary := filepath.Join(t.TempDir(), "clickvibe-runner")
	buildRunner := exec.CommandContext(build, "go", "build", "-o", binary, "../cmd/clickvibe-runner")
	buildRunner.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := buildRunner.CombinedOutput(); err != nil {
		t.Fatalf("build Runner: %v\n%s", err, out)
	}
	version, err := exec.CommandContext(build, "go", "version", "-m", binary).CombinedOutput()
	if err != nil {
		t.Fatalf("get Runner build info: %v\n%s", err, version)
	}
	t.Logf("native Runner build info:\n%s", version)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Run("once", func(t *testing.T) { verifyRunnerNativeExit(t, binary, true) })
	t.Run("resident", func(t *testing.T) { verifyRunnerNativeExit(t, binary, false) })
}

func verifyRunnerNativeExit(t *testing.T, binary string, once bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	project := repo(t)
	archive, runtime, home := t.TempDir(), t.TempDir(), t.TempDir()
	cache := filepath.Join(home, "managed-go-cache")
	protected := []string{
		filepath.Join(project.Path, "keep"),
		filepath.Join(archive, "keep"),
		filepath.Join(home, "protected-cache", "keep"),
		filepath.Join(runtime, nativeHeld, "keep"),
		filepath.Join(runtime, nativeFresh, "keep"),
	}
	for _, path := range protected {
		nativeWrite(t, path, nativeKeep)
	}
	git(t, project.Path, "add", "keep")
	git(t, project.Path, "commit", "-m", "protected fixture")
	heldSpool := filepath.Join(runtime, nativeHeld, "spool.lock")
	held, err := node.Lock(heldSpool)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	nativeWrite(t, filepath.Join(runtime, nativeFresh, "spool.lock"), "")
	// The harness holds a real flock on this synthetic claim. Age only
	// this witness so the startup sweep would otherwise be able to clear it.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Dir(heldSpool), past, past); err != nil {
		t.Fatal(err)
	}

	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "Native Runner exit", "Verify write boundaries and archive the report", "native-runner-exit")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan string, 1), make(chan struct{})
	handler := desk.Handler(nativeToken, "admin", "native-console-key", http.NotFoundHandler())
	httpd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/result" {
			select {
			case entered <- r.Header.Get("X-ClickVibe-Claim"):
			case <-ctx.Done():
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer func() {
		cancel()
		httpd.Close()
	}()

	model := append(fake(t, t.TempDir(), "native-lead", `cat >/dev/null
# Exercise writes from a child of the model CLI. macOS native read
# isolation denies reading outside the sandbox's authorized paths, so
# the sentinels are never read here; write denial is proven inside the
# sandbox and their intact content is re-checked from the host below.
for path do
    if /bin/sh -c 'printf overwrite > "$1"' sh "$path" 2>/dev/null; then
        echo 'protected write unexpectedly succeeded' >&2
        exit 21
    fi
done
printf private > "$TMPDIR/native-tmp"
printf cache > "$GOCACHE/native-probe"
printf 'native sandbox report' > "$CV_ARTIFACT_DIR/native-report.txt"
printf 'native model stdout fixture\n'
/usr/bin/curl -fsS --noproxy '*' -H 'Content-Type: application/json' \
    --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_no_changes","arguments":{"summary":"native fixture done"}}}' "$CLICKVIBE_MCP" >/dev/null
`), protected...)
	cfg := node.Config{
		Server: httpd.URL, Name: "native-fixture", Runtime: runtime, Capacity: 2, PollSeconds: 1,
		GoBuildCache: cache,
		Models: p.Models{
			Lead: model, Worker: []string{"/usr/bin/false"}, Reviewer: []string{"/usr/bin/false"},
			TimeoutSeconds: 20,
		},
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, "runner.json")
	nativeWrite(t, config, string(b))
	args := []string{"-config", config}
	if once {
		args = append(args, "-once")
	}
	logPath := filepath.Join(home, "runner.log")
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(binary, args...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "TMPDIR=" + home,
		"CV_SERVER_TOKEN=" + nativeToken, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	parent := cmd.Process.Pid
	exited := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(exited)
	}()
	defer func() {
		select {
		case <-exited:
		default:
			// Resident Teams are separate sessions and normally survive a
			// parent shutdown. Clean up only this fixture's children on failure.
			children, _ := nativeTeamChildren(binary, parent)
			for _, pid := range children {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			_ = cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			content, _ := os.ReadFile(logPath)
			t.Logf("Runner log:\n%s", content)
			logs, _ := desk.Logs(ctx, project.Name, issue.ID)
			if n := len(logs); n != 0 {
				t.Logf("last Server event: %s %s", logs[n-1].Kind, logs[n-1].Text)
			}
		}
	}()

	var claim string
	select {
	case claim = <-entered:
	case <-exited:
		t.Fatalf("Runner exited before result submission: %v", exitErr)
	case <-ctx.Done():
		t.Fatal("Runner did not reach result submission")
	}
	if len(claim) != 48 || strings.Trim(claim, "0123456789abcdef") != "" || claim == nativeHeld || claim == nativeFresh {
		t.Fatal("result did not report a fixture claim")
	}
	// Host-side sentinel integrity: the model's in-sandbox write attempts
	// are done by the time the result arrives, so every witness still
	// holds its original bytes.
	for _, path := range protected {
		nativeRead(t, path, nativeKeep)
	}
	session := p.RunSession(claim)
	dir := filepath.Join(runtime, claim)
	nativeRequireHeld(t, filepath.Join(dir, "spool.lock"))
	children, err := nativeTeamChildren(binary, parent)
	if err != nil {
		t.Fatal(err)
	}
	var child int
	if once {
		if len(children) != 0 {
			t.Fatalf("one-shot has an unexpected hidden Team: %v", children)
		}
	} else {
		if len(children) != 1 {
			t.Fatalf("resident Runner should own one hidden Team: %v", children)
		}
		child = children[0]
	}
	nativeRead(t, filepath.Join(dir, "artifacts", "lead", "native-report.txt"), nativeReport)
	nativeRead(t, filepath.Join(dir, "tmp", "lead", "native-tmp"), "private")
	nativeRead(t, filepath.Join(cache, "native-probe"), "cache")
	reportDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(nativeReport)))
	if receipt, err := os.Lstat(filepath.Join(dir, "artifact-receipts", reportDigest)); err != nil || !receipt.Mode().IsRegular() || receipt.Size() != 0 {
		t.Fatalf("missing or invalid artifact receipt before exit: %v", err)
	}
	nativeRequireArchive(t, ctx, desk, project.Name, issue.ID, session, false)
	t.Logf("before result: parent=%d child=%d session=%s artifact_receipt=%s", parent, child, session, reportDigest)

	released := time.Now()
	close(release)
	reclaim, cancelReclaim := context.WithTimeout(ctx, 10*time.Second)
	defer cancelReclaim()
	if once {
		nativeWaitExit(t, reclaim, exited, &exitErr)
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("claim still present after one-shot Runner exited: %v", err)
		}
	} else {
		nativeWaitReclaim(t, reclaim, dir)
	}
	t.Logf("claim removed %s after result release", time.Since(released).Round(time.Millisecond))
	if !once {
		if err := syscall.Kill(child, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("hidden Team %d still exists after reclaim: %v", child, err)
		}
		select {
		case <-exited:
			t.Fatalf("resident parent exited before being stopped: %v", exitErr)
		default:
		}
		nativeRequireLog(t, logPath, "team exit", session)
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		nativeWaitExit(t, ctx, exited, &exitErr)
	}
	nativeRequireLog(t, logPath, "exit reclaim", session)
	nativeRequireArchive(t, ctx, desk, project.Name, issue.ID, session, true)
	for _, path := range protected {
		nativeRead(t, path, nativeKeep)
	}
	nativeRead(t, filepath.Join(cache, "native-probe"), "cache")
	nativeRequireHeld(t, heldSpool)
	t.Logf("normal exit verified; archive and protected witnesses intact")
}

func nativeTeamChildren(binary string, parent int) ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/pgrep", "-P", strconv.Itoa(parent), "-f", "^"+regexp.QuoteMeta(binary)+" team ").Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // no matching child
	}
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, field := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, err
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func nativeWaitExit(t *testing.T, ctx context.Context, exited <-chan struct{}, exitErr *error) {
	t.Helper()
	select {
	case <-exited:
		if *exitErr != nil {
			t.Fatalf("Runner exit: %v", *exitErr)
		}
	case <-ctx.Done():
		t.Fatalf("waiting for Runner exit: %v", ctx.Err())
	}
}

func nativeWaitReclaim(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("claim directory was not reclaimed promptly")
		case <-tick.C:
		}
	}
}

func nativeRequireLog(t *testing.T, path, message, session string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		var entry struct {
			Message string `json:"msg"`
			Session string `json:"session"`
			Level   string `json:"level"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Message == message && entry.Session == session && entry.Level == "INFO" {
			return
		}
	}
	t.Fatalf("missing Runner log event %q for session %s", message, session)
}

func nativeRequireArchive(t *testing.T, ctx context.Context, desk *server.Server, project, issue, session string, diagnostic bool) {
	t.Helper()
	events, err := desk.Logs(ctx, project, issue)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		fmt.Sprintf("%x", sha256.Sum256([]byte(nativeOriginal))): nativeOriginal,
		fmt.Sprintf("%x", sha256.Sum256([]byte(nativeReport))):   nativeReport,
	}
	var haveDiagnostic bool
	for _, event := range events {
		if event.Session != session {
			continue
		}
		if event.Kind == p.TeamDiagnosticKind {
			haveDiagnostic = haveDiagnostic || strings.Contains(event.Text, "team finished no_changes")
		}
		want, ok := expected[event.To]
		if !ok || (event.Kind != p.OriginalKind && !(event.Kind == "artifact" && event.Text == "native-report.txt")) {
			continue
		}
		stream, err := desk.OpenLogOriginal(ctx, p.LogOriginalRef{Project: project, Issue: issue, Digest: event.To})
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(stream.Body)
		stream.Body.Close()
		if err != nil || string(body) != want {
			t.Fatalf("unexpected downloaded bytes: %q: %v", body, err)
		}
		delete(expected, event.To)
	}
	if len(expected) != 0 || (diagnostic && !haveDiagnostic) {
		t.Fatalf("incomplete Server archive for session %s: missing payloads=%d team_diagnostic=%t", session, len(expected), haveDiagnostic)
	}
}

func nativeRequireHeld(t *testing.T, path string) {
	t.Helper()
	// Open existing only: the probe must never recreate a reclaimed lock.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("expected held spool lock: %v", err)
	}
}

func nativeWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func nativeRead(t *testing.T, path, expected string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil || string(body) != expected {
		t.Fatalf("unexpected bytes at %s: %q: %v", path, body, err)
	}
}
