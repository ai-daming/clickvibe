package store

import (
	"errors"
	"testing"
)

func TestShimProgressPublishesEachFrameEventOnce(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	const repo = "fixture/shim-progress"
	seedTasks(t, db, repo, Queued)
	task, found, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !found {
		t.Fatalf("claim: found %v, err %v", found, err)
	}
	run, err := db.StartRun(ctx, Run{Role: "reviewer", TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("event write failed")
	if err := db.recordProgressAt(ctx, run.ID, 5, 1, func(*Tx) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("failed progress = %v", err)
	}
	for _, event := range []struct {
		seq   uint64
		index uint32
	}{
		{5, 1}, {5, 1}, {5, 2}, {4, 8}, {6, 1}, {5, 3},
	} {
		err := db.RecordRunProgressAt(ctx, run, "replayed", 1, 2, map[string]any{"seq": event.seq}, event.seq, event.index)
		if err != nil {
			t.Fatal(err)
		}
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var progress int
	for _, event := range events {
		if event.Type == "run.progress" {
			progress++
		}
	}
	if progress != 3 {
		t.Fatalf("published %d progress events, want 3", progress)
	}
}
