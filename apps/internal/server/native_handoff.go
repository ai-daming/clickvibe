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

// capacityWaitPoll paces the re-checks of a platform handoff queued on the
// target's full Runner load (#1199): the same cadence as the preference
// window and the hosted-CI poll, so a freed slot is taken within one
// re-check and the heartbeat registry stays the only capacity fact source.
// The queue spends no execution slot, starts no Team and counts no failure:
// the persisted wait's retry budget stays untouched while it runs.
const capacityWaitPoll = 2 * time.Minute

// queueCapacityWait keeps a platform handoff queued on the target
// platform's temporary full load (#1199): the persisted wait keeps its
// identity — Kind, Stage, Platform and the handoff Reason the taking-over
// Team receives as NativeCheck — and gains only the capacity marker and a
// fresh re-check schedule. The preference window restarts with the
// schedule: while the re-check is ahead, an online target keeps its
// preference, and only a target that lets the renewed window pass with
// capacity free reaches the #1128 pause.
func (s *Server) queueCapacityWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, w *extWait) error {
	now := s.now().UTC()
	w.CapacityWait = true
	w.Next = now.Add(capacityWaitPoll)
	d.Wait = w
	d.Detail = s.waitDetailFor(w)
	next := w.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")
	s.auditDelivery(pr, i, d, w.Kind, attemptWaiting,
		"平台交接排队等待容量：目标平台 "+w.Platform+" 的在线 Runner 当前全部满载，将于 "+next+" 重新检查。")
	return d.save(ctx, pr, i.ID)
}
