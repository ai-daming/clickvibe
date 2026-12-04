package hitl

// Regression coverage for review finding F11 on the HITL substitute prompt
// (issue #224): the prompt sanitizer composes transcript and credential
// coverage on the same normalized prompt, so a private reply that is itself
// a credential label cannot strand the value, and a credential inside a
// longer private transcript cannot strand its tail.

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// postReconcilePrompt opens one reconcile attention with prompt on a
// feedback-enabled comment channel and returns the single posted body.
func postReconcilePrompt(t *testing.T, ctx context.Context, db *store.Store, task store.Task, prompt string) string {
	t.Helper()
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: prompt}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("HITL tick: err=%v posts=%d", err, fake.posts)
	}
	return fake.comments[0].Body
}

// TestGitHubReconcilePromptMasksCredentialBehindLabelReply walks the real
// comment channel with a private reply that is itself a credential key: a
// sanitizer that redacted transcripts before credentials would erase the key
// evidence and publish the value behind it.
func TestGitHubReconcilePromptMasksCredentialBehindLabelReply(t *testing.T) {
	ctx, db, task := fixture(t, store.Merging)
	const secret = "syntheticHitlSecretValue61"
	task, err := db.UpdateTask(ctx, task.ID, store.Merging, func(task *store.Task) error {
		task.ReplyText = "password"
		task.PendingEffect = "merge:abc123"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body := postReconcilePrompt(t, ctx, db, task, `configuration excerpt {"password":"`+secret+`"}`)
	if strings.Contains(body, secret) || strings.Contains(body, "password") {
		t.Fatalf("HITL prompt leaked the stranded credential value behind a label reply:\n%s", body)
	}
	if !strings.Contains(body, "`/resolve-unmerged`") {
		t.Fatalf("HITL prompt lost the pending-effect recovery instruction:\n%s", body)
	}
}

// TestGitHubReconcilePromptCoversCredentialInsideTranscriptTail pins the
// reverse overlap: the secret sits inside a longer private transcript with a
// tail, so a credential-first ordering would erase the head of the transcript
// match and strand the private tail into the public prompt.
func TestGitHubReconcilePromptCoversCredentialInsideTranscriptTail(t *testing.T) {
	ctx, db, task := fixture(t, store.Merging)
	const secret = "syntheticHitlSecretValue62"
	transcript := "password=" + secret + " and a private tail note"
	task, err := db.UpdateTask(ctx, task.ID, store.Merging, func(task *store.Task) error {
		task.ReplyText = transcript
		task.PendingEffect = "merge:abc123"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body := postReconcilePrompt(t, ctx, db, task, "merge failed after: "+transcript)
	if strings.Contains(body, secret) || strings.Contains(body, "private tail note") || strings.Contains(body, "password=") {
		t.Fatalf("HITL prompt leaked a transcript tail stranded by the credential rule:\n%s", body)
	}
	if !strings.Contains(body, "merge failed after:") || !strings.Contains(body, "[REDACTED]") {
		t.Fatalf("HITL prompt lost the meaningful cause beside the redaction:\n%s", body)
	}
}
