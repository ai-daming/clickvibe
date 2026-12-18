package server

import (
	"context"
	"errors"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// The channels see only the Issue thread. No private draft, work log or
// delivery diagnostic is copied into it.
func (s *Server) Comments(ctx context.Context, project, id string) ([]p.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[project]
	if h == nil || id == "" {
		return nil, errors.New("unknown project or issue")
	}
	if _, err := h.Get(ctx, id); err != nil {
		return nil, err
	}
	return h.Comments(ctx, id)
}

func (s *Server) Comment(ctx context.Context, project, id string, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[project]
	if h == nil || id == "" || (c.Role != "user" && c.Role != "assistant") {
		return errors.New("invalid issue comment")
	}
	if _, err := h.Get(ctx, id); err != nil {
		return err
	}
	return postComment(ctx, h, id, c)
}

func postComment(ctx context.Context, h p.Host, id string, c p.Comment) error {
	if strings.TrimSpace(c.Text) == "" {
		return errors.New("empty issue comment")
	}
	if c.RequestID == "" {
		c.RequestID = token()
	}
	return h.Comment(ctx, id, c)
}

// Only a current Team can write as Lead, and only to its own Issue.
func (s *Server) leadComment(ctx context.Context, key string, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return err
	}
	if c.RequestID == "" || (c.Role != "" && c.Role != "lead") {
		return errors.New("invalid Lead comment")
	}
	msg := p.Comment{Role: "lead", Text: c.Text, RequestID: c.RequestID}
	if err = postComment(ctx, s.hosts[j.Project.Name], j.Issue.ID, msg); err != nil {
		return err
	}
	for _, notify := range s.notify {
		go notify(j.Project.Name, j.Issue.ID, msg)
	}
	return nil
}

// Feishu mirrors a posted Lead message to the original topic. Delivery of a
// notification never controls the claim or causes another Issue write.
func (s *Server) OnLeadComment(notify func(string, string, p.Comment)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notify = append(s.notify, notify)
}

// A returned candidate can also have a check or integration failure for the
// team to handle. It is local execution context, never a public comment.
func teamComments(ctx context.Context, h p.Host, id string, d decision) ([]p.Comment, error) {
	cs, err := h.Comments(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.Hold == "" && d.Detail != "" {
		cs = append(cs, p.Comment{Role: "system", Text: d.Detail})
	}
	return cs, nil
}

func (s *Server) comments(ctx context.Context, key string) ([]p.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return nil, err
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return nil, err
	}
	return teamComments(ctx, s.hosts[j.Project.Name], j.Issue.ID, d)
}

// Old teams still running through a runner upgrade read the same thread.
func (s *Server) feedback(ctx context.Context, key string) (string, error) {
	cs, err := s.comments(ctx, key)
	return p.Transcript(cs), err
}
