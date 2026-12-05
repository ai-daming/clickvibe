package service

import (
	"context"
	"log"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
)

const (
	agentTempRetention = 7 * 24 * time.Hour
	// Match Go's five-day trim limit plus the maximum one-hour lag in
	// its last-use mtime updates.
	goCacheRetention = 5*24*time.Hour + time.Hour
)

func (m Maintenance) sweepAgentStorage(ctx context.Context, now time.Time) {
	if m.Worktrees == nil {
		return
	}
	m.Worktrees.SweepAgentStorage(ctx, now.Add(-agentTempRetention), now.Add(-goCacheRetention),
		m.issueTempInactive, func(err error) {
			log.Printf("maintain managed agent storage: %v", err)
		})
}

func (m Maintenance) issueTempInactive(ctx context.Context, repo string, issue int) (bool, error) {
	owners, err := m.Repos.Store.AgentTempOwners(ctx, repo, issue)
	if err != nil {
		return false, err
	}
	for _, owner := range owners {
		if owner.Pending || recovery.ProcessMayBeLive(ctx, owner.PID, owner.ProcessStartTime) {
			return false, nil
		}
	}
	return ctx.Err() == nil, ctx.Err()
}
