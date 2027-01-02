//go:build !linux

package node

import (
	"context"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
)

func prepareVerifyProjectHome(ctx context.Context, cache, project, work, scratch string) (context.Context, func(), error) {
	home, err := gocache.PrepareProjectHome(cache, project, filepath.Join(scratch, "home"), work, scratch)
	if home == nil {
		return ctx, nil, err
	}
	return ctx, home.Close, nil
}
