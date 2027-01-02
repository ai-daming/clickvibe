//go:build darwin || linux

package team

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProjectHomeFormalChecksPromotion(t *testing.T) {
	t.Setenv("GOCACHE", "")
	personal := t.TempDir()
	t.Setenv("HOME", personal)
	credential := filepath.Join(personal, ".gitconfig")
	if err := os.WriteFile(credential, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}

	const project = "home-cache-project"
	buildCache := filepath.Join(t.TempDir(), "go-build")
	work := t.TempDir()
	newTeam := func(checks ...[]string) *team {
		t.Helper()
		tk := &team{
			dir: t.TempDir(), cachePath: buildCache, sink: &memSink{},
			job: protocol.Job{Project: protocol.Project{Name: project, Checks: checks}},
		}
		t.Cleanup(tk.releaseCacheLease)
		return tk
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cold := newTeam(
		[]string{"/bin/sh", "-ec", `test ! -r "$1"; test ! -w "$1"; mkdir -p "$XDG_CACHE_HOME/asset-builder"; printf warm > "$XDG_CACHE_HOME/asset-builder/font"; printf check-data > "$HOME/.gitconfig"`, "check", credential},
		[]string{"/bin/sh", "-ec", `test "$(cat "$XDG_CACHE_HOME/asset-builder/font")" = warm`},
	)
	if err := cold.checks(ctx, work, "review"); err != nil {
		t.Fatal(err)
	}

	// Filesystems without reflink must take the explicit cold path while
	// keeping the sandbox and batch semantics above.
	probeHome := filepath.Join(t.TempDir(), "home")
	probe, err := gocache.PrepareProjectHome(buildCache, project, probeHome)
	if err != nil {
		if runtime.GOOS != "linux" || !errors.Is(err, syscall.ENOTSUP) && !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.ENOTTY) && !errors.Is(err, syscall.EINVAL) {
			t.Fatal(err)
		}
		t.Logf("native filesystem clone unavailable: %v", err)
		fallback, err := newTeam().memberEnv(&member{id: "worker"})
		if err != nil {
			t.Fatal(err)
		}
		fallbackHome := envValue(fallback, "HOME")
		if err := os.WriteFile(filepath.Join(fallbackHome, "private"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(fallbackHome, ".cache", "asset-builder", "font")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("fallback contains a partial snapshot: %v", err)
		}
		return
	}
	probe.Close()

	worker := newTeam()
	first, err := worker.memberEnv(&member{id: "first"})
	if err != nil {
		t.Fatal(err)
	}
	font := filepath.Join(envValue(first, "XDG_CACHE_HOME"), "asset-builder", "font")
	if err := os.WriteFile(font, []byte("worker edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	rejected := newTeam(
		[]string{"/bin/sh", "-ec", `printf rejected > "$XDG_CACHE_HOME/rejected"`},
		[]string{"/bin/sh", "-ec", "exit 7"},
	)
	if err := rejected.checks(ctx, work, "review"); err == nil {
		t.Fatal("failed batch passed")
	}
	warm := newTeam([]string{"/bin/sh", "-ec", `test "$(cat "$XDG_CACHE_HOME/asset-builder/font")" = warm;
		test ! -e "$HOME/.gitconfig"; test ! -e "$XDG_CACHE_HOME/rejected"`})
	if err := warm.checks(ctx, work, "review"); err != nil {
		t.Fatal(err)
	}
	second, err := worker.memberEnv(&member{id: "second"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(envValue(second, "XDG_CACHE_HOME"), "asset-builder", "font"))
	if err != nil || string(got) != "warm" {
		t.Fatalf("second worker cache = %q, %v", got, err)
	}
	entries, err := os.ReadDir(personal)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".gitconfig" {
		t.Fatalf("personal HOME changed: %v, %v", entries, err)
	}
}
