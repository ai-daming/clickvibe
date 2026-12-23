package server

import (
	"context"
	"log"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// OnProgress is optional. With no Feishu connector there are no background
// reads. Each issue delivers serially outside Server locks. While a sink
// is busy, only the newest observation for that issue needs to be sent.
// The final argument permits a first post only after a confirmed start.
func (s *Server) OnProgress(send func(string, string, p.ProgressSummary, bool)) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	s.progressSinks = append(s.progressSinks, send)
	if s.pendingProgress == nil {
		s.pendingProgress = make(map[[2]string]*progressWake)
	}
}

type progressWake struct {
	issue   p.Issue
	started bool
	dirty   bool
}

// Called at committed transitions, sometimes under the lease lock. Only
// enqueue here. In particular, a tick never waits for Git or a connector.
func (s *Server) progressChanged(project string, issue p.Issue, started bool) {
	s.notifyEvents(project, issue.ID)
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	if len(s.progressSinks) == 0 {
		return
	}
	key := [2]string{project, issue.ID}
	if w := s.pendingProgress[key]; w != nil {
		w.issue, w.started, w.dirty = issue, w.started || started, true
		return
	}
	w := &progressWake{issue: issue, started: started}
	s.pendingProgress[key] = w
	go s.sendProgress(key, w)
}

// Read the latest committed decision, never a partially mutated delivery.
// The issue's live admission is read only where the render consults it
// (#793) — an auto-wait or a snapshot outside the claim pool; closed,
// running, starting, queue and held cards are decided by the lease and the
// decision first, so they cost no platform read. At most one reader runs
// per issue. A later notification supersedes an in-flight read but
// preserves the right to post the first card.
func (s *Server) sendProgress(key [2]string, w *progressWake) {
	project, id := key[0], key[1]
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		d, err := readDecision(ctx, s.projects[project], id)
		l, _ := s.activeLease(project, id)
		s.notifyMu.Lock()
		if w.dirty {
			w.dirty = false
			s.notifyMu.Unlock()
			cancel()
			continue
		}
		i, started, sinks := w.issue, w.started || l.Started, s.progressSinks
		s.notifyMu.Unlock()
		if err != nil {
			cancel()
			log.Print("progress: 读取工单决策失败")
		} else {
			// The card's admission reading must track the current labels
			// (#793): the enqueued issue copy may be the claim-time snapshot.
			// The live read runs only where the render consults admission; it
			// uses the live bounded context — a cancelled one would fail every
			// read and silently freeze the stale copy in the card. A failed
			// read renders uncertainty with a bounded redacted diagnostic:
			// neither an automatic continuation promise nor a stale exclusion.
			var unreadable error
			if h := s.hosts[project]; h != nil && admissionRenderReads(s.projects[project], i, d, l) {
				if fresh, gerr := h.Get(ctx, id); gerr == nil {
					i = fresh
				} else {
					unreadable = gerr
				}
			}
			cancel()
			it := s.displayItem(project, i, d, l)
			if unreadable != nil {
				log.Print("progress: 领取资格暂时无法确认，按未知准入渲染：" + p.Diagnostic(unreadable.Error()))
				// No promise either way: any schedule the stale copy derived is
				// dropped, and a stale exclusion degrades to plain uncertainty.
				it.Status = "blocked"
				it.WaitKind, it.WaitNext = "", nil
				it.Detail = waitUnreadableLine(unreadable)
			}
			// The milestone stream reads outside every Server lock: this is
			// the async progress goroutine, never the heartbeat path. A
			// failed read degrades to no milestones and leaves the rest of
			// the card intact.
			if it.Progress != nil {
				ectx, ecancel := context.WithTimeout(context.Background(), 5*time.Second)
				es, err := s.Logs(ectx, project, id)
				ecancel()
				if err == nil {
					it.Progress.Milestones = milestoneProgress(es, time.Now())
				}
			}
			for _, send := range sinks {
				send(project, id, *it.Progress, started)
			}
		}
		s.notifyMu.Lock()
		if !w.dirty {
			delete(s.pendingProgress, key)
			s.notifyMu.Unlock()
			cancel()
			return
		}
		w.dirty = false
		s.notifyMu.Unlock()
		cancel()
	}
}

// admissionRenderReads reports whether this item's render consults the
// issue's current admission (#793). The lease state leads: closed, running,
// starting and queue-verification cards are decided before admission is
// ever reached, as is a hold — reading the platform for them would cost a
// read that cannot change the card. For the remaining cards only the two
// admission-dependent branches remain: the persisted auto-wait (excluded,
// recovered or plain) and the claimable fallback.
func admissionRenderReads(pr p.Project, i p.Issue, d decision, l lease) bool {
	if i.Closed || l.Started || l.Job.Claim != "" || l.Job.Queue != nil || d.Hold != "" {
		return false
	}
	return autoWaiting(&d) || !admits(pr, i)
}

// Deferred around delivery paths that can change a decision without a
// running team (approval, queue recovery, backoff and manual actions).
func (s *Server) progressOnSave(project string, i p.Issue, d *decision, before string) {
	if d.revision != before {
		s.progressChanged(project, i, false)
	}
}
