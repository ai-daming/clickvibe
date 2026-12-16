package runner

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// A continued delivery round starts a fresh Lead: the continue transition
// leaves the Lead row blank idle with the earlier rounds' turn history, and
// the controller hydrates that row with the current round's configured
// identity and seeds a new control round with the full Lead prompt, instead
// of resuming the closed round's session.
func TestContinuedRoundStartsFreshLead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	db, task, repo, root := newDetachedStore(t)

	// Round one: a Lead session ran one successful turn and was closed by
	// the merge, exactly as closeLeadActorTerminal leaves it.
	err := db.Change(ctx, func(tx *store.Tx) error {
		lead := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), Workspace{Dir: root, BaseSHA: "lead-base"})
		lead.SessionID = "round-one-session"
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		turn.Status, turn.Summary = store.TurnDone, "round one partial"
		done := lead
		done.SessionID = "round-one-session"
		done.LastAction, done.LastSummary = leadDone, "round one partial"
		if err := tx.FinishActorTurn(&turn, done); err != nil {
			return err
		}
		closed := lead
		closed.State = store.ActorClosed
		if err := tx.SaveActor(&closed); err != nil {
			return err
		}
		task, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		task.State, task.PRNumber, task.PRURL, task.PartialDelivery =
			store.Merged, 17, "https://github.com/example/project/pull/17",
			&store.TaskPartialDelivery{TurnID: turn.ID, Remaining: "- [ ] 真实机构验收"}
		return tx.SaveTask(&task)
	})
	if err != nil {
		t.Fatal(err)
	}

	continued, err := db.ContinuePartialDeliveryRound(ctx, task.ID)
	if err != nil {
		t.Fatalf("continue: %v", err)
	}
	if continued.State != store.Queued || len(continued.DeliveryHistory) != 1 {
		t.Fatalf("continued task = %+v, want a fresh queued round with one finished round", continued)
	}
	leadID := store.LeadActorID(task.ID)
	reset, err := db.Actor(ctx, task.ID, leadID)
	if err != nil || reset.State != store.ActorIdle || reset.SessionID != "" ||
		reset.WorktreePath != "" || reset.BaseSHA != "" || reset.LastAction != "" {
		t.Fatalf("reset Lead actor = %+v (%v), want a blank idle row", reset, err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.ID != task.ID || claimed.State != store.Running {
		t.Fatalf("re-claim of the continued round: %t (%v)", ok, err)
	}

	lead := make(chan *mockSession, 8)
	cfg := detachedConfig(db, claimed, repo, root, func(error) {})
	cfg.NewDriver = func(role config.Role) (SessionDriver, error) {
		d := newMockSession()
		if role.Backend == repo.Roles.Lead.Backend {
			lead <- d
		}
		return d, nil
	}
	c := NewTaskController(cfg)
	go func() { _, _ = c.Run(ctx) }()

	var prompt string
	select {
	case session := <-lead:
		select {
		case prompt = <-session.initial:
		case <-ctx.Done():
			t.Fatalf("seeded Lead turn never received its prompt: %v", ctx.Err())
		}
	case <-ctx.Done():
		t.Fatalf("continued round never started a Lead session: %v", ctx.Err())
	}
	active, err := db.ActiveActorTurn(ctx, task.ID, leadID)
	if err != nil {
		t.Fatal(err)
	}
	if want := leadTurnPrompt(active.ID, cfg.LeadPrompt, WorkerCapacity{Limit: 3, Running: 0, Available: 3}); prompt != want {
		t.Fatalf("continued round prompt = %q, want the fresh Lead prompt %q", prompt, want)
	}

	fresh, err := db.Actor(ctx, task.ID, leadID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != store.ActorRunning || fresh.Backend != repo.Roles.Lead.Backend ||
		fresh.SessionDir != filepath.Join(root, "lead-sessions") ||
		fresh.WorktreePath != root || fresh.BaseSHA != "lead-base" || fresh.LastAction != "" {
		t.Fatalf("hydrated Lead actor = %+v, want the current round's fresh identity", fresh)
	}
	turns, err := db.ActorTurns(ctx, task.ID, leadID)
	if err != nil || len(turns) != 2 || turns[0].Summary != "round one partial" ||
		turns[1].TriggerKind != "initial" {
		t.Fatalf("lead turns = %+v (%v), want the round-one turn kept and one fresh seeded turn", turns, err)
	}
}
