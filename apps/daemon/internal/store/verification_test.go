package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

func seedVerificationTask(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO tasks (id,issue_key,repo,issue_number,title,state,created_at,updated_at)
		VALUES (?, ?, 'org/repo', 1, 'task', 'running', 1, 1)`, id, id+"-issue"); err != nil {
		t.Fatal(err)
	}
}

func verificationFixture(source verification.Source) verification.Evidence {
	evidence := verification.Evidence{Source: source, Identifier: "smoke", Result: verification.ResultPass,
		ArtifactIndex: "artifacts/index.json",
		Binding:       verification.Binding{ObservedCommit: strings.Repeat("a", 40), IssueDigest: strings.Repeat("b", 64)}}
	if source != verification.SourceCI {
		evidence.Command = "./smoke"
		evidence.Scopes = []string{"lib", "Makefile"}
		evidence.Binding.Objects = []verification.ScopeObject{
			{Path: "lib", OID: strings.Repeat("c", 40), Mode: "040000"},
			{Path: "Makefile", OID: strings.Repeat("d", 40), Mode: "100644"},
		}
	}
	return evidence
}

func TestVerificationLedgerConcurrentReplayAndOrder(t *testing.T) {
	db := openTestStore(t, 100)
	ctx := t.Context()
	seedVerificationTask(t, db, "task1")
	seedVerificationTask(t, db, "task2")
	const count = 24
	type submission struct {
		record VerificationRecord
		replay bool
		err    error
	}
	start := make(chan struct{})
	reports := make(chan submission, count)
	var writers sync.WaitGroup
	for i := range count {
		writers.Go(func() {
			attempt := verificationFixture(verification.SourceWorker)
			attempt.Binding.ObservedCommit = fmt.Sprintf("%040x", i+1)
			<-start
			record, replay, err := db.AddVerification(ctx, "task1", "worker:shared", attempt)
			reports <- submission{record, replay, err}
		})
	}
	close(start)
	writers.Wait()
	close(reports)
	var original VerificationRecord
	var replays []VerificationRecord
	for result := range reports {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.replay {
			replays = append(replays, result.record)
			continue
		}
		if original.ID != 0 {
			t.Fatal("more than one insertion for the same identity")
		}
		original = result.record
	}
	if original.ID == 0 {
		t.Fatal("no insertion for the shared identity")
	}
	for _, replay := range replays {
		if !reflect.DeepEqual(replay, original) {
			t.Fatalf("concurrent replay returned a different record: %+v", replay)
		}
	}
	rows, err := db.ListVerification(ctx, "task1")
	if err != nil || !reflect.DeepEqual(rows, []VerificationRecord{original}) {
		t.Fatalf("shared identity ledger = %+v, %v", rows, err)
	}
	retry := verificationFixture(verification.SourceWorker)
	retry.Scopes = []string{"Makefile", "lib"}
	retry.Binding = verification.Binding{}
	got, replay, err := db.AddVerification(ctx, "task1", "worker:shared", retry)
	if err != nil || !replay || !reflect.DeepEqual(got, original) {
		t.Fatalf("retry = %+v, %v, %v", got, replay, err)
	}
	retry.Result = verification.ResultFail
	if _, _, err := db.AddVerification(ctx, "task1", "worker:shared", retry); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed request returned %v", err)
	}

	for _, source := range []verification.Source{verification.SourceCI, verification.SourceReviewer, verification.SourceHuman} {
		if _, replay, err := db.AddVerification(ctx, "task1", "worker:shared", verificationFixture(source)); err != nil || replay {
			t.Fatalf("separate source %s: replay=%v, err=%v", source, replay, err)
		}
	}
	if _, replay, err := db.AddVerification(ctx, "task2", "worker:shared", verificationFixture(verification.SourceWorker)); err != nil || replay {
		t.Fatalf("other task: replay=%v, err=%v", replay, err)
	}

	// Concurrent, distinct failures also persist. They cannot update older rows.
	for i := range count {
		writers.Go(func() {
			evidence := verificationFixture(verification.SourceWorker)
			evidence.Result = verification.ResultFail
			_, replay, err := db.AddVerification(ctx, "task1", fmt.Sprintf("failure:%d", i), evidence)
			if err != nil || replay {
				t.Errorf("distinct request %d: replay=%v, err=%v", i, replay, err)
			}
		})
	}
	writers.Wait()
	rows, err = db.ListVerification(ctx, "task1")
	if err != nil || len(rows) != 4+count {
		t.Fatalf("task1 ledger count = %d, %v", len(rows), err)
	}
	for i, row := range rows {
		if row.TaskID != "task1" || (i > 0 && row.ID <= rows[i-1].ID) {
			t.Fatalf("task1 row %d: %+v", i, row)
		}
		if i >= 4 && row.Evidence.Result != verification.ResultFail {
			t.Fatalf("failure lost from row %d", row.ID)
		}
	}
}

func TestVerificationLedgerMigratesExistingTasksAndManualReviews(t *testing.T) {
	for _, version := range []int{17, 19} {
		t.Run(fmt.Sprintf("dev-v%d", version), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "state.sqlite")
			s, err := Open(path, 25)
			if err != nil {
				t.Fatal(err)
			}
			seedVerificationTask(t, s, "historical")
			binding := ReviewBinding{PRNumber: 38, CandidateSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("c", 40),
				BaseBranch: "dev", IssueDigest: strings.Repeat("b", 64)}
			human := HumanReview{ReviewBinding: binding, Accepted: true, Verdict: "pass",
				Evidence: []review.ManualEvidence{{Name: "smoke", CandidateSHA: binding.CandidateSHA,
					Command: "./smoke", Result: "pass", EvidenceURL: "https://example.invalid/report"}}}
			raw, err := json.Marshal(human)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO attentions
				(task_id,kind,revision,prompt_text,status,resolved_by_channel,response_text,created_at)
				VALUES ('historical',?,1,'review','resolved',?,?,1)`, AttentionReviewTakeover, ReviewTakeoverChannel, string(raw)); err != nil {
				t.Fatal(err)
			}
			// Recreate a released dev layout and preserve the records it supports.
			if _, err := s.db.Exec(`DROP TABLE verification_records;
				ALTER TABLE task_actors DROP COLUMN verification_issue_digest`); err != nil {
				t.Fatal(err)
			}
			var external *ExternalMerge
			var snapshot *ReviewerVerification
			if version == 17 {
				if _, err := s.db.Exec(`ALTER TABLE tasks DROP COLUMN external_merge_json;
					ALTER TABLE tasks DROP COLUMN reviewer_verification_json; PRAGMA user_version = 17`); err != nil {
					t.Fatal(err)
				}
			} else {
				external = &ExternalMerge{Source: "external", CandidateSHA: binding.CandidateSHA, MergeCommitSHA: strings.Repeat("d", 40)}
				snapshot = &ReviewerVerification{ReviewVerification: ReviewVerification{ReviewBinding: binding}, PRDigest: strings.Repeat("e", 64)}
				if _, err := s.UpdateTask(ctx, "historical", Running, func(task *Task) error {
					task.ExternalMerge = external
					task.ReviewerVerification = snapshot
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec("PRAGMA user_version = 19"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(path, 25)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var migratedVersion int
			if err := s.db.QueryRow("PRAGMA user_version").Scan(&migratedVersion); err != nil || migratedVersion != schemaVersion {
				t.Fatalf("migrated version = %d, error %v", migratedVersion, err)
			}
			task, err := s.Task(ctx, "historical")
			if err != nil || !reflect.DeepEqual(task.ExternalMerge, external) || !reflect.DeepEqual(task.ReviewerVerification, snapshot) {
				t.Fatalf("historical merge and Reviewer state = %+v / %+v, error %v", task.ExternalMerge, task.ReviewerVerification, err)
			}
			var digestColumn bool
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('task_actors')
				WHERE name='verification_issue_digest')`).Scan(&digestColumn); err != nil || !digestColumn {
				t.Fatalf("migrated worker digest column missing: %v", err)
			}
			rows, err := s.ListVerification(ctx, "historical")
			if err != nil || len(rows) != 0 {
				t.Fatalf("historical ledger = %+v, %v", rows, err)
			}
			if got := verification.EvaluateCI(verification.Candidate{Commit: binding.CandidateSHA, IssueDigest: binding.IssueDigest}, nil); got.Status != verification.Missing {
				t.Fatalf("historical CI status = %+v", got)
			}
			got, err := s.LatestHumanReview(ctx, "historical")
			if err != nil || !reflect.DeepEqual(got, &human) {
				t.Fatalf("historical human review = %+v, %v", got, err)
			}
			if _, _, err := s.AddVerification(ctx, "historical", "ci-first", verificationFixture(verification.SourceCI)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestVerificationLedgerFailureDiagnostics(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	seedVerificationTask(t, db, "task")
	e := verificationFixture(verification.SourceWorker)
	check := func(err error, phase, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), phase) || !strings.Contains(err.Error(), want) ||
			len(err.Error()) > 240 || strings.ContainsAny(err.Error(), "\r\n") ||
			strings.Contains(err.Error(), "ghp_secret") || strings.Contains(err.Error(), "/tmp/secret") {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	}
	invalid := e
	invalid.Command = "https://user:ghp_secret@example.invalid\n/tmp/secret"
	_, _, err := db.AddVerification(ctx, "task", "valid", invalid)
	check(err, "add verification record", "invalid identifier, command or artifact index")
	_, _, err = db.AddVerification(ctx, "task", "ghp_secret\n/tmp/secret", e)
	check(err, "add verification record", "invalid request identifier")
	_, _, err = db.AddVerification(ctx, "/tmp/secret", "valid", e)
	check(err, "add verification record", "task does not exist")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing task: %v", err)
	}
	if _, _, err := db.AddVerification(ctx, "task", "ghp_secret", e); err != nil {
		t.Fatal(err)
	}
	conflict := e
	conflict.Identifier = "different"
	_, _, err = db.AddVerification(ctx, "task", "ghp_secret", conflict)
	check(err, "add verification record", "request payload differs")

	canceled, cancel := context.WithCancelCause(ctx)
	cancel(errors.New("ghp_secret"))
	_, _, err = db.AddVerification(canceled, "task", "cancel", e)
	check(err, "add verification record", "context canceled")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled submit: %v", err)
	}

	if _, err := db.db.Exec(`CREATE TRIGGER verification_test_failure BEFORE INSERT ON verification_records
		BEGIN SELECT RAISE(ABORT, 'https://user:ghp_secret@example.invalid/tmp/secret'); END`); err != nil {
		t.Fatal(err)
	}
	_, _, err = db.AddVerification(ctx, "task", "db-fails", e)
	check(err, "add verification record", "SQLite error code")
	rows, err := db.ListVerification(ctx, "task")
	if err != nil || len(rows) != 1 || rows[0].RequestID != "ghp_secret" {
		t.Fatalf("invalid submissions affected the ledger: %d rows, %v", len(rows), err)
	}

	if _, err := db.db.Exec(`UPDATE verification_records SET evidence_json='ghp_secret /tmp/secret'`); err != nil {
		t.Fatal(err)
	}
	_, err = db.ListVerification(ctx, "task")
	check(err, "list verification records", "persisted evidence is invalid")
	_, _, err = db.AddVerification(ctx, "task", "ghp_secret", e)
	check(err, "add verification record", "persisted evidence is invalid")
}
