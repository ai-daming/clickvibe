//go:build linux

package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProjectHomeOverlayJourney(t *testing.T) {
	if err := fsbox.Available(); err != nil {
		t.Skipf("live filesystem isolation unavailable: %v", err)
	}
	t.Setenv("GOCACHE", "")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	work := t.TempDir()
	tk := &team{
		dir: t.TempDir(), cachePath: filepath.Join(t.TempDir(), "go-build"), sink: &memSink{},
		job: protocol.Job{Project: protocol.Project{Name: "overlay-journey"}},
	}
	t.Cleanup(tk.releaseCacheLease)
	probeCtx, probe, err := tk.prepareHomeOverlay(ctx, filepath.Join(tk.dir, "probe"))
	if err != nil || probe == nil {
		t.Fatalf("prepare overlay: %v", err)
	}
	lower, _, _ := probe.Paths()
	probe.Close()
	if _, active := probeCtx.Value(sandboxHomeOverlayKey{}).(fsbox.Overlay); !active {
		t.Skip("host cannot mount a HOME overlay on the test filesystem")
	}
	t.Log("formal checks and concurrent members are using native HOME overlays")

	checks := func(scripts ...string) error {
		var cmds [][]string
		for _, script := range scripts {
			cmds = append(cmds, []string{"/bin/sh", "-ec", script})
		}
		tk.job.Project.Checks = cmds
		return tk.checks(ctx, work, "review")
	}
	asset := filepath.Join(lower, ".cache", "asset")
	if err := checks(
		`mkdir -p "$XDG_CACHE_HOME"; printf baseline > "$XDG_CACHE_HOME/asset"; printf secret > "$HOME/.gitconfig"`,
		`test "$(cat "$XDG_CACHE_HOME/asset")" = baseline`,
	); err != nil {
		t.Fatal(err)
	}
	if err := checks(
		`test "$(cat "$XDG_CACHE_HOME/asset")" = baseline; printf rejected > "$XDG_CACHE_HOME/rejected"`,
		`test "$(cat "$XDG_CACHE_HOME/rejected")" = rejected; exit 7`,
	); err == nil {
		t.Fatal("failed batch passed")
	}
	envs := make([][]string, 2)
	for i, id := range []string{"first", "second"} {
		env, err := tk.memberEnv(&member{id: id})
		if err != nil {
			t.Fatal(err)
		}
		envs[i] = env
	}
	run := func(env []string, self, other string) error {
		session := toolSession{team: tk}
		child, closeHome, err := session.prepareMemberHome(ctx, env)
		if err != nil {
			return err
		}
		defer closeHome()
		overlay, active := child.Value(sandboxHomeOverlayKey{}).(fsbox.Overlay)
		if !active {
			return fmt.Errorf("%s: overlay not enabled", self)
		}
		out, err := runIsolated(child, []string{"/bin/sh", "-ec", `
test "$(cat "$XDG_CACHE_HOME/asset")" = baseline
test ! -e "$HOME/.gitconfig"
test ! -e "$XDG_CACHE_HOME/rejected"
test ! -e "$3"
test ! -e "$4"
test ! -e "$5"
printf '%s' "$1" > "$XDG_CACHE_HOME/asset"
touch "$1-ready"
while [ ! -f "$2-ready" ]; do sleep 0.05; done
test "$(cat "$XDG_CACHE_HOME/asset")" = "$1"
`, "worker", self, other, overlay.Lower, overlay.Upper, overlay.Work}, work, "", env, nil)
		if err != nil {
			return fmt.Errorf("%s: %w (%s)", self, err, out)
		}
		return nil
	}
	done := make(chan error, 2)
	go func() { done <- run(envs[0], "first", "second") }()
	go func() { done <- run(envs[1], "second", "first") }()
	if err := <-done; err != nil {
		t.Error(err)
		cancel()
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	if data, err := os.ReadFile(asset); err != nil || string(data) != "baseline" {
		t.Fatalf("member or failed check changed the baseline: %q, %v", data, err)
	}
}

func TestProjectHomeOverlayOldBubblewrap(t *testing.T) {
	if err := fsbox.Available(); err != nil {
		t.Skipf("live filesystem isolation unavailable: %v", err)
	}
	t.Setenv("GOCACHE", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	work, cache := t.TempDir(), filepath.Join(t.TempDir(), "go-build")
	sink := &memSink{}
	tk := &team{
		dir: t.TempDir(), cachePath: cache, sink: sink,
		job: protocol.Job{Project: protocol.Project{Name: "overlay-fallback", Checks: [][]string{
			{"/bin/sh", "-ec", `mkdir -p "$XDG_CACHE_HOME"; printf warm > "$XDG_CACHE_HOME/asset"`},
		}}},
	}
	t.Cleanup(tk.releaseCacheLease)
	if err := tk.checks(ctx, work, "review"); err != nil {
		t.Fatal(err)
	}
	old := fsboxToolPath
	t.Cleanup(func() { fsboxToolPath = old })
	fsboxToolPath = filepath.Join(t.TempDir(), "bwrap-old")
	script := `#!/bin/sh
for arg; do
	if [ "$arg" = --overlay-src ]; then
		printf 'unknown option --overlay-src\n/private/overlay-error\n' >&2
		exit 1
	fi
done
exec /usr/bin/bwrap "$@"
`
	if err := os.WriteFile(fsboxToolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	tk.job.Project.Checks = [][]string{{"/bin/sh", "-ec",
		`test ! -e "$XDG_CACHE_HOME/asset"; test ! -e /etc/shadow
mkdir -p "$XDG_CACHE_HOME"; printf fallback > "$XDG_CACHE_HOME/private"; printf x >> launches`}}
	if err := tk.checks(ctx, work, "review"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(work, "launches")); err != nil || string(data) != "x" {
		t.Fatalf("check payload did not run exactly once: %q, %v", data, err)
	}
	const note = "project HOME overlay probe: bubblewrap does not support overlay options"
	found := false
	for _, event := range sink.events {
		if strings.Contains(event.Text, "/private/overlay-error") {
			t.Fatalf("mount diagnostic leaked a path: %s", event.Text)
		}
		found = found || event.Text == note
	}
	if !found {
		t.Fatalf("missing fallback diagnostic %q", note)
	}
}
