package main

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// validateProject is the entry's thin wrapper around the shared Server
// project validation (apps/internal/servercfg): the rules live in one
// place, shared with the bootstrap first-import registration.
func validateProject(ctx context.Context, pr p.Project) error {
	return servercfg.ValidateProject(ctx, pr)
}
