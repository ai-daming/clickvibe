package runner

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestTalkCurrentTurnAndTeam(t *testing.T) {
	h := newControllerHarness(t, 0)
	c := h.c
	leadID := store.LeadActorID(h.task.ID)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)

	w1, _ := h.startWorker(t, "w1", "a.txt")
	w2, d2 := func() (WorkerStatus, *mockSession) {
		st, err := c.Spawn(h.ctx, WorkerSpec{Label: "w2", Prompt: "start w2", TargetFiles: []string{"b.txt"}})
		if err != nil {
			t.Fatalf("spawn w2: %v", err)
		}
		return st, nextValue(t, h.ctx, h.worker)
	}()
	nextValue(t, h.ctx, d2.initial)

	snap, err := c.Team(h.ctx, "")
	if err != nil {
		t.Fatalf("team: %v", err)
	}
	if snap.Lead.ActorID != leadID || snap.Self.ActorID != leadID {
		t.Fatalf("lead/self mismatch: %+v", snap)
	}
	if snap.WorkerCount != 2 || len(snap.Workers) != 2 {
		t.Fatalf("expected 2 workers, got count=%d len=%d", snap.WorkerCount, len(snap.Workers))
	}
	var workerIDs []string
	for _, member := range snap.Workers {
		workerIDs = append(workerIDs, member.ActorID)
	}
	if joined := strings.Join(workerIDs, ","); !strings.Contains(joined, w1.WorkerID) || !strings.Contains(joined, w2.WorkerID) {
		t.Fatalf("snapshot workers missing spawned ids: %v", workerIDs)
	}

	before, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, w2.WorkerID)
	if err != nil {
		t.Fatalf("w2 active turn: %v", err)
	}

	lead.finish(t, "plain current-turn text")
	h.awaitActor(t, leadID, store.ActorIdle)

	if _, err := c.Talk(h.ctx, w1.WorkerID, "lead", "req-literal", "你好美"); err != nil {
		t.Fatalf("talk literal lead: %v", err)
	}
	wake := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(wake, store.MailboxTalk) {
		t.Fatalf("unexpected talk kind in %q", wake)
	}
	if !strings.Contains(wake, w1.WorkerID) {
		t.Fatalf("expected sender %q in %q", w1.WorkerID, wake)
	}
	if !strings.Contains(wake, "你好美") {
		t.Fatalf("expected unicode payload, got %q", wake)
	}

	if _, err := c.Talk(h.ctx, "", w2.WorkerID, "req-w2", "reply to w2"); err != nil {
		t.Fatalf("lead->w2: %v", err)
	}
	if got := nextValue(t, h.ctx, d2.steers); !strings.Contains(got, "reply to w2") {
		t.Fatalf("expected lead->w2 steer, got %q", got)
	}

	if _, err := c.Talk(h.ctx, w1.WorkerID, w2.WorkerID, "req-peer", "peer to w2"); err != nil {
		t.Fatalf("w1->w2: %v", err)
	}
	if received := nextValue(t, h.ctx, d2.steers); !strings.Contains(received, "peer to w2") {
		t.Fatalf("expected peer steer, got %q", received)
	} else if !strings.Contains(received, w1.WorkerID) {
		t.Fatalf("expected peer sender %q in %q", w1.WorkerID, received)
	}

	after, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, w2.WorkerID)
	if err != nil {
		t.Fatalf("w2 active turn after steering: %v", err)
	}
	if after.ID != before.ID {
		t.Fatalf("active turn changed: %d vs %d", after.ID, before.ID)
	}

	if _, err := c.Talk(h.ctx, w1.WorkerID, w1.WorkerID, "req-self", "self"); err == nil {
		t.Fatalf("expected error for self talk")
	}
	if _, err := c.Talk(h.ctx, w1.WorkerID, "not-an-actor", "req-invalid", "x"); err == nil {
		t.Fatalf("expected error for invalid actor")
	}
}

func TestTalkIdleQueueAndReplay(t *testing.T) {
	h := newControllerHarness(t, 0)
	c := h.c
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)

	w1, d1 := h.startWorker(t, "w1", "a.txt")
	w2, d2 := func() (WorkerStatus, *mockSession) {
		st, err := c.Spawn(h.ctx, WorkerSpec{Label: "w2", Prompt: "start w2", TargetFiles: []string{"b.txt"}})
		if err != nil {
			t.Fatalf("spawn w2: %v", err)
		}
		return st, nextValue(t, h.ctx, h.worker)
	}()
	nextValue(t, h.ctx, d2.initial)

	d1.finish(t, "done")
	h.awaitActor(t, w1.WorkerID, store.ActorIdle)
	actor, err := h.db.Actor(h.ctx, h.task.ID, w1.WorkerID)
	if err != nil || actor.State != store.ActorIdle {
		t.Fatalf("w1 idle read: %+v (%v)", actor, err)
	}

	first, err := c.Talk(h.ctx, "", w1.WorkerID, "req-q", "queued chatter")
	if err != nil {
		t.Fatalf("first talk: %v", err)
	}
	if first.MessageID <= 0 || first.Delivery != "queued" {
		t.Fatalf("unexpected receipt %+v", first)
	}
	second, err := c.Talk(h.ctx, "", w1.WorkerID, "req-q", "queued chatter")
	if err != nil {
		t.Fatalf("replay talk: %v", err)
	}
	if first.MessageID != second.MessageID {
		t.Fatalf("replay should reuse message id: %d vs %d", first.MessageID, second.MessageID)
	}

	other, err := c.Talk(h.ctx, w2.WorkerID, w1.WorkerID, "req-q", "queued chatter")
	if err != nil {
		t.Fatalf("distinct sender same request id: %v", err)
	}
	if other.MessageID <= 0 || other.MessageID == first.MessageID {
		t.Fatalf("distinct sender should get distinct message id: %d vs %d", other.MessageID, first.MessageID)
	}

	if _, err := c.Talk(h.ctx, "", w1.WorkerID, "req-q", "changed text"); err == nil {
		t.Fatalf("expected rejection for changed payload on same sender+id")
	}

	actor, err = h.db.Actor(h.ctx, h.task.ID, w1.WorkerID)
	if err != nil || actor.State != store.ActorIdle {
		t.Fatalf("w1 should remain idle: %+v (%v)", actor, err)
	}

	if _, err := c.Send(h.ctx, w1.WorkerID, "explicit assignment", false); err != nil {
		t.Fatalf("send: %v", err)
	}
	got := nextValue(t, h.ctx, d1.initial)
	if !strings.Contains(got, "queued chatter") || !strings.Contains(got, "explicit assignment") {
		t.Fatalf("expected queued chatter and assignment, got %q", got)
	}
	if strings.Index(got, "queued chatter") >= strings.Index(got, "explicit assignment") {
		t.Fatalf("expected old chatter before the assignment, got %q", got)
	}
}

func TestTalkReplayAfterRecipientCloses(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, session := h.startWorker(t, "recipient", "work.txt")
	session.finish(t, "done")
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)

	receipt, err := h.c.Talk(h.ctx, "", worker.WorkerID, "retry", "a queued message")
	if err != nil || receipt.MessageID == 0 || receipt.Delivery != talkDeliveryQueued {
		t.Fatalf("initial receipt: %+v (%v)", receipt, err)
	}
	if _, err := h.c.Close(h.ctx, worker.WorkerID); err != nil {
		t.Fatal(err)
	}
	h.awaitActor(t, worker.WorkerID, store.ActorClosed)

	replay, err := h.c.Talk(h.ctx, "", worker.WorkerID, "retry", "a queued message")
	if err != nil || replay.MessageID != receipt.MessageID || replay.Delivery != talkUncertainDelivery {
		t.Fatalf("receipt after recipient closes: %+v (%v)", replay, err)
	}
	if _, err := h.c.Talk(h.ctx, "", worker.WorkerID, "new", "a new message"); err == nil {
		t.Fatal("closed recipient accepted a new talk")
	}
}

func TestTalkDuringPendingHumanSteer(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan error, 1)
	h := newControllerHarness(t, 0, func(h *controllerHarness) {
		factory := h.c.config.NewDriver
		h.c.config.NewDriver = func(role config.Role) (SessionDriver, error) {
			driver, err := factory(role)
			if role.Backend == "codex" && err == nil {
				driver = &gatedWorkerSteer{mockSession: driver.(*mockSession), entered: entered, release: release}
			}
			return driver, err
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	sender, _ := h.startWorker(t, "sender", "sender.txt")
	recipient, session := h.startWorker(t, "recipient", "recipient.txt")
	before, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, recipient.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	h.apply(t, "steer", "Hold the old assignment")
	nextValue(t, h.ctx, entered)

	if _, err := h.c.Talk(h.ctx, sender.WorkerID, recipient.WorkerID, "pending-steer", "independent talk"); err != nil {
		t.Fatal(err)
	}
	if got := nextValue(t, h.ctx, session.steers); !strings.Contains(got, "independent talk") {
		t.Fatalf("Worker received %q", got)
	}
	release <- nil
	if got := nextValue(t, h.ctx, lead.steers); got != "Hold the old assignment" {
		t.Fatalf("Lead received %q", got)
	}
	after, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, recipient.WorkerID)
	if err != nil || after.ID != before.ID {
		t.Fatalf("Worker turn changed from %d to %d (%v)", before.ID, after.ID, err)
	}
}
