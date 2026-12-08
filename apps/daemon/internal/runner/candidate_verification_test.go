package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

func TestCandidateVerificationProvenanceAndReruns(t *testing.T) {
	engine, task, _, _, dir := newReviewerFixture(t)
	ctx := t.Context()
	gitT(t, dir, "init", "-b", "dev")
	for _, path := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, dir, "add", "--all")
	gitT(t, dir, "commit", "-qm", "fixture")
	candidate := verification.Candidate{Commit: gitT(t, dir, "rev-parse", "HEAD"), IssueDigest: strings.Repeat("a", 64)}
	check := merge.CheckEvidence{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS"}
	ci := merge.PullRequest{HeadSHA: candidate.Commit, State: "open", SameRepositoryHead: true, Checks: []merge.CheckEvidence{check}}
	record := func(request, identifier, command string, result verification.Result, scope string, source verification.Source) {
		t.Helper()
		ev := verification.Evidence{Identifier: identifier, Command: command, Result: result, Source: source}
		if source == verification.SourceCI {
			ev.Binding = verification.Binding{ObservedCommit: candidate.Commit, IssueDigest: candidate.IssueDigest}
		} else {
			ev.Scopes = []string{scope}
			var err error
			ev.Binding, err = verification.Capture(ctx, dir, candidate.IssueDigest, ev.Scopes)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := engine.Store.AddVerification(ctx, task.ID, request, ev); err != nil {
			t.Fatal(err)
		}
	}
	record("worker-build", "build", "make build", verification.ResultPass, "one", verification.SourceWorker)
	record("stored-ci", "build", "", verification.ResultPass, "", verification.SourceCI)
	record("first-pass", "smoke", "make smoke", verification.ResultPass, "one", verification.SourceWorker)
	record("second-pass", "smoke", "make smoke", verification.ResultPass, "two", verification.SourceWorker)
	record("worker-rerun", "smoke", "make smoke", verification.ResultFail, "one", verification.SourceWorker)
	record("wrong-command", "smoke", "make smoke --dry-run", verification.ResultPass, "one", verification.SourceWorker)
	record("human-evidence", "manual", "make manual", verification.ResultPass, "one", verification.SourceHuman)
	requirements := []review.Requirement{
		{Kind: review.NamedCI, Name: "build"},
		{Kind: review.Manual, Name: "build", Command: "make other"},
		{Kind: review.Manual, Name: "smoke", Command: "make smoke"},
		{Kind: review.Manual, Name: "manual", Command: "make manual"},
	}
	report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, &ci)
	want := []verification.Status{verification.ValidCI, verification.Missing, verification.Stale, verification.ValidLocal, verification.Missing}
	var got []verification.Status
	for _, item := range report.Items {
		got = append(got, item.Status)
	}
	if !slices.Equal(got, want) || !slices.Equal(report.Items[2].Scope, []string{"one"}) ||
		!slices.Equal(report.Items[3].Scope, []string{"two"}) {
		t.Fatalf("verification observations = %+v, want %v", report.Items, want)
	}

	for _, tc := range []struct {
		name   string
		change func(*merge.PullRequest)
		want   verification.Status
	}{
		{"wrong candidate", func(pr *merge.PullRequest) { pr.HeadSHA = strings.Repeat("a", 40) }, verification.Stale},
		{"unknown repository", func(pr *merge.PullRequest) { pr.SameRepositoryHead = false }, verification.Missing},
		{"conflicting check", func(pr *merge.PullRequest) {
			pr.Checks = append(pr.Checks, merge.CheckEvidence{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE"})
		}, verification.Stale},
		{"green rollup only", func(pr *merge.PullRequest) { pr.Checks, pr.ChecksGreen = nil, true }, verification.Missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := ci
			tc.change(&snapshot)
			report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements[:1], &snapshot)
			if item := report.Items[0]; item.Status != tc.want || item.Source != verification.SourceCI ||
				!strings.HasPrefix(item.Cause, "verification CI:") {
				t.Fatalf("CI status = %+v, want %s", item, tc.want)
			}
		})
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	report = engine.observeCandidateVerification(cancelled, task.ID, dir, candidate, requirements[1:], nil)
	if item := report.Items[0]; item.Status != verification.Missing || !strings.Contains(item.Cause, "list verification records: context canceled") {
		t.Fatalf("cancelled ledger read = %+v", item)
	}
}
