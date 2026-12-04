package browserqa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestUnsupportedDriverWritesScopedFailure(t *testing.T) {
	tree := makeWorktree(t)
	t.Chdir(tree)
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)
	var stdout bytes.Buffer
	err = CLI(t.Context(), []string{"--driver", "ego", "--scenario", "unused.json"}, &stdout)
	if err == nil || !strings.Contains(err.Error(), "driver \"ego\" is unavailable") {
		t.Fatalf("CLI error = %v", err)
	}
	result := decodeReport(t, stdout.Bytes())
	if result.Status != "fail" || result.Revision == "" || result.WorktreeDirty ||
		filepath.Dir(filepath.Dir(result.ReportPath)) != temp || result.Screenshot != "" {
		t.Fatalf("unexpected report: %+v", result)
	}
	if result.PageErrors == nil || result.ConsoleErrors == nil || result.NetworkErrors == nil || result.Assertions == nil {
		t.Fatalf("expected empty evidence arrays: %+v", result)
	}
	reportData, readErr := os.ReadFile(result.ReportPath)
	if readErr != nil || !bytes.Equal(reportData, stdout.Bytes()) {
		t.Fatalf("read matching report: %v", readErr)
	}
}

func TestArtifactDirectoryRejectsWorktreeAlias(t *testing.T) {
	tree := t.TempDir()
	alias := filepath.Join(t.TempDir(), "temp")
	if err := os.Symlink(tree, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", alias)
	if _, err := artifactDir(tree); err == nil || !strings.Contains(err.Error(), "outside the Git worktree") {
		t.Fatalf("artifactDir error = %v", err)
	}
}

func TestMissingPlaywrightLauncherDiagnostic(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := (playwright{}).run(t.Context(), invocation{Run: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "Node.js is required") ||
		!strings.Contains(err.Error(), "executable file not found") {
		t.Fatalf("missing launcher error = %v", err)
	}
}

func TestBrowserFailureDiagnostics(t *testing.T) {
	t.Setenv("FIXTURE_SECRET", "private-fixture-value")
	text := diagnostic("line 1\nAuthorization: Bearer abc123 token=other private-fixture-value https://user:pass@example.test/ " +
		strings.Repeat("界", 420))
	for _, secret := range []string{"abc123", "other", "private-fixture-value", "user:pass"} {
		if strings.Contains(text, secret) {
			t.Fatalf("secret %q survived in %q", secret, text)
		}
	}
	if !strings.Contains(text, "line 1") || !strings.Contains(text, "[REDACTED]") ||
		strings.Contains(text, "\n") || len([]rune(text)) > 321 {
		t.Fatalf("invalid diagnostic %q", text)
	}
}

func TestInvalidBrowserScenarios(t *testing.T) {
	validStep := []step{{Action: "expect_visible", Selector: "#ok"}}
	cases := []scenario{
		{URL: "https://example.test", Steps: validStep},
		{URL: "http://user:password@localhost", Steps: validStep},
		{URL: "http://127.0.0.1", Steps: []step{{Action: "click", Selector: "button"}}},
		{Path: "//elsewhere", Service: &service{Ready: "/health", Command: []string{"fixture"}}, Steps: validStep},
	}
	for _, spec := range cases {
		if err := spec.validate(); err == nil {
			t.Errorf("invalid scenario accepted: %+v", spec)
		}
	}
}

func TestServiceReadinessRetainsHTTPStatusWhenFinalProbeHitsDeadline(t *testing.T) {
	portFile := filepath.Join(t.TempDir(), "port")
	if err := os.WriteFile(portFile, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		probes := 0
		client := &http.Client{Transport: readinessTransport(func(req *http.Request) (*http.Response, error) {
			probes++
			if probes == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		app := &localProcess{done: make(chan struct{})}

		_, err := waitReady(ctx, app, client, portFile, "/healthz")
		if probes < 2 || !errors.Is(err, context.DeadlineExceeded) ||
			!strings.HasSuffix(err.Error(), "last check: health endpoint returned HTTP 503") {
			t.Fatalf("readiness returned %v after %d probes", err, probes)
		}
	})
}

type readinessTransport func(*http.Request) (*http.Response, error)

func (transport readinessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestServiceReadinessFailureIncludesBoundedRootCause(t *testing.T) {
	for _, fixture := range []struct {
		mode string
		want string
	}{
		{"unhealthy", "health endpoint returned HTTP 503"},
		{"invalid_port", "invalid service port"},
	} {
		t.Run(fixture.mode, func(t *testing.T) {
			t.Setenv("QA_TEST_FIXTURE", "1")
			t.Setenv("FIXTURE_SECRET", "private-fixture-value")
			ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
			defer cancel()
			spec := scenario{Path: "/", Service: helperService(fixture.mode, "")}
			_, err := runScenario(ctx, nil, spec, t.TempDir(), t.TempDir())
			if !errors.Is(err, context.DeadlineExceeded) ||
				!strings.Contains(err.Error(), fixture.want) ||
				!strings.Contains(err.Error(), "fixture stderr") ||
				strings.Contains(err.Error(), "private-fixture-value") {
				t.Fatalf("readiness error = %v", err)
			}
		})
	}
}

// This test binary doubles as a local foreground HTTP fixture.
func TestHTTPFixture(t *testing.T) {
	if os.Getenv("QA_TEST_FIXTURE") != "1" {
		return
	}
	mode, marker := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	portPath := os.Getenv("BROWSER_QA_PORT_FILE")
	fmt.Fprintln(os.Stderr, "fixture stderr token=private-fixture-value")
	if mode == "invalid_port" {
		if err := os.WriteFile(portPath, []byte("invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		return
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(os.Getenv("HOST"), os.Getenv("PORT")))
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile(portPath+".tmp", []byte(strconv.Itoa(port)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(portPath+".tmp", portPath); err != nil {
		t.Fatal(err)
	}
	var markClick sync.Once
	handler := func(w http.ResponseWriter, r *http.Request) {
		if marker != "" && (r.URL.Path == "/change" || r.URL.Path == "/drop") {
			markClick.Do(func() {
				data, _ := json.Marshal(appMarker{PID: os.Getpid(), Port: port})
				if err := os.WriteFile(marker+".tmp", data, 0o600); err != nil {
					panic(err)
				}
				if err := os.Rename(marker+".tmp", marker); err != nil {
					panic(err)
				}
			})
		}
		switch r.URL.Path {
		case "/healthz":
			if mode == "unhealthy" {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<button id=go>Go</button><p id=status>Ready</p>")
			if mode == "errors" {
				fmt.Fprint(w, "<script>console.error('fixture console token=private-fixture-value'); "+
					"setTimeout(() => { throw new Error('fixture page exception') }, 0)</script>")
			}
			fetch := "await fetch('/change'); "
			if mode == "transport_error" {
				fetch = "await fetch('/drop').catch(() => {}); "
			}
			fmt.Fprint(w, "<script>document.querySelector('#go').onclick = async () => { "+
				fetch+"document.querySelector('#status').textContent = 'Done'; };</script>")
		case "/drop":
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				panic(err)
			}
			_ = conn.Close()
		case "/change":
			if mode == "held" {
				wait := time.NewTicker(30 * time.Millisecond)
				defer wait.Stop()
				for {
					if _, err := os.Stat(marker + ".release"); err == nil {
						break
					}
					select {
					case <-r.Context().Done():
						return
					case <-wait.C:
					}
				}
			}
			if mode == "errors" {
				w.WriteHeader(http.StatusInternalServerError)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
	if err := http.Serve(listener, http.HandlerFunc(handler)); err != nil {
		t.Fatal(err)
	}
}

type appMarker struct {
	PID  int
	Port int
}

func helperService(mode, marker string) *service {
	return &service{
		Command: []string{os.Args[0], "-test.run=^TestHTTPFixture$", "--", mode, marker},
		Ready:   "/healthz",
	}
}

func makeWorktree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "-c", "core.hooksPath=/dev/null", "-c", "user.name=Browser QA",
		"-c", "user.email=qa@example.test", "commit", "-q", "--allow-empty", "-m", "fixture")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func decodeReport(t *testing.T, data []byte) report {
	t.Helper()
	var result report
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode Browser QA report: %v: %s", err, data)
	}
	return result
}
