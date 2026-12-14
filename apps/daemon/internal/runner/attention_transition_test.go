package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type startupFetchWorktrees struct {
	*fakeWorktrees
	ws        Workspace
	failFetch bool
}

func TestLeadStartsAfterTimedOutBaseFetch(t *testing.T) {
	origin := newOriginRepo(t)
	want := originTip(t, origin)
	worktrees := newWorktrees(t, origin)
	worktrees.fetchAttemptTimeout = 750 * time.Millisecond
	useRetryDelays(worktrees, time.Millisecond, time.Millisecond)
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_HANG_FIRST_FETCH", "1")

	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := testRepo("unused")
	repo.Roles.Lead.Backend = config.BackendCodex
	task := newResumeTask(t, db, repo.Repo, "clickvibe/issue-25", 25)
	task.EffectiveBaseBranch, err = db.BindBaseBranch(t.Context(), task.ID, repo.BaseBranch)
	if err != nil {
		t.Fatal(err)
	}
	lead := newMockDetached()
	engine := &Engine{
		Store: db, LogRoot: logs, GitHub: &reconHost{t: t}, Worktrees: worktrees,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached:    &DetachedSessions{New: func(ShimIdentity) DetachableSession { return lead }},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx, task); close(done) }()
	defer func() { cancel(); <-done }()
	select {
	case <-lead.initial:
	case err := <-done:
		current, readErr := db.Task(t.Context(), task.ID)
		t.Fatalf("execution exited before Lead started: %v; task read: %v, pause: %s", err, readErr, current.ReconcileReason)
	case <-ctx.Done():
		t.Fatalf("Lead did not start after retry: %v", ctx.Err())
	}
	actor, err := db.Actor(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.BaseSHA != want {
		t.Fatalf("Lead base = %s, err = %v, want %s", actor.BaseSHA, err, want)
	}
	if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected no open attention after automatic retry, got %v", err)
	}
	if n := shimAttempts(t, state, "fetch"); n != 2 {
		t.Fatalf("fetch attempts = %d, want 2", n)
	}
}

func (w *startupFetchWorktrees) Prepare(context.Context, config.Repo, int, int) (Workspace, error) {
	// Prepare fetches the base ref before opening or reusing the worktree.
	if w.failFetch {
		return Workspace{}, fmt.Errorf("runner: fetch base branch: %w", context.DeadlineExceeded)
	}
	return w.ws, nil
}

func TestStartupFetchTimeoutWithPendingHumanReply(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const branch = "clickvibe/issue-393"
	repo := testRepo("unused")
	repo.Roles.Lead.Backend = config.BackendCodex
	task := newReconTask(t, db, branch, nil)
	if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, store.NeedsInput, "Which option?"); err != nil {
		t.Fatal(err)
	}
	old, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AttentionRef(ctx, old.ID, "fixture", "original-ref"); err != nil {
		t.Fatal(err)
	}
	const reply = "Please proceed with the blue option"
	replyToNeedsInput(t, ctx, db, task.ID, reply)
	task, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok || task.State != store.Running {
		t.Fatalf("claim after natural reply: %s, %t, %v", task.State, ok, err)
	}
	open, err := db.OpenAttention(ctx, task.ID)
	messages, mailErr := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || open.ID != old.ID || mailErr != nil || len(messages) != 1 || messages[0].Kind != store.MailboxHumanReply {
		t.Fatalf("fixture did not retain its blocker and pending reply: %+v, %v, %+v, %v", open, err, messages, mailErr)
	}
	worktrees := &startupFetchWorktrees{fakeWorktrees: &fakeWorktrees{t: t},
		ws: Workspace{Dir: root, Branch: branch, BaseSHA: "abc123"}, failFetch: true}
	engine := &Engine{
		Store: db, LogRoot: logs, GitHub: &reconHost{t: t}, Worktrees: worktrees,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
	}
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	runErr := engine.Run(ctx, task)
	stored, err := db.Task(ctx, task.ID)
	if err != nil || stored.State != store.Reconcile || runErr != nil {
		t.Fatalf("startup fetch failure: state=%s, task error=%v, execution error=%v", stored.State, err, runErr)
	}
	open, err = db.OpenAttention(ctx, task.ID)
	if err != nil || open.ID == old.ID || open.Kind != store.AttentionReconcile || open.Revision != stored.Revision {
		t.Fatalf("expected replacement reconcile Attention: %+v, %v", open, err)
	}
	if stored.ResumeState != store.Running || !strings.Contains(open.Prompt, "开发执行阶段") ||
		!strings.Contains(open.Prompt, "runner: fetch base branch: context deadline exceeded") ||
		strings.ContainsAny(open.Prompt, "\r\n") {
		t.Fatalf("wrong pause phase or diagnostic: %+v, %q", stored, open.Prompt)
	}
	phase, cause, bound := audit.PauseEvidence(open)
	if !bound || phase != store.Running || !strings.Contains(cause.String(), "deadline exceeded") {
		t.Fatalf("wrong notification evidence: %s, %s, %t", phase, cause.String(), bound)
	}
	events, _, _, err := db.Events(ctx, cursor)
	if err != nil || len(events) != 4 || events[0].Type != "task.updated" || events[1].Type != "task.updated" ||
		events[2].Type != "attention.changed" || events[3].Type != "attention.changed" {
		t.Fatalf("unexpected SSE events: %+v (%v)", events, err)
	}
	var retired, opened store.Attention
	if err := json.Unmarshal(events[2].Payload, &retired); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(events[3].Payload, &opened); err != nil {
		t.Fatal(err)
	}
	if retired.ID != old.ID || retired.Revision != old.Revision || retired.ResolvedAt == nil ||
		retired.Status != "resolved" || retired.ResolvedByChannel != "" || retired.Response != "" ||
		retired.ExternalRefs["fixture"] != "original-ref" || opened.ID != open.ID ||
		opened.Prompt != open.Prompt || opened.Kind != store.AttentionReconcile || opened.Status != "open" {
		t.Fatalf("unexpected blocker disposition: old=%+v new=%+v", retired, opened)
	}
	if count, err := db.ActiveCount(ctx); err != nil || count != 0 {
		t.Fatalf("paused task holds capacity: count=%d err=%v", count, err)
	}
	resume := func(att store.Attention) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			body := fmt.Sprintf(`{"text":"/resume","attention_id":%d,"revision":%d}`, att.ID, att.Revision)
			_, err := hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelControlAPI, []byte(body))
			return err
		})
	}
	if err := resume(old); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale blocker accepted: %v", err)
	}
	if err := resume(open); err != nil {
		t.Fatalf("valid /resume rejected: %v", err)
	}
	pending, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(pending) != 1 || pending[0].ID != messages[0].ID || string(pending[0].Payload) != string(messages[0].Payload) {
		t.Fatalf("reply changed across failure and resume: %+v, %v", pending, err)
	}
	task, ok, err = db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok || task.State != store.Running {
		t.Fatalf("claim after /resume: %s, %t, %v", task.State, ok, err)
	}
	worktrees.failFetch = false
	lead := newMockDetached()
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return lead }}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- engine.Run(runCtx, task); close(done) }()
	defer func() { cancel(); <-done }()
	if prompt := nextValue(t, runCtx, lead.initial); !strings.Contains(prompt, reply) ||
		!strings.Contains(prompt, store.MailboxHumanReply) {
		t.Fatalf("Lead startup did not deliver mailbox input: %s", prompt)
	}
	lead.finish(t, `{"status":"answer","summary":"Proceeding with blue"}`)
	if prompt := nextValue(t, runCtx, lead.initial); !strings.Contains(prompt, "Continue the work") {
		t.Fatalf("answer tried to restore a superseded blocker: %s", prompt)
	}
	changed, unsubscribe := db.WatchTask(task.ID)
	defer unsubscribe()
	lead.finish(t, `{"status":"needs_input","question":"Which blue?"}`)
	for {
		current, err := db.Task(runCtx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == store.NeedsInput {
			break
		}
		select {
		case <-changed:
		case err := <-done:
			t.Fatalf("execution exited before Lead's new blocker: %v", err)
		case <-runCtx.Done():
			t.Fatalf("Lead's new blocker was not persisted: %v", runCtx.Err())
		}
	}
	next, err := db.OpenAttention(ctx, task.ID)
	if err != nil || next.ID == old.ID || next.ID == open.ID || next.Prompt != "Which blue?" {
		t.Fatalf("wrong new Lead blocker: %+v (%v)", next, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		delivered, err := tx.LastDeliveredLeadReply(task.ID)
		if err != nil || delivered.AttentionID == nil || *delivered.AttentionID != old.ID ||
			delivered.Message != reply || delivered.Phase != store.NeedsInput || delivered.Channel != hitl.ChannelControlAPI {
			t.Fatalf("delivered reply provenance: %+v (%v)", delivered, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEnginePausePersistenceErrorReleasesSchedulerSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/reconcile"
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now},
		{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now.Add(time.Second)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER fail_engine_pause BEFORE INSERT ON attentions
			WHEN NEW.kind='reconcile_required'
			BEGIN SELECT RAISE(ABORT, 'fixture-private-row'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, ResolveRepo: func(context.Context, string) (config.Repo, error) {
		return config.Repo{}, fmt.Errorf("resolve repository: %w\nBearer fixtureSecret", context.DeadlineExceeded)
	}}
	type executionResult struct {
		steered store.Task
		err     error
	}
	result, next := make(chan executionResult, 1), make(chan store.Task, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduler.Dispatch(ctx, db, 1, func(context.Context) ([]string, error) { return []string{repo}, nil },
			func(ctx context.Context, claimed store.Task) error {
				if claimed.IssueNumber == 2 {
					next <- claimed
					<-ctx.Done()
					return ctx.Err()
				}
				var steered store.Task
				err := db.Change(ctx, func(tx *store.Tx) error {
					var err error
					steered, err = hitl.Apply(ctx, tx, claimed.ID, "steer", hitl.ChannelControlAPI, []byte(`{"text":"Keep the new direction"}`))
					return err
				})
				if err == nil {
					err = engine.Run(ctx, claimed)
				}
				result <- executionResult{steered, err}
				return err
			})
	}()
	defer func() { cancel(); <-done }()
	first := nextValue(t, ctx, result)
	var persistence store.PausePersistenceError
	if !errors.As(first.err, &persistence) || persistence.ExecutionGeneration != first.steered.ExecutionGeneration ||
		!strings.Contains(persistence.Diagnostic, "开发执行阶段") || !strings.Contains(persistence.Diagnostic, "context deadline exceeded") ||
		!strings.Contains(persistence.Diagnostic, "SQLite error (code 1811)") || strings.ContainsAny(persistence.Diagnostic, "\r\n") ||
		strings.Contains(persistence.Diagnostic, "fixtureSecret") || strings.Contains(persistence.Diagnostic, "fixture-private-row") {
		t.Fatalf("expected safe pause-persistence error for generation %d, got %v", first.steered.ExecutionGeneration, first.err)
	}
	if claimed := nextValue(t, ctx, next); claimed.IssueNumber != 2 {
		t.Fatalf("failed Engine pause stranded the slot: next=%+v", claimed)
	}
	current, err := db.Task(ctx, first.steered.ID)
	if err != nil || current.State != store.Running || current.Revision != first.steered.Revision ||
		len(current.Steering) != 1 || current.Steering[0] != "Keep the new direction" {
		t.Fatalf("failed Engine pause modified the durable task: %+v (%v)", current, err)
	}
	if _, err := db.OpenAttention(ctx, current.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed Engine pause left an Attention: %v", err)
	}
	if count, err := db.ActiveCount(ctx); err != nil || count != 1 {
		t.Fatalf("only the successor should consume capacity: %d (%v)", count, err)
	}
}
