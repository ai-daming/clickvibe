//go:build linux

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
)

type verifyHomeOverlayKey struct{}

func prepareVerifyProjectHome(ctx context.Context, cache, project, work, scratch string) (context.Context, func(), error) {
	private, err := os.MkdirTemp(filepath.Dir(scratch), "cv-verify-home-")
	if err != nil {
		return ctx, nil, errors.New("project HOME overlay upper: cannot create private directory")
	}
	o, err := gocache.PrepareHomeOverlay(cache, project, filepath.Join(private, "upper"), work, scratch)
	if err != nil {
		_ = os.RemoveAll(private)
		return ctx, nil, err
	}
	closeHome := func() {
		o.Close()
		_ = os.RemoveAll(private)
	}
	lower, upper, overlayWork := o.Paths()
	overlay := &fsbox.Overlay{Lower: lower, Upper: upper, Work: overlayWork, Box: filepath.Join(scratch, "home")}
	if err := fsbox.ProbeOverlay(ctx, "/usr/bin/bwrap", *overlay); err != nil {
		closeHome()
		return ctx, nil, err
	}
	return context.WithValue(ctx, verifyHomeOverlayKey{}, overlay), closeHome, nil
}

func verifySandboxWithHome(ctx context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
	if overlay, ok := ctx.Value(verifyHomeOverlayKey{}).(*fsbox.Overlay); ok {
		return buildVerifySandboxArgv(argv, work, writable, toolPath, readable, overlay)
	}
	return verifySandboxArgv(argv, work, writable, toolPath, readable)
}
