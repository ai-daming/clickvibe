package runner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLeadDialogueRetainsOriginalAttention(t *testing.T) {
	for _, phase := range []string{store.NeedsInput, store.ReadyToMerge} {
		t.Run(phase, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx := t.Context()
			if err := db.Change(ctx, func(tx *store.Tx) error {
				current, err := tx.Task(task.ID)
				if err != nil {
					return err
				}
				current.State, current.PRNumber = phase, 42
				current.ReviewedSHA, current.ApprovedSHA = "fixture-head", "fixture-head"
				current.ReviewRounds = 1
				if phase == store.NeedsInput {
					current.ResumeState = store.Reviewing
					current.ReviewReport = `{"decision":"WAIT","baseline":"fixture-head","summary":"Waiting for decision","decisionBrief":"A human decision is required."}`
				}
				if err := tx.SaveTask(&current); err != nil {
					return err
				}
				return tx.NewAttention(current, phase, "Existing human decision")
			}); err != nil {
				t.Fatal(err)
			}
			original, err := db.OpenAttention(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, question := range []string{"What progress has been made?", "Please use shorter progress updates."} {
				body, _ := json.Marshal(map[string]any{"text": question, "attention_id": original.ID, "revision": original.Revision})
				if err := db.Change(ctx, func(tx *store.Tx) error {
					if current, err := tx.OpenAttention(task.ID); err == nil && current.ID != original.ID {
						// Still exercise the second dialogue turn on the baseline.
						body, _ = json.Marshal(map[string]any{"text": question, "attention_id": current.ID, "revision": current.Revision})
					}
					_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, body)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				current, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
				if err != nil || !claimed {
					t.Fatalf("claim=%v err=%v", claimed, err)
				}
				cfg := detachedConfig(db, current, repo, root, nil)
				cfg.Answer = func(tx *store.Tx, verdict leadResult) error {
					return (&Engine{}).routeLeadAnswer(tx, current, verdict)
				}
				session, exit, _ := runReplyLead(t, ctx, cfg)
				if prompt := nextValue(t, ctx, session.initial); !strings.Contains(prompt, question) {
					t.Fatalf("missing question in prompt: %q", prompt)
				}
				session.finish(t, `{"status":"answer","summary":"The existing decision is still open."}`)
				if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "answer" {
					t.Fatalf("answer outcome: %+v", got)
				}
			}
			latest, err := db.OpenAttention(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			events, _, resync, err := db.Events(ctx, cursor)
			if err != nil || resync {
				t.Fatalf("events resync=%v err=%v", resync, err)
			}
			var opened, changed, reviewing, merging int
			for _, event := range events {
				if event.Type == "attention.changed" {
					changed++
					var attention store.Attention
					if err := json.Unmarshal(event.Payload, &attention); err != nil {
						t.Fatal(err)
					}
					if attention.Status == "open" {
						opened++
					}
				}
				if event.Type == "task.updated" {
					var state struct {
						State string `json:"state"`
					}
					if err := json.Unmarshal(event.Payload, &state); err != nil {
						t.Fatal(err)
					}
					switch state.State {
					case store.Reviewing:
						reviewing++
					case store.Merging:
						merging++
					}
				}
			}
			t.Logf("attention ID %d -> %d, new=%d changes=%d, review rounds=%d additional review/merge transitions=%d/%d approval=%q",
				original.ID, latest.ID, opened, changed, current.ReviewRounds, reviewing, merging, current.ApprovedSHA)
			if latest.ID != original.ID || latest.Revision != original.Revision || opened != 0 || changed != 0 ||
				current.State != phase || current.ApprovedSHA != "fixture-head" || current.ReviewRounds != 1 || reviewing != 0 || merging != 0 {
				t.Fatal("ordinary dialogue changed the existing decision or review evidence")
			}
		})
	}
}
