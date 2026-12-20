package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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

// sameTeamEvent compares the fields the Team authors, including the
// structured collaboration facts (session marker, delegation round, member
// identity, commits, candidate, linked review round). The Server fills ID,
// Time and Profile itself, so a replay is judged on exactly what the Team
// sent: an event ID resent with a differing fact is a conflict, never a
// silent replacement.
func sameTeamEvent(a, b p.Event) bool {
	if a.Agent != b.Agent || a.Role != b.Role || a.Kind != b.Kind ||
		a.To != b.To || a.Text != b.Text ||
		a.Session != b.Session || a.Delegation != b.Delegation ||
		a.ReviewRound != b.ReviewRound || a.Candidate != b.Candidate {
		return false
	}
	if !slices.Equal(a.Commits, b.Commits) {
		return false
	}
	if (a.Member == nil) != (b.Member == nil) {
		return false
	}
	return a.Member == nil || *a.Member == *b.Member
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
	// A non-empty session marker must be this claim's own: the marker is
	// what ties one run's events together, so a foreign or stale one would
	// cross-link two runs' members in the display. Older runners record no
	// marker at all; their events stay unattributed history, never refused.
	if event.Session != "" && event.Session != p.RunSession(key) {
		return errors.New("event session does not match this claim")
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
		if !sameTeamEvent(old, event) {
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
	if err := atomicWrite(path, event); err != nil {
		return err
	}
	// Replays returned above. Only a newly durable event changes the view.
	s.notifyEvents(target.Project, target.Issue)
	return nil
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
	switch a.Action {
	case "approve":
		e.Text = a.Head
	case "adopt_body", "reject_body":
		e.Text = a.Digest // the proposal version the decision was bound to
	}
	return record(s.logdir(a.Project, a.Issue), e.ID, e)
}
