package server

import (
	"context"
	"os"
	"path/filepath"
)

// Enroll takes one snapshot before any user can create a new issue. Tagged
// projects already have an explicit handover boundary. Existing decisions,
// including stopped and pending deliveries, always take precedence.
func (s *Server) Enroll(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range s.Projects() {
		pr := s.projects[name]
		if pr.RequiredLabel != "" {
			continue
		}
		marker := filepath.Join(s.root, "enrolled-"+hash(name, pr.Path, pr.Repo))
		if _, err := os.Stat(marker); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		items, err := s.hosts[name].List(ctx)
		if err != nil {
			return err
		}
		for _, i := range items {
			if i.Closed {
				continue
			}
			d, err := readDecision(ctx, pr, i.ID)
			if err != nil {
				return err
			}
			if d.revision != "" {
				continue
			}
			d.Hold = "paused"
			d.Detail = "接入前已存在的工单，确认交办后可恢复执行。"
			if err := d.save(ctx, pr, i.ID); err != nil {
				return err
			}
		}
		if err := atomicWrite(marker, true); err != nil {
			return err
		}
	}
	return nil
}
