// Fresh-import single-trial and confirmed-history exclusion at the runtime
// level (Issue #1028): the trial record admits exactly the recorded issue
// until it closes, and an enrollment marker written by the import (not by
// Enroll) excludes historical issues for tagged projects while legacy
// tagged projects without a marker keep today's behavior.
package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func writeTrialRecord(t *testing.T, root string, pr p.Project, id string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"issue_id": "` + id + `", "recorded_at": "` + time.Now().UTC().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(trialPath(root, pr), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A recorded trial admits exactly the trial issue; another open issue of
// the same project stays out of the claim pool.
func TestTrialRecordLimitsClaimToExactIssue(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	other := p.Issue{ID: "other", Title: "not the trial", Body: "goal"}
	trial := p.Issue{ID: "trial", Title: "trial", Body: "goal"}
	f.issues = []p.Issue{other, trial}
	writeTrialRecord(t, root, pr, "trial")
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "trial" {
		t.Fatalf("want the trial issue claimed, got %+v, %v", j.Issue, err)
	}
}

// The trial ends when the trial issue closes: the record is removed and
// the project's own rules apply again.
func TestTrialEndsWhenTrialIssueCloses(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{{ID: "trial", Title: "trial", Body: "goal", Closed: true}, {ID: "other", Title: "next", Body: "goal"}}
	writeTrialRecord(t, root, pr, "trial")
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "other" {
		t.Fatalf("want the next issue claimed after the trial closed, got %+v, %v", j.Issue, err)
	}
	if _, err := os.Stat(trialPath(root, pr)); !os.IsNotExist(err) {
		t.Fatal("the closed trial issue must clear the trial record", err)
	}
}

// An unreadable trial record fails the claim transiently; it never widens
// the scope silently.
func TestCorruptTrialRecordFailsClaim(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{{ID: "1", Title: "work", Body: "goal"}}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trialPath(root, pr), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if j, err := s.Claim(t.Context()); err == nil || j.Claim != "" {
		t.Fatalf("a corrupt trial record must fail the claim, got %+v, %v", j, err)
	}
}

// A tagged project without a marker keeps the legacy behavior: Enroll
// records no boundary and historical matching-label issues stay admissible.
func TestTaggedProjectWithoutMarkerKeepsLegacyAdmission(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	pr.RequiredLabel = "clickvibe"
	s.projects[pr.Name] = pr
	old := time.Now().UTC().Add(-24 * time.Hour)
	f.issues = []p.Issue{{ID: "hist", Title: "historical", Body: "goal", Labels: []string{"clickvibe"}, CreatedAt: old}}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))); !os.IsNotExist(err) {
		t.Fatal("Enroll must not create a boundary for a tagged project", err)
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "hist" {
		t.Fatalf("legacy tagged projects keep admitting historical matching-label issues, got %+v, %v", j.Issue, err)
	}
}

// The import-written marker activates the confirmed history exclusion for
// a tagged project: historical matching-label issues are skipped while
// fresh ones stay admissible.
func TestImportMarkerExcludesHistoryForTaggedProject(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	pr.RequiredLabel = "clickvibe"
	s.projects[pr.Name] = pr
	old := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	fresh := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	f.issues = []p.Issue{
		{ID: "hist", Title: "historical", Body: "goal", Labels: []string{"clickvibe"}, CreatedAt: old},
		{ID: "fresh", Title: "fresh", Body: "goal", Labels: []string{"clickvibe"}, CreatedAt: fresh},
	}
	marker := filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"enrolled_at": "` + old.Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "fresh" {
		t.Fatalf("the confirmed history exclusion must skip the historical issue, got %+v, %v", j.Issue, err)
	}
}
