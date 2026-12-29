package server

import (
	"context"
	"slices"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Remember only ordinary work polls from live, identified runners. A poll
// never refreshes a heartbeat. No machine name or account leaves the server.
func (s *Server) observePlatform(ctx context.Context) {
	r, _ := ctx.Value(claimRunnerKey{}).(runnerIdentity)
	plat, ok := claimPlatformOf(ctx)
	if r.id == "" {
		return
	}
	s.runnersMu.Lock()
	defer s.runnersMu.Unlock()
	rec, known := s.runners[r.id]
	if !known {
		return
	}
	rec.platform = ""
	if ok {
		rec.platform = plat.String()
	}
	s.runners[r.id] = rec
}

func (s *Server) onlinePlatforms() []string {
	now := s.now()
	s.runnersMu.Lock()
	defer s.runnersMu.Unlock()
	var out []string
	for _, r := range s.runners {
		if r.platform != "" && now.Before(r.lastSeen.Add(runnerOfflineAfter)) {
			out = append(out, r.platform)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Preference only. Don't strand an issue when a runner is busy, disappears,
// or the baseline excludes it. Reapply ordinary platform gates to every claim.
func (s *Server) preferNative(ctx context.Context, w *extWait) bool {
	if w == nil || w.Stage != p.WaitStagePlatform || w.Platform == "" || !s.now().Before(w.Next.Add(2*time.Minute)) {
		return false
	}
	current, _ := claimPlatformOf(ctx)
	return current.String() != w.Platform && slices.Contains(s.onlinePlatforms(), w.Platform)
}
