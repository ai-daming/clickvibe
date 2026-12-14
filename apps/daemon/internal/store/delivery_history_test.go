package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// seedMergedPartialDeliveryTask reuses the discovery fixture and drives one
// task to the merged partial-delivery shape the continue transition starts
// from: the round's PR fields, review bookkeeping and the human's agreement
// are all in place, and a closed Lead actor row keeps the round's session.
func seedMergedPartialDeliveryTask(t *testing.T, s *Store) (context.Context, Task) {
	t.Helper()
	ctx, seeded := seedPartialDeliveryTask(t, s)
	merged, err := s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.State = Merged
		task.Branch = "clickvibe/issue-1"
		task.PRNumber = 17
		task.PRURL = "https://github.com/example/project/pull/17"
		task.PRBody = "🤖 ClickVibe — merged, awaiting acceptance\n\n剩余验收事项\n- [ ] 真实机构验收"
		task.ReviewedSHA = "abc123"
		task.ReviewedBaseSHA = "def456"
		task.ReviewedIssueDigest = "digest-1"
		task.ReviewReport = "review passed"
		task.ApprovedSHA = "abc123"
		task.ReviewRounds = 3
		task.BaseDriftRounds = 1
		task.ConsecutiveDesignTrips = 2
		task.Steering = []string{"keep the flow"}
		task.ReplyText = "earlier reply"
		task.ReconcileReason = "stale pause"
		task.ReconcileAction = "resume"
		task.PendingEffect = "push:abc123"
		task.LeadSessionID = "lead-session-1"
		task.SetupComplete = true
		task.ResumeState = "merging"
		task.ExternalMerge = &ExternalMerge{Source: ExternalMergeSource, MergeCommitSHA: "aaa111"}
		task.ReviewerVerification = &ReviewerVerification{PRDigest: "pr-digest"}
		task.PartialDelivery = &TaskPartialDelivery{
			TurnID: 7, Deferred: []string{"真实机构验收", "build"}, Remaining: "- [ ] 真实机构验收",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The merge save forces a zero CI-repair streak on the terminal row; the
	// transition must still clear the column explicitly, so seed a live
	// streak through the raw row as the scheduler would leave behind when a
	// reviewer repair round preceded the merge.
	if _, err := s.db.Exec(`UPDATE tasks SET ci_repair_rounds=2 WHERE id=?`, merged.ID); err != nil {
		t.Fatal(err)
	}
	merged.CIRepairRounds = 2
	// worktree_cleaned and effective_base_branch sit outside the task
	// snapshot; both are reset by the transition's direct row update.
	if _, err := s.db.Exec(`UPDATE tasks SET worktree_cleaned=1, effective_base_branch='main' WHERE id=?`, merged.ID); err != nil {
		t.Fatal(err)
	}
	return ctx, merged
}

// seedClosedLeadActor creates the Lead actor row and one settled turn the
// way merge leaves them: a closed session-carrying actor with turn history.
func seedClosedLeadActor(t *testing.T, s *Store, taskID string) {
	t.Helper()
	ctx := context.Background()
	lead := Actor{
		ID: LeadActorID(taskID), TaskID: taskID, Role: "lead", Label: "lead",
		Backend: "pi", Model: "default", SessionDir: "sessions/" + taskID,
		WorktreePath: "worktrees/" + taskID, BaseSHA: "base123",
	}
	if err := s.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		turn := ActorTurn{TaskID: taskID, ActorID: lead.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		turn.Status, turn.Summary = TurnDone, "round one done"
		actor := lead
		actor.SessionID = "lead-session-1"
		actor.LastAction, actor.LastSummary = "lead_done", "round one done"
		if err := tx.FinishActorTurn(&turn, actor); err != nil {
			return err
		}
		closed := actor
		closed.State = ActorClosed
		return tx.SaveActor(&closed)
	}); err != nil {
		t.Fatal(err)
	}
}

func mergedPartialFixture(t *testing.T) (context.Context, *Store, Task) {
	t.Helper()
	s, err := Open(t.TempDir()+"/daemon.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx, task := seedMergedPartialDeliveryTask(t, s)
	seedClosedLeadActor(t, s, task.ID)
	return ctx, s, task
}

// The continue transition resets every round-scoped field to a fresh queued
// task, keeps every permanent field, appends the finished round to the
// history and resets the Lead actor, all in one revision-bumped save that
// emits the ordinary task.updated event.
func TestContinuePartialDeliveryRoundResetsRoundFields(t *testing.T) {
	ctx, s, merged := mergedPartialFixture(t)
	before, err := s.Task(ctx, merged.ID)
	if err != nil {
		t.Fatal(err)
	}
	var worktreeCleaned int
	if err := s.db.QueryRow(`SELECT worktree_cleaned FROM tasks WHERE id=?`, before.ID).Scan(&worktreeCleaned); err != nil || worktreeCleaned != 1 {
		t.Fatalf("fixture worktree_cleaned = %d (%v), want 1", worktreeCleaned, err)
	}
	mergedAt := before.UpdatedAt

	continued, err := s.ContinuePartialDeliveryRound(ctx, before.ID)
	if err != nil {
		t.Fatalf("continue: %v", err)
	}

	t.Run("history appended", func(t *testing.T) {
		want := []TaskDeliveryRound{{
			Round:     1,
			PRNumber:  17,
			PRURL:     "https://github.com/example/project/pull/17",
			Remaining: "- [ ] 真实机构验收",
			Deferred:  []string{"真实机构验收", "build"},
			MergedAt:  mergedAt,
		}}
		if !reflect.DeepEqual(continued.DeliveryHistory, want) {
			t.Fatalf("history = %+v, want %+v", continued.DeliveryHistory, want)
		}
	})

	t.Run("round-scoped fields reset", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			got  any
			want any
		}{
			{"state", continued.State, Queued},
			{"branch", continued.Branch, ""},
			{"pr_number", continued.PRNumber, 0},
			{"pr_url", continued.PRURL, ""},
			{"pr_body", continued.PRBody, ""},
			{"reviewed_sha", continued.ReviewedSHA, ""},
			{"reviewed_base_sha", continued.ReviewedBaseSHA, ""},
			{"reviewed_issue_digest", continued.ReviewedIssueDigest, ""},
			{"review_report", continued.ReviewReport, ""},
			{"approved_sha", continued.ApprovedSHA, ""},
			{"review_rounds", continued.ReviewRounds, 0},
			{"base_drift_rounds", continued.BaseDriftRounds, 0},
			{"ci_repair_rounds", continued.CIRepairRounds, 0},
			{"consecutive_design_trips", continued.ConsecutiveDesignTrips, 0},
			{"steering", continued.Steering, []string{}},
			{"reply_text", continued.ReplyText, ""},
			{"reconcile_reason", continued.ReconcileReason, ""},
			{"reconcile_action", continued.ReconcileAction, ""},
			{"pending_effect", continued.PendingEffect, ""},
			{"lead_session_id", continued.LeadSessionID, ""},
			{"setup_complete", continued.SetupComplete, false},
			{"resume_state", continued.ResumeState, ""},
			{"effective_base_branch", continued.EffectiveBaseBranch, ""},
			{"wait_due", continued.WaitDue, time.Time{}},
		} {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Errorf("%s = %#v, want %#v", tc.name, tc.got, tc.want)
			}
		}
		// The round's records are gone, not merely typed nils in a snapshot.
		for name, record := range map[string]any{
			"external_merge":        continued.ExternalMerge,
			"reviewer_verification": continued.ReviewerVerification,
			"partial_delivery":      continued.PartialDelivery,
			"external_wait":         continued.ExternalWait,
			"wait_episode":          continued.WaitEpisode,
		} {
			if !reflect.ValueOf(record).IsNil() {
				t.Errorf("%s = %#v, want nil", name, record)
			}
		}
		if got := continued.UpdatedAt; !got.After(mergedAt) {
			t.Errorf("updated_at = %v, want later than the merged save %v", got, mergedAt)
		}
		if got := continued.Revision; got != before.Revision+1 {
			t.Errorf("revision = %d, want %d", got, before.Revision+1)
		}
		if got := continued.ExecutionGeneration; got != before.ExecutionGeneration+1 {
			t.Errorf("execution generation = %d, want %d: a task that leaves merged starts a new generation", got, before.ExecutionGeneration+1)
		}
	})

	t.Run("permanent fields kept", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			got  any
			want any
		}{
			{"id", continued.ID, before.ID},
			{"issue_key", continued.IssueKey, before.IssueKey},
			{"repo", continued.Repo, before.Repo},
			{"issue_number", continued.IssueNumber, before.IssueNumber},
			{"title", continued.Title, before.Title},
			{"created_at", continued.CreatedAt, before.CreatedAt},
			{"depends_on", continued.DependsOn, before.DependsOn},
			{"base_branch", continued.BaseBranch, before.BaseBranch},
			{"base_branch_error", continued.BaseBranchError, before.BaseBranchError},
		} {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Errorf("%s = %#v, want %#v", tc.name, tc.got, tc.want)
			}
		}
		var flags struct{ cleaned, effective string }
		if err := s.db.QueryRow(`SELECT worktree_cleaned, effective_base_branch FROM tasks WHERE id=?`, before.ID).
			Scan(&flags.cleaned, &flags.effective); err != nil || flags.cleaned != "0" || flags.effective != "" {
			t.Fatalf("worktree_cleaned=%q effective_base_branch=%q (%v), want cleared", flags.cleaned, flags.effective, err)
		}
	})

	t.Run("lead actor reset", func(t *testing.T) {
		actor, err := s.Actor(ctx, before.ID, LeadActorID(before.ID))
		if err != nil {
			t.Fatal(err)
		}
		if actor.State != ActorIdle || actor.Backend != "" || actor.Model != "" ||
			actor.SessionID != "" || actor.SessionDir != "" || actor.WorktreePath != "" ||
			actor.BaseSHA != "" || actor.LastAction != "" || actor.LastSummary != "" ||
			actor.PID != 0 || actor.ProcessStartTime != "" || !actor.ClosedAt.IsZero() ||
			len(actor.ChangedFiles) != 0 || len(actor.TargetFiles) != 0 {
			t.Fatalf("continued Lead actor = %+v, want a fresh idle row", actor)
		}
		turns, err := s.ActorTurns(ctx, before.ID, actor.ID)
		if err != nil || len(turns) != 1 {
			t.Fatalf("lead turn history = %d turns (%v), want the finished round's turn kept", len(turns), err)
		}
	})

	t.Run("task.updated event carries the fresh round", func(t *testing.T) {
		events, _, _, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		var last []byte
		for _, event := range events {
			if event.Type == "task.updated" && event.TaskID == before.ID {
				last = event.Payload
			}
		}
		var payload struct {
			State           string               `json:"state"`
			Revision        int64                `json:"revision"`
			PRNumber        int                  `json:"pr_number"`
			PartialDelivery *TaskPartialDelivery `json:"partial_delivery"`
			DeliveryHistory []TaskDeliveryRound  `json:"delivery_history"`
		}
		if len(last) == 0 || json.Unmarshal(last, &payload) != nil {
			t.Fatalf("task.updated payload %s", last)
		}
		if payload.State != Queued || payload.Revision != continued.Revision || payload.PRNumber != 0 ||
			payload.PartialDelivery != nil || len(payload.DeliveryHistory) != 1 || payload.DeliveryHistory[0].Round != 1 {
			t.Fatalf("event lost the fresh round shape: %s", last)
		}
	})

	t.Run("continued round runs the ordinary path again", func(t *testing.T) {
		// The fresh queued row saves through the ordinary path with its new
		// revision, and a second partial round joins the history with the
		// next round number.
		roundTwo, err := s.UpdateTask(ctx, before.ID, Queued, func(task *Task) error {
			task.State, task.PRNumber, task.PRURL = Merged, 23, "https://github.com/example/project/pull/23"
			task.PartialDelivery = &TaskPartialDelivery{TurnID: 9, Remaining: "- [ ] build"}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		second, err := s.ContinuePartialDeliveryRound(ctx, before.ID)
		if err != nil {
			t.Fatalf("second continue: %v", err)
		}
		if len(second.DeliveryHistory) != 2 || second.DeliveryHistory[1].Round != 2 ||
			second.DeliveryHistory[1].PRNumber != 23 || second.DeliveryHistory[1].Remaining != "- [ ] build" ||
			!second.DeliveryHistory[1].MergedAt.Equal(roundTwo.UpdatedAt) {
			t.Fatalf("second round entry = %+v, merged at %v", second.DeliveryHistory, roundTwo.UpdatedAt)
		}
		if second.DeliveryHistory[0].PRNumber != 17 {
			t.Fatalf("first round entry rewritten: %+v", second.DeliveryHistory[0])
		}
	})
}

// Continue refuses everything that is not a merged partial delivery, and a
// merged task without an agreement stays exactly as it was.
func TestContinuePartialDeliveryRoundRefusesIneligibleTasks(t *testing.T) {
	ctx, s, merged := mergedPartialFixture(t)
	if err := s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(merged.ID)
		if err != nil {
			return err
		}
		task.PartialDelivery = nil
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Task(ctx, merged.ID)
	if err != nil {
		t.Fatal(err)
	}

	// The wanted message is written out, not rendered by the function under
	// test: the merged case must say why, not just name the phase.
	refuse := func(t *testing.T, task Task, want string) {
		t.Helper()
		_, err := s.ContinuePartialDeliveryRound(ctx, task.ID)
		var unavailable *ContinueUnavailableError
		if !errors.As(err, &unavailable) || unavailable.WithoutPRIdentity {
			t.Fatalf("continue = %v, want a phase refusal", err)
		}
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("refusal %v must stay a conflict", err)
		}
		if err.Error() != want {
			t.Fatalf("refusal message = %q, want %q", err.Error(), want)
		}
		after, readErr := s.Task(ctx, task.ID)
		if readErr != nil || after.Revision != task.Revision {
			t.Fatalf("refused task changed: %+v (%v)", after, readErr)
		}
	}

	t.Run("merged without a record", func(t *testing.T) {
		refuse(t, before, "Only a merged partial delivery can start another round; this task merged without a partial-delivery record.")
	})

	for i, state := range []string{WaitingDeps, Queued, Running, NeedsInput, Reviewing, ReadyToMerge, Merging, Reconcile, Cancelled} {
		other := seedPartialDeliveryTaskAt(t, s, 10+i)
		if _, err := s.UpdateTask(ctx, other.ID, Queued, func(task *Task) error {
			task.State = state
			if state == Queued {
				task.PartialDelivery = &TaskPartialDelivery{TurnID: 3, Remaining: "- [ ] x"}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		task, err := s.Task(ctx, other.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(state, func(t *testing.T) {
			refuse(t, task, "Only a merged partial delivery can start another round; this task is "+state+".")
		})
	}
	t.Run("missing task", func(t *testing.T) {
		if _, err := s.ContinuePartialDeliveryRound(ctx, "t-missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing task = %v, want ErrNotFound", err)
		}
	})
}

// seedPartialDeliveryTaskAt commits another ordinary queued task in the
// fixture repo so refusal cases never share a row with the merged fixture.
func seedPartialDeliveryTaskAt(t *testing.T, s *Store, number int) Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Add(time.Duration(number) * time.Second)
	if err := s.CommitDiscovery(ctx, "org/partial", now, []Task{{
		Repo: "org/partial", IssueKey: "org/partial#" + itoa(number), IssueNumber: number,
		State: Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := s.Tasks(ctx, Filter{Repo: "org/partial"})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("seeded issue #%d not found", number)
	return Task{}
}

// The delivery history is one task column: a task without rounds keeps the
// old wire shape, a continued task's history round-trips through the
// revision-CAS save, and the round number always follows the history length.
func TestTaskDeliveryHistoryRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir()+"/daemon.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, seeded := seedPartialDeliveryTask(t, s)
	if seeded.DeliveryHistory != nil {
		t.Fatalf("a new task carries delivery history: %+v", seeded.DeliveryHistory)
	}
	encoded, err := json.Marshal(seeded)
	if err != nil || strings.Contains(string(encoded), "delivery_history") {
		t.Fatalf("an ordinary task advertises the field: %s (%v)", encoded, err)
	}

	mergedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(seeded.ID)
		if err != nil {
			return err
		}
		task.State, task.PRNumber, task.PRURL = Merged, 5, "https://github.com/example/project/pull/5"
		task.UpdatedAt = mergedAt
		task.DeliveryHistory = append(task.DeliveryHistory, TaskDeliveryRound{
			Round: 1, PRNumber: 5, PRURL: "https://github.com/example/project/pull/5",
			Remaining: "- [ ] 真实机构验收", Deferred: []string{"build"}, MergedAt: mergedAt,
		})
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
	read, err := s.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []TaskDeliveryRound{{
		Round: 1, PRNumber: 5, PRURL: "https://github.com/example/project/pull/5",
		Remaining: "- [ ] 真实机构验收", Deferred: []string{"build"}, MergedAt: mergedAt,
	}}
	if !reflect.DeepEqual(read.DeliveryHistory, want) {
		t.Fatalf("read history = %+v, want %+v", read.DeliveryHistory, want)
	}
	encoded, err = json.Marshal(read)
	wantJSON := `"delivery_history":[{"round":1,"pr_number":5,"pr_url":"https://github.com/example/project/pull/5","remaining":"- [ ] 真实机构验收","deferred":["build"],"merged_at":"2026-01-02T03:04:05Z"}]`
	if err != nil || !strings.Contains(string(encoded), wantJSON) {
		t.Fatalf("task JSON lacks %s: %s (%v)", wantJSON, encoded, err)
	}

	// The empty list is never persisted as a non-empty value: clearing the
	// history returns the task to the ordinary wire shape.
	if err := s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(seeded.ID)
		if err != nil {
			return err
		}
		task.DeliveryHistory = nil
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
	var column string
	if err := s.db.QueryRow(`SELECT delivery_history_json FROM tasks WHERE id=?`, seeded.ID).Scan(&column); err != nil || column != "" {
		t.Fatalf("cleared history column = %q (%v), want empty", column, err)
	}
}

// A database from schema 35 has no delivery-history column: the migration
// adds it without touching a row, and a database that already carries the
// column keeps the rows it holds.
func TestMigrateV36AddsDeliveryHistoryColumn(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dropColumn   bool
		keepExisting bool
	}{
		{"released v35 layout", true, false},
		{"mixed layout keeps its rows", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/daemon.sqlite"
			s, err := Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			ctx, seeded := seedPartialDeliveryTask(t, s)
			record := &TaskPartialDelivery{TurnID: 3, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收"}
			if _, err = s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
				task.State, task.PRNumber, task.PartialDelivery = Merged, 17, record
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var existing []TaskDeliveryRound
			if tc.keepExisting {
				existing = []TaskDeliveryRound{{
					Round: 1, PRNumber: 9, PRURL: "https://github.com/example/project/pull/9",
					Remaining: "- [ ] 早期轮次", MergedAt: time.Date(2025, 12, 31, 8, 0, 0, 0, time.UTC),
				}}
				if err := s.Change(ctx, func(tx *Tx) error {
					task, err := tx.Task(seeded.ID)
					if err != nil {
						return err
					}
					task.DeliveryHistory = existing
					return tx.SaveTask(&task)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.dropColumn {
				if _, err = s.db.Exec(`ALTER TABLE tasks DROP COLUMN delivery_history_json; PRAGMA user_version = 35`); err != nil {
					t.Fatal(err)
				}
			} else if _, err = s.db.Exec("PRAGMA user_version = 35"); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}

			s, err = Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var version int
			if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
				t.Fatalf("migrated version = %d, want %d (%v)", version, schemaVersion, err)
			}
			var column bool
			if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('tasks')
				WHERE name='delivery_history_json')`).Scan(&column); err != nil || !column {
				t.Fatalf("migrated column missing: %v", err)
			}
			task, err := s.Task(ctx, seeded.ID)
			if err != nil || task.State != Merged || task.PRNumber != 17 || !reflect.DeepEqual(task.PartialDelivery, record) {
				t.Fatalf("migration changed the task row: %+v (%v)", task, err)
			}
			if !reflect.DeepEqual(task.DeliveryHistory, existing) {
				t.Fatalf("migrated history = %+v, want %+v", task.DeliveryHistory, existing)
			}
			// The migrated row saves again through the ordinary path.
			if _, err = s.UpdateTask(ctx, seeded.ID, Merged, func(task *Task) error {
				task.DeliveryHistory = append(task.DeliveryHistory, TaskDeliveryRound{
					Round: len(task.DeliveryHistory) + 1, PRNumber: 23,
					Remaining: "- [ ] 其余", Deferred: []string{},
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if task, err = s.Task(ctx, seeded.ID); err != nil || len(task.DeliveryHistory) != len(existing)+1 {
				t.Fatalf("history not writable after the migration: %+v (%v)", task.DeliveryHistory, err)
			}
		})
	}
}

// The console client pins the wire shape of every history round and drops a
// whole delivery_history array over one drift. Marshal a task with two
// finished rounds — one with deferred evidence and remaining work, one with
// neither — and pin the exact JSON keys present and absent per round.
func TestTaskDeliveryHistoryWireShape(t *testing.T) {
	s, err := Open(t.TempDir()+"/daemon.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, seeded := seedPartialDeliveryTask(t, s)
	mergedAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(seeded.ID)
		if err != nil {
			return err
		}
		task.State, task.PRNumber, task.PRURL = Merged, 41, "https://github.com/example/project/pull/41"
		task.UpdatedAt = mergedAt
		task.DeliveryHistory = []TaskDeliveryRound{
			{Round: 1, PRNumber: 17, PRURL: "https://github.com/example/project/pull/17",
				Remaining: "- [ ] 真实机构验收", Deferred: []string{"真实机构验收", "build"}, MergedAt: mergedAt.Add(-time.Hour)},
			{Round: 2, PRNumber: 23, PRURL: "https://github.com/example/project/pull/23", MergedAt: mergedAt},
		}
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
	read, err := s.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	want := `"delivery_history":[` +
		`{"round":1,"pr_number":17,"pr_url":"https://github.com/example/project/pull/17","remaining":"- [ ] 真实机构验收","deferred":["真实机构验收","build"],"merged_at":"2026-02-03T03:05:06Z"},` +
		`{"round":2,"pr_number":23,"pr_url":"https://github.com/example/project/pull/23","merged_at":"2026-02-03T04:05:06Z"}]`
	if !strings.Contains(string(encoded), want) {
		t.Fatalf("delivery_history wire shape drifted.\nwant substring: %s\ntask JSON:      %s", want, encoded)
	}
	plain, err := json.Marshal(Task{ID: "t-plain", IssueKey: "example/project#9", Repo: "example/project", State: Queued})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "delivery_history") {
		t.Fatalf("a task without finished rounds must omit delivery_history:\n%s", plain)
	}
	var payload struct {
		DeliveryHistory []map[string]json.RawMessage `json:"delivery_history"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.DeliveryHistory) != 2 {
		t.Fatalf("history rounds = %d, want 2", len(payload.DeliveryHistory))
	}
	fullRound := map[string]bool{"round": true, "pr_number": true, "pr_url": true,
		"remaining": true, "deferred": true, "merged_at": true}
	bareRound := map[string]bool{"round": true, "pr_number": true, "pr_url": true, "merged_at": true}
	for i, want := range []map[string]bool{fullRound, bareRound} {
		keys := make(map[string]bool, len(payload.DeliveryHistory[i]))
		for key := range payload.DeliveryHistory[i] {
			keys[key] = true
		}
		if !reflect.DeepEqual(keys, want) {
			t.Fatalf("round %d keys = %v, want exactly %v", i+1, keys, want)
		}
	}
	// Every round the console reads carries the values it refuses to drop.
	for i, round := range read.DeliveryHistory {
		if round.Round != i+1 || round.PRNumber <= 0 || round.PRURL == "" || round.MergedAt.IsZero() {
			t.Fatalf("round %d carries an unusable identity: %+v", i+1, round)
		}
	}
}

// A finished round always carries its pull request: a merged row without a
// stored URL gets the canonical github.com link derived from a validated
// owner/repo slug, and a row without a pull request number or whose
// repository has no valid slug is refused instead of writing a round the
// client would drop.
func TestContinuePartialDeliveryRoundPRIdentity(t *testing.T) {
	ctx, s, merged := mergedPartialFixture(t)
	if _, err := s.db.Exec(`UPDATE tasks SET pr_url='' WHERE id=?`, merged.ID); err != nil {
		t.Fatal(err)
	}
	continued, err := s.ContinuePartialDeliveryRound(ctx, merged.ID)
	if err != nil {
		t.Fatalf("continue: %v", err)
	}
	if len(continued.DeliveryHistory) != 1 ||
		continued.DeliveryHistory[0].PRURL != "https://github.com/org/partial/pull/17" ||
		continued.DeliveryHistory[0].PRNumber != 17 {
		t.Fatalf("derived round identity = %+v, want the canonical github link", continued.DeliveryHistory)
	}

	// mergedWithoutPR leaves a merged partial delivery of the fixture
	// repository at the stored row shape the case needs.
	mergedWithoutPR := func(t *testing.T, number int, repo string, prNumber int, prURL string) Task {
		t.Helper()
		invalid := time.Now().UTC().Add(time.Minute)
		if _, err := s.GetOrStartCursor(ctx, repo, invalid); err != nil {
			t.Fatal(err)
		}
		if err := s.CommitDiscovery(ctx, repo, invalid, []Task{{
			Repo: repo, IssueKey: repo + "#" + itoa(number), IssueNumber: number,
			State: Queued, CreatedAt: invalid,
		}}, nil); err != nil {
			t.Fatal(err)
		}
		tasks, _, err := s.Tasks(ctx, Filter{Repo: repo})
		if err != nil || len(tasks) != 1 {
			t.Fatalf("seed %s: %d tasks (%v)", repo, len(tasks), err)
		}
		if _, err = s.UpdateTask(ctx, tasks[0].ID, Queued, func(task *Task) error {
			task.State, task.PRNumber, task.PRURL, task.PartialDelivery = Merged, prNumber, prURL,
				&TaskPartialDelivery{TurnID: 3, Remaining: "- [ ] x"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		broken, err := s.Task(ctx, tasks[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		return broken
	}
	requireRefusedWithoutPRIdentity(t, s, mergedWithoutPR(t, 2, "not a slug repo", 8, ""))
	// A stored link does not make up for a missing pull request number.
	requireRefusedWithoutPRIdentity(t, s,
		mergedWithoutPR(t, 3, "org/stored-link", 0, "https://github.com/org/stored-link/pull/3"))
}

// requireRefusedWithoutPRIdentity checks the typed refusal of a merged
// partial delivery without a pull request identity, and that the row is
// left exactly as it was.
func requireRefusedWithoutPRIdentity(t *testing.T, s *Store, task Task) {
	t.Helper()
	ctx := context.Background()
	_, err := s.ContinuePartialDeliveryRound(ctx, task.ID)
	var unavailable *ContinueUnavailableError
	if !errors.As(err, &unavailable) || !unavailable.WithoutPRIdentity || unavailable.State != Merged {
		t.Fatalf("continue without a PR identity = %v, want the typed refusal naming the merged task", err)
	}
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("refusal %v must stay a conflict", err)
	}
	const want = "Only a merged partial delivery can start another round; this task's partial delivery carries no pull request identity, so its finished round cannot be recorded."
	if err.Error() != want {
		t.Fatalf("refusal message = %q, want %q", err.Error(), want)
	}
	after, err := s.Task(ctx, task.ID)
	if err != nil || after.Revision != task.Revision || after.State != Merged ||
		len(after.DeliveryHistory) != 0 || after.PartialDelivery == nil || after.PRNumber != task.PRNumber ||
		after.PRURL != task.PRURL {
		t.Fatalf("refused transition changed the row: %+v (%v)", after, err)
	}
}

// TestContinuePartialDeliveryRoundDropsTheLeadMailbox pins that a message
// still waiting for the closed round's Lead never reaches the next round's
// fresh Lead. The merge's terminal close drops the mailbox itself and a
// closed actor accepts no new mail, so a waiting message can only be a
// leftover of a close that did not drop it; the transition must not hand it
// to the next round.
func TestContinuePartialDeliveryRoundDropsTheLeadMailbox(t *testing.T) {
	s, err := Open(t.TempDir()+"/daemon.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx, merged := seedMergedPartialDeliveryTask(t, s)
	lead := Actor{
		ID: LeadActorID(merged.ID), TaskID: merged.ID, Role: "lead", Label: "lead",
		Backend: "pi", Model: "default", SessionDir: "sessions/" + merged.ID,
		WorktreePath: "worktrees/" + merged.ID, BaseSHA: "base123",
	}
	if err := s.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if _, err := tx.EnqueueActorMessage(ActorMessage{
			TaskID: merged.ID, ToActorID: lead.ID, Kind: MailboxHumanReply,
			Payload: json.RawMessage(`{"message":"a late reply for the closed round"}`),
		}); err != nil {
			return err
		}
		closed := lead
		closed.State = ActorClosed
		return tx.SaveActor(&closed)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ContinuePartialDeliveryRound(ctx, merged.ID); err != nil {
		t.Fatalf("continue: %v", err)
	}
	messages, err := s.ListActorMessages(ctx, merged.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Status != "dropped" {
		t.Fatalf("the closed round's message reached the next round: %+v", messages)
	}
}
