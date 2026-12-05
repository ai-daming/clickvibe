package runner

import (
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLeadNeedsInputRedactsPersistedAttention(t *testing.T) {
	engine, task, _, _, _ := newReviewerFixture(t)
	ctx := t.Context()
	if _, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(task *store.Task) error {
		task.State = store.Running
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	verdict := leadResult{
		Question: "Registry authentication rejected because the token expired.\n" +
			"Rotate the registry credential. The log reported token opaqueFixtureValue01.",
		Options: []string{
			"Rotate token xY and retry.",
			"Replace registry_token='a2'.\nConfirm once the new token is active.",
		},
	}
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		return leadNeedsInput(tx, task.ID, verdict)
	}); err != nil {
		t.Fatal(err)
	}

	// Use a separate SQLite connection to read the committed attention.
	db, err := store.OpenReadOnly(filepath.Join(filepath.Dir(engine.LogRoot), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := "Registry authentication rejected because the token expired.\n" +
		"Rotate the registry credential. The log reported token [REDACTED].\n" +
		"- Rotate token [REDACTED] and retry.\n" +
		"- Replace registry_token='[REDACTED]'.\nConfirm once the new token is active."
	if attention.Kind != "needs_input" || attention.Prompt != want {
		t.Fatalf("persisted attention = %q, %q, want needs_input, %q", attention.Kind, attention.Prompt, want)
	}
}
