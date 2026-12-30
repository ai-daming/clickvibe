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

// decisionSinks are the committed-decision-event subscribers (#958): the
// connector's delivery settlement registers one and keys its pass on the
// exact (project, issue). progressChanged is every committed transition's
// single wake point — release paths, progressOnSave around decision
// saves, comment books and claim snapshots — so a cancel that releases
// without an active lease (no issue message) still wakes the settlement.

// OnDecisionEvent registers a subscriber for committed decision
// transitions, keyed by exact project and issue name. The sink is invoked
// asynchronously and must never block; a slow sink can never delay a
// decision save, a tick or a release. Delivery settlement is the intended
// consumer; repeated events are harmless — the pass is idempotent.
func (s *Server) OnDecisionEvent(fn func(project, issue string)) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	if s.decisionSinks == nil {
		s.decisionSinks = make([]func(string, string), 0, 1)
	}
	s.decisionSinks = append(s.decisionSinks, fn)
}

// Called at committed transitions, sometimes under the lease lock. Only
// enqueue here. In particular, a tick never waits for Git or a connector.
func (s *Server) progressChanged(project string, issue p.Issue, started bool) {
	s.notifyEvents(project, issue.ID)
	s.notifyMu.Lock()
	for _, fn := range s.decisionSinks {
		s.decisionPending++
		s.notifyBackgroundChanged()
		go func(fn func(string, string)) {
			defer func() {
				s.notifyMu.Lock()
				s.decisionPending--
				s.notifyMu.Unlock()
				s.notifyBackgroundChanged()
			}()
			fn(project, issue.ID)
		}(fn)
	}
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
	s.notifyBackgroundChanged()
	go s.sendProgress(key, w)
}

// Read the latest committed decision, never the platform or a partially
// mutated delivery. At most one reader runs per issue. A later notification
// supersedes an in-flight read but preserves the right to post the first card.
func (s *Server) sendProgress(key [2]string, w *progressWake) {
	project, id := key[0], key[1]
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		d, err := readDecision(ctx, s.projects[project], id)
		cancel()
		l, _ := s.activeLease(project, id)
		s.notifyMu.Lock()
		if w.dirty {
			w.dirty = false
			s.notifyMu.Unlock()
			continue
		}
		i, started, sinks := w.issue, w.started || l.Started, s.progressSinks
		s.notifyMu.Unlock()
		if err != nil {
			log.Print("progress: 读取工单决策失败")
		} else {
			it := s.displayItem(project, i, d, l)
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
			s.notifyBackgroundChanged()
			return
		}
		w.dirty = false
		s.notifyMu.Unlock()
	}
}

// Deferred around delivery paths that can change a decision without a
// running team (approval, queue recovery, backoff and manual actions).
func (s *Server) progressOnSave(project string, i p.Issue, d *decision, before string) {
	if d.revision != before {
		s.progressChanged(project, i, false)
	}
}
