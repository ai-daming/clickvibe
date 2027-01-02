//go:build linux

package team

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
)

type sandboxHomeOverlayKey struct{}

func (t *team) prepareHomeOverlay(ctx context.Context, home string) (context.Context, *gocache.HomeOverlay, error) {
	if t.cachePath == "" || t.job.Project.Name == "" || home == "" {
		return ctx, nil, nil
	}
	o, err := gocache.PrepareHomeOverlay(t.cachePath, t.job.Project.Name, home, t.repo, t.dir)
	if err != nil {
		if errors.Is(err, gocache.ErrHomeOverlayBusy) {
			return ctx, nil, err
		}
		t.homeCacheNote(ctx, err)
		return ctx, nil, nil
	}
	lower, upper, work := o.Paths()
	overlay := fsbox.Overlay{Lower: lower, Upper: upper, Work: work, Box: "/home/cv-home-probe"}
	if err := fsbox.ProbeOverlay(ctx, fsboxToolPath, overlay); err != nil {
		o.ReleaseLower()
		t.homeCacheNote(ctx, err)
		return ctx, o, nil
	}
	return context.WithValue(ctx, sandboxHomeOverlayKey{}, overlay), o, nil
}

func (t *team) prepareCheckHome(ctx context.Context, home string) (context.Context, func(), func(), error) {
	ctx, overlay, err := t.prepareHomeOverlay(ctx, home)
	if err != nil {
		return ctx, nil, nil, err
	}
	if overlay == nil {
		return ctx, nil, func() {}, nil
	}
	return ctx, func() {
		if err := overlay.Promote(); err != nil {
			t.homeCacheNote(ctx, err)
		}
	}, overlay.Close, nil
}

func (s *toolSession) prepareMemberHome(ctx context.Context, env []string) (context.Context, func(), error) {
	ctx, overlay, err := s.team.prepareHomeOverlay(ctx, taskEnvValue(env, "HOME"))
	if err != nil {
		return ctx, nil, err
	}
	if overlay == nil {
		return ctx, func() {}, nil
	}
	return ctx, overlay.Close, nil
}

func (s *toolSession) prepareExecHome(ctx context.Context, env []string) (context.Context, []string, func(), error) {
	oldHome := taskEnvValue(env, "HOME")
	if s.team.cachePath == "" || s.team.job.Project.Name == "" || oldHome == "" {
		return ctx, env, func() {}, nil
	}
	// cv_exec runs in a second sandbox while the member CLI is still live.
	// Keep a separate persistent upper for this member's shell commands.
	home := filepath.Join(s.team.dir, "exec-home", s.me.id)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return ctx, nil, nil, errors.New("project HOME overlay upper: cannot create private shell directory")
	}
	boxEnv := make([]string, len(env))
	for i, kv := range env {
		boxEnv[i] = rewriteBoxHomeValue(kv, oldHome, home)
	}
	ctx, closeHome, err := s.prepareMemberHome(ctx, boxEnv)
	return ctx, boxEnv, closeHome, err
}

func applySandboxHomeOverlay(ctx context.Context, spec *fsbox.Spec) {
	if ctx == nil {
		return
	}
	overlay, ok := ctx.Value(sandboxHomeOverlayKey{}).(fsbox.Overlay)
	if !ok || !slices.Contains(spec.Writable, overlay.Upper) {
		return
	}
	overlay.Box = overlay.Upper
	spec.Writable = slices.DeleteFunc(spec.Writable, func(path string) bool {
		return containsPath(overlay.Upper, path)
	})
	spec.Aliases = slices.DeleteFunc(spec.Aliases, func(alias fsbox.Alias) bool {
		if alias.Writable && alias.Host == overlay.Upper {
			overlay.Box = alias.Box
			return true
		}
		return false
	})
	spec.Overlay = &overlay
}
