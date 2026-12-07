package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestShimEntrypointRequiresDirectory(t *testing.T) {
	for _, args := range [][]string{{"shim"}, {"shim", "--dir", "state", "extra"}} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "shim requires exactly --dir") {
			t.Fatalf("run(%q) = %v", args, err)
		}
	}
}

func TestShimEntrypointLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon command")
	}
	binary := os.Getenv("CLICKVIBE_TEST_DAEMON")
	if binary == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		binary = filepath.Join(t.TempDir(), "clickvibe-daemon")
		build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build daemon: %v\n%s", err, output)
		}
	}
	t.Run("oneshot-bootstrap", func(t *testing.T) {
		testShimOneshotBootstrap(t, binary)
	})
	t.Run("live-directory-loss", func(t *testing.T) {
		testShimLiveDirectoryLoss(t, binary, true)
	})
	t.Run("launcher-pipe-reaches-eof", func(t *testing.T) {
		testShimLiveDirectoryLoss(t, binary, false)
	})
	t.Run("exited-leader-with-live-group", func(t *testing.T) {
		testShimExitedLeader(t, binary)
	})
}

func testShimOneshotBootstrap(t *testing.T, binary string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()

	const payload = "review-result\n"
	meta, err := shimtest.Launch(t, ctx, binary, filepath.Join(root, "runtime"), shim.LaunchSpec{
		ShimID: "entrypoint-review", TaskID: "task-1", RunID: "1",
		Role: "reviewer", Kind: shim.KindOneshot, Path: "/bin/cat",
		Dir: root, Input: []byte(payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var stdout bytes.Buffer
	exit, err := client.Subscribe(ctx, 1, func(frame shim.Frame) error {
		if frame.Stream == "stdout" {
			_, _ = stdout.Write(frame.Data)
		}
		return nil
	})
	if err != nil || exit.ExitCode != 0 || stdout.String() != payload {
		t.Fatalf("oneshot output = %q, exit = %+v, err = %v", stdout.String(), exit, err)
	}
	if err := client.AckExit(ctx); err != nil {
		t.Fatal(err)
	}
	waitShimIdentity(t, ctx, meta.ShimPID, meta.ShimStartTime)
	stdout.Reset()
	err = shim.Replay(ctx, meta.Dir, 1, func(frame shim.Frame) error {
		if frame.Stream == "stdout" {
			_, _ = stdout.Write(frame.Data)
		}
		return nil
	})
	if err != nil || stdout.String() != payload {
		t.Fatalf("offline replay = %q, error = %v", stdout.String(), err)
	}
}

const (
	shimLauncherEnv = "CLICKVIBE_TEST_SHIM_LAUNCHER"
	shimSecretArg   = "sensitive-shim-argument"
	shimSecretEnv   = "sensitive-shim-environment"
)

// Exercise Launch from a short-lived daemon-side process, with real OS
// descriptors supplied by the supervisor (the parent test).
func TestShimLauncherProcess(t *testing.T) {
	if os.Getenv(shimLauncherEnv) == "" {
		return
	}
	args := os.Args[len(os.Args)-2:]
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	meta, err := shim.Launch(ctx, args[0], args[1], shim.LaunchSpec{
		ShimID: "directory-loss", Kind: shim.KindDuplex, Path: "/bin/sh",
		Args: []string{"-c", "exec /bin/sleep 15", shimSecretArg},
		Env:  []string{"TEST_SECRET=" + shimSecretEnv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(meta); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func testShimLiveDirectoryLoss(t *testing.T, binary string, fileStderr bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	runtimeDir := shortShimRuntime(t)
	shimtest.RegisterRuntime(t, runtimeDir)

	var pipe bytes.Buffer
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestShimLauncherProcess$", "--", binary, runtimeDir)
	cmd.Env = append(os.Environ(), shimLauncherEnv+"=1")
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = &pipe
	logPath := filepath.Join(root, "daemon.stderr")
	var logFile *os.File
	if fileStderr {
		log, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		logFile = log
		cmd.Stderr = log
	}
	output, err := cmd.Output()
	if logFile != nil {
		err = errors.Join(err, logFile.Close())
	}
	if err != nil {
		t.Fatalf("launcher wait: %v, stderr=%q", err, pipe.String())
	}
	var meta shim.Meta
	if err := json.Unmarshal(output, &meta); err != nil {
		t.Fatalf("launcher metadata: %v", err)
	}
	assertLiveShimIdentity(t, ctx, meta.ShimPID, meta.ShimStartTime)
	assertLiveShimIdentity(t, ctx, meta.ChildPID, meta.ChildStartTime)
	t.Logf("after launcher exit: shim=%d/%s child=%d/%s", meta.ShimPID, meta.ShimStartTime, meta.ChildPID, meta.ChildStartTime)
	moved := filepath.Join(runtimeDir, "moved")
	if err := os.Rename(meta.Dir, moved); err != nil {
		t.Fatal(err)
	}
	waitShimIdentity(t, ctx, meta.ShimPID, meta.ShimStartTime)
	waitShimIdentity(t, ctx, meta.ChildPID, meta.ChildStartTime)
	t.Logf("after directory loss: shim=%d/%s child=%d/%s both gone", meta.ShimPID, meta.ShimStartTime, meta.ChildPID, meta.ChildStartTime)
	for _, dir := range []string{meta.Dir, moved} {
		if _, err := shim.ReadExit(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected exit record after directory loss: %v", err)
		}
	}
	if fileStderr {
		data, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		line := strings.TrimSuffix(string(data), "\n")
		if !strings.Contains(line, "shim: shutdown: inspect state directory: no such file") ||
			!strings.Contains(line, "record exit state:") || len(line) > 380 || strings.ContainsAny(line, "\r\n") {
			t.Fatalf("expected one bounded shutdown diagnostic, got %q", data)
		}
		for _, secret := range []string{meta.Dir, moved, meta.SocketPath, shimSecretArg, shimSecretEnv} {
			if strings.Contains(line, secret) {
				t.Fatal("shutdown diagnostic exposed fixture data")
			}
		}
		t.Log(line)
	}
}

func testShimExitedLeader(t *testing.T, binary string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	pidPath := filepath.Join(root, "member.pid")
	release := filepath.Join(root, "release")
	stop := filepath.Join(root, "stop")
	// The background shell closes all three inherited descriptors.
	// Its private stop file permits cleanup without signaling a PID
	// that could have been recycled after the shim reaped the leader.
	const script = `
		/bin/sh -c '
			i=0
			while [ "$i" -lt 100 ] && [ ! -e "$1" ]; do
				sleep 0.2
				i=$((i + 1))
			done
		' fixture "$3" </dev/null >/dev/null 2>&1 &
		printf '%s\n' "$!" > "$1.tmp" && mv "$1.tmp" "$1" || exit 91
		i=0
		while [ "$i" -lt 100 ]; do
			if [ -e "$2" ]; then printf 'leader output\n'; exit 7; fi
			sleep 0.1
			i=$((i + 1))
		done
		exit 90
	`
	meta, err := shimtest.Launch(t, ctx, binary, shortShimRuntime(t), shim.LaunchSpec{
		ShimID: "process-group", Kind: shim.KindDuplex, Path: "/bin/sh",
		Args: []string{"-c", script, "fixture", pidPath, release, stop},
		Env:  []string{"PATH=/usr/bin:/bin"},
	})
	var pid int
	var marker string
	t.Cleanup(func() {
		if err := os.WriteFile(stop, nil, 0600); err != nil {
			t.Error(err)
			return
		}
		if marker != "" {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			waitShimIdentity(t, cleanup, pid, marker)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	waitFile(t, pidPath, 2*time.Second)
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 || pid == meta.ChildPID {
		t.Fatalf("invalid group member PID %q: %v", data, err)
	}
	marker, err = sysproc.ProcessMarker(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	pgid, err := sysproc.ProcessGroup(pid)
	if err != nil || pgid != meta.ChildPID {
		t.Fatalf("member %d PGID=%d, want %d: %v", pid, pgid, meta.ChildPID, err)
	}
	assertLiveShimIdentity(t, ctx, meta.ChildPID, meta.ChildStartTime)
	t.Logf("before leader exit: shim=%d/%s leader=%d/%s member=%d/%s pgid=%d",
		meta.ShimPID, meta.ShimStartTime, meta.ChildPID, meta.ChildStartTime, pid, marker, pgid)
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	exit, err := client.Subscribe(ctx, 1, func(frame shim.Frame) error {
		if frame.Stream == "stdout" {
			_, _ = stdout.Write(frame.Data)
		}
		return nil
	})
	if err != nil || exit.ExitCode != 7 || exit.Signal != "" || exit.Error != "exit status 7" || stdout.String() != "leader output\n" {
		t.Fatalf("leader exit=%+v stdout=%q error=%v", exit, stdout.String(), err)
	}
	if recorded, err := shim.ReadExit(meta.Dir); err != nil || recorded.ExitCode != exit.ExitCode || recorded.Signal != exit.Signal {
		t.Fatalf("recorded leader exit=%+v error=%v", recorded, err)
	}
	if err := os.RemoveAll(meta.Dir); err != nil {
		t.Fatal(err)
	}
	waitShimIdentity(t, ctx, meta.ShimPID, meta.ShimStartTime)
	waitShimIdentity(t, ctx, meta.ChildPID, meta.ChildStartTime)
	memberGone, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	waitShimIdentity(t, memberGone, pid, marker)
	t.Logf("after leader exit and directory removal: shim=%d leader=%d member=%d/%s pgid=%d all gone",
		meta.ShimPID, meta.ChildPID, pid, marker, pgid)
}

func shortShimRuntime(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cv-shim")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func assertLiveShimIdentity(t *testing.T, ctx context.Context, pid int, marker string) {
	t.Helper()
	if live, err := sysproc.ProcessMatches(ctx, pid, marker); err != nil || !live {
		t.Fatalf("expected live identity %d/%s, live=%t error=%v", pid, marker, live, err)
	}
}

func waitShimIdentity(t *testing.T, ctx context.Context, pid int, marker string) {
	t.Helper()
	for {
		live, err := sysproc.ProcessMatches(ctx, pid, marker)
		if err != nil {
			t.Fatalf("check identity %d/%s: %v", pid, marker, err)
		}
		if !live {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("identity %d/%s still live: %v", pid, marker, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}
