package audit

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// bindClassFixture pauses the seeded task through the same transaction shape
// the fresh pause producers use (state saves, the reserved cause ref binds in
// the creating pause transaction) and returns the open attention.
func bindClassFixture(t *testing.T, db *store.Store, task store.Task, cause error) store.Attention {
	t.Helper()
	var attention store.Attention
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		// One open attention per task: retire the previous case's pause first.
		if previous, err := tx.OpenAttention(task.ID); err == nil {
			if err := tx.ResolveAttention(previous, "control_api", ""); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState = store.Reconcile, store.Reviewing
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		ref := BindPauseCause(current, cause)
		if err := tx.NewReconcileAttention(current, "fixture pause prompt",
			map[string]string{store.AttentionCauseRef: ref}); err != nil {
			return err
		}
		attention, err = tx.OpenAttention(current.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return attention
}

// TestBindPauseCauseCarriesFailureClass pins the durable failure-class field
// of the versioned pause cause document: a cause carrying any of the three
// classes stores it beside the unchanged safe cause text, an unclassified
// cause stores no class at all, and the class reads back from the stored
// attention. A stored document whose class is not one of the three known
// values is unparseable evidence — every consumer renders metadata-only,
// exactly like any other validation failure.
func TestBindPauseCauseCarriesFailureClass(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)

	t.Run("waitable deadline keeps its cause and gains the class", func(t *testing.T) {
		attention := bindClassFixture(t, db, task,
			gitexec.WithFailureClass(context.DeadlineExceeded, gitexec.FailureWaitable))
		phase, cause, ok := PauseEvidence(attention)
		if !ok || phase != store.Reviewing || cause.String() != "interrupted: deadline exceeded" {
			t.Fatalf("PauseEvidence = %q %q ok=%v: cause text must stay unchanged", phase, cause.String(), ok)
		}
		if class, ok := PauseFailureClass(attention); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("PauseFailureClass = %q ok=%v, want waitable", class, ok)
		}
	})

	t.Run("needs-human cause carries needs_human", func(t *testing.T) {
		attention := bindClassFixture(t, db, task,
			gitexec.WithFailureClass(errors.New("fixture failure"), gitexec.FailureNeedsHuman))
		if _, cause, ok := PauseEvidence(attention); !ok || cause.String() == "" {
			t.Fatalf("classified payload must still validate: %q ok=%v", cause.String(), ok)
		}
		if class, ok := PauseFailureClass(attention); !ok || class != gitexec.FailureNeedsHuman {
			t.Fatalf("PauseFailureClass = %q ok=%v, want needs_human", class, ok)
		}
	})

	t.Run("deterministic cause carries deterministic", func(t *testing.T) {
		attention := bindClassFixture(t, db, task,
			gitexec.WithFailureClass(errors.New("fixture failure"), gitexec.FailureDeterministic))
		if _, cause, ok := PauseEvidence(attention); !ok || cause.String() == "" {
			t.Fatalf("classified payload must still validate: %q ok=%v", cause.String(), ok)
		}
		if class, ok := PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
	})

	t.Run("unclassified plain error stays classless", func(t *testing.T) {
		attention := bindClassFixture(t, db, task, errors.New("fixture plain failure"))
		if _, _, ok := PauseEvidence(attention); !ok {
			t.Fatal("unclassified payload must validate exactly as before")
		}
		if _, ok := PauseFailureClass(attention); ok {
			t.Fatal("an unclassified cause must not read back as carrying a class")
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(attention.ExternalRefs[store.AttentionCauseRef]), &fields); err != nil {
			t.Fatal(err)
		}
		if _, present := fields["class"]; present {
			t.Fatalf("unclassified payload stored a class field: %v", fields["class"])
		}
	})

	t.Run("unknown stored class renders metadata-only", func(t *testing.T) {
		attention := store.Attention{
			TaskID: task.ID, Kind: store.AttentionReconcile, Revision: 7,
			ExternalRefs: map[string]string{store.AttentionCauseRef: encodePauseCause(pauseCausePayload{
				Version: pauseCauseVersion, TaskID: task.ID, Revision: 7, Phase: store.Reviewing,
				Cause: "interrupted: deadline exceeded",
				Class: gitexec.FailureClass("mysterious"),
			})},
		}
		if _, _, ok := PauseEvidence(attention); ok {
			t.Fatal("an unknown class must invalidate the payload like any other validation failure")
		}
		if _, ok := PauseFailureClass(attention); ok {
			t.Fatal("an unknown class must not read back as a class")
		}
	})
}
