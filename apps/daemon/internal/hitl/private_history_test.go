package hitl

// Tests for the historical half of the HITL substitute-prompt privacy
// envelope: the reconcile prompt shown on the comment channel must redact not
// only the live task reply and steering but also the earlier replies that
// hitl.Apply overwrote on the task row — those stay durable in resolved
// attentions.response_text and can be quoted back by a later pause cause.
// Tasks without history keep the legacy sanitization unchanged.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	historyPriorOne = "earlier private instruction from the human reply thread"
	historyPriorTwo = "second line of the replaced conversation note"
	historyLatest   = "latest answer replaced the earlier note entirely"
)

// TestGitHubReconcilePromptRedactsPriorResolvedReply walks the real channel:
// two needs_input cycles land both replies in resolved response_text while
// the task row keeps only the newest, then a reconcile pause cause quotes the
// prior reply. The posted substitute prompt must redact both the overwritten
// reply and the live one, keep the meaningful cause and the recovery
// instructions, and stay anchored to its attention marker.
func TestGitHubReconcilePromptRedactsPriorResolvedReply(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)

	reply := func(text string) {
		t.Helper()
		raw, err := json.Marshal(payload{Text: text})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, raw)
			return err
		}); err != nil {
			t.Fatalf("apply reply: %v", err)
		}
	}
	askForInput := func() {
		t.Helper()
		current, err := db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput,
			Prompt: "What should change?"}, current); err != nil {
			t.Fatalf("open needs_input: %v", err)
		}
	}
	askForInput()
	reply(historyPriorOne + "\n" + historyPriorTwo)
	askForInput()
	reply(historyLatest)

	// The prior reply survives only as a resolved response now; the task row
	// carries the overwriting reply.
	replies, err := db.ResolvedReplies(ctx, task.ID, 10)
	if err != nil || len(replies) != 2 || replies[0] != historyLatest ||
		replies[1] != historyPriorOne+"\n"+historyPriorTwo {
		t.Fatalf("fixture precondition — resolved replies = %q (err=%v)", replies, err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.ReplyText != historyLatest {
		t.Fatalf("fixture precondition — task reply = %q (err=%v)", current.ReplyText, err)
	}

	if current, err = db.UpdateTask(ctx, task.ID, current.State, func(task *store.Task) error {
		task.State = store.Merging
		task.PendingEffect = "merge:abc123"
		task.ReviewedSHA = "abc123"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cause := "Merge delivery failed while the human had said " + historyPriorTwo + " earlier"
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired,
		Prompt: cause}, current); err != nil {
		t.Fatal(err)
	}

	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("reconcile prompt not posted: err=%v posts=%d", err, fake.posts)
	}
	body := fake.comments[0].Body
	for _, banned := range []string{
		historyPriorOne, historyPriorTwo, "earlier private instruction", "replaced conversation",
		historyLatest, "latest answer",
	} {
		if strings.Contains(body, banned) {
			t.Fatalf("reconcile prompt leaked historical private text %q:\n%s", banned, body)
		}
	}
	for _, want := range []string{
		"Merge delivery failed while the human had said", // the meaningful reason survives
		"[REDACTED]",
		"After checking the result, reply with `/resume` or `/resolve-unmerged`.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("reconcile prompt lost %q:\n%s", want, body)
		}
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMarkerLine(body, attentionMarker(attention)) {
		t.Fatalf("sanitized prompt lost the attention anchor marker:\n%s", body)
	}
}

// TestGitHubReconcilePromptWithoutHistoryKeepsLegacySanitization pins the
// legacy behavior: a task whose replies never entered the durable attention
// history keeps sanitizing the live reply alone — the meaningful cause stays
// readable and nothing fails closed.
func TestGitHubReconcilePromptWithoutHistoryKeepsLegacySanitization(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	private := "current private reply that never reached the durable history"
	current, err := db.UpdateTask(ctx, task.ID, store.NeedsInput, func(task *store.Task) error {
		task.State = store.Merging
		task.PendingEffect = "merge:abc123"
		task.ReviewedSHA = "abc123"
		task.ReplyText = private
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired,
		Prompt: "Merge failed after the human said " + private + " and stopped"}, current); err != nil {
		t.Fatal(err)
	}
	if replies, err := db.ResolvedReplies(ctx, task.ID, 10); err != nil || len(replies) != 0 {
		t.Fatalf("fixture precondition — resolved replies = %q (err=%v)", replies, err)
	}

	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("reconcile prompt not posted: err=%v posts=%d", err, fake.posts)
	}
	body := fake.comments[0].Body
	if strings.Contains(body, private) || strings.Contains(body, "[withheld:") {
		t.Fatalf("legacy reconcile prompt leaked private text or failed closed:\n%s", body)
	}
	for _, want := range []string{
		"Merge failed after the human said", // the meaningful reason survives
		"[REDACTED]",
		"After checking the result, reply with `/resume` or `/resolve-unmerged`.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("legacy reconcile prompt lost %q:\n%s", want, body)
		}
	}
}
