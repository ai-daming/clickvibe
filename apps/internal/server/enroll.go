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
	// VerifiedAt (#974) is a display-only cutoff for legacy "true" projects
	// whose real enrollment instant was later verified from operational
	// evidence. It scopes only the project issue list and never activates
	// operational enrollment: claim skipping, Prior tracking and the paused
	// synthesis keep the legacy true-marker behavior while a verified time
	// is present alone.
	VerifiedAt time.Time `json:"verified_enrolled_at"`
}

// The decision ref is a one-way hash. Only explicitly managed historical
// issues need their ID and ordering key to survive a filtered host list.
type priorIssue struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

// enrolledAt is the operational enrollment boundary: it drives claim
// skipping, Prior tracking and the paused synthesis, exactly as before
// #974. Legacy "true" markers keep it zero.
func (lock *projectLock) enrolledAt() time.Time {
	if at := lock.enrollmentTime.Load(); at != nil {
		return *at
	}
	return time.Time{}
}

// displayBoundary (#974) is the list-only cutoff: the verified legacy time
// when one was backfilled, otherwise the operational enrollment time. Zero
// keeps every issue visible (legacy "true" markers, label projects).
func (lock *projectLock) displayBoundary() time.Time {
	if at := lock.verifiedTime.Load(); at != nil {
		return *at
	}
	return lock.enrolledAt()
}

func historical(i p.Issue, at time.Time) bool {
	return !at.IsZero() && !i.CreatedAt.After(at)
}

// Enroll establishes the automatic handover boundary before accepting
// work. Tagged projects without an existing marker keep today's behavior:
// no boundary is created, so every matching-label issue stays admissible.
// A marker a fresh import already wrote (confirmed history exclusion,
// Issue #1028) is loaded for every project, tagged or not.
func (s *Server) Enroll(ctx context.Context) error {
	for _, name := range s.Projects() {
		pr := s.projects[name]
		if err := s.enrollProject(ctx, pr); err != nil {
			return err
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
			// legacy operational behavior (claim skipping, Prior tracking,
			// paused synthesis) keeps running unchanged across restart.
			// #974 display boundary: only a verified time backfilled with
			// explicit evidence scopes the project issue list. Supported
			// backfill syntax: rewrite the whole marker as the JSON object
			// {"verified_enrolled_at":"<RFC3339 UTC>"} — and only when
			// operational evidence (e.g. the batch-pause records from the
			// original enrollment) pins the boundary to an exact instant;
			// never the file's mtime, never the current time. The field is
			// display-only: it never activates operational enrollment.
			// {"enrolled_at":...} stays reserved for the marker Enroll itself
			// writes and does activate operational enrollment. #974 performs
			// no production backfill; unverified projects stay unknown.
			return nil
		}
		var m enrollment
		if json.Unmarshal(data, &m) != nil || (m.At.IsZero() && m.VerifiedAt.IsZero()) {
			return errors.New("invalid project enrollment marker")
		}
		if !m.At.IsZero() {
			at := m.At.UTC()
			lock.enrollmentTime.Store(&at)
			if m.VerifiedAt.IsZero() {
				lock.verifiedTime.Store(&at)
			}
		}
		if !m.VerifiedAt.IsZero() {
			vt := m.VerifiedAt.UTC()
			lock.verifiedTime.Store(&vt)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	// A tagged project without a marker keeps the legacy semantics: no
	// created boundary, so historical matching-label issues stay admissible.
	// Only untagged projects get a boundary recorded here.
	if pr.RequiredLabel != "" {
		return nil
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
	lock.verifiedTime.Store(&at)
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
