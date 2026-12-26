package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type enrollment struct {
	At time.Time `json:"enrolled_at"`
}

// The decision ref is a one-way hash. Only explicitly managed historical
// issues need their ID and ordering key to survive a filtered host list.
type priorIssue struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

// Display readers can observe the boundary without taking the writer lock.
func (lock *projectLock) enrolledAt() time.Time {
	if at := lock.enrollmentTime.Load(); at != nil {
		return *at
	}
	return time.Time{}
}

func historical(i p.Issue, at time.Time) bool {
	return !at.IsZero() && !i.CreatedAt.After(at)
}

// Enroll establishes the automatic handover boundary before accepting work.
// Tagged projects already have an explicit boundary.
func (s *Server) Enroll(ctx context.Context) error {
	for _, name := range s.Projects() {
		pr := s.projects[name]
		if pr.RequiredLabel == "" {
			if err := s.enrollProject(ctx, pr); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) enrollProject(ctx context.Context, pr p.Project) error {
	lock := s.pl(pr.Name)
	lock.Lock()
	defer lock.Unlock()
	marker := filepath.Join(s.root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	data, err := os.ReadFile(marker)
	if err == nil {
		// Legacy projects used individual paused decisions. Taking another
		// snapshot now would also pause work created since the first enrollment.
		if bytes.Equal(bytes.TrimSpace(data), []byte("true")) {
			// Legacy marker: no time inside, so enrolledAt stays zero and the
			// display boundary (#974) never hides anything for this project.
			// Verified-time backfill procedure: only when operational
			// evidence (e.g. the batch-pause records from the original
			// enrollment) pins the boundary to an exact instant, rewrite this
			// marker as JSON {"enrolled_at":"<RFC3339 UTC>"} — never the
			// file's mtime, never the current time. The next Enroll load then
			// applies the same strict created-after rule to the project;
			// already-settled tasks keep their recorded state. #974 performs
			// no production backfill; unverified projects stay unknown.
			return nil
		}
		var m enrollment
		if json.Unmarshal(data, &m) != nil || m.At.IsZero() {
			return errors.New("invalid project enrollment marker")
		}
		at := m.At.UTC()
		lock.enrollmentTime.Store(&at)
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	records, err := scanDecisions(ctx, pr, "project enrollment")
	if err != nil {
		return err
	}
	h := s.hosts[pr.Name]
	_, paged := h.(p.IssuePager)
	var latest time.Time
	if fast, ok := h.(interface {
		LatestOpen(context.Context) (time.Time, error)
	}); ok && len(records) == 0 {
		latest, err = fast.LatestOpen(ctx)
		if err != nil {
			return err
		}
	} else {
		items, err := h.List(ctx)
		if err != nil {
			return err
		}
		for _, i := range items {
			if i.Closed {
				continue
			}
			if i.CreatedAt.After(latest) {
				latest = i.CreatedAt
			}
			if d, ok := records[decisionRef(i.ID)]; ok && paged && d.Prior == nil && d.Hold != "paused" && d.Hold != "cancelled" {
				d.Prior = &priorIssue{ID: i.ID, CreatedAt: i.CreatedAt}
				if err := d.save(ctx, pr, i.ID); err != nil {
					return err
				}
			}
		}
	}
	at := s.now().UTC()
	if latest.After(at) {
		at = latest.UTC()
	}
	if err := s.atomicWrite(marker, enrollment{At: at}); err != nil {
		return err
	}
	lock.enrollmentTime.Store(&at)
	return nil
}

func priorIDs(records map[string]decision, now time.Time) []string {
	var prior []priorIssue
	for ref, d := range records {
		if d.Prior == nil || ref != decisionRef(d.Prior.ID) || d.Hold == "paused" || d.Hold == "cancelled" || d.Hold == "closed" || waiting(&d, now) {
			continue
		}
		prior = append(prior, *d.Prior)
	}
	slices.SortFunc(prior, func(a, b priorIssue) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	var ids []string
	for _, i := range prior {
		ids = append(ids, i.ID)
	}
	return ids
}
