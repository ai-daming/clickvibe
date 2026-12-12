package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
)

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnknownBackend(t *testing.T) {
	dir := t.TempDir()
	_, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "nope"},
		WorkDir: dir,
	}, Hooks{})
	if err == nil || !strings.Contains(err.Error(), "unsupported agent backend") {
		t.Fatalf("err = %v", err)
	}
}

func TestAvailableAndMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if Available()["pi"] {
		t.Fatal("pi should be unavailable on an empty PATH")
	}
	writeScript(t, dir, "pi", "#!/bin/sh\nexit 0\n")
	if !Available()["pi"] {
		t.Fatal("pi should be available")
	}
	if ProcessAlive(context.Background(), -1, "linux/x/1") {
		t.Fatal("pid <= 0 must not be alive")
	}
}

func TestActivityUsesWorktreeRelativePaths(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	path := filepath.Join(state.workDir, "web", "src", "routes.tsx")
	var entry runlog.Entry
	hooks := Hooks{Trace: func(value runlog.Entry) error {
		entry = value
		return nil
	}}
	if err := state.ingest(fmt.Appendf(nil, `{"type":"tool_execution_start","toolName":"read","args":{"path":%q}}`, path), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "file_read web/src/routes.tsx" {
		t.Fatalf("Pi activity = %q", entry.Action)
	}
	state.backend = "codex"
	if err := state.ingest(fmt.Appendf(nil, `{"type":"item.completed","item":{"type":"file_change","changes":[{"path":%q}]}}`, path), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "file_edit web/src/routes.tsx" {
		t.Fatalf("Codex activity = %q", entry.Action)
	}
	if state.activityPath(filepath.Join(state.workDir, "..", "outside")) != "" {
		t.Fatal("external path was exposed")
	}
}

func TestLocalBrowserQAExecutableIsDaemonSupplied(t *testing.T) {
	t.Setenv("CLICKVIBE_BROWSER_QA", "/inherited/command")
	cli := CLI{BrowserQAExecutable: "/installed/clickvibe-daemon"}
	env, err := cli.childEnv(AgentRequest{})
	if err != nil {
		t.Fatal(err)
	}
	visible := strings.Join(env, "\n")
	if !strings.Contains(visible, "CLICKVIBE_BROWSER_QA=/installed/clickvibe-daemon") ||
		strings.Contains(visible, "/inherited/command") {
		t.Fatal("agent did not receive the configured Browser QA executable")
	}
	if _, err := cli.childEnv(AgentRequest{Env: map[string]string{"CLICKVIBE_BROWSER_QA": "/override"}}); err == nil {
		t.Fatal("agent request overrode the daemon Browser QA executable")
	}
}

func TestAgentRequestEnvNoTokenLeak(t *testing.T) {
	t.Setenv("CLICKVIBE_TASK_ID", "stale-task")
	t.Setenv("CLICKVIBE_PARENT_RUN_ID", "stale-run")
	t.Setenv("CLICKVIBE_WORKER_SOCKET", "stale-socket")
	t.Setenv("CLICKVIBE_DAEMON_TOKEN", "secret-token")
	t.Setenv("GH_TOKEN", "gh-secret")
	t.Setenv("CUSTOM_TOKEN", "custom-secret")
	t.Setenv("MY_OVERRIDE", "parent-value")
	t.Setenv("HTTPS_PROXY", "http://ambient.example")
	t.Setenv("NO_PROXY", ".ambient.example")
	t.Setenv("no_proxy", ".ambient.example")
	const proxyURL = "socks5h://proxy.example:1080"
	cli := CLI{ControlTokenEnv: "CUSTOM_TOKEN", Proxy: config.Proxy{URL: proxyURL, NoProxy: []string{".corp.example"}}}
	env, err := cli.childEnv(AgentRequest{Env: map[string]string{
		"CLICKVIBE_WORKER_ENDPOINT": "/tmp/clickvibe-testing",
		"CLICKVIBE_WORKER_SOCKET":   "/tmp/clickvibe-testing.sock",
		"MY_OVERRIDE":               "child-value",
		"http_proxy":                "http://request.example",
		"no_proxy":                  ".request.example",
	}})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	const bypass = "127.0.0.1,localhost,::1,.ambient.example,.request.example,.corp.example"
	for _, want := range []string{
		"CLICKVIBE_WORKER_ENDPOINT=/tmp/clickvibe-testing", "MY_OVERRIDE=child-value",
		"CLICKVIBE_WORKER_SOCKET=/tmp/clickvibe-testing.sock",
		"http_proxy=" + proxyURL, "HTTPS_PROXY=" + proxyURL, "NO_PROXY=" + bypass, "no_proxy=" + bypass,
	} {
		if !slices.Contains(env, want) {
			t.Errorf("child environment missing %s", want)
		}
	}
	for _, unwanted := range []string{"parent-value", "stale-task", "stale-run", "stale-socket", "secret-token", "gh-secret", "custom-secret", "http://ambient.example", "http://request.example"} {
		if strings.Contains(joined, unwanted) {
			t.Error("child environment leaked a protected value")
		}
	}
	for _, key := range []string{"CUSTOM_TOKEN", "CLICKVIBE_DAEMON_TOKEN", "CLICKVIBE_UNRECOGNIZED_CONTEXT"} {
		_, err := cli.childEnv(AgentRequest{Env: map[string]string{key: "sneaky"}})
		if err == nil || !strings.Contains(err.Error(), "refusing protected child env override") {
			t.Errorf("protected override %s was accepted: %v", key, err)
		}
	}
}

func TestManagedPathsReachDirectAndDetachedAgentProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	worktrees := newManagedWorktrees(t)
	lead := mustPrepare(t, worktrees, 276)
	worker, err := worktrees.CreateSubtask(ctx, lead, "w-fixture")
	if err != nil {
		t.Fatal(err)
	}
	directReview := prepareManagedReview(t, worktrees, lead)
	detachedReview := prepareManagedReview(t, worktrees, lead)

	bin := t.TempDir()
	sessions := t.TempDir()
	captureDir := t.TempDir()
	personalDir := t.TempDir()
	runtimeRoot := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOCACHE", "/inherited-cache")
	t.Setenv("TMPDIR", "/inherited-temp")
	writeScript(t, bin, "pi", `#!/bin/sh
set -eu
test -d "$GOCACHE"
test -d "$TMPDIR"
if test -n "${CLICKVIBE_WORKER_HOME:-}"; then
    printf '%s\n' "$CLICKVIBE_WORKER_HOME" > "$CV_CAPTURE.home"
fi
printf '%s\n' "$GOCACHE" "$TMPDIR" > "$CV_CAPTURE"
touch "$TMPDIR/probe"
while IFS= read -r line; do
    case "$line" in
    *'"type":"get_state"'*) printf '%s\n' '{"id":"1","success":true,"data":{"sessionId":"managed-fixture"}}' ;;
    *'"type":"prompt"'*) printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}' '{"id":"2","success":true,"data":{"disposition":"handled"}}' ;;
    esac
done
`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cli := CLI{StateDir: worktrees.StateDir}
	// The capability probe must bind within the kernel's sun_path limit:
	// a platform temp dir whose path exceeds it fails with EINVAL, which
	// is an address-length artefact, not a denied environment, and would
	// silently drop the detached cases onto the handoff-only fixture
	// instead of exercising the real shim.
	probeDir := shimtest.ShortSocketRoot(t)
	probe, socketErr := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(probeDir, "probe.sock"), Net: "unix"})
	if socketErr == nil {
		probe.Close()
	} else if !errors.Is(socketErr, syscall.EPERM) && !errors.Is(socketErr, syscall.EACCES) {
		t.Fatal(socketErr)
	}
	scope := filepath.Join(worktrees.StateDir, "agent-tmp", "octo__demo", "issue-276")
	cache := filepath.Join(worktrees.StateDir, "cache", "go-build")

	for _, tc := range []struct {
		name     string
		role     string
		work     Workspace
		temp     string
		detached bool
	}{
		{"lead", "lead", lead, "task", false},
		{"worker", "worker", worker, "task", false},
		{"detached lead", "lead", lead, "task", true},
		{"detached worker", "worker", worker, "task", true},
		{"direct review", roleReview, directReview, filepath.Base(directReview.Dir), false},
		{"detached review", roleReview, detachedReview, filepath.Base(detachedReview.Dir), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := filepath.Join(captureDir, tc.name)
			tmp := filepath.Join(scope, tc.temp)
			req := AgentRequest{
				Role: config.Role{Backend: "pi"}, WorkDir: tc.work.Dir, SessionDir: sessions, Prompt: "fixture",
				Env: map[string]string{"CV_CAPTURE": capture, "GOCACHE": "/request-cache", "TMPDIR": "/request-temp"},
			}
			if tc.role == "worker" {
				req.Env["CLICKVIBE_WORKER_HOME"] = personalDir
			}
			if tc.detached {
				shimBinary := binary
				if socketErr != nil {
					// Assert the real launch handoff even when this environment
					// denies the shim's Unix listener.
					t.Logf("verifying detached launch configuration: %v", socketErr)
					shimBinary = writeScript(t, bin, "capture-shim-"+tc.role,
						fmt.Sprintf("#!/bin/sh\n/bin/cat <&3 > %q\nexit 78\n", capture))
				}
				runtimeDir := filepath.Join(runtimeRoot, tc.role)
				if socketErr == nil {
					shimtest.RegisterRuntime(t, runtimeDir)
				}
				detached := NewDetachedSessions(cli, runtimeDir, shimBinary)
				driver := detached.New(ShimIdentity{TaskID: "octo/demo#276", ActorID: tc.role, Role: tc.role, RunID: "1"})
				t.Cleanup(func() { _ = driver.Close() })
				err := driver.Start(ctx, req)
				if socketErr == nil && err != nil {
					t.Fatal(err)
				}
				if socketErr != nil && (err == nil || !strings.Contains(err.Error(), "exit status 78")) {
					t.Fatalf("launch did not reach the shim fixture: %v", err)
				}
			} else if _, err := cli.Run(ctx, req, Hooks{}); err != nil {
				t.Fatal(err)
			}
			out, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			if tc.detached && socketErr != nil {
				var spec struct {
					Path string
					Dir  string
					Env  []string
				}
				if err := json.Unmarshal(out, &spec); err != nil {
					t.Fatal(err)
				}
				if spec.Dir != tc.work.Dir || spec.Path != filepath.Join(bin, "pi") {
					t.Fatalf("unexpected shim child command: %s in %s", spec.Path, spec.Dir)
				}
				var managed []string
				for _, entry := range spec.Env {
					if strings.HasPrefix(entry, "GOCACHE=") || strings.HasPrefix(entry, "TMPDIR=") {
						managed = append(managed, entry)
					}
				}
				if !slices.Equal(managed, []string{"GOCACHE=" + cache, "TMPDIR=" + tmp}) {
					t.Fatalf("unexpected shim child paths: %v", managed)
				}
				if slices.Contains(spec.Env, "CLICKVIBE_WORKER_HOME="+personalDir) != (tc.role == "worker") {
					t.Fatal("unexpected personal directory in shim environment")
				}
			} else if want := cache + "\n" + tmp + "\n"; string(out) != want {
				t.Fatalf("child environment = %q, want %q", out, want)
			}
			if info, err := os.Stat(tmp); err != nil || !info.IsDir() {
				t.Fatalf("temporary directory was not prepared: %v", err)
			}
			if !tc.detached || socketErr == nil {
				home, err := os.ReadFile(capture + ".home")
				if tc.role == "worker" && (err != nil || strings.TrimSpace(string(home)) != personalDir) || tc.role != "worker" && !os.IsNotExist(err) {
					t.Fatalf("unexpected personal directory: %q %v", home, err)
				}
				_, err = os.Stat(filepath.Join(tmp, "probe"))
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := gitT(t, tc.work.Dir, "status", "--porcelain"); got != "" {
				t.Fatalf("temporary files changed Git status: %q", got)
			}
		})
	}
}

func TestManagedLaunchFailsBeforeStartingAgent(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 23)
	cache := filepath.Join(w.StateDir, "cache")
	if err := os.WriteFile(cache, nil, 0600); err != nil {
		t.Fatal(err)
	}
	started := false
	_, err := (CLI{StateDir: w.StateDir}).Run(t.Context(), AgentRequest{
		Role: config.Role{Backend: "acp"}, WorkDir: lead.Dir,
		Env: map[string]string{"GOCACHE": t.TempDir(), "TMPDIR": t.TempDir()},
	}, Hooks{Started: func(int, string) error {
		started = true
		return nil
	}})
	// The diagnostic names the invalid cache — whole, or by its head and
	// leaf once it exceeds the target budget — and keeps the cause.
	if started || err == nil || !namesBoundedTarget(err.Error(), cache) || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("launch fell back after invalid cache: started=%v err=%v", started, err)
	}
}
