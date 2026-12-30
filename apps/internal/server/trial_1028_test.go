// Fresh-import single-trial and confirmed-history exclusion at the runtime
// level (Issue #1028): the confirmed trial issue is the exact ID stored in
// the project's published configuration, it alone may predate the
// enrollment boundary, and an enrollment marker written by the import (not
// by Enroll) excludes historical issues for tagged projects while legacy
// tagged projects without a marker keep today's behavior. The confirmed
// scope never widens: not on the trial closing, not on a restart.
package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A configured trial admits exactly the trial issue; another open issue
// that predates the enrollment boundary stays out of the claim pool. The
// trial keeps the tagged project's label rules.
func TestTrialRecordLimitsClaimToExactIssue(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.TrialIssueID = "trial"
	s.projects[pr.Name] = pr
	pr.RequiredLabel = "clickvibe"
	old := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	marker := filepath.Join(s.root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"enrolled_at": "` + old.Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := p.Issue{ID: "other", Title: "not the trial", Body: "goal", CreatedAt: old, Labels: []string{"clickvibe"}}
	trial := p.Issue{ID: "trial", Title: "trial", Body: "goal", CreatedAt: old, Labels: []string{"clickvibe"}}
	f.issues = []p.Issue{other, trial}
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "trial" {
		t.Fatalf("want the trial issue claimed, got %+v, %v", j.Issue, err)
	}
}

// The confirmed scope never widens when the trial issue closes: the trial
// ID stays in the published configuration and the other historical issue
// stays excluded, across a re-read of the configuration (restart).
func TestTrialDoesNotWidenWhenTrialIssueCloses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.TrialIssueID = "trial"
	s.projects[pr.Name] = pr
	old := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	marker := filepath.Join(s.root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"enrolled_at": "` + old.Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.issues = []p.Issue{{ID: "trial", Title: "trial", Body: "goal", Closed: true, CreatedAt: old}, {ID: "other", Title: "next", Body: "goal", CreatedAt: old}}
	// The same configuration is reloaded (restart) and re-enrolled.
	s.projects[pr.Name] = pr
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j, err := s.Claim(t.Context()); err != nil || j.Claim != "" || j.Issue.ID != "" {
		t.Fatalf("closing the trial issue must never widen the scope to the other historical issue, got %+v, %v", j.Issue, err)
	}
	if pr.TrialIssueID != "trial" {
		t.Fatal("the confirmed trial ID must stay in the published configuration")
	}
}

// A second historical issue never joins the pool, before or after the
// trial closes; a fresh (post-boundary) issue is admitted by the normal
// rules.
func TestSecondHistoricalIssueStaysExcluded(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.TrialIssueID = "trial"
	s.projects[pr.Name] = pr
	boundary := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	marker := filepath.Join(s.root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"enrolled_at": "` + boundary.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.issues = []p.Issue{
		{ID: "trial", Title: "trial", Body: "goal", CreatedAt: boundary.Add(-time.Hour)},
		{ID: "second", Title: "second old issue", Body: "goal", CreatedAt: boundary.Add(-time.Hour)},
	}
	if j, err := s.Claim(t.Context()); err != nil || j.Issue.ID != "trial" {
		t.Fatalf("want the trial issue, got %+v, %v", j.Issue, err)
	}
	// Trial closes; the second historical issue stays out.
	f.issues[0].Closed = true
	if j, err := s.Claim(t.Context()); err != nil || j.Claim != "" || j.Issue.ID != "" {
		t.Fatalf("the second historical issue must stay excluded after the trial closed, got %+v, %v", j, err)
	}
	// A fresh issue created after the boundary follows the normal rules.
	f.issues = append(f.issues, p.Issue{ID: "fresh", Title: "fresh", Body: "goal", CreatedAt: boundary.Add(time.Hour)})
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "fresh" {
		t.Fatalf("a fresh issue must stay admissible, got %+v, %v", j.Issue, err)
	}
}

// The listing projection shares the claim rule: only the confirmed trial
// renders claimable despite its pre-enrollment creation time; every other
// historical issue renders the pre-enrollment hold.
func TestTrialDisplayProjectionMatchesClaim(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	pr.TrialIssueID = "trial"
	s.projects[pr.Name] = pr
	old := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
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
	trial := s.displayItemFor(pr.Name, p.Issue{ID: "trial", Title: "trial", Body: "goal", CreatedAt: old}, decision{}, lease{})
	if trial.Status != "available" {
		t.Fatalf("the confirmed trial must render claimable, got status %q", trial.Status)
	}
	other := s.displayItemFor(pr.Name, p.Issue{ID: "other", Title: "other", Body: "goal", CreatedAt: old}, decision{}, lease{})
	if other.Status != "paused" {
		t.Fatalf("a second historical issue must render the pre-enrollment hold, got status %q", other.Status)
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
