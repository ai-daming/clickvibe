package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestHardStopTerminatesRunnerRetainedBySIGTERM(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and restarts the actual daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	fixture := newSmokeConfig(t)
	root := filepath.Dir(fixture.path)
	binary := filepath.Join(root, "clickvibe-daemon")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v\n%s", err, out)
	}
	meta, err := shimtest.Launch(t, ctx, binary, filepath.Join(root, "runtime"), shim.LaunchSpec{
		ShimID: "disconnected-worker", TaskID: "orphaned-task", Role: "worker",
		Kind: shim.KindDuplex, Path: "/bin/sleep", Args: []string{"30"}, Dir: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	old := startHardStopFixtureDaemon(t, ctx, fixture, binary)
	if err := old.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	old.wait(t)
	if old.err != nil {
		t.Fatalf("hot shutdown failed: %v", old.err)
	}
	if live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime); err != nil || !live {
		t.Fatalf("ordinary SIGTERM failed to retain the runner: alive=%v, err=%v", live, err)
	}
	replacement := startHardStopFixtureDaemon(t, ctx, fixture, binary)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.baseURL+"/api/v1/node/shutdown?kill_runners=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+smokeToken)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("hard shutdown status = %d", response.StatusCode)
	}
	replacement.wait(t)
	if replacement.err != nil {
		log, _ := os.ReadFile(replacement.log)
		t.Fatalf("hard shutdown failed: %v\n%s", replacement.err, log)
	}
	if live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime); err != nil || live {
		t.Fatalf("hard shutdown did not terminate the runner: alive=%v, err=%v", live, err)
	}
	if _, err := shim.ReadExit(meta.Dir); err != nil {
		t.Fatalf("hard shutdown lost the exit record: %v", err)
	}
}

func startHardStopFixtureDaemon(t *testing.T, ctx context.Context, fixture smokeConfig, binary string) *smokeChild {
	t.Helper()
	output, err := os.CreateTemp(filepath.Dir(fixture.path), "daemon-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	cmd := exec.CommandContext(ctx, binary, "--config", fixture.path)
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s", smokeTokenEnv, smokeToken))
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &smokeChild{cmd: cmd, done: make(chan struct{}), log: output.Name()}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		select {
		case <-child.done:
		default:
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("stop hard-stop fixture daemon: %v", err)
			}
			child.wait(t)
		}
	})
	child.await(t, func(ctx context.Context) bool {
		resp, err := smokeGET(ctx, fixture.baseURL+"/api/v1/node/info", smokeToken)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return child
}
