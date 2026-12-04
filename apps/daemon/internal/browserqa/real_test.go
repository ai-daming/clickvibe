package browserqa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestRealPlaywrightCLI(t *testing.T) {
	if os.Getenv("BROWSER_QA_REAL_TEST") != "1" {
		t.Skip("set BROWSER_QA_REAL_TEST=1 with matching Playwright and Chromium installed")
	}
	bin := filepath.Join(t.TempDir(), "clickvibe-daemon")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./cmd/clickvibe-daemon")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v: %s", err, output)
	}
	tree := makeWorktree(t)
	revision := runGit(t, tree, "rev-parse", "HEAD")
	t.Run("normal and failure evidence", func(t *testing.T) {
		for _, tc := range []struct {
			label string
			mode  string
			want  string
		}{
			{"HTTP 204 click and assert", "ok", "Done"},
			{"failed assertion", "ok", "Wrong text"},
			{"browser errors", "errors", "Done"},
			{"transport failure", "transport_error", "Done"},
		} {
			t.Run(tc.label, func(t *testing.T) {
				run := startRealCLI(t, bin, tree, tc.mode, tc.want)
				wantFail := tc.want != "Done" || tc.mode != "ok"
				got := run.finish(t, wantFail)
				if got.Revision != revision || got.WorktreeDirty || len(got.Assertions) != 2 ||
					!got.Assertions[0].Passed || got.Assertions[1].Passed != (tc.want == "Done") {
					t.Fatalf("unexpected assertion evidence: %+v", got)
				}
				if tc.mode == "errors" && (len(got.ConsoleErrors) == 0 || len(got.PageErrors) == 0 ||
					!hasNetworkStatus(got.NetworkErrors, 500) || strings.Contains(run.stdout.String(), "private-fixture-value")) {
					t.Fatalf("browser failures missing or unredacted: %+v", got)
				}
				if tc.mode == "ok" && len(got.NetworkErrors) != 0 {
					t.Fatalf("successful 204 endpoint produced a network error: %+v", got.NetworkErrors)
				}
				if tc.mode == "transport_error" {
					found := false
					for _, problem := range got.NetworkErrors {
						if strings.HasSuffix(problem.URL, "/drop") && problem.Status == 0 && problem.Message != "" {
							found = true
						}
					}
					if !found {
						t.Fatalf("dropped local connection produced no network evidence: %+v", got)
					}
				}
				checkPNG(t, got.Screenshot)
				checkServiceStopped(t, waitApp(t, run.marker))
				if status := runGit(t, tree, "status", "--porcelain"); status != "" {
					t.Fatalf("Browser QA modified Git worktree: %s", status)
				}
			})
		}
	})
	t.Run("parallel cancellation", func(t *testing.T) {
		peer := filepath.Join(t.TempDir(), "peer")
		runGit(t, tree, "worktree", "add", "-q", "--detach", peer, revision)
		first := startRealCLI(t, bin, tree, "held", "Done")
		second := startRealCLI(t, bin, peer, "held", "Done")
		// Each marker means the click reached the server and its response is held.
		app1 := waitApp(t, first.marker)
		app2 := waitApp(t, second.marker)
		if app1.Port == app2.Port {
			t.Fatalf("parallel apps shared port %d", app1.Port)
		}
		group1 := chromiumPIDs(t, first.temp)
		group2 := chromiumPIDs(t, second.temp)
		if len(group1) == 0 || len(group2) == 0 {
			t.Fatalf("expected independent live Chromium processes: %v and %v", group1, group2)
		}
		if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(second.marker+".release", []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		cancelled := first.finish(t, true)
		kept := second.finish(t, false)
		if cancelled.Failure == "" || cancelled.ReportPath == kept.ReportPath ||
			cancelled.Revision != revision || kept.Revision != revision {
			t.Fatalf("cancelled run and peer evidence: %+v and %+v", cancelled, kept)
		}
		checkServiceStopped(t, app1)
		checkServiceStopped(t, app2)
		for _, pid := range append(group1, group2...) {
			waitProcessExit(t, pid)
		}
		if chromiumPIDs(t, first.temp) != nil || chromiumPIDs(t, second.temp) != nil {
			t.Fatal("Chromium was left running after Browser QA returned")
		}
		checkPNG(t, kept.Screenshot)
		if strings.TrimSpace(runGit(t, tree, "status", "--porcelain")+runGit(t, peer, "status", "--porcelain")) != "" {
			t.Fatal("Browser QA modified parallel Git worktrees")
		}
	})
}

type realRun struct {
	cmd    *exec.Cmd
	stdout bytes.Buffer
	stderr bytes.Buffer
	temp   string
	marker string
	waited bool
}

func startRealCLI(t *testing.T, bin, tree, mode, expected string) *realRun {
	t.Helper()
	dir := t.TempDir()
	temp, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := &realRun{temp: temp, marker: filepath.Join(dir, "service.json")}
	spec := scenario{
		Path: "/", Service: helperService(mode, run.marker),
		Steps: []step{{Action: "click", Selector: "#go"}, {Action: "expect_text", Selector: "#status", Text: &expected}},
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	scenarioPath := filepath.Join(dir, "scenario.json")
	if err := os.WriteFile(scenarioPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	run.cmd = exec.CommandContext(ctx, bin, "browser-qa", "--scenario", scenarioPath, "--timeout", "35s")
	run.cmd.Dir = tree
	run.cmd.Env = append(os.Environ(), "QA_TEST_FIXTURE=1", "TMPDIR="+temp)
	run.cmd.Stdout, run.cmd.Stderr = &run.stdout, &run.stderr
	if err := run.cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer cancel()
		if !run.waited {
			_ = run.cmd.Process.Signal(syscall.SIGTERM)
			_ = run.cmd.Wait()
		}
	})
	return run
}

func (run *realRun) finish(t *testing.T, wantFail bool) report {
	t.Helper()
	err := run.cmd.Wait()
	run.waited = true
	if (err != nil) != wantFail {
		t.Fatalf("CLI exit = %v, want failure %t: %s\n%s", err, wantFail, &run.stdout, &run.stderr)
	}
	result := decodeReport(t, run.stdout.Bytes())
	if (result.Status == "fail") != wantFail {
		t.Fatalf("wrong status for exit = %v: %+v", err, result)
	}
	return result
}

func hasNetworkStatus(items []networkError, target int) bool {
	for _, item := range items {
		if item.Status == target {
			return true
		}
	}
	return false
}

func checkPNG(t *testing.T, name string) {
	t.Helper()
	img, err := os.ReadFile(name)
	if err != nil || !bytes.HasPrefix(img, []byte{137, 'P', 'N', 'G', 13, 10, 26, 10}) {
		t.Fatalf("expected PNG screenshot %q: %v", name, err)
	}
}

func waitApp(t *testing.T, marker string) appMarker {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
		if data, err := os.ReadFile(marker); err == nil {
			var result appMarker
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatalf("read service evidence: %v", err)
			}
			return result
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("browser did not reach fixture at %s", marker)
	return appMarker{}
}

func checkServiceStopped(t *testing.T, app appMarker) {
	t.Helper()
	waitProcessExit(t, app.PID)
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(app.Port)))
	if err != nil {
		t.Fatalf("service port %d was not released: %v", app.Port, err)
	}
	_ = listener.Close()
}

func waitProcessExit(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		_, err := sysproc.ProcessMarker(t.Context(), pid)
		if errors.Is(err, sysproc.ErrProcessAbsent) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Browser QA process %d still exists", pid)
}

func chromiumPIDs(t *testing.T, runRoot string) []int {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "ps", "-ww", "-axo", "pid=,args=").Output()
	if err != nil {
		t.Fatalf("inspect Chromium processes: %v", err)
	}
	var pids []int
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "--user-data-dir="+runRoot+"/clickvibe-browser-qa-") {
			pid, err := strconv.Atoi(strings.Fields(line)[0])
			if err != nil {
				t.Fatal(err)
			}
			pids = append(pids, pid)
		}
	}
	return pids
}
