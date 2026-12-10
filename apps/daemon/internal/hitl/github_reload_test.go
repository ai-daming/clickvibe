package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// reloadableRepo models the service-owned authorization snapshot: the
// baseline read is atomic, and a separate guard excludes hot settings
// reloads from the settlement authorization and acceptance transactions.
type reloadableRepo struct {
	guard      sync.Mutex
	mu         sync.Mutex
	responders []string
}

func (r *reloadableRepo) resolve(_ context.Context, ref string) (config.Repo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return config.Repo{
		Repo: ref, Enabled: true, GitHubCommentFeedback: true,
		AuthorizedResponders: append([]string(nil), r.responders...),
	}, nil
}

// swap publishes a new authorized_responders list, the way a SIGHUP reload
// swaps the service snapshot.
func (r *reloadableRepo) swap(responders ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.responders = append([]string(nil), responders...)
}

// lockHot models the service guard owner: Poller.LockHotSettings wires it.
func (r *reloadableRepo) lockHot() func() {
	r.guard.Lock()
	return r.guard.Unlock
}

// resolveWithInFlightReload returns the current snapshot and, on the given
// call, lands a reload just before the settlement authorization read. The
// poll reads call 1; the settlement re-check reads call 2.
func resolveWithInFlightReload(auth *reloadableRepo, reloadOnCall int, reload func()) func(context.Context, string) (config.Repo, error) {
	calls := 0
	return func(ctx context.Context, ref string) (config.Repo, error) {
		calls++
		if calls == reloadOnCall {
			reload()
		}
		return auth.resolve(ctx, ref)
	}
}

func assertReceipts(t *testing.T, ctx context.Context, db *store.Store, taskID string, attentionID int64, wantTask map[int64]bool, wantAttention map[int64]bool) {
	t.Helper()
	wantCount := func(want map[int64]bool) int {
		count := 0
		for _, present := range want {
			if present {
				count++
			}
		}
		return count
	}
	taskReceipts, err := db.GitHubTaskCommentReceipts(ctx, taskID)
	if err != nil || len(taskReceipts) != wantCount(wantTask) {
		t.Fatalf("task receipts=%v want %d keys, err=%v", taskReceipts, wantCount(wantTask), err)
	}
	for id, present := range wantTask {
		if _, got := taskReceipts[id]; got != present {
			t.Fatalf("task receipt %d present=%t, want %t (%v)", id, got, present, taskReceipts)
		}
	}
	if attentionID == 0 {
		return
	}
	attentionReceipts, err := db.AttentionCommentReceipts(ctx, attentionID)
	if err != nil || len(attentionReceipts) != wantCount(wantAttention) {
		t.Fatalf("attention receipts=%v want %d keys, err=%v", attentionReceipts, wantCount(wantAttention), err)
	}
	for id, present := range wantAttention {
		if _, got := attentionReceipts[id]; got != present {
			t.Fatalf("attention receipt %d present=%t, want %t (%v)", id, got, present, attentionReceipts)
		}
	}
}

func assertMailbox(t *testing.T, ctx context.Context, db *store.Store, taskID string, want []string) {
	t.Helper()
	messages, err := db.PendingActorMessages(ctx, taskID, store.LeadActorID(taskID))
	if err != nil || len(messages) != len(want) {
		t.Fatalf("pending=%d want=%d err=%v", len(messages), len(want), err)
	}
	for i, message := range messages {
		var reply store.LeadReply
		if err := json.Unmarshal(message.Payload, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Message != want[i] {
			t.Fatalf("mailbox %d = %q, want %q", i, reply.Message, want[i])
		}
	}
}

func TestGitHubAttentionReplyUsesCurrentRespondersAtSettlement(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	auth := &reloadableRepo{responders: []string{"maintainer", "daemon-bot"}}
	var attention store.Attention
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, KindNeedsInput, "Which wording?"); err != nil {
			return err
		}
		var err error
		attention, err = tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return writeCommentRef(tx, attention, "10")
	}); err != nil {
		t.Fatal(err)
	}
	base := task.CreatedAt.Add(time.Second)
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 10, Author: "daemon-bot", Body: attentionMarker(attention), CreatedAt: task.CreatedAt},
		{ID: 11, Author: "maintainer", Body: "First answer", CreatedAt: base},
		{ID: 12, Author: "newcomer", Body: "/reply Second answer", CreatedAt: base.Add(time.Second)},
	}}
	// A reload lands between polling and settlement and drops the polled
	// author from authorized_responders.
	poller := &Poller{Store: db, GitHub: host, Resolve: resolveWithInFlightReload(auth, 2, func() {
		auth.swap("newcomer", "daemon-bot")
	})}
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second answer"})
	assertReceipts(t, ctx, db, task.ID, attention.ID,
		map[int64]bool{11: false, 12: true}, map[int64]bool{11: false, 12: true})

	// A later reload adds a responder: newly processed comments use the
	// current list, and already accepted receipts stay durable.
	auth.swap("newcomer", "daemon-bot", "third")
	host.comments = append(host.comments, github.Comment{
		ID: 13, Author: "third", Body: "Third answer", CreatedAt: base.Add(2 * time.Second),
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second answer", "Third answer"})
	assertReceipts(t, ctx, db, task.ID, attention.ID,
		map[int64]bool{11: false, 12: true, 13: true}, map[int64]bool{11: false, 12: true, 13: true})

	// Removing a responder leaves their fresh comment unconsumed.
	auth.swap("daemon-bot", "third")
	host.comments = append(host.comments, github.Comment{
		ID: 14, Author: "newcomer", Body: "/reply Late answer", CreatedAt: base.Add(3 * time.Second),
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second answer", "Third answer"})
	assertReceipts(t, ctx, db, task.ID, attention.ID,
		map[int64]bool{11: false, 12: true, 13: true, 14: false}, map[int64]bool{11: false, 12: true, 13: true, 14: false})

	// A reload that changes unrelated responders never replays persisted
	// receipts or re-executes accepted operations.
	auth.swap("daemon-bot", "third", "fourth")
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second answer", "Third answer"})
	assertReceipts(t, ctx, db, task.ID, attention.ID,
		map[int64]bool{11: false, 12: true, 13: true, 14: false}, map[int64]bool{11: false, 12: true, 13: true, 14: false})

	// Re-adding a removed author makes their still-unconsumed comment newly
	// processable under the current list, exactly once.
	auth.swap("daemon-bot", "third", "maintainer")
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second answer", "Third answer", "First answer"})
	assertReceipts(t, ctx, db, task.ID, attention.ID,
		map[int64]bool{11: true, 12: true, 13: true, 14: false}, map[int64]bool{11: true, 12: true, 13: true, 14: false})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second answer", "Third answer", "First answer"})
}

func TestGitHubControlCommentUsesCurrentRespondersAtSettlement(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	auth := &reloadableRepo{responders: []string{"maintainer", "second", "daemon-bot"}}
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 11, Author: "maintainer", Body: "/steer First direction", CreatedAt: task.CreatedAt.Add(time.Second)},
		{ID: 12, Author: "second", Body: "/steer Second direction", CreatedAt: task.CreatedAt.Add(2 * time.Second)},
	}}
	// A reload lands between polling and settlement and drops the polled
	// author from authorized_responders.
	poller := &Poller{Store: db, GitHub: host, Resolve: resolveWithInFlightReload(auth, 2, func() {
		auth.swap("second", "daemon-bot")
	})}
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second direction"})
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.ReplyText != "Second direction" || current.State != store.Running {
		t.Fatalf("reply text=%q state=%s err=%v", current.ReplyText, current.State, err)
	}
	assertReceipts(t, ctx, db, task.ID, 0, map[int64]bool{11: false, 12: true}, nil)

	// A newly added responder's control comment is processed under the
	// current list.
	auth.swap("second", "daemon-bot", "third")
	host.comments = append(host.comments, github.Comment{
		ID: 13, Author: "third", Body: "/steer Third direction", CreatedAt: task.CreatedAt.Add(3 * time.Second),
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second direction", "Third direction"})
	assertReceipts(t, ctx, db, task.ID, 0, map[int64]bool{11: false, 12: true, 13: true}, nil)

	// Removing a responder leaves their fresh control comment unconsumed.
	auth.swap("daemon-bot", "third")
	host.comments = append(host.comments, github.Comment{
		ID: 14, Author: "second", Body: "/steer Late direction", CreatedAt: task.CreatedAt.Add(4 * time.Second),
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second direction", "Third direction"})
	assertReceipts(t, ctx, db, task.ID, 0, map[int64]bool{11: false, 12: true, 13: true, 14: false}, nil)

	// A reload that changes unrelated responders never replays persisted
	// receipts or re-executes accepted operations.
	auth.swap("daemon-bot", "third", "fourth")
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"Second direction", "Third direction"})
	assertReceipts(t, ctx, db, task.ID, 0, map[int64]bool{11: false, 12: true, 13: true, 14: false}, nil)

	// A responder present under the current list can cancel the running
	// task, consuming exactly their comment.
	host.comments = append(host.comments, github.Comment{
		ID: 15, Author: "third", Body: "/cancel", CreatedAt: task.CreatedAt.Add(5 * time.Second),
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	current, err = db.Task(ctx, task.ID)
	if err != nil || current.State != store.Cancelled || current.PendingEffect != "" {
		t.Fatalf("added responder could not cancel: %+v (%v)", current, err)
	}
	assertReceipts(t, ctx, db, task.ID, 0,
		map[int64]bool{11: false, 12: true, 13: true, 14: false, 15: true}, nil)
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubSettlementSerializesWithHotSettingsReload(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = "push:abc123"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: "执行阶段暂停，需要核对：interrupted"}, task); err != nil {
		t.Fatal(err)
	}
	var attention store.Attention
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		attention, err = tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return writeCommentRef(tx, attention, "10")
	}); err != nil {
		t.Fatal(err)
	}
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 10, Author: "daemon-bot", Body: attentionMarker(attention), CreatedAt: task.CreatedAt},
		{ID: 11, Author: "maintainer", Body: "/cancel", CreatedAt: task.CreatedAt.Add(time.Second)},
	}}
	auth := &reloadableRepo{responders: []string{"maintainer", "daemon-bot"}}
	// Only the settlement pass holds the guard: within the settling tick,
	// the first resolve is the poll read and the second is the settlement
	// authorization, which must already run under the guard.
	var checkUnderGuard bool
	calls := 0
	resolve := func(ctx context.Context, ref string) (config.Repo, error) {
		if checkUnderGuard {
			calls++
			if calls > 1 && auth.guard.TryLock() {
				auth.guard.Unlock()
				t.Error("settlement authorization ran outside the hot settings guard")
			}
		}
		return auth.resolve(ctx, ref)
	}
	poller := &Poller{
		Store: db, GitHub: host, Resolve: resolve, LockHotSettings: auth.lockHot,
		BeforeResolve: func(context.Context, *store.Tx, string) error {
			if auth.guard.TryLock() {
				auth.guard.Unlock()
				t.Error("acceptance transaction ran outside the hot settings guard")
			}
			return nil
		},
	}
	checkUnderGuard = true
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	checkUnderGuard = false
	if !auth.guard.TryLock() {
		t.Fatal("hot settings guard leaked across ticks")
	}
	auth.guard.Unlock()
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Cancelled {
		t.Fatalf("guarded settlement did not cancel: %+v (%v)", current, err)
	}
	assertReceipts(t, ctx, db, task.ID, attention.ID, map[int64]bool{11: true}, map[int64]bool{11: true})
	// Reload after acceptance never replays the persisted operation.
	auth.swap("daemon-bot")
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertReceipts(t, ctx, db, task.ID, attention.ID, map[int64]bool{11: true}, map[int64]bool{11: true})
}

func TestGitHubSettlementAuthorizationFailureKeepsCommentConsumable(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	var attention store.Attention
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, KindNeedsInput, "Which wording?"); err != nil {
			return err
		}
		var err error
		attention, err = tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return writeCommentRef(tx, attention, "10")
	}); err != nil {
		t.Fatal(err)
	}
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 10, Author: "daemon-bot", Body: attentionMarker(attention), CreatedAt: task.CreatedAt},
		{ID: 11, Author: "maintainer", Body: "An answer", CreatedAt: task.CreatedAt.Add(time.Second)},
	}}
	calls := 0
	resolve := func(ctx context.Context, ref string) (config.Repo, error) {
		calls++
		if calls == 2 {
			// The settlement authorization read fails with a multiline,
			// secret-bearing cause that must stay bounded and redacted.
			return config.Repo{}, errors.New("repo override read failed\nghp_abcdefghijklmnopqrstuvwxyz1234567890")
		}
		return repoResolver(true)(ctx, ref)
	}
	poller := &Poller{Store: db, GitHub: host, Resolve: resolve}
	err := poller.Tick(ctx)
	if err == nil || !strings.Contains(err.Error(), "re-check repository authorization") ||
		strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), "ghp_") {
		t.Fatalf("expected a single-line redacted settlement failure, got %v", err)
	}
	assertReceipts(t, ctx, db, task.ID, attention.ID, map[int64]bool{11: false}, map[int64]bool{11: false})
	assertMailbox(t, ctx, db, task.ID, nil)

	// Recovery: the failed settlement consumed nothing, so the next
	// successful authorization accepts the same comment exactly once.
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"An answer"})
	assertReceipts(t, ctx, db, task.ID, attention.ID, map[int64]bool{11: true}, map[int64]bool{11: true})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertMailbox(t, ctx, db, task.ID, []string{"An answer"})
}
