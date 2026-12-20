package server

import (
	"context"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Enroll takes one snapshot before any user can create a new issue. Tagged
// projects already have an explicit handover boundary. Existing decisions,
// including stopped and pending deliveries, always take precedence. Each
// project is enrolled under its own lock, so one slow project never blocks
// another.
func (s *Server) Enroll(ctx context.Context) error {
	for _, name := range s.Projects() {
		pr := s.projects[name]
		if pr.RequiredLabel != "" {
			continue
		}
		if err := s.enrollProject(ctx, pr); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) enrollProject(ctx context.Context, pr p.Project) error {
	unlock := s.pl(pr.Name)
	unlock.Lock()
	defer unlock.Unlock()
	marker := filepath.Join(s.root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	if _, err := os.Stat(marker); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	items, err := s.hosts[pr.Name].List(ctx)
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
	return s.atomicWrite(marker, true)
}
