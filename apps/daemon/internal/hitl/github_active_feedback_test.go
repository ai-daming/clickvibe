package hitl

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestGitHubLegacyFeedbackFromV14(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	db, err := store.Open(path, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	if _, err := db.GetOrStartCursor(ctx, testRepo, start); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, start, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6,
		State: store.NeedsInput, Title: "legacy issue", CreatedAt: start,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks=%d err=%v", len(tasks), err)
	}
	task := tasks[0]
	const reply = "/reply Keep the approved wording."
	var attention store.Attention
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, KindNeedsInput, "Prior request"); err != nil {
			return err
		}
		var err error
		attention, err = tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		if err := writeCommentRef(tx, attention, "16"); err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, ChannelGitHubComment, reply); err != nil {
			return err
		}
		task.State, task.ReplyText = store.Running, reply
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		// Remove the post-v14 additions to exercise Store.Open's upgrade path.
		_, err = tx.Exec(`DROP TABLE lead_public_replies;
			DROP TABLE github_task_comment_receipts;
			ALTER TABLE lead_github_edits DROP COLUMN authorization_turn_id;
			ALTER TABLE lead_github_edits DROP COLUMN repo;
			DROP TABLE attention_comment_receipts;
			DROP TABLE lead_turn_inputs;
			DROP TABLE lead_decisions;
			PRAGMA user_version=14;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = store.Open(path, 50)
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 17, Author: "maintainer", Body: reply, CreatedAt: start.Add(3 * time.Second)},
		{ID: 16, Author: "daemon-bot", Body: attentionMarker(attention), CreatedAt: start.Add(2 * time.Second)},
	}}
	tick := func(want int) {
		t.Helper()
		p := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
		if err := p.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		messages, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
		if err != nil || len(messages) != want || host.posts != 0 {
			t.Fatalf("pending=%d want=%d GitHub posts=%d err=%v", len(messages), want, host.posts, err)
		}
	}
	tick(0)
	reopen()
	tick(0)
	host.comments = append(host.comments,
		// A distinct comment with identical text and the same GitHub timestamp.
		github.Comment{ID: 18, Author: "maintainer", Body: reply, CreatedAt: start.Add(3 * time.Second)},
		github.Comment{ID: 19, Author: "maintainer", Body: "A different request.", CreatedAt: time.Now().UTC()},
		github.Comment{ID: 20, Author: "stranger", Body: "/cancel", CreatedAt: time.Now().UTC()},
		github.Comment{ID: 21, Author: "maintainer", Body: "/approve", CreatedAt: time.Now().UTC()},
	)
	tick(1)
	tick(2)
	tick(2)
	receipts, err := db.AttentionCommentReceipts(ctx, attention.ID)
	if _, old := receipts[17]; err != nil || len(receipts) != 1 || !old {
		t.Fatalf("historical attention receipts=%v err=%v", receipts, err)
	}
	all, err := db.GitHubTaskCommentReceipts(ctx, task.ID)
	_, duplicate := all[18]
	_, distinct := all[19]
	if err != nil || len(all) != 3 || !duplicate || !distinct {
		t.Fatalf("task receipts=%v err=%v", all, err)
	}
	host.comments = append(host.comments, github.Comment{
		ID: 22, Author: "maintainer", Body: "/cancel", CreatedAt: time.Now().UTC(),
	})
	tick(2)
	tick(2)
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Cancelled || current.ApprovedSHA != "" {
		t.Fatalf("explicit cancellation or approval gating failed: %+v (%v)", current, err)
	}
}

func TestGitHubLegacyReceiptWriteFailure(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	const reply = "Prior instruction"
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, KindNeedsInput, "Prior prompt"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, ChannelGitHubComment, reply); err != nil {
			return err
		}
		_, err = tx.Exec(`CREATE TRIGGER reject_legacy_receipt BEFORE INSERT ON attention_comment_receipts
			BEGIN SELECT RAISE(ABORT, 'receipt write failed' || char(10) || 'ghp_abcdefghijklmnopqrstuvwxyz1234567890'); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	host := &fakeGitHub{comments: []github.Comment{{
		ID: 17, Author: "maintainer", Body: reply, CreatedAt: task.CreatedAt.Add(time.Nanosecond),
	}}}
	p := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	err := p.Tick(ctx)
	if err == nil || !strings.Contains(err.Error(), "GitHub active task feedback") ||
		strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), "ghp_") {
		t.Fatalf("expected a single-line redacted polling failure, got %v", err)
	}
	receipts, err := db.GitHubTaskCommentReceipts(ctx, task.ID)
	if err != nil || len(receipts) != 0 || host.posts != 0 {
		t.Fatalf("receipts=%v GitHub posts=%d err=%v", receipts, host.posts, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("DROP TRIGGER reject_legacy_receipt")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	messages, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 0 {
		t.Fatalf("retry replayed legacy feedback: pending=%d err=%v", len(messages), err)
	}
}

func TestGitHubLegacyReopenedAttentionKeepsDistinctComment(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	const reply = "Continue the wording update."
	var attention store.Attention
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, KindNeedsInput, "Prior prompt"); err != nil {
			return err
		}
		var err error
		attention, err = tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		if err := writeCommentRef(tx, attention, "20"); err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, ChannelGitHubComment, reply); err != nil {
			return err
		}
		attention, err = tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ReopenLeadReplyAttention(attention, store.LeadReply{
			Phase: store.NeedsInput, Message: reply, AttentionID: &attention.ID,
		})
	}); err != nil {
		t.Fatal(err)
	}
	// GitHub timestamps have second precision, so the prompt and responses
	// can sort after each other while all appearing earlier than task creation.
	at := task.CreatedAt.Truncate(time.Second)
	body := reply + "\n\n" + attentionMarker(attention)
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 23, Author: "maintainer", Body: body, CreatedAt: at},
		{ID: 22, Author: "maintainer", Body: body, CreatedAt: at},
		{ID: 21, Author: "stranger", Body: body, CreatedAt: at},
		{ID: 20, Author: "daemon-bot", Body: attentionMarker(attention), CreatedAt: at},
		{ID: 19, Author: "maintainer", Body: body, CreatedAt: at},
	}}
	p := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	for range 2 {
		if err := p.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	messages, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 1 || host.posts != 0 {
		t.Fatalf("pending=%d want=1 GitHub posts=%d err=%v", len(messages), host.posts, err)
	}
	receipts, err := db.AttentionCommentReceipts(ctx, attention.ID)
	_, old := receipts[22]
	_, fresh := receipts[23]
	if err != nil || len(receipts) != 2 || !old || !fresh {
		t.Fatalf("reopened attention receipts=%v err=%v", receipts, err)
	}
}

func TestGitHubPollerPreservesFeedbackAcrossTaskPhases(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	tickTime := task.CreatedAt.Add(time.Minute)
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 1, Author: "maintainer", Body: "a stale comment from before this task", CreatedAt: task.CreatedAt.Add(-time.Second)},
		{ID: 2, Author: "stranger", Body: "write into this task", CreatedAt: tickTime},
		{ID: 3, Author: "daemon-bot", Body: "bot output", CreatedAt: tickTime},
	}}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	post := func(id int64, author, body string) {
		tickTime = tickTime.Add(time.Second)
		host.comments = append(host.comments, github.Comment{ID: id, Author: author, Body: body, CreatedAt: tickTime})
	}
	tick := func() {
		t.Helper()
		if err := poller.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setPhase := func(phase string) {
		t.Helper()
		if err := db.Change(ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if err := tx.RetireLeadBlocker(task.ID); err != nil {
				return err
			}
			current.State = phase
			if phase == store.ReadyToMerge {
				current.ReviewedSHA = "candidate"
			}
			if err := tx.SaveTask(&current); err != nil {
				return err
			}
			if phase == store.NeedsInput || phase == store.ReadyToMerge {
				return tx.NewAttention(current, phase, "pending human input")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	post(4, "Maintainer", "Continue the documented change.")
	tick()
	tick()
	setPhase(store.Reviewing)
	post(5, "maintainer", "/steer Keep updates short.")
	tick()
	tick()
	setPhase(store.NeedsInput)
	wait, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	post(6, "daemon-bot", attentionMarker(wait))
	post(7, "maintainer", "/reply Check the acceptance text.")
	tick()
	tick()
	setPhase(store.ReadyToMerge)
	ready, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	post(8, "daemon-bot", attentionMarker(ready))
	post(9, "maintainer", "Is approval still needed?")
	tick()
	tick()
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.ApprovedSHA != "" {
		t.Fatalf("natural conversation approved merge: %+v (%v)", current, err)
	}
	// Simulate the accepted answer returning to the same retained blocker.
	if _, err := db.UpdateTask(ctx, task.ID, current.State, func(current *store.Task) error {
		current.State = store.ReadyToMerge
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	post(10, "stranger", "/approve")
	post(11, "maintainer", "/approve")
	tick()
	tick()
	current, err = db.Task(ctx, task.ID)
	if err != nil || current.State != store.Queued || current.ResumeState != store.Merging || current.ApprovedSHA != "candidate" {
		t.Fatalf("explicit approval did not advance its bound candidate: %+v (%v)", current, err)
	}
	messages, err := db.ListActorMessages(ctx, task.ID, 25)
	want := []store.LeadReply{
		{Message: "Continue the documented change.", Phase: store.Running},
		{Message: "Keep updates short.", Phase: store.Reviewing},
		{Message: "Check the acceptance text.", Phase: store.NeedsInput, AttentionID: &wait.ID},
		{Message: "Is approval still needed?", Phase: store.ReadyToMerge, AttentionID: &ready.ID},
	}
	if err != nil || len(messages) != len(want) || host.posts != 0 {
		t.Fatalf("messages=%d posts=%d err=%v", len(messages), host.posts, err)
	}
	for i, msg := range messages {
		var reply store.LeadReply
		if err := json.Unmarshal(msg.Payload, &reply); err != nil {
			t.Fatal(err)
		}
		if msg.Kind != store.MailboxHumanReply || reply.Channel != ChannelGitHubComment ||
			reply.Message != want[i].Message || reply.Phase != want[i].Phase ||
			(reply.AttentionID == nil) != (want[i].AttentionID == nil) ||
			reply.AttentionID != nil && *reply.AttentionID != *want[i].AttentionID {
			t.Fatalf("message %d = %+v", i, reply)
		}
	}
}
