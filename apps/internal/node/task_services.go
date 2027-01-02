package node

import (
	"context"
	"path/filepath"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/taskservices"
)

func serviceStateDir(runtimeDir string) string {
	return filepath.Join(runtimeDir, "task-services")
}

func serviceCapabilityLoop(ctx context.Context, c *Client) {
	tick := time.NewTicker(heartbeatInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		state := p.CapabilityReady
		if taskservices.Probe(ctx) != nil {
			state = p.CapabilityUnavailable
		}
		prev := c.serviceProbe.Swap(&state)
		if prev == nil || *prev != state {
			select {
			case c.beatNow <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
