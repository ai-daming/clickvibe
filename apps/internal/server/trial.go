// Single-trial admission for freshly imported projects (Issue #1028). A
// trial record names the exact one issue a fresh import may take over; the
// canonical runtime eligibility path (claim dispatch) enforces it, so no
// second admission concept is introduced. The record lives in the data
// directory next to the enrollment marker, keyed by the same project
// identity hash; it is cleared when the trial issue closes, restoring the
// project's configured scope.
package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type trialRecord struct {
	IssueID    string    `json:"issue_id"`
	RecordedAt time.Time `json:"recorded_at"`
}

// trialPath keys the record by the project's own identity — the same hash
// the enrollment marker uses — so a project re-registered elsewhere never
// inherits another repository's trial.
func trialPath(root string, pr p.Project) string {
	return filepath.Join(root, "trial-"+hash(pr.Name, pr.Path, pr.Repo))
}

// trialIssueID loads the trial issue ID, "" when none is recorded. The
// loaded value is cached on the project lock like the enrollment time; an
// unreadable existing record is an error, never a silent full scope.
func (s *Server) trialIssueID(pr p.Project) (string, error) {
	lock := s.pl(pr.Name)
	if v := lock.trialID.Load(); v != nil {
		return *v, nil
	}
	data, err := os.ReadFile(trialPath(s.root, pr))
	if os.IsNotExist(err) {
		empty := ""
		lock.trialID.Store(&empty)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var m trialRecord
	if json.Unmarshal(data, &m) != nil || m.IssueID == "" {
		return "", errors.New("invalid project trial record")
	}
	lock.trialID.Store(&m.IssueID)
	return m.IssueID, nil
}

// trialAllows reports whether the claim pool may consider this issue: a
// recorded trial admits exactly the trial issue, no trial admits everything
// the project rules already admit.
func (s *Server) trialAllows(pr p.Project, i p.Issue) (bool, error) {
	id, err := s.trialIssueID(pr)
	if err != nil {
		return false, err
	}
	return id == "" || id == i.ID, nil
}

// settleTrial ends the trial when the trial issue is closed, so the
// project returns to its configured scope without manual cleanup. It
// runs on the eligibility re-checks every later operation performs on the
// fresh host truth; a still-open trial issue keeps the trial active.
func (s *Server) settleTrial(pr p.Project, i p.Issue) {
	id, err := s.trialIssueID(pr)
	if err != nil || id == "" || id != i.ID || !i.Closed {
		return
	}
	lock := s.pl(pr.Name)
	empty := ""
	lock.trialID.Store(&empty)
	_ = os.Remove(trialPath(s.root, pr))
}
