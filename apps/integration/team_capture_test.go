package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const leadPromptFiles = "lead/lead-in-*"

// captureTeamFiles snapshots fake CLI evidence after the Team returns and
// before the one-shot Runner can reclaim the claim directory. Read the
// snapshot after Serve returns.
func captureTeamFiles(t *testing.T, run node.RunTeam, patterns ...string) (node.RunTeam, map[string][]string) {
	t.Helper()
	captured := make(map[string][]string)
	return func(ctx context.Context, job p.Job, models p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
		result, runErr := run(ctx, job, models, dir, sink, opts...)
		for _, pattern := range patterns {
			matches, err := filepath.Glob(filepath.Join(dir, "tmp", pattern))
			if err != nil {
				t.Errorf("glob Team fixture files %q: %v", pattern, err)
				continue
			}
			for _, path := range matches {
				body, err := os.ReadFile(path)
				if err != nil {
					t.Errorf("read Team fixture file %q: %v", path, err)
					continue
				}
				captured[pattern] = append(captured[pattern], string(body))
			}
		}
		return result, runErr
	}, captured
}
