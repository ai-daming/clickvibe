package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Immutable archive entries are also the receipt for repeated submissions.
// Ordered filenames preserve ingestion order; event IDs are scoped to claims.
func entries[T any](dir string) ([]T, error) {
	rows := []T{}
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range files {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		var row T
		if err = json.Unmarshal(b, &row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}
func record(dir, id string, v any) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), hash(id)))
	return atomicWrite(path, v)
}
func (s *Server) logdir(name, id string) string {
	return filepath.Join(s.root, "events", hash(name, id))
}

type origin struct {
	Project, Issue string
	Profiles       map[string]p.Profile
}

func profile(profiles map[string]p.Profile, role, agent string) *p.Profile {
	if v, ok := profiles[agent]; role == "worker" && ok && v.ID != "" {
		return &v
	}
	return nil
}

func (s *Server) Log(ctx context.Context, key string, event p.Event) error {
	if err := s.archiveEvent(key, event); err != nil {
		return err
	}
	if event.Agent == "team" && event.Role == "system" && event.Kind == "start" {
		return s.started(key)
	}
	if event.Agent == "lead" && event.Role == "lead" && event.Kind == "answered" && event.To != "" {
		s.setQuestion(key, event.To, "")
	}
	return nil
}
func (s *Server) archiveEvent(key string, event p.Event) error {
	b, e := os.ReadFile(filepath.Join(s.root, "origins", hash(key)))
	if os.IsNotExist(e) {
		return ErrStale
	}
	if e != nil {
		return e
	}
	var target origin
	if e = json.Unmarshal(b, &target); e != nil {
		return e
	}
	if _, ok := s.projects[target.Project]; !ok {
		return ErrStale
	}
	if event.ID == "" || event.Kind == "" {
		return errors.New("missing event identifier or kind")
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	dir := s.logdir(target.Project, target.Issue)
	id := hash(key, event.ID)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	path := filepath.Join(dir, id+".json")
	if b, e := os.ReadFile(path); e == nil {
		var old p.Event
		if e = json.Unmarshal(b, &old); e != nil {
			return e
		}
		if old.Text != event.Text || old.Kind != event.Kind || old.To != event.To || old.Agent != event.Agent || old.Role != event.Role {
			return errors.New("event ID conflict")
		}
		return nil
	} else if !os.IsNotExist(e) {
		return e
	}
	if event.Time == "" {
		event.Time = s.now().UTC().Format(time.RFC3339Nano)
	}
	event.Profile = profile(target.Profiles, event.Role, event.Agent)
	event.Project, event.Issue = target.Project, target.Issue
	event.ID = id
	return atomicWrite(path, event)
}
func (s *Server) Logs(ctx context.Context, name, id string) ([]p.Event, error) {
	if _, ok := s.projects[name]; name != "" && !ok {
		return nil, errors.New("unknown project")
	}
	es := []p.Event{}
	if name != "" && id != "" {
		rows, err := entries[p.Event](s.logdir(name, id))
		if err != nil {
			return nil, err
		}
		es = rows
	} else {
		dirs, err := os.ReadDir(filepath.Join(s.root, "events"))
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			if !dir.IsDir() {
				continue
			}
			rows, err := entries[p.Event](filepath.Join(s.root, "events", dir.Name()))
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				if _, visible := s.projects[r.Project]; visible && (name == "" || name == r.Project) && (id == "" || id == r.Issue) {
					es = append(es, r)
				}
			}
		}
	}
	sort.SliceStable(es, func(a, b int) bool {
		x, _ := time.Parse(time.RFC3339Nano, es[a].Time)
		y, _ := time.Parse(time.RFC3339Nano, es[b].Time)
		return x.Before(y)
	})
	return es, nil
}

// Keep the human instruction even if its subsequent external effect fails.
func (s *Server) audit(a p.Action) error {
	e := p.Event{ID: token(), Project: a.Project, Issue: a.Issue, Role: "human", Agent: "operator", Kind: a.Action, Time: s.now().UTC().Format(time.RFC3339Nano), Text: a.Text}
	if a.Action == "approve" {
		e.Text = a.Head
	}
	return record(s.logdir(a.Project, a.Issue), e.ID, e)
}
func (s *Server) Posts(ctx context.Context, q string) ([]p.Post, error) {
	all, e := entries[p.Post](filepath.Join(s.root, "board"))
	if e != nil {
		return nil, e
	}
	results := []p.Post{}
	for i := len(all) - 1; i >= 0; i-- {
		v := all[i]
		if _, ok := s.projects[v.Project]; ok && strings.Contains(strings.ToLower(v.Text), strings.ToLower(q)) {
			results = append(results, v)
		}
	}
	return results, nil
}
func (s *Server) Board(ctx context.Context, key string, r p.BoardRequest) ([]p.Post, error) {
	j, e := s.current(key, false)
	if e != nil {
		return nil, e
	}
	if !s.board || !j.Board {
		return nil, errors.New("board disabled")
	}
	if r.Agent == "" || (r.Role != "lead" && r.Role != "worker" && r.Role != "reviewer") {
		return nil, errors.New("unknown board member")
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	if r.Op == "read" {
		return s.Posts(ctx, r.Query)
	}
	if r.Op != "post" || r.ID == "" || strings.TrimSpace(r.Text) == "" || len(r.Text) > 65536 || len(r.Quotes) > 20 {
		return nil, errors.New("invalid board post")
	}
	r.ID = hash(key, r.Agent, r.ID)
	ps, e := s.Posts(ctx, "")
	if e != nil {
		return nil, e
	}
	visible := map[string]bool{}
	for _, prev := range ps {
		if prev.ID == r.ID {
			if r.Text != prev.Text || r.Role != prev.Role || strings.Join(r.Quotes, ",") != strings.Join(prev.Quotes, ",") {
				return nil, errors.New("post ID conflict")
			}
			return []p.Post{prev}, nil
		}
		visible[prev.ID] = true
	}
	for _, id := range r.Quotes {
		if !visible[id] {
			return nil, errors.New("quoted post unavailable")
		}
	}
	v := p.Post{BoardRequest: r, Profile: profile(j.Project.WorkerProfiles, r.Role, r.Agent), Time: s.now().UTC().Format(time.RFC3339Nano), Project: j.Project.Name, Issue: j.Issue.ID}
	if err := record(filepath.Join(s.root, "board"), r.ID, v); err != nil {
		return nil, err
	}
	return []p.Post{v}, nil
}
