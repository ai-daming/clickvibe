// Trial issue resolution for the first-repository import (Issue #1028).
// The single-trial answer names one exact existing issue; the import
// verifies it live through the backend's own read paths before anything is
// confirmed or recorded, and the runtime's canonical claim eligibility
// enforces it afterwards (internal/server/trial.go).
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// resolveTrialIssue verifies the customer-named trial issue against the
// actual backend: it must exist, be open and be admitted by the previewed
// project rules (exclusion labels, adoption label). The verified hosting
// tool resolves GitHub issues; a local project resolves through its own
// host read path. Nothing is written.
func resolveTrialIssue(ctx context.Context, gitDir, ghDir, dataDir string, cand importCandidate, base, label, input string) (protocol.Issue, *StepResult) {
	input = strings.TrimSpace(input)
	if input == "" {
		return protocol.Issue{}, &StepResult{Status: StatusMissing,
			Detail:       "no trial issue was named",
			RecoveryHint: "create the trial issue in the repository, then re-run this entry and give its number, URL or issue ID"}
	}
	pr := protocol.Project{Name: cand.name, Kind: cand.kind, Path: cand.entry.checkout, Repo: cand.repo, Base: base}
	var issue protocol.Issue
	var err error
	if cand.kind == "github" {
		issue, err = ghIssue(ctx, ghDir, cand.repo, input)
	} else {
		h, e := host.Open(pr, filepath.Join(dataDir, "hosts", cand.name))
		if e != nil {
			err = e
		} else {
			issue, e = h.Get(ctx, input)
			if e != nil {
				err = e
			}
		}
	}
	if err != nil {
		return protocol.Issue{}, &StepResult{Status: StatusFailed,
			Detail:       "the trial issue could not be read from the repository: " + err.Error(),
			RecoveryHint: "check the issue number or URL, then re-run this entry"}
	}
	if issue.Closed {
		return protocol.Issue{}, &StepResult{Status: StatusFailed,
			Detail:       "issue " + issue.ID + " is already closed and cannot be the trial issue",
			RecoveryHint: "name an open issue, then re-run this entry"}
	}
	if trialExclusionLabel(issue) != "" {
		return protocol.Issue{}, &StepResult{Status: StatusFailed,
			Detail:       "issue " + issue.ID + " carries an exclusion label and cannot be the trial issue",
			RecoveryHint: "remove the exclusion label or name another issue, then re-run this entry"}
	}
	if label != "" && !hasAdoptionLabel(label, issue) {
		return protocol.Issue{}, &StepResult{Status: StatusFailed,
			Detail:       "issue " + issue.ID + " does not carry the adoption label " + label,
			RecoveryHint: "label the issue with " + label + " or name another issue, then re-run this entry"}
	}
	return issue, nil
}

// trialExclusionLabel names the first label that keeps an issue out of the
// claim pool, matching the Server's own claim exclusion list.
func trialExclusionLabel(i protocol.Issue) string {
	for _, v := range i.Labels {
		switch strings.ToLower(v) {
		case "clickvibe:ignore", "clickvibe:ignored", "draft", "question", "wontfix":
			return v
		}
	}
	return ""
}

func hasAdoptionLabel(label string, i protocol.Issue) bool {
	for _, v := range i.Labels {
		if strings.EqualFold(v, label) {
			return true
		}
	}
	return false
}

// ghIssue reads one GitHub issue through the verified gh read path; the
// locator may be the plain number or an issue URL.
func ghIssue(ctx context.Context, ghDir, repo, input string) (protocol.Issue, error) {
	number := input
	if i := strings.LastIndex(input, "/"); i >= 0 {
		number = strings.TrimPrefix(input[i+1:], "#")
	}
	number = strings.TrimPrefix(number, "#")
	if number == "" || !isPlainNumber(number) {
		return protocol.Issue{}, errors.New("expected an issue number or issue URL")
	}
	raw, err := accessCommand(ctx, ghDir, "gh", "api", "repos/"+repo+"/issues/"+number)
	if err != nil {
		return protocol.Issue{}, err
	}
	var doc struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Title  string `json:"title"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if e := json.Unmarshal([]byte(raw), &doc); e != nil || doc.Number == 0 {
		return protocol.Issue{}, fmt.Errorf("unreadable issue reply: %v", e)
	}
	issue := protocol.Issue{ID: fmt.Sprint(doc.Number), Title: doc.Title, Closed: !strings.EqualFold(doc.State, "open")}
	for _, l := range doc.Labels {
		issue.Labels = append(issue.Labels, l.Name)
	}
	return issue, nil
}

func isPlainNumber(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
