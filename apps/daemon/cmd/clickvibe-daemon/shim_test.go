package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
)

func TestShimEntrypointRequiresDirectory(t *testing.T) {
	for _, args := range [][]string{{"shim"}, {"shim", "--dir", "state", "extra"}} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "shim requires exactly --dir") {
			t.Fatalf("run(%q) = %v", args, err)
		}
	}
}

func TestShimEntrypointRunsOneshotThroughBootstrap(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon command")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	binary := filepath.Join(root, "clickvibe-daemon")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v\n%s", err, output)
	}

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
}
