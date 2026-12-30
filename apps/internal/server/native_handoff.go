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
	entries := s.onlineCapabilityEntries()
	var out []string
	for _, e := range entries {
		if e.Platform != "" {
			out = append(out, e.Platform)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Preference only. Don't strand an issue when a runner is busy, disappears,
// or the baseline excludes it. Reapply ordinary platform gates to every claim.
// A capability wait is stricter: only an online Runner whose live capability
// fact is ready (and whose platform matches when explicitly narrowed) may
// claim; unknown/offline/mismatched Runners never satisfy it, and it never
// falls back to a non-matching Runner after a preference window.
func (s *Server) nativeHandoffWindowOver(w *extWait) bool {
	return !s.now().Before(w.Next.Add(2 * time.Minute))
}

func (s *Server) preferNative(ctx context.Context, w *extWait) bool {
	if w == nil || w.Stage != p.WaitStagePlatform {
		return false
	}
	if w.Capability != nil {
		return !s.claimerMeetsCapability(ctx, *w.Capability, w.Platform)
	}
	if w.Platform == "" || s.nativeHandoffWindowOver(w) {
		return false
	}
	current, _ := claimPlatformOf(ctx)
	return current.String() != w.Platform && slices.Contains(s.onlinePlatforms(), w.Platform)
}
