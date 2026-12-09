package runner

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

func TestCandidateCILedgerObservationPersistence(t *testing.T) {
	engine, task, repo, _, dir := newReviewerFixture(t)
	ctx := t.Context()
	body := "## Verification\n- CI: build"
	bindContractGate(t, engine, body)
	candidate := verification.Candidate{Commit: reviewCandidateHEAD, IssueDigest: issueReviewDigest(body)}
	requirements := review.Requirements(body)
	pr := engine.GitHub.(*contractGateGitHub).pr
	pr.SameRepositoryHead = true
	success := merge.CheckEvidence{Name: "build", Context: "runner-a", Status: "COMPLETED", Conclusion: "SUCCESS"}
	other := success
	other.Context = "runner-b"
	failed := success
	failed.Conclusion = "FAILURE"

	observe := func(t *testing.T, checks []merge.CheckEvidence, want verification.Status) candidateVerificationItem {
		t.Helper()
		snapshot := pr
		snapshot.Checks = checks
		report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, &snapshot)
		if len(report.Items) != 1 || report.Items[0].Status != want ||
			report.Items[0].Source != verification.SourceCI || report.Items[0].Identifier != "build" {
			t.Fatalf("CI observation = %+v, want %s", report.Items, want)
		}
		return report.Items[0]
	}
	checkLedger := func(t *testing.T, ids ...int64) {
		t.Helper()
		rows, err := engine.Store.ListVerification(ctx, task.ID)
		if err != nil || len(rows) != len(ids) {
			t.Fatalf("ledger = %+v, %v, want %d rows", rows, err, len(ids))
		}
		for i, row := range rows {
			ev := row.Evidence
			want := verification.ResultPass
			if i == 1 {
				want = verification.ResultFail
			}
			if ids[i] == 0 || row.ID != ids[i] || row.TaskID != task.ID || ev.Source != verification.SourceCI ||
				ev.Identifier != "build" || ev.Result != want || ev.Command != "" || len(ev.Scopes) != 0 ||
				ev.Binding.ObservedCommit != candidate.Commit || ev.Binding.IssueDigest != candidate.IssueDigest ||
				ev.Binding.Dirty || len(ev.Binding.Objects) != 0 {
				t.Fatalf("unexpected CI record: %+v", row)
			}
		}
	}

	green := []merge.CheckEvidence{success, other}
	pass := observe(t, green, verification.ValidCI)
	checkLedger(t, pass.RecordID)
	if pass.TestedHEAD != candidate.Commit {
		t.Fatalf("green observation HEAD = %q", pass.TestedHEAD)
	}
	t.Run("concurrent replay", func(t *testing.T) {
		for _, checks := range [][]merge.CheckEvidence{green, {other, success, {Name: "unrelated"}}} {
			t.Run("observation", func(t *testing.T) {
				t.Parallel()
				if item := observe(t, checks, verification.ValidCI); item.RecordID != pass.RecordID {
					t.Fatalf("replayed a different record: %+v", item)
				}
			})
		}
	})
	checkLedger(t, pass.RecordID)

	red := []merge.CheckEvidence{failed, other}
	fail := observe(t, red, verification.Stale)
	for _, tc := range []struct {
		checks []merge.CheckEvidence
		want   verification.Status
	}{
		{nil, verification.Missing},
		{[]merge.CheckEvidence{{Name: "build", Status: "IN_PROGRESS"}}, verification.Stale},
	} {
		if item := observe(t, tc.checks, tc.want); item.RecordID != 0 {
			t.Fatalf("unavailable result reused a ledger row: %+v", item)
		}
	}
	checkLedger(t, pass.RecordID, fail.RecordID)

	const privateToken = "ghp_SyntheticLedgerTrigger"
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER reject_candidate_ci_ledger BEFORE INSERT ON verification_records
			WHEN NEW.source='ci'
			BEGIN SELECT RAISE(ABORT, 'fixture refused https://user:` + privateToken + `@example.invalid/tmp/secret'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A different current observation must attempt a write, rather than
	// replay the pass already in the ledger for this candidate.
	fresh := success
	fresh.Context = "replacement"
	refused := observe(t, []merge.CheckEvidence{fresh}, verification.Missing)
	if refused.RecordID != 0 || !strings.Contains(refused.Cause, "verification CI ledger: add verification record: SQLite error") ||
		strings.Contains(refused.Cause, privateToken) || strings.Contains(refused.Cause, "/tmp/secret") ||
		strings.ContainsAny(refused.Cause, "\r\n") || utf8.RuneCountInString(refused.Cause) > 512 {
		t.Fatalf("refused CI write diagnostic: %+v", refused)
	}

	task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(t *store.Task) error {
		t.ReviewedSHA, t.ReviewedBaseSHA, t.ReviewedIssueDigest = candidate.Commit, pr.BaseSHA, candidate.IssueDigest
		t.ReviewReport = approveVerdictText()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	pr.Checks = []merge.CheckEvidence{fresh}
	if ok, err := engine.validateLandingReview(ctx, &task, repo, &pr, "", false); err != nil || !ok {
		t.Fatalf("green landing gate after ledger write failure = %v, %v", ok, err)
	}
	for _, checks := range [][]merge.CheckEvidence{red, nil} {
		pr.Checks = slices.Clone(checks)
		ok, err := engine.validateLandingReview(ctx, &task, repo, &pr, "", true)
		if ok || err == nil || !strings.Contains(err.Error(), "verification is incomplete") {
			t.Fatalf("landing gate for current checks %v with a historical pass = %v, %v", checks, ok, err)
		}
	}
	stored, err := engine.Store.Task(ctx, task.ID)
	if err != nil || stored.Revision != task.Revision || stored.ReviewedSHA != candidate.Commit {
		t.Fatalf("queue replay changed the reviewed task: %+v, %v", stored, err)
	}
	checkLedger(t, pass.RecordID, fail.RecordID)
}
