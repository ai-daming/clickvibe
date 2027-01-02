//go:build darwin || linux

package taskservices

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	redisImage = "redis:7-alpine"
	httpImage  = "python:3.12-slim"
)

func liveDocker(t *testing.T, ctx context.Context, refs ...string) docker {
	t.Helper()
	if err := Probe(ctx); err != nil {
		t.Skipf("live Docker unavailable: %v", err)
	}
	d, err := localDocker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		if _, err := d.call(ctx, 3*time.Second, "test", "cached image unavailable", nil, "image", "inspect", ref); err != nil {
			t.Skipf("live Docker fixture requires locally available %s: %v", ref, err)
		}
	}
	return d
}

func testSource(t *testing.T, content string) *bytes.Reader {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.WriteHeader(&tar.Header{Name: "candidate.txt", Mode: 0644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b.Bytes())
}

func redisService() protocol.Service {
	return protocol.Service{Image: redisImage, Healthcheck: []string{"redis-cli", "ping"}}
}

func requireCheck(t *testing.T, ctx context.Context, r *Run) {
	t.Helper()
	out, err := r.Command.CombinedOutput()
	if err != nil {
		t.Fatalf("check failed: %v\n%s", err, out)
	}
	started, code, err := r.Result(ctx)
	if err != nil || !started || code != 0 {
		t.Fatalf("check result: started=%v code=%d error=%v", started, code, err)
	}
}

func assertClean(t *testing.T, ctx context.Context, d docker, group string) {
	t.Helper()
	for _, kind := range []string{"container", "network", "volume"} {
		argv := []string{kind, "ls", "-q", "--filter", "label=" + groupLabel + "=" + group}
		if kind == "container" {
			argv = append(argv, "--all")
		}
		out, err := d.call(ctx, 4*time.Second, "test", "cannot inspect resources", nil, argv...)
		if err != nil || out != "" {
			t.Errorf("%s resources for %s: %q (%v)", kind, group, out, err)
		}
	}
}

func TestLiveTaskServicesConcurrentIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	d := liveDocker(t, ctx, redisImage, httpImage)
	root := t.TempDir()
	services := map[string]protocol.Service{
		"cache": redisService(),
		"web": {
			Image:       httpImage,
			Command:     []string{"python", "-m", "http.server", "8080"},
			Healthcheck: []string{"python", "-c", "import socket; socket.create_connection(('127.0.0.1', 8080), 1).close()"},
		},
	}
	prepare := func(script, input string) *Run {
		r, err := Prepare(ctx, root, services, []string{redisImage, "sh", "-ec", script}, testSource(t, input))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if r.record.file != nil {
				_ = r.Close()
			}
		})
		return r
	}
	check := `
test "$(cat candidate.txt)" = "$1"
test ! -S /var/run/docker.sock
test -z "$(redis-cli -h cache GET owner)"
redis-cli -h cache SET owner "$1"
wget -qO /dev/null http://web:8080/
if [ "$#" = 2 ]; then
    if nc -w 1 "$2" 6379 </dev/null; then exit 81; fi
fi
sleep 2
test "$(redis-cli -h cache GET owner)" = "$1"
`
	a := prepare("set -- first; "+check, "first")
	ip, err := d.call(ctx, 4*time.Second, "test", "cannot examine private address", nil, "inspect", "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", a.record.name+"-s0")
	if err != nil || ip == "" {
		t.Fatalf("service address: %q (%v)", ip, err)
	}
	b := prepare("set -- second "+ip+"; "+check, "second")
	if err := sweep(ctx, root, time.Now().Add(recoveryGrace+time.Second)); err != nil {
		t.Fatal(err)
	}
	outA := make(chan error, 1)
	go func() {
		out, err := a.Command.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		outA <- err
	}()
	requireCheck(t, ctx, b)
	if err := <-outA; err != nil {
		t.Fatalf("first check: %v", err)
	}
	for _, r := range []*Run{a, b} {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		r.record.file = nil
		assertClean(t, ctx, d, r.record.name)
	}
}

func TestLiveTaskServicesTimeoutAndRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	d := liveDocker(t, ctx, redisImage)
	root := t.TempDir()
	runCtx, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	r, err := Prepare(runCtx, root, map[string]protocol.Service{"cache": redisService()},
		[]string{redisImage, "sleep", "120"}, testSource(t, "timeout"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Command.Run(); err == nil || runCtx.Err() != context.DeadlineExceeded {
		t.Fatalf("expected hard deadline: err=%v ctx=%v", err, runCtx.Err())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	assertClean(t, ctx, d, r.record.name)

	// A separate process represents a check owner lost to SIGKILL.
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLiveTaskServicesCrashChild$")
	child.Env = append(os.Environ(), "CLICKVIBE_TEST_SERVICE_CHILD="+root)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	var group string
	for lines.Scan() {
		if groupName.MatchString(lines.Text()) {
			group = lines.Text()
			break
		}
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	if group == "" {
		t.Fatal("check owner did not create its group")
	}
	if err := sweep(ctx, root, time.Now().Add(recoveryGrace+time.Second)); err != nil {
		t.Fatal(err)
	}
	assertClean(t, ctx, d, group)
	if _, err := os.Stat(filepath.Join(root, group)); !os.IsNotExist(err) {
		t.Fatalf("orphan ownership record remains: %v", err)
	}
}

func TestLiveTaskServicesCrashChild(t *testing.T) {
	root := os.Getenv("CLICKVIBE_TEST_SERVICE_CHILD")
	if root == "" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	r, err := Prepare(ctx, root, map[string]protocol.Service{"cache": redisService()},
		[]string{redisImage, "sleep", "120"}, testSource(t, "crash"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Command.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Println(r.record.name)
	_ = r.Command.Wait()
}

func TestLiveTaskServicesHealthFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	d := liveDocker(t, ctx, redisImage)
	root := t.TempDir()
	runCtx, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	run, err := Prepare(runCtx, root, map[string]protocol.Service{
		"cache": {Image: redisImage, Healthcheck: []string{"false"}},
	}, []string{redisImage, "true"}, testSource(t, "health"))
	if run != nil || err == nil || !strings.Contains(err.Error(), "health") {
		t.Fatalf("health failure: run=%v err=%v", run, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		assertClean(t, ctx, d, entry.Name())
	}
}
