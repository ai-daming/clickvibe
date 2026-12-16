package recovery

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRestartRetainsUncertainEffectAndChecksProcessIdentity(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := store.Open(database, 100)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "acme/test", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "acme/test", now, []store.Task{{
		Repo: "acme/test", IssueKey: "acme/test#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{"acme/test"})
	if err != nil || !ok {
		t.Fatalf("claim: %v, %t", err, ok)
	}
	const effect = "push:fixed-head"
	task, err = db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State, task.PendingEffect = store.Running, effect
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	marker, err := runner.ProcessMarker(ctx, child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "worker-secret-note", Stage: "wave"}, func(run *store.Run) error {
		run.LogPath = filepath.Join(filepath.Dir(database), "worker.ndjson")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProcess(ctx, run.ID, child.Process.Pid, marker); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	task, err = db.Task(ctx, task.ID)
	if err != nil || task.State != store.Reconcile || task.PendingEffect != effect ||
		task.ResumeState != store.Running || !strings.Contains(task.ReconcileReason, "from worker-secret-note is still running") {
		t.Fatalf("recovery evidence: %+v err=%v", task, err)
	}
	// The identifier-shaped private role stays local: the outbound pause
	// projects the actual human stage, the actual pid and the actual
	// liveness fact with the generic wording — never the stored label.
	comments := &startupComments{}
	poller := &hitl.Poller{Store: db, GitHub: comments,
		Resolve: func(context.Context, string) (config.Repo, error) {
			return config.Repo{Enabled: true, GitHubCommentFeedback: true, AuthorizedResponders: []string{"maintainer"}}, nil
		}}
	if err := poller.Tick(ctx); err != nil || len(comments.comments) != 1 {
		t.Fatalf("publish startup attention: %v, %v", comments.comments, err)
	}
	body := comments.comments[0].Body
	warning := fmt.Sprintf("Prior process %d is still running.", child.Process.Pid)
	if !strings.Contains(body, warning) ||
		!strings.Contains(body, "The daemon stopped during the development stage.") ||
		!strings.Contains(body, "A durable operation was still pending.") ||
		strings.Contains(body, "worker-secret-note") || strings.Contains(body, "(running)") {
		t.Fatalf("outbound pause leaked the private role or lost the sanitized blocker: %q", body)
	}
	check := func() error {
		return db.Change(ctx, func(tx *store.Tx) error { return CheckTask(ctx, tx, task.ID) })
	}
	if err := check(); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("live process should block resume: %v", err)
	}
	if current, err := db.Run(ctx, task.ID, run.ID); err != nil || current.Status != "running" {
		t.Fatalf("live process was changed by the blocked check: %+v (%v)", current, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if err := check(); err != nil {
		t.Fatalf("dead process should allow explicit reconcile: %v", err)
	}
	if current, err := db.Run(ctx, task.ID, run.ID); err != nil || current.Status != "interrupted" || current.FinishedAt.IsZero() {
		t.Fatalf("exited worker was not finalized: %+v (%v)", current, err)
	}
	if err := check(); err != nil {
		t.Fatalf("repeated check after reconciliation: %v", err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	finished := 0
	for _, event := range events {
		if event.Type == "run.finished" && event.RunID != nil && *event.RunID == run.ID {
			finished++
		}
	}
	if finished != 1 {
		t.Fatalf("published %d finish events for the interrupted run", finished)
	}
	if _, ok, err := db.Claim(ctx, 1, []string{"acme/test"}); err != nil || ok {
		t.Fatalf("reconcile unexpectedly reran without explicit action: %t %v", ok, err)
	}
}

func TestActorStartupRestoresWorkerEvidenceAndRespectsHumanPause(t *testing.T) {
	for _, tc := range []struct {
		paused, live bool
	}{{live: true}, {live: false}, {paused: true, live: true}, {paused: true, live: false}} {
		name := fmt.Sprintf("state=%s,process=%s", map[bool]string{false: "running", true: "needs_input"}[tc.paused],
			map[bool]string{false: "dead", true: "live"}[tc.live])
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Now().UTC()
			const repo = "fixture/restart"
			if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
				Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, CreatedAt: now, State: store.Queued,
			}}, nil); err != nil {
				t.Fatal(err)
			}
			limits := []string{repo}
			task, ok, err := db.Claim(ctx, 1, limits)
			if err != nil || !ok {
				t.Fatalf("claim: %v, %t", err, ok)
			}
			child := exec.Command("sleep", "30")
			child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
			marker, err := runner.ProcessMarker(ctx, child.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "codex", SessionID: "lead-saved"}
			worker := store.Actor{ID: "w-fixture", TaskID: task.ID, Role: "worker", Backend: "pi", Label: "worker",
				SessionID: "saved-session", WorktreePath: "/fixture/work", BaseSHA: "unchanged-base",
				PID: child.Process.Pid, ProcessStartTime: marker}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.CreateActor(&lead); err != nil {
					return err
				}
				if err := tx.CreateActor(&worker); err != nil {
					return err
				}
				turn := store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
				if err := tx.StartActorTurn(&turn, nil); err != nil {
					return err
				}
				worker.State = store.ActorRunning
				if err := tx.SaveActor(&worker); err != nil {
					return err
				}
				if !tc.paused {
					leadTurn := store.ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
					return tx.StartActorTurn(&leadTurn, nil)
				}
				task.State, task.ResumeState = store.NeedsInput, store.Running
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				return tx.NewAttention(task, "needs_input", "Which requirement?")
			}); err != nil {
				t.Fatal(err)
			}
			if !tc.live {
				if err := child.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				_, _ = child.Process.Wait()
			}
			if err := Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			if tc.live {
				if tc.paused {
					// A positively identified live orphan of a waiting task
					// gets the baseline cleanup without changing the human
					// attention: the process is stopped, the Worker evidence
					// lands in the Lead mailbox, the task stays NeedsInput.
					if runner.ProcessAlive(ctx, child.Process.Pid, marker) {
						t.Fatal("live orphan of a waiting task must be cleaned up")
					}
					got, err := db.Actor(ctx, task.ID, worker.ID)
					if err != nil || got.State != store.ActorFailed || got.PID != 0 || got.SessionID != worker.SessionID {
						t.Fatalf("waiting-task orphan recovery: %+v (%v)", got, err)
					}
					messages, err := db.PendingActorMessages(ctx, task.ID, lead.ID)
					if err != nil || len(messages) != 1 || messages[0].Kind != "worker_failed" {
						t.Fatalf("waiting-task orphan mailbox: %+v (%v)", messages, err)
					}
					current, err := db.Task(ctx, task.ID)
					if err != nil || current.State != store.NeedsInput {
						t.Fatalf("waiting task must keep its waiting state: %+v (%v)", current, err)
					}
					attention, err := db.OpenAttention(ctx, task.ID)
					if err != nil || attention.Kind != "needs_input" {
						t.Fatalf("existing human attention must survive the cleanup: %+v (%v)", attention, err)
					}
					if _, claimed, err := db.Claim(ctx, 1, limits); err != nil || claimed {
						t.Fatalf("waiting task must not be claimable: %t (%v)", claimed, err)
					}
					return
				}
				// A live actor process of active work stays intact: no kill,
				// no evidence rewrite; the task waits in reconcile.
				if !runner.ProcessAlive(ctx, child.Process.Pid, marker) {
					t.Fatal("live actor process did not survive recovery")
				}
				got, err := db.Actor(ctx, task.ID, worker.ID)
				if err != nil || got.State != store.ActorRunning || got.PID != child.Process.Pid ||
					got.ProcessStartTime != marker {
					t.Fatalf("live worker record must stay intact: %+v (%v)", got, err)
				}
				current, err := db.Task(ctx, task.ID)
				if err != nil || current.State != store.Reconcile {
					t.Fatalf("live task state: %+v (%v)", current, err)
				}
				if _, claimed, err := db.Claim(ctx, 1, limits); err != nil || claimed {
					t.Fatalf("protected task must not be claimable: %t (%v)", claimed, err)
				}
				return
			}
			if runner.ProcessAlive(ctx, worker.PID, marker) {
				t.Fatal("identified orphan survived recovery")
			}
			got, err := db.Actor(ctx, task.ID, worker.ID)
			if err != nil || got.State != store.ActorFailed || got.PID != 0 || got.SessionID != worker.SessionID ||
				got.WorktreePath != worker.WorktreePath || got.BaseSHA != worker.BaseSHA {
				t.Fatalf("worker recovery: %+v (%v)", got, err)
			}
			got, err = db.Actor(ctx, task.ID, lead.ID)
			if err != nil || got.State != store.ActorIdle || got.SessionID != lead.SessionID {
				t.Fatalf("lead recovery: %+v (%v)", got, err)
			}
			messages, err := db.PendingActorMessages(ctx, task.ID, lead.ID)
			if err != nil || len(messages) != 1 || messages[0].Kind != "worker_failed" ||
				!strings.Contains(string(messages[0].Payload), `"worker_id":"w-fixture"`) ||
				!strings.Contains(string(messages[0].Payload), restartReason) {
				t.Fatalf("recovery mailbox: %+v (%v)", messages, err)
			}
			current, err := db.Task(ctx, task.ID)
			want := store.Queued
			if tc.paused {
				want = store.NeedsInput
			}
			if err != nil || current.State != want {
				t.Fatalf("task after restart: %+v (%v)", current, err)
			}
			if _, claimed, err := db.Claim(ctx, 1, limits); err != nil || claimed == tc.paused {
				t.Fatalf("claim after restart: %t (%v)", claimed, err)
			}
		})
	}
}

// fixtureTask creates one queued task and claims it into the given state.
func fixtureTask(t *testing.T, ctx context.Context, db *store.Store, repo string) store.Task {
	t.Helper()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
		Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim: %v, %t", err, ok)
	}
	return task
}

func TestStartupRestoresPendingLeadDecision(t *testing.T) {
	for _, tc := range []struct {
		name          string
		accept, input bool
		wantKind      string
	}{
		{"pending", true, false, ""},
		{"new-input", true, true, store.MailboxHumanReply},
		{"interrupted", false, false, "system_nudge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "state.sqlite")
			db, err := store.Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			task := fixtureTask(t, ctx, db, "fixture/lead")
			lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "codex"}
			turn := store.ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "human_input"}
			const plan = `{"before":"base","verdict":{"status":"review"}}`
			const input = `{"message":"new requirement"}`
			if err := db.Change(ctx, func(tx *store.Tx) error {
				task.State = store.Running
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				if err := tx.CreateActor(&lead); err != nil {
					return err
				}
				if err := tx.StartActorTurn(&turn, nil); err != nil {
					return err
				}
				if !tc.accept {
					return nil
				}
				turn.Status, lead.State = store.TurnDone, store.ActorIdle
				if err := tx.FinishActorTurn(&turn, lead); err != nil {
					return err
				}
				if err := tx.AcceptLeadDecision(store.LeadDecision{TaskID: task.ID, TurnID: turn.ID, Action: "review", Status: store.LeadDecisionPending, Decision: []byte(plan)}, "ready"); err != nil {
					return err
				}
				if tc.input {
					_, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: lead.ID, Kind: store.MailboxHumanReply, Payload: []byte(input)})
					return err
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = store.Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil || got.State != store.Queued || got.ResumeState != store.Running {
				t.Fatalf("not resumed: %+v %v", got, err)
			}
			d, err := db.UnsettledLeadDecision(ctx, task.ID)
			if tc.accept {
				if err != nil || d.TurnID != turn.ID || d.Status != store.LeadDecisionPending || string(d.Decision) != plan {
					t.Fatalf("lost accepted decision: %+v %v", d, err)
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("invented acceptance: %+v %v", d, err)
			}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				msgs, err := tx.PendingActorMessages(task.ID, lead.ID)
				if err != nil {
					return err
				}
				if tc.wantKind == "" {
					if len(msgs) != 0 {
						return fmt.Errorf("unexpected input supersedes decision: %+v", msgs)
					}
				} else if len(msgs) != 1 || msgs[0].Kind != tc.wantKind || (tc.input && string(msgs[0].Payload) != input) {
					return fmt.Errorf("expected %s, got %+v", tc.wantKind, msgs)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStartupDeadReviewRequeuesWithoutRerunning(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/dead-review"
	task := fixtureTask(t, ctx, db, repo)
	limits := []string{repo}
	lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "codex", SessionID: "lead-saved"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		task.State, task.ResumeState = store.Reviewing, ""
		task.ReviewedBaseSHA, task.ReviewedSHA, task.ReviewReport = "base-1", "head-1", "## Review\napproved"
		task.PRNumber = 17
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
	run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "reviewer", Stage: "review"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// No process was ever registered: the reviewer never started or died
	// without leaving a pid.
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Queued || current.ResumeState != store.Reviewing {
		t.Fatalf("dead review must requeue with its resume state: %+v", current)
	}
	if current.ReviewReport == "" || current.ReviewedSHA != "head-1" || current.PRNumber != 17 {
		t.Fatalf("durable review evidence was lost: %+v", current)
	}
	finished, err := db.Run(ctx, task.ID, run.ID)
	if err != nil || finished.Status != "interrupted" {
		t.Fatalf("review run must be marked interrupted: %+v (%v)", finished, err)
	}
	// A reviewing task has no controller mailbox contract; no system_nudge
	// note is created for it.
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "attention.opened" {
			t.Fatalf("dead review must not open an attention: %+v", event)
		}
	}
	// The scheduler can immediately re-claim the parked review.
	if _, claimed, err := db.Claim(ctx, 1, limits); err != nil || !claimed {
		t.Fatalf("requeued review must be claimable: %t (%v)", claimed, err)
	}
}

type startupComments struct {
	comments []github.Comment
	posted   chan struct{} // optional; signaled on every POST for cross-goroutine waits
}

func (f *startupComments) Actor(context.Context, config.Repo) (string, error) { return "bot", nil }

func (f *startupComments) Comments(context.Context, config.Repo, int) ([]github.Comment, error) {
	return append([]github.Comment(nil), f.comments...), nil
}

func (f *startupComments) PostComment(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
	comment := github.Comment{ID: 1, Author: "bot", Body: body, CreatedAt: time.Unix(1, 0)}
	f.comments = append(f.comments, comment)
	if f.posted != nil {
		select {
		case f.posted <- struct{}{}:
		default:
		}
	}
	return comment, nil
}

func TestStartupReconcileProjectsDurableActionsToGitHub(t *testing.T) {
	for _, tc := range []struct {
		name, effect, phase string
		resume, retryMerge  bool
	}{
		{"no effect", "", store.Merging, true, false},
		{"push", "push:abc123", store.Running, true, false},
		{"create", "create_pr:abc123", store.Running, true, false},
		{"body update", "update_pr_body:abc123", store.Running, true, false},
		{"merge", "merge:abc123", store.Merging, true, true},
		{"verify merge", "verify_merge:abc123", store.Merging, true, false},
		{"close issue", "close_issue:abc123", store.Merging, true, false},
		{"unknown", "future:abc123", store.Running, false, false},
		{"blank identity", "push: ", store.Running, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			task := fixtureTask(t, ctx, db, "fixture/pending")
			if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
				task.Branch = "clickvibe/issue-1"
				task.State, task.PendingEffect = tc.phase, tc.effect
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil || got.State != store.Reconcile || got.PendingEffect != tc.effect {
				t.Fatalf("startup lost durable recovery evidence: %+v (%v)", got, err)
			}
			attention, err := db.OpenAttention(ctx, task.ID)
			stage := "development (running)"
			if tc.phase == store.Merging {
				stage = "merge delivery (merging)"
			}
			if err != nil || attention.Prompt != got.ReconcileReason || !strings.Contains(attention.Prompt, stage) ||
				strings.Contains(attention.Prompt, "resume") || strings.Contains(attention.Prompt, "resolve_unmerged") {
				t.Fatalf("expected diagnostic-only persisted attention: %+v (%v)", attention, err)
			}
			comments := &startupComments{}
			poller := &hitl.Poller{Store: db, GitHub: comments, BeforeResolve: CheckTask,
				Resolve: func(context.Context, string) (config.Repo, error) {
					return config.Repo{Enabled: true, GitHubCommentFeedback: true, AuthorizedResponders: []string{"maintainer"}}, nil
				}}
			if err := poller.Tick(ctx); err != nil || len(comments.comments) != 1 {
				t.Fatalf("publish startup attention: %v, %v", comments.comments, err)
			}
			body := comments.comments[0].Body
			if (strings.Count(body, "`/resume`") == 1) != tc.resume ||
				strings.Contains(body, "`/retry-merge`") != tc.retryMerge ||
				strings.Contains(body, "`/resolve-unmerged`") || strings.Contains(body, "`/resume --confirm`") ||
				strings.Count(body, "`/cancel`") != 1 {
				t.Fatalf("commands disagree with pending effect %q: %q", tc.effect, body)
			}
			command, want, wantQueued := "/cancel", store.Cancelled, ""
			switch {
			case tc.retryMerge:
				command, want, wantQueued = "/retry-merge", store.Queued, "resolve_unmerged"
			case tc.resume:
				command, want, wantQueued = "/resume", store.Queued, "resume"
			}
			comments.comments = append(comments.comments, github.Comment{ID: 2, Author: "maintainer",
				Body: command, CreatedAt: time.Unix(2, 0)})
			if err := poller.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			got, err = db.Task(ctx, task.ID)
			if err != nil || got.State != want || got.PendingEffect != tc.effect || got.ReconcileAction != wantQueued ||
				(want == store.Queued && got.ResumeState != tc.phase) {
				t.Fatalf("consume startup command %s: %+v (%v)", command, got, err)
			}
		})
	}
}

func TestStartupSkipsAttachedTasksEntirely(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/attached"
	task := fixtureTask(t, ctx, db, repo)
	lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "codex"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		lead.PID, lead.ProcessStartTime, lead.State = 999999, "999999-stale", store.ActorRunning
		return tx.SaveActor(&lead)
	}); err != nil {
		t.Fatal(err)
	}
	run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "worker", Stage: "wave"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Startup(ctx, db, map[string]bool{task.ID: true}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Running {
		t.Fatalf("attached task must stay untouched: %+v (%v)", current, err)
	}
	got, err := db.Actor(ctx, task.ID, lead.ID)
	if err != nil || got.PID != 999999 || got.State != store.ActorRunning {
		t.Fatalf("attached actor records must stay untouched: %+v (%v)", got, err)
	}
	if _, err := db.Run(ctx, task.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "attention.opened" || event.Type == "run.finished" {
			t.Fatalf("attached task must produce no recovery notes: %+v", event)
		}
	}
}

// TestStartupLiveActorOfTerminalPendingEffectKeepsRecords pins the
// pending-effect protection: a positively identified live actor of a
// terminal task with an uncertain remote write keeps its records intact
// and the task reconciles, even though the state is not active.
func TestStartupLiveActorOfTerminalPendingEffectKeepsRecords(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/terminal-effect"
	task := fixtureTask(t, ctx, db, repo)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(t *store.Task) error {
		t.State, t.PendingEffect = store.Merged, "merge:abc123"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	worker := store.Actor{ID: "w-effect", TaskID: task.ID, Role: "worker", Backend: "pi", Label: "worker"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		worker.PID, worker.ProcessStartTime, worker.State = 4242, "live-marker", store.ActorRunning
		return tx.SaveActor(&worker)
	}); err != nil {
		t.Fatal(err)
	}
	previous := processState
	processState = func(context.Context, int, string) (bool, bool) { return true, false }
	defer func() { processState = previous }()
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	// The terminal task stays untouched (settleTask leaves non-active
	// protected tasks alone), but the pending effect and actor records are
	// retained and the live actor is never orphan-killed.
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Merged || current.PendingEffect != "merge:abc123" {
		t.Fatalf("terminal pending effect with a live actor must stay untouched: %+v (%v)", current, err)
	}
	got, err := db.Actor(ctx, task.ID, worker.ID)
	if err != nil || got.PID != 4242 || got.State != store.ActorRunning {
		t.Fatalf("live actor records must be kept while the effect is uncertain: %+v (%v)", got, err)
	}
}

func TestStartupAmbiguousActorProcessFailsClosedToReconcile(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/ambiguous"
	task := fixtureTask(t, ctx, db, repo)
	worker := store.Actor{ID: "w-amb", TaskID: task.ID, Role: "worker", Backend: "pi", Label: "worker"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		worker.PID, worker.ProcessStartTime, worker.State = 4242, "ambiguous-marker", store.ActorRunning
		return tx.SaveActor(&worker)
	}); err != nil {
		t.Fatal(err)
	}
	previous := processState
	processState = func(context.Context, int, string) (bool, bool) { return false, true }
	defer func() { processState = previous }()
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Reconcile {
		t.Fatalf("ambiguous process must reconcile without killing: %+v (%v)", current, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	phase, cause, ok := audit.PauseEvidence(attention)
	if !ok || phase != store.Running || !strings.Contains(cause.String(), "Prior process 4242 could not be verified.") ||
		strings.Contains(cause.String(), worker.ID) {
		t.Fatalf("ambiguous process evidence lost its blocker or exposed the actor ID: %q", cause.String())
	}
	got, err := db.Actor(ctx, task.ID, worker.ID)
	if err != nil || got.PID != 4242 || got.ProcessStartTime != "ambiguous-marker" {
		t.Fatalf("ambiguous actor evidence must be retained: %+v (%v)", got, err)
	}
	// CheckTask fails closed for the ambiguous process and keeps evidence.
	check := func() error {
		return db.Change(ctx, func(tx *store.Tx) error { return CheckTask(ctx, tx, task.ID) })
	}
	if err := check(); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("CheckTask must fail closed on ambiguity: %v", err)
	}
	if got, err = db.Actor(ctx, task.ID, worker.ID); err != nil || got.PID != 4242 {
		t.Fatalf("blocked check must retain evidence: %+v (%v)", got, err)
	}
}

// TestStartupLiveActorWithoutMarkerFailsClosed uses a real live process
// recorded without a start-time marker: identity is ambiguous, so recovery
// keeps the records intact and CheckTask blocks until the process is proved
// absent; afterwards the stale evidence is restored cleanly.
func TestStartupLiveActorWithoutMarkerFailsClosed(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/unmarked"
	task := fixtureTask(t, ctx, db, repo)
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	worker := store.Actor{ID: "w-unmarked", TaskID: task.ID, Role: "worker", Backend: "pi", Label: "worker",
		WorktreePath: "/fixture/work", BaseSHA: "unchanged-base",
		PID: child.Process.Pid, ProcessStartTime: ""}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		worker.State = store.ActorRunning
		return tx.SaveActor(&worker)
	}); err != nil {
		t.Fatal(err)
	}
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	// The live process survived and its record stays intact for reconcile.
	if _, err := runner.ProcessMarker(ctx, child.Process.Pid); err != nil {
		t.Fatalf("unmarked live process must not be signalled by recovery: %v", err)
	}
	got, err := db.Actor(ctx, task.ID, worker.ID)
	if err != nil || got.State != store.ActorRunning || got.PID != child.Process.Pid {
		t.Fatalf("unmarked live actor record must stay intact: %+v (%v)", got, err)
	}
	// The conservative cleanup helper must treat the unverified pid as
	// potentially live; only the verified read may report not-live.
	if IsLive(ctx, store.Run{PID: child.Process.Pid, ProcessStartTime: ""}) {
		t.Fatal("unmarked pid must not count as verified live")
	}
	if !ProcessMayBeLive(ctx, child.Process.Pid, "") {
		t.Fatal("ProcessMayBeLive must stay conservative for an unmarked live pid")
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Reconcile || !strings.Contains(current.ReconcileReason, "could not be verified") {
		t.Fatalf("unmarked live process must reconcile: %+v (%v)", current, err)
	}
	check := func() error {
		return db.Change(ctx, func(tx *store.Tx) error { return CheckTask(ctx, tx, task.ID) })
	}
	if err := check(); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("CheckTask must block on the unverified pid: %v", err)
	}
	// Proving the process absent unblocks the check and restores evidence.
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	if err := check(); err != nil {
		t.Fatalf("proved-absent pid must allow the check: %v", err)
	}
	if got, err = db.Actor(ctx, task.ID, worker.ID); err != nil || got.State != store.ActorFailed || got.PID != 0 {
		t.Fatalf("stale evidence must be restored after the check: %+v (%v)", got, err)
	}
}

// TestStartupVerifyMergeReconcilesWithResumeGuidance pins F5 for an
// interrupted verify_merge:<head> effect of active merging: Startup
// reconciles with the exact marker preserved, a diagnostic-only persisted
// reason (no raw marker, no literal commands) and an open attention. The
// channel projects the inspection-only guidance from the shared policy —
// known-merged wording, /resume and the valid /cancel, never
// /resolve-unmerged — keeping the concrete process blocker before the
// recovery guidance. If the PR later reads open, moved or missing, the
// daemon keeps the marker and stays paused for inspection. A live prior
// process keeps its run intact, and CheckTask stays conflicted until the
// process is proved gone.
func TestStartupVerifyMergeReconcilesWithResumeGuidance(t *testing.T) {
	for _, tc := range []struct{ live bool }{{}, {live: true}} {
		name := map[bool]string{false: "interrupted", true: "live-process"}[tc.live]
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			const repo = "fixture/verify-merge"
			const effect = "verify_merge:head123"
			task := fixtureTask(t, ctx, db, repo)
			if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
				task.Branch = "issue-1"
				task.State, task.ResumeState = store.Merging, store.Merging
				task.PendingEffect, task.ReviewedSHA, task.PRNumber = effect, "head123", 17
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "merger", Stage: "merge"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			live := tc.live
			previous := processState
			processState = func(context.Context, int, string) (bool, bool) { return live, false }
			defer func() { processState = previous }()
			if err := Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			current, err := db.Task(ctx, task.ID)
			if err != nil || current.State != store.Reconcile || current.PendingEffect != effect {
				t.Fatalf("verify_merge must reconcile with the exact marker: %+v (%v)", current, err)
			}
			if current.ResumeState != store.Merging {
				t.Fatalf("reconcile must preserve the merging resume state: %+v", current)
			}
			// The persisted reason stays diagnostic-only: the stage note and
			// the pending-operation fact, but no raw marker and no literal
			// commands — those are projected by the channel from the shared
			// policy.
			reason := current.ReconcileReason
			for _, want := range []string{
				"The daemon stopped during the merge delivery (merging) stage.",
				"A durable operation was still pending.",
			} {
				if !strings.Contains(reason, want) {
					t.Fatalf("reconcile reason must mention %q: %q", want, reason)
				}
			}
			for _, banned := range []string{"verify_merge:", "The PR has merged", "/resume", "resolve_unmerged", "/resolve-unmerged", "merge did not land"} {
				if strings.Contains(reason, banned) {
					t.Fatalf("reconcile reason must not contain %q: %q", banned, reason)
				}
			}
			attention, err := db.OpenAttention(ctx, task.ID)
			if err != nil || attention.Kind != hitl.KindReconcileRequired || attention.Prompt != reason {
				t.Fatalf("stored reconcile attention: %+v (%v) reason=%q", attention, err, reason)
			}
			// The channel projects the inspection-only guidance from the
			// shared policy: the validated phase, the actual sanitized startup
			// cause bound at the pause, known-merged wording, `/resume` and the
			// valid `/cancel` — never `/resolve-unmerged` or the delivery
			// confirm, and never the local prompt or raw marker.
			comments := &startupComments{}
			poller := &hitl.Poller{Store: db, GitHub: comments,
				Resolve: func(context.Context, string) (config.Repo, error) {
					return config.Repo{Enabled: true, GitHubCommentFeedback: true, AuthorizedResponders: []string{"maintainer"}}, nil
				}}
			if err := poller.Tick(ctx); err != nil || len(comments.comments) != 1 {
				t.Fatalf("publish startup attention: %v, %v", comments.comments, err)
			}
			body := comments.comments[0].Body
			if !strings.Contains(body, "Phase: Merge") ||
				!strings.Contains(body, "The daemon stopped during the merge delivery stage.") ||
				!strings.Contains(body, "A durable operation was still pending.") ||
				!strings.Contains(body, "The PR was observed merged") ||
				!strings.Contains(body, "verify the merge commit") ||
				strings.Count(body, "`/resume`") != 1 || strings.Count(body, "`/cancel`") != 1 ||
				strings.Contains(body, "/retry-merge") || strings.Contains(body, "/resolve-unmerged") || strings.Contains(body, "/resume --confirm") {
				t.Fatalf("channel projection disagrees with the known-merged policy: %q", body)
			}
			// The local startup prompt stays local: the raw state token and the
			// raw effect marker never cross to GitHub.
			if strings.Contains(body, reason) || strings.Contains(body, "(merging)") || strings.Contains(body, effect) {
				t.Fatalf("channel projection leaked the local prompt or raw marker: %q", body)
			}
			if tc.live {
				warning := "Process 0 from merger is still running."
				if !strings.Contains(body, warning) || strings.Index(body, warning) > strings.Index(body, "/resume") {
					t.Fatalf("channel projection must keep the live process blocker before the recovery guidance: %q", body)
				}
			}
			check := func() error {
				return db.Change(ctx, func(tx *store.Tx) error { return CheckTask(ctx, tx, task.ID) })
			}
			if !tc.live {
				if strings.Contains(reason, effect) {
					t.Fatalf("interrupted reason must stay diagnostic-only without the raw marker: %q", reason)
				}
				if finished, err := db.Run(ctx, task.ID, run.ID); err != nil || finished.Status != "interrupted" {
					t.Fatalf("dead merge run must be marked interrupted: %+v (%v)", finished, err)
				}
				if err := check(); err != nil {
					t.Fatalf("dead process must not block the check: %v", err)
				}
				// resolve_unmerged stays rejected for the known-merged marker
				// while the reconcile attention is still open.
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "resolve_unmerged", hitl.ChannelControlAPI, nil)
					return err
				}); !errors.Is(err, hitl.ErrInvalid) {
					t.Fatalf("verify_merge accepted resolve_unmerged: %v", err)
				}
				// resume is admitted for the marker and routes back to merging.
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelControlAPI, nil)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if admitted, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || !ok ||
					admitted.State != store.Merging || admitted.PendingEffect != effect ||
					admitted.ReconcileAction != "resume" {
					t.Fatalf("resume did not re-admit the verification: %+v ok=%t (%v)", admitted, ok, err)
				}
				return
			}
			warning := "from merger is still running"
			if !strings.Contains(reason, warning) {
				t.Fatalf("persisted reason must keep the process blocker: %q", reason)
			}
			if !strings.Contains(body, warning) || strings.Index(body, warning) > strings.Index(body, "/resume") {
				t.Fatalf("channel projection must keep the process blocker before the recovery guidance: %q", body)
			}
			if got, err := db.Run(ctx, task.ID, run.ID); err != nil || got.Status != "starting" {
				t.Fatalf("live merge run must stay unfinalized: %+v (%v)", got, err)
			}
			if err := check(); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("recovery must stay gated on the live process: %v", err)
			}
			if current, err = db.Task(ctx, task.ID); err != nil || current.State != store.Reconcile || current.PendingEffect != effect {
				t.Fatalf("blocked check must leave the reconcile intact: %+v (%v)", current, err)
			}
			if got, err := db.Run(ctx, task.ID, run.ID); err != nil || got.Status != "starting" {
				t.Fatalf("blocked check must not finalize the live run: %+v (%v)", got, err)
			}
			if _, err := db.OpenAttention(ctx, task.ID); err != nil {
				t.Fatalf("blocked check must keep the attention open: %v", err)
			}
		})
	}
}

// TestStartupIssueClosureReconcilesWithResumeGuidance pins F3 for an
// interrupted close_issue:<head> effect of active merging: Startup
// reconciles with the exact pending effect preserved, a diagnostic-only
// persisted reason (no raw marker, no literal commands) and an open
// attention. The channel projects the inspection-only guidance from the
// shared policy — known-merged wording, /resume and the valid /cancel,
// never /resolve-unmerged — keeping the concrete process blocker before
// the recovery guidance. A live prior process keeps its run intact, and
// CheckTask stays conflicted until the process is proved gone.
func TestStartupIssueClosureReconcilesWithResumeGuidance(t *testing.T) {
	for _, tc := range []struct{ live bool }{{}, {live: true}} {
		name := map[bool]string{false: "interrupted", true: "live-process"}[tc.live]
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			const repo = "fixture/issue-closure"
			const effect = "close_issue:head123"
			task := fixtureTask(t, ctx, db, repo)
			if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
				task.Branch = "issue-1"
				task.State, task.ResumeState = store.Merging, store.Merging
				task.PendingEffect, task.ReviewedSHA, task.PRNumber = effect, "head123", 17
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "merger", Stage: "merge"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			live := tc.live
			previous := processState
			processState = func(context.Context, int, string) (bool, bool) { return live, false }
			defer func() { processState = previous }()
			if err := Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			current, err := db.Task(ctx, task.ID)
			if err != nil || current.State != store.Reconcile || current.PendingEffect != effect {
				t.Fatalf("issue closure must reconcile with the exact effect: %+v (%v)", current, err)
			}
			if current.ResumeState != store.Merging {
				t.Fatalf("reconcile must preserve the merging resume state: %+v", current)
			}
			// The persisted reason stays diagnostic-only: no raw marker and
			// no literal commands — commands are projected by the channel
			// from the shared policy.
			reason := current.ReconcileReason
			for _, want := range []string{
				"The daemon stopped during the merge delivery (merging) stage.",
				"A durable operation was still pending.",
			} {
				if !strings.Contains(reason, want) {
					t.Fatalf("reconcile reason must mention %q: %q", want, reason)
				}
			}
			for _, banned := range []string{"close_issue:", "The PR has merged", "/resume", "Verify", "resolve_unmerged", "/resolve-unmerged", "merge did not land"} {
				if strings.Contains(reason, banned) {
					t.Fatalf("reconcile reason must not contain %q: %q", banned, reason)
				}
			}
			attention, err := db.OpenAttention(ctx, task.ID)
			if err != nil || attention.Kind != hitl.KindReconcileRequired || attention.Prompt != reason {
				t.Fatalf("stored reconcile attention: %+v (%v) reason=%q", attention, err, reason)
			}
			// The channel projects the inspection-only guidance from the
			// shared policy: the validated phase, the actual sanitized startup
			// cause bound at the pause, known-merged wording, `/resume` and the
			// valid `/cancel` — never `/resolve-unmerged` or the delivery
			// confirm, and never the local prompt or raw marker.
			comments := &startupComments{}
			poller := &hitl.Poller{Store: db, GitHub: comments,
				Resolve: func(context.Context, string) (config.Repo, error) {
					return config.Repo{Enabled: true, GitHubCommentFeedback: true, AuthorizedResponders: []string{"maintainer"}}, nil
				}}
			if err := poller.Tick(ctx); err != nil || len(comments.comments) != 1 {
				t.Fatalf("publish startup attention: %v, %v", comments.comments, err)
			}
			body := comments.comments[0].Body
			if !strings.Contains(body, "Phase: Merge") ||
				!strings.Contains(body, "The daemon stopped during the merge delivery stage.") ||
				!strings.Contains(body, "A durable operation was still pending.") ||
				!strings.Contains(body, "The PR has already merged") ||
				!strings.Contains(body, "recover the source issue closure") ||
				strings.Count(body, "`/resume`") != 1 || strings.Count(body, "`/cancel`") != 1 ||
				strings.Contains(body, "/retry-merge") || strings.Contains(body, "/resolve-unmerged") || strings.Contains(body, "/resume --confirm") {
				t.Fatalf("channel projection disagrees with the known-merged policy: %q", body)
			}
			// The local startup prompt stays local: the raw state token and the
			// raw effect marker never cross to GitHub.
			if strings.Contains(body, reason) || strings.Contains(body, "(merging)") || strings.Contains(body, effect) {
				t.Fatalf("channel projection leaked the local prompt or raw marker: %q", body)
			}
			if tc.live {
				warning := "Process 0 from merger is still running."
				if !strings.Contains(body, warning) || strings.Index(body, warning) > strings.Index(body, "/resume") {
					t.Fatalf("channel projection must keep the live process blocker before the recovery guidance: %q", body)
				}
			}
			check := func() error {
				return db.Change(ctx, func(tx *store.Tx) error { return CheckTask(ctx, tx, task.ID) })
			}
			if !tc.live {
				if strings.Contains(reason, effect) {
					t.Fatalf("interrupted reason must stay diagnostic-only without the raw marker: %q", reason)
				}
				if finished, err := db.Run(ctx, task.ID, run.ID); err != nil || finished.Status != "interrupted" {
					t.Fatalf("dead merge run must be marked interrupted: %+v (%v)", finished, err)
				}
				if err := check(); err != nil {
					t.Fatalf("dead process must not block the check: %v", err)
				}
				return
			}
			warning := "from merger is still running"
			if !strings.Contains(reason, warning) {
				t.Fatalf("persisted reason must keep the process blocker: %q", reason)
			}
			if !strings.Contains(body, warning) || strings.Index(body, warning) > strings.Index(body, "/resume") {
				t.Fatalf("channel projection must keep the process blocker before the recovery guidance: %q", body)
			}
			if got, err := db.Run(ctx, task.ID, run.ID); err != nil || got.Status != "starting" {
				t.Fatalf("live merge run must stay unfinalized: %+v (%v)", got, err)
			}
			if err := check(); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("recovery must stay gated on the live process: %v", err)
			}
			if current, err = db.Task(ctx, task.ID); err != nil || current.State != store.Reconcile || current.PendingEffect != effect {
				t.Fatalf("blocked check must leave the reconcile intact: %+v (%v)", current, err)
			}
			if got, err := db.Run(ctx, task.ID, run.ID); err != nil || got.Status != "starting" {
				t.Fatalf("blocked check must not finalize the live run: %+v (%v)", got, err)
			}
			if _, err := db.OpenAttention(ctx, task.ID); err != nil {
				t.Fatalf("blocked check must keep the attention open: %v", err)
			}
			live = false
			if err := check(); err != nil {
				t.Fatalf("proved-gone process must open the guard: %v", err)
			}
			if got, err := db.Run(ctx, task.ID, run.ID); err != nil || got.Status != "interrupted" {
				t.Fatalf("guard must finalize the run after process exit: %+v (%v)", got, err)
			}
		})
	}
}

// TestStartupPauseEnqueuesDurableAuditMilestoneOnce covers the disabled
// HITL feedback mode for a startup reconcile pause: the Poller publishes
// the pause through the shared persisted-attention entry point
// (Publisher.EnqueueReconcile), repeated ticks stay deduplicated by the
// durable outbox, and the delivered milestone renders the same durable
// evidence — the validated phase and the actual sanitized startup cause —
// without any recovery commands or local prompt text.
func TestStartupPauseEnqueuesDurableAuditMilestoneOnce(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/disabled-audit"
	const effect = "verify_merge:head123"
	task := fixtureTask(t, ctx, db, repo)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.Branch = "issue-1"
		task.State, task.ResumeState = store.Merging, store.Merging
		task.PendingEffect, task.ReviewedSHA, task.PRNumber = effect, "head123", 17
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "merger", Stage: "merge"}, nil); err != nil {
		t.Fatal(err)
	}
	previous := processState
	processState = func(context.Context, int, string) (bool, bool) { return false, false }
	defer func() { processState = previous }()
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Reconcile || current.PendingEffect != effect {
		t.Fatalf("startup did not reconcile: %+v (%v)", current, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired || attention.Revision != current.Revision {
		t.Fatalf("open attention: %+v (%v)", attention, err)
	}
	comments := &startupComments{posted: make(chan struct{}, 1)}
	publisher := audit.NewPublisher(db, comments, func(_ context.Context, ref string) (config.Repo, error) {
		return config.Repo{Repo: ref, Enabled: false}, nil
	}, nil)
	poller := &hitl.Poller{Store: db, GitHub: comments, Publisher: publisher,
		Resolve: func(context.Context, string) (config.Repo, error) {
			return config.Repo{Repo: repo, Enabled: true, GitHubCommentFeedback: false}, nil
		}}
	// Repeated ticks enqueue the milestone exactly once (durable dedup).
	for range 3 {
		if err := poller.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].Kind != store.AuditReconcile || events[0].Round != attention.Revision {
		t.Fatalf("durable enqueue did not deduplicate: %+v (%v)", events, err)
	}
	if !strings.Contains(events[0].Evidence, "The daemon stopped during the merge delivery stage.") ||
		strings.Contains(events[0].Evidence, "(merging)") || strings.Contains(events[0].Evidence, effect) {
		t.Fatalf("milestone evidence lost the sanitized cause: %s", events[0].Evidence)
	}
	// The publisher drains exactly one POST carrying the same evidence and
	// no recovery commands. The wait reads the POST signal, not the slice,
	// so the publisher goroutine stays race-free; cancel and join are
	// deferred so any test timeout still joins the goroutine.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		publisher.Run(runCtx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-comments.posted:
	case <-time.After(3 * time.Second):
		t.Fatal("publisher never posted the milestone")
	}
	cancel()
	<-done
	if len(comments.comments) != 1 {
		t.Fatalf("milestone POSTs = %d", len(comments.comments))
	}
	body := comments.comments[0].Body
	if !strings.Contains(body, "Phase: Merge") ||
		!strings.Contains(body, "A durable operation was still pending.") ||
		!strings.Contains(body, audit.ReconcileMarkerLine(task.ID, attention.Revision)) ||
		strings.Contains(body, "`/resume`") || strings.Contains(body, "/retry-merge") ||
		strings.Contains(body, effect) || strings.Contains(body, "(merging)") {
		t.Fatalf("milestone body disagrees with the durable evidence: %q", body)
	}
	// Mode flip back to enabled HITL feedback stays deduplicated: the
	// once-only reconcile journal already holds the delivered milestone, so
	// the channel posts no second prompt for the same pause.
	poller.Resolve = func(context.Context, string) (config.Repo, error) {
		return config.Repo{Repo: repo, Enabled: true, GitHubCommentFeedback: true, AuthorizedResponders: []string{"maintainer"}}, nil
	}
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(comments.comments) != 1 {
		t.Fatalf("mode flip duplicated the delivered pause: %d POSTs", len(comments.comments))
	}
}

func TestStartupRequeuesManagedGitMergeForAutomaticReconciliation(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task := fixtureTask(t, ctx, db, "acme/test")
	head := strings.Repeat("a", 40)
	task, err = db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.State, task.ResumeState, task.ReviewedSHA = store.Merging, store.Running, head
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := db.EnqueueMerge(ctx, store.MergeQueueEntry{
		Lane: "lane", TaskID: task.ID, Ref: "refs/heads/change", Head: head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []store.MergeQueueEntry{entry}, store.MergeQueued, store.MergePublishing,
		strings.Repeat("b", 40), strings.Repeat("c", 40), ""); err != nil {
		t.Fatal(err)
	}
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	task, err = db.Task(ctx, task.ID)
	if err != nil || task.State != store.Queued || task.ResumeState != store.Merging {
		t.Fatalf("expected automatic resumption of native merge, got %+v (%v)", task, err)
	}
	current, err := db.MergeQueueEntry(ctx, entry.Lane, entry.TaskID)
	if err != nil || current.State != store.MergePublishing {
		t.Fatalf("expected saved Git delivery proof, got %+v (%v)", current, err)
	}
}
