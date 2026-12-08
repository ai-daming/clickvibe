package api

import (
	"context"
	"strings"
)

// The cache lives for one list or event batch so later reads see new overrides.
func (s *server) taskDefaultBaseBranch(ctx context.Context, repo string, cache map[string]string) string {
	if ctx.Err() != nil || s.opts.Repo == nil {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(repo))
	if branch, ok := cache[key]; ok {
		return branch
	}
	cfg, _, err := s.opts.Repo(ctx, repo)
	var branch string
	if err == nil {
		branch = cfg.BaseBranch
	}
	if cache != nil {
		cache[key] = branch
	}
	return branch
}
