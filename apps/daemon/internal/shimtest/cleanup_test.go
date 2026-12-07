package shimtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 5 && os.Args[1] == "shim" && os.Args[2] == "--dir" && os.Args[4] == "--report-startup" {
		if filepath.Base(os.Args[3]) == "late-launch-fixture" {
			time.Sleep(200 * time.Millisecond)
		}
		if err := shim.ServeWithReporter(os.Args[3], os.NewFile(3, "shim-launch"), os.NewFile(4, "shim-start-error")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fixture(t *testing.T) (string, string, shim.LaunchSpec) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	return binary, root, shim.LaunchSpec{
		ShimID: "cleanup-fixture", TaskID: "task-1", Role: "worker", Kind: shim.KindDuplex,
		Path: "/bin/sleep", Args: []string{"30"}, Dir: root,
	}
}

func requireFixtureGone(t *testing.T, meta shim.Meta) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, target := range []struct {
		pid    int
		marker string
	}{{meta.ChildPID, meta.ChildStartTime}, {meta.ShimPID, meta.ShimStartTime}} {
		live, err := sysproc.ProcessMatches(ctx, target.pid, target.marker)
		if err != nil || live {
			t.Errorf("fixture process %d after teardown: live=%t, err=%v", target.pid, live, err)
		}
	}
}

func TestRegisterRuntimeCleansBeforeTempDirWithoutAClient(t *testing.T) {
	binary, root, spec := fixture(t)
	var meta shim.Meta
	t.Cleanup(func() {
		if meta.Dir == "" {
			return
		}
		if _, err := shim.ReadMeta(meta.Dir); err != nil {
			t.Errorf("fixture runtime removed before cleanup verification: %v", err)
		}
		requireFixtureGone(t, meta)
	})
	RegisterRuntime(t, root)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var err error
	// The producer launched a shim but never obtained a control client.
	meta, err = shim.Launch(ctx, binary, root, spec)
	if err != nil {
		t.Fatal(err)
	}
}

func TestLaunchCleansAfterStartupWaitIsCancelled(t *testing.T) {
	binary, root, spec := fixture(t)
	spec.ShimID = "late-launch-fixture"
	t.Cleanup(func() {
		meta, err := shim.ReadMeta(filepath.Join(root, "shims", spec.ShimID))
		if err != nil {
			t.Fatalf("read late fixture identity after teardown: %v", err)
		}
		requireFixtureGone(t, meta)
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Launch(t, ctx, binary, root, spec); err == nil || !strings.Contains(err.Error(), "startup wait cancelled") {
		t.Fatalf("launch error = %v, want cancelled startup wait", err)
	}
}

func TestStopFallsBackWhenControlSocketIsMissing(t *testing.T) {
	binary, root, spec := fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	meta, err := Launch(t, ctx, binary, root, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := signalProcess(ctx, process{meta.ChildPID, "different-start-marker"}, true); err != nil {
		t.Fatal(err)
	}
	if live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime); err != nil || !live {
		t.Fatalf("mismatched marker affected the fixture child: live=%t, err=%v", live, err)
	}
	if err := os.Remove(meta.SocketPath); err != nil {
		t.Fatal(err)
	}
	if err := Stop(meta); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cleanup error = %v, want the missing control socket cause", err)
	}
	requireFixtureGone(t, meta)
}
