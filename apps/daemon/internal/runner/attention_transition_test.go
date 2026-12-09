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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type startupFetchWorktrees struct {
	*fakeWorktrees
	ws        Workspace
	failFetch bool
}

func (w *startupFetchWorktrees) Prepare(context.Context, config.Repo, int) (Workspace, error) {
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
