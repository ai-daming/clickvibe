package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorkerSpawnRechecksLeadInputAfterPreparingWorktree(t *testing.T) {
	const stop = "Stop. Do not start another Worker."
	var prepared Workspace
	var preparedID string
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		create := h.c.config.CreateWorker
		h.c.config.CreateWorker = func(ctx context.Context, id string) (Workspace, error) {
			ws, err := create(ctx, id)
			if err != nil {
				return ws, err
			}
			if preparedID == "" {
				prepared, preparedID = ws, id
				return ws, dialogueReply(ctx, h.db, h.task.ID, stop)
			}
			return ws, nil
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"}); !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn after committed reply: %v", err)
	}
	if preparedID == "" {
		t.Fatal("test did not reach worktree preparation")
	}
	if _, err := os.Stat(prepared.Dir); !os.IsNotExist(err) {
		t.Fatalf("prepared worktree was not removed: %v", err)
	}
	if _, err := h.db.Actor(h.ctx, h.task.ID, preparedID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale worker actor was committed: %v", err)
	}
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, preparedID); err != nil || len(turns) != 0 || len(h.worker) != 0 {
		t.Fatalf("stale spawn admitted %d turns and %d drivers: %v", len(turns), len(h.worker), err)
	}
	if prompt := nextValue(t, h.ctx, lead.steers); !strings.Contains(prompt, stop) {
		t.Fatalf("Lead steer omitted the stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	h.startWorker(t, "updated plan", "allowed.txt")
}

func TestWorkerAdmissionRejectsUnseenReplyAndAllowsRecovery(t *testing.T) {
	h := newControllerHarness(t, time.Minute)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	idle, idleDriver := h.startWorker(t, "idle", "idle.txt")
	idleDriver.finish(t, "completed")
	h.awaitActor(t, idle.WorkerID, store.ActorIdle)
	h.awaitLeadMailboxEmpty(t)
	active, activeDriver := h.startWorker(t, "active", "active.txt")
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()

	const stop = "Stop assigning Workers until you have reviewed this."
	if err := dialogueReply(h.ctx, h.db, h.task.ID, stop); err != nil {
		t.Fatal(err)
	}
	nextValue(t, h.ctx, lead.rejected)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan", TargetFiles: []string{"new.txt"}}); !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn with unseen input: %v", err)
	}
	for _, worker := range []WorkerStatus{idle, active} {
		if _, err := h.c.Send(h.ctx, worker.WorkerID, "Stale steering", true); !errors.Is(err, errUndeliveredLeadInput) {
			t.Fatalf("send to %s with unseen input: %v", worker.WorkerID, err)
		}
		if pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(pending) != 0 {
			t.Fatalf("stale send was enqueued: %+v (%v)", pending, err)
		}
		if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(turns) != 1 {
			t.Fatalf("stale send started another turn: %+v (%v)", turns, err)
		}
	}
	if len(idleDriver.initial)+len(activeDriver.initial)+len(activeDriver.aborts)+len(activeDriver.steers)+len(h.worker) != 0 {
		t.Fatal("stale request started, steered, or interrupted a worker")
	}
	if _, err := h.c.Abort(h.ctx, active.WorkerID); err != nil {
		t.Fatalf("abort during pending stop: %v", err)
	}
	nextValue(t, h.ctx, activeDriver.aborts)
	if _, err := h.c.Close(h.ctx, active.WorkerID); err != nil {
		t.Fatalf("close during pending stop: %v", err)
	}
	h.awaitActor(t, active.WorkerID, store.ActorClosed)

	lead.finish(t, `{"status":"needs_input","question":"This stale decision must wait."}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, stop) {
		t.Fatalf("next Lead turn omitted the stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	if _, err := h.c.Send(h.ctx, idle.WorkerID, "Updated assignment", false); err != nil {
		t.Fatalf("send after Lead received input: %v", err)
	}
	if prompt := nextValue(t, h.ctx, idleDriver.initial); prompt != "Updated assignment" {
		t.Fatalf("resumed worker received %q", prompt)
	}
}

func TestWorkerReplacementRequiresFreshCommandAfterLeadInput(t *testing.T) {
	const stop = "Stop before starting the replacement turn."
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Answer = func(*store.Tx, leadResult) error { return nil }
		h.c.config.WorkerChanges = func(ctx context.Context, _ store.Actor, success bool, _ []PeerScope) ([]string, []string, error) {
			// An admitted interrupt can finish just as a new human reply arrives.
			if success {
				return nil, nil, nil
			}
			return nil, nil, dialogueReply(ctx, h.db, h.task.ID, stop)
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, session := h.startWorker(t, "interruptible", "work.txt")
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()

	status, err := h.c.Send(h.ctx, worker.WorkerID, "Replacement assignment", true)
	if err != nil || status.Delivery != "queued" {
		t.Fatalf("replacement did not stay queued: %+v (%v)", status, err)
	}
	nextValue(t, h.ctx, session.aborts)
	nextValue(t, h.ctx, lead.rejected)
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil || len(turns) != 1 || turns[0].Status != store.TurnAborted || len(session.initial) != 0 {
		t.Fatalf("replacement started before the stop reached Lead: %+v (%v)", turns, err)
	}
	if pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID)); err != nil ||
		len(pending) != 1 || pending[0].Kind != store.MailboxHumanReply {
		t.Fatalf("deferred start emitted a Worker failure or dropped the reply: %+v (%v)", pending, err)
	}

	lead.finish(t, `{"status":"needs_input","question":"This stale decision must wait."}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, stop) {
		t.Fatalf("Lead did not receive stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	inputTurn := h.lastTurn(t, store.LeadActorID(h.task.ID))
	lead.finish(t, `{"status":"answer","summary":"Stop received."}`)
	nextValue(t, h.ctx, lead.initial) // The existing continuation nudge follows the persisted answer.
	if _, err := h.db.OpenAttention(h.ctx, h.task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("superseded assignment created a human attention: %v", err)
	}
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil ||
		len(turns) != 1 || len(session.initial)+len(session.steers) != 0 {
		t.Fatalf("before explicit continuation: turns=%d prompts=%d err=%v", len(turns), len(session.initial)+len(session.steers), err)
	}
	assertWorkerMailboxOrder(t, h, worker.WorkerID, inputTurn.ID, "Replacement assignment", "")
	if status, err := h.c.Status(h.ctx, worker.WorkerID); err != nil || !strings.Contains(status.Summary, "fresh cv-worker send") {
		t.Fatalf("superseded work unavailable in Worker status: %+v (%v)", status, err)
	}
	if _, err := h.c.Send(h.ctx, worker.WorkerID, "Fresh assignment", false); err != nil {
		t.Fatal(err)
	}
	if prompt := nextValue(t, h.ctx, session.initial); prompt != "Fresh assignment" {
		t.Fatalf("replacement prompt: %q", prompt)
	}
	session.finish(t, "continued")
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil ||
		len(turns) != 2 || turns[1].Status != store.TurnDone || len(session.initial)+len(session.steers) != 0 {
		t.Fatalf("after explicit continuation: turns=%+v extra prompts=%d err=%v", turns, len(session.initial)+len(session.steers), err)
	}
	assertWorkerMailboxOrder(t, h, worker.WorkerID, inputTurn.ID, "Replacement assignment", "Fresh assignment")
	t.Log("replacement prompts before receipt/after receipt and answer=0, explicit prompts=1, original turns=1, final turns=2")
}

func assertWorkerMailboxOrder(t *testing.T, h *controllerHarness, workerID string, leadTurnID int64, staleText, freshText string) {
	t.Helper()
	rows, err := h.db.ListActorMessages(h.ctx, h.task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var stale, human, fresh store.ActorMessage
	for _, row := range rows {
		if row.ToActorID == store.LeadActorID(h.task.ID) && (row.Kind == store.MailboxHumanReply || row.Kind == store.MailboxSteer) {
			human = row
		}
		if row.ToActorID != workerID {
			continue
		}
		var body map[string]string
		if err := json.Unmarshal(row.Payload, &body); err != nil {
			t.Fatal(err)
		}
		switch body["message"] {
		case staleText:
			if stale.ID != 0 {
				t.Fatal("stale command duplicated")
			}
			stale = row
		case freshText:
			if fresh.ID != 0 {
				t.Fatal("fresh command duplicated")
			}
			fresh = row
		}
	}
	if stale.ID == 0 || stale.ID >= human.ID || stale.Status != "dropped" || !stale.DeliveredAt.IsZero() || human.Status != "delivered" {
		t.Fatalf("stale and human mailbox disposition: stale=%+v human=%+v", stale, human)
	}
	if freshText != "" && (human.ID >= fresh.ID || fresh.Status != "delivered" || fresh.DeliveredAt.IsZero()) {
		t.Fatalf("fresh mailbox disposition: human=%+v fresh=%+v", human, fresh)
	}
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		inputs, err := tx.LeadTurnInputs(h.task.ID, leadTurnID)
		if err != nil {
			return err
		}
		var previous int64
		var receipts int
		for _, input := range inputs {
			if input.ID <= previous {
				return fmt.Errorf("Lead input IDs are out of order: %d after %d", input.ID, previous)
			}
			previous = input.ID
			if input.ID == human.ID {
				receipts++
			}
		}
		if receipts != 1 {
			return fmt.Errorf("unexpected Lead receipt for turn %d: %+v", leadTurnID, inputs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("ordered mailbox stale=%d:%s human=%d:%s fresh=%d:%s", stale.ID, stale.Status, human.ID, human.Status, fresh.ID, fresh.Status)
}

func TestWorkerSpawnBlockedCleanupFailureIsRedacted(t *testing.T) {
	const secret = "ghp_fixtureSecretToken123456789"
	const detail = "fixture worktree removal denied"
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		create := h.c.config.CreateWorker
		h.c.config.CreateWorker = func(ctx context.Context, id string) (Workspace, error) {
			ws, err := create(ctx, id)
			if err != nil {
				return ws, err
			}
			return ws, dialogueReply(ctx, h.db, h.task.ID, "Stop before starting work.")
		}
		h.c.config.RemoveWorker = func(context.Context, store.Actor) error {
			return errors.New(detail + "\n" + secret + strings.Repeat(" extra", 500))
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"})
	if !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn lost its admission failure: %v", err)
	}
	message := err.Error()
	if !strings.Contains(message, "Worker turn admission") || !strings.Contains(message, detail) ||
		strings.ContainsAny(message, "\r\n") || strings.Contains(message, secret) || len(message) > 500 {
		t.Fatalf("cleanup cause was missing or unsafe: %q", message)
	}
	if len(h.worker) != 0 {
		t.Fatal("blocked spawn started a Worker driver")
	}
}

type gatedWorkerSteer struct {
	*mockSession
	entered chan struct{}
	release chan error
}

func (d *gatedWorkerSteer) SendRunning(ctx context.Context, prompt string, mode SendMode) error {
	d.entered <- struct{}{}
	select {
	case err := <-d.release:
		if err != nil {
			return err
		}
		return d.mockSession.SendRunning(ctx, prompt, mode)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWorkerIssuedSteerAndQueuedSendAcrossHumanInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "acknowledged", want: "delivered"},
		{name: "uncertain", err: errors.New("fixture link failed\nghp_fixtureSecretToken123456789"), want: "dropped"},
		{name: "known_unsent", err: ErrSteerUnsupported, want: "dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}, 1), make(chan error, 1)
			h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
				factory := h.c.config.NewDriver
				h.c.config.NewDriver = func(role config.Role) (SessionDriver, error) {
					driver, err := factory(role)
					if role.Backend == "pi" && err == nil {
						driver = &gatedWorkerSteer{mockSession: driver.(*mockSession), entered: entered, release: release}
					}
					return driver, err
				}
			})
			lead := nextValue(t, h.ctx, h.lead)
			nextValue(t, h.ctx, lead.initial)
			worker, session := h.startWorker(t, "running", "work.txt")
			// The mock exposes its prompt before the controller settles its
			// launch operation. Start the steer after that acknowledgement.
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				rows, err := h.db.ListActorMessages(h.ctx, h.task.ID, 20)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) == 1 && rows[0].Status == "delivered" {
					break
				}
				nextValue(t, h.ctx, ticker.C)
			}
			first := make(chan workerResponse, 1)
			go func() {
				status, err := h.c.Send(h.ctx, worker.WorkerID, "in flight", false)
				first <- workerResponse{status: status, err: err}
			}()
			nextValue(t, h.ctx, entered)
			if status, err := h.c.Send(h.ctx, worker.WorkerID, "queued old work", false); err != nil || status.Delivery != "queued" {
				t.Fatalf("second command: %+v (%v)", status, err)
			}
			h.apply(t, "steer", "Stop queued work")
			if prompt := nextValue(t, h.ctx, lead.steers); prompt != "Stop queued work" {
				t.Fatalf("Lead received %q", prompt)
			}
			h.awaitLeadMailboxEmpty(t)
			inputTurn := h.lastTurn(t, store.LeadActorID(h.task.ID))
			release <- tc.err
			resp := nextValue(t, h.ctx, first)
			wantPrompts := 0
			if tc.err == nil {
				wantPrompts = 1
				if resp.err != nil || nextValue(t, h.ctx, session.steers) != "in flight" {
					t.Fatalf("issued steer result: %+v", resp)
				}
			} else if tc.want == "dropped" && !errors.Is(tc.err, ErrSteerUnsupported) {
				if !errors.Is(resp.err, tc.err) || resp.status.Delivery != "uncertain" ||
					strings.ContainsAny(resp.err.Error(), "\r\n") || strings.Contains(resp.err.Error(), "ghp_") {
					t.Fatalf("unsafe uncertain steer result: %+v", resp)
				}
			}
			// While held, closing remains valid. Await the stale disposition
			// before closing so the close itself cannot satisfy the assertion.
			for {
				status, err := h.c.Status(h.ctx, worker.WorkerID)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(status.Summary, "superseded") {
					break
				}
			}
			assertWorkerMailboxOrder(t, h, worker.WorkerID, inputTurn.ID, "queued old work", "")
			rows, err := h.db.ListActorMessages(h.ctx, h.task.ID, 20)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) < 2 || !strings.Contains(string(rows[1].Payload), "in flight") || rows[1].Status != tc.want {
				t.Fatalf("issued command disposition: %+v", rows)
			}
			if _, err := h.c.Abort(h.ctx, worker.WorkerID); err != nil {
				t.Fatal(err)
			}
			nextValue(t, h.ctx, session.aborts)
			if _, err := h.c.Close(h.ctx, worker.WorkerID); err != nil {
				t.Fatal(err)
			}
			turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID)
			if err != nil || len(turns) != 1 || len(session.initial)+len(session.steers)+len(entered) != 0 {
				t.Fatalf("Worker side effects: turns=%d prompts=%d extra sends=%d err=%v", len(turns), len(session.initial)+len(session.steers), len(entered), err)
			}
			t.Logf("in-flight prompts=%d queued prompts=0 Worker turns=1, issued=%s", wantPrompts, tc.want)
		})
	}
}

func TestWorkerDispatchAfterSQLiteReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, task, repo, root := newDetachedStore(t)
	workerID := "w-recovered"
	leadID := store.LeadActorID(task.ID)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		lead := newLeadActor(task.ID, repo, filepath.Join(root, "lead"), Workspace{Dir: root})
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		worker := store.Actor{ID: workerID, TaskID: task.ID, Role: "worker", Label: "recovered",
			Backend: "pi", WorktreePath: filepath.Join(root, "worker"), State: store.ActorIdle}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		// The first row models a recovered operation whose issue committed.
		// The other two were pending at shutdown, one from the legacy path.
		for _, cmd := range []struct{ text, kind string }{
			{"issued with no receipt", store.MailboxWorkerCommand},
			{"queued before restart", store.MailboxWorkerCommand},
			{"legacy before restart", store.MailboxSteer},
		} {
			msg, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: workerID,
				FromActorID: leadID, Kind: cmd.kind, Payload: json.RawMessage(fmt.Sprintf(`{"message":%q}`, cmd.text))})
			if err != nil {
				return err
			}
			if cmd.text == "issued with no receipt" {
				if err := tx.DropWorkerMessages(task.ID, workerID, []int64{msg.ID}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := dialogueReply(ctx, db, task.ID, "Stop work queued by the previous daemon"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lead, worker := newMockSession(), newMockSession()
	cfg := detachedConfig(db, task, repo, root, nil)
	cfg.Answer = func(*store.Tx, leadResult) error { return nil }
	cfg.NewDriver = func(role config.Role) (SessionDriver, error) {
		if role.Backend == "codex" {
			return lead, nil
		}
		return worker, nil
	}
	cfg.RemoveWorker = nil
	ctrl := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := ctrl.Run(ctx); exit <- controllerExit{result, err} }()
	defer func() { cancel(); <-ctrl.done }()
	if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, "Stop work queued") {
		t.Fatalf("restored Lead input: %q", prompt)
	}
	h := &controllerHarness{ctx: ctx, db: db, task: task, c: ctrl}
	h.awaitLeadMailboxEmpty(t)
	inputTurn := h.lastTurn(t, leadID)
	lead.finish(t, `{"status":"answer","summary":"Stop received after restart."}`)
	nextValue(t, ctx, lead.initial)
	if turns, err := db.ActorTurns(ctx, task.ID, workerID); err != nil || len(turns) != 0 || len(worker.initial) != 0 {
		t.Fatalf("recovered command replayed: turns=%d prompts=%d err=%v", len(turns), len(worker.initial), err)
	}
	if _, err := ctrl.Send(ctx, workerID, "explicit after restart", false); err != nil {
		t.Fatal(err)
	}
	if prompt := nextValue(t, ctx, worker.initial); prompt != "explicit after restart" {
		t.Fatalf("recovered Worker received %q", prompt)
	}
	worker.finish(t, "continued")
	h.awaitActor(t, workerID, store.ActorIdle)
	// The worker result is queued in the same transaction as the idle state.
	// Let the Lead receive it before completing the current turn.
	h.awaitLeadMailboxEmpty(t)
	for _, text := range []string{"queued before restart", "legacy before restart", "issued with no receipt"} {
		assertWorkerMailboxOrder(t, h, workerID, inputTurn.ID, text, "explicit after restart")
	}
	if turns, err := db.ActorTurns(ctx, task.ID, workerID); err != nil || len(turns) != 1 || len(worker.initial) != 0 {
		t.Fatalf("fresh command duplicated: turns=%d extra prompts=%d err=%v", len(turns), len(worker.initial), err)
	}
	lead.finish(t, doneVerdict())
	if out := nextValue(t, ctx, exit); out.err != nil {
		t.Fatal(out.err)
	}
	t.Log("after SQLite reopen: recovered turns=0 prompts=0, explicit turns=1 prompts=1")
}

func TestWorkerAdoptedWithPendingCommandChecksRecoveredMailbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, task, repo, root := newDetachedStore(t)
	leadID := store.LeadActorID(task.ID)
	actor := store.Actor{ID: "w-adopted", TaskID: task.ID, Role: "worker", Label: "adopted",
		Backend: "pi", WorktreePath: root, State: store.ActorIdle}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		lead := newLeadActor(task.ID, repo, filepath.Join(root, "lead"), Workspace{Dir: root})
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		if err := tx.StartActorTurn(&turn, func(t *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(filepath.Join(root, "logs"), task, actor, t, "original")
			if err != nil {
				return err
			}
			return log.Close()
		}); err != nil {
			return err
		}
		_, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: actor.ID,
			FromActorID: leadID, Kind: store.MailboxWorkerCommand, Interrupt: true,
			Payload: json.RawMessage(`{"message":"old command for the adopted Worker"}`)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := dialogueReply(ctx, db, task.ID, "Stop the pending replacement"); err != nil {
		t.Fatal(err)
	}
	lead, worker := newMockDetached(), newMockDetached()
	worker.mockSession.running = true
	ready := make(chan error, 1)
	cfg := detachedConfig(db, task, repo, root, func(err error) { ready <- err })
	cfg.RemoveWorker = nil
	cfg.Detached = &DetachedSessions{
		New: func(ShimIdentity) DetachableSession { return lead },
		Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
			if meta.ActorID != actor.ID || anchor != turnAnchor(&turn) {
				return nil, fmt.Errorf("unexpected adopted actor %s anchor %s", meta.ActorID, anchor)
			}
			return worker, nil
		},
	}
	cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "worker"}}
	cfg.CheckPendingDelivery = true
	ctrl := NewTaskController(cfg)
	go func() { _, _ = ctrl.Run(ctx) }()
	defer func() { cancel(); <-ctrl.done }()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatal(err)
	}
	nextValue(t, ctx, lead.initial)
	h := &controllerHarness{ctx: ctx, db: db, task: task, c: ctrl}
	h.awaitLeadMailboxEmpty(t)
	if turns, err := db.ActorTurns(ctx, task.ID, actor.ID); err != nil || len(turns) != 1 ||
		len(worker.initial)+len(worker.steers)+len(worker.aborts) != 0 {
		t.Fatalf("adopted Worker was disturbed: turns=%d prompts=%d steers=%d aborts=%d err=%v",
			len(turns), len(worker.initial), len(worker.steers), len(worker.aborts), err)
	}
	worker.finish(t, "original turn completed")
	h.awaitActor(t, actor.ID, store.ActorIdle)
	inputTurn := h.lastTurn(t, leadID)
	if _, err := ctrl.Send(ctx, actor.ID, "explicit after adoption", false); err != nil {
		t.Fatal(err)
	}
	if prompt := nextValue(t, ctx, worker.initial); prompt != "explicit after adoption" {
		t.Fatalf("adopted Worker received %q", prompt)
	}
	worker.finish(t, "continued")
	h.awaitActor(t, actor.ID, store.ActorIdle)
	assertWorkerMailboxOrder(t, h, actor.ID, inputTurn.ID, "old command for the adopted Worker", "explicit after adoption")
	if turns, err := db.ActorTurns(ctx, task.ID, actor.ID); err != nil || len(turns) != 2 ||
		len(worker.initial)+len(worker.steers)+len(worker.aborts) != 0 {
		t.Fatalf("unexpected extra adoption work: turns=%d extra prompts=%d err=%v", len(turns), len(worker.initial)+len(worker.steers), err)
	}
	t.Log("adopted Worker preserved original turn, recovered command prompts=0 aborts=0, explicit prompts=1, total turns=2")
}

// startPiFallbackController starts one detached controller whose Worker role
// carries the opt-in Pi backup model, with the Lead served by the mock
// detached session and Workers running the real managed Pi launcher. Options
// run before Run starts, so any value they configure stays immutable while
// the controller's own event loop owns it.
func startPiFallbackController(t *testing.T, cli CLI, ds *DetachedSessions, options ...func(*TaskController)) (*TaskController, *store.Store, store.Task) {
	t.Helper()
	db, task, repo, root := newDetachedStore(t)
	repo.Roles.Worker.Model = "zai-coding-cn/glm-5.3-flash"
	repo.Roles.Worker.FallbackModel = "deepseek/deepseek-flash"
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan error, 1)
	cfg := detachedConfig(db, task, repo, root, func(err error) { ready <- err })
	cfg.Detached = ds
	c := NewTaskController(cfg)
	for _, option := range options {
		option(c)
	}
	exit := make(chan error, 1)
	go func() { _, err := c.Run(ctx); exit <- err }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-exit:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		case <-time.After(8 * time.Second):
			t.Error("controller did not shut down")
		}
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("controller did not become ready")
	}
	return c, db, task
}

// TestWorkerPiFallbackFailureDeliversOneLeadResult drives the real controller
// Worker entry with real Pi 1.7.0 RPC and fixed loopback providers: when both
// routes answer with rate limit evidence, exactly one Worker failure reaches
// the Lead result mailbox naming both models with one bounded redacted cause
// each, and the actor is failed.
func TestWorkerPiFallbackFailureDeliversOneLeadResult(t *testing.T) {
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	var zaiRequests, deepseekRequests atomic.Int32
	zai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		zaiRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"code":"1302","message":"busy"}}`)
	}))
	defer zai.Close()
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		deepseekRequests.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, "Too many requests")
	}))
	defer deepseek.Close()
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zai.URL+"/v1", deepseek.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(2)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ds := NewDetachedSessions(cli, runtimeDir, binary)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		return newSession(id)
	}
	c, db, task := startPiFallbackController(t, cli, ds)

	spawnCtx, stopSpawn := context.WithTimeout(t.Context(), 5*time.Second)
	status, err := c.Spawn(spawnCtx, WorkerSpec{Label: "fallback", Prompt: "Use the model fixture.", TargetFiles: []string{"fallback"}})
	stopSpawn()
	if err != nil || status.State != store.ActorRunning {
		t.Fatalf("spawned %+v: %v", status, err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		actor, err := db.Actor(t.Context(), task.ID, status.WorkerID)
		if err != nil {
			t.Fatal(err)
		}
		if actor.State == store.ActorFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not fail in time: %+v", actor)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Exactly one Worker failure reaches the Lead result mailbox for this
	// specific Worker turn, naming both models with two independent bounded
	// redacted limit causes (the primary's structured 1302 code and the
	// backup's plain HTTP 429).
	var stalledPayload json.RawMessage
	failed, err := db.ListActorMessages(t.Context(), task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range failed {
		if message.Kind != "worker_failed" || message.ToActorID != store.LeadActorID(task.ID) {
			continue
		}
		if stalledPayload != nil {
			t.Fatalf("Lead received a second worker_failed result: %s", message.Payload)
		}
		var body struct {
			WorkerID string `json:"worker_id"`
			Summary  string `json:"summary"`
		}
		if json.Unmarshal(message.Payload, &body) != nil {
			t.Fatalf("worker_failed payload = %s", message.Payload)
		}
		if body.WorkerID != status.WorkerID {
			t.Fatalf("worker_failed result belongs to %s, want %s", body.WorkerID, status.WorkerID)
		}
		summary := body.Summary
		for _, want := range []string{
			"zai-coding-cn/glm-5.3-flash: HTTP 429 provider rate limit (code 1302)",
			"deepseek/deepseek-flash: HTTP 429 provider rate limit",
		} {
			if !strings.Contains(summary, want) {
				t.Fatalf("Lead mailbox summary missing independent cause %s: %q", want, summary)
			}
		}
		if strings.ContainsFunc(summary, unicode.IsControl) || len(summary) > 300 || strings.Contains(summary, "fixture-key") {
			t.Fatalf("Lead mailbox summary is not one bounded redacted line: %q", summary)
		}
		stalledPayload = message.Payload
	}
	if stalledPayload == nil {
		t.Fatal("no worker_failed message reached the Lead mailbox")
	}
	if got := int(zaiRequests.Load()); got != 1 {
		t.Fatalf("primary requests = %d, want 1 armed attempt", got)
	}
	if got := int(deepseekRequests.Load()); got != 1 {
		t.Fatalf("backup requests = %d, want 1 armed attempt", got)
	}
	// The daemon persisted the shared cooldown for both physical models.
	data, err := os.ReadFile(shared)
	if err != nil || !strings.Contains(string(data), "deepseek/deepseek-flash") {
		t.Fatalf("shared cooldown file = %s, %v", data, err)
	}
}

// awaitWorkerState polls the actor until it reaches the wanted state.
func awaitWorkerState(t *testing.T, db *store.Store, task store.Task, workerID, state string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		actor, err := db.Actor(t.Context(), task.ID, workerID)
		if err != nil {
			t.Fatal(err)
		}
		if actor.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker %s did not reach %s in time: %+v", workerID, state, actor)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// leadWorkerFinished returns the summary of the worker_finished message a
// worker delivered to the Lead result mailbox.
func leadWorkerFinished(t *testing.T, db *store.Store, task store.Task) string {
	t.Helper()
	messages, err := db.ListActorMessages(t.Context(), task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	summary := ""
	for _, message := range messages {
		if message.Kind != "worker_finished" || message.ToActorID != store.LeadActorID(task.ID) {
			continue
		}
		var body struct {
			Summary string `json:"summary"`
		}
		if json.Unmarshal(message.Payload, &body) != nil {
			t.Fatalf("worker_finished payload = %s", message.Payload)
		}
		summary = body.Summary
	}
	return summary
}

// TestWorkerPiFallbackSuccessSharedCooldownAndExpiry drives the real
// controller Worker entry with real Pi 1.7.0 and fixed loopback providers:
// a Worker that hits a definite rate limit after one completed tool effect
// delivers its successful result through the Lead mailbox with the effect
// performed once; a second Worker in the same daemon observes the shared
// cooldown and skips the primary before any inference; after expiry a third
// Worker prefers the recovered primary.
func TestWorkerPiFallbackSuccessSharedCooldownAndExpiry(t *testing.T) {
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	var zaiRequests, deepseekRequests atomic.Int32
	zai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := zaiRequests.Add(1)
		switch {
		case n == 1:
			writePiFixtureStream(w, `{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo once >> tool-count\"}"}}]}`, "tool_calls")
		case n == 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"1302","message":"busy"}}`)
		default:
			writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
		}
	}))
	defer zai.Close()
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		deepseekRequests.Add(1)
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	}))
	defer deepseek.Close()
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zai.URL+"/v1", deepseek.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	// Regression: a relative state path used to hand the launcher the same
	// relative cooldown location, which detached Pi resolved against each
	// Worker worktree instead of the daemon directory, so Worker B never saw
	// Worker A's evidence. The daemon must resolve one absolute location
	// shared by its own reader and every shim-side writer.
	t.Chdir(t.TempDir())
	const state = "state"
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(state, "pi-cooldown.json")
	turns := NewPiTurns(2)
	turns.cooldown = newPiCooldown(shared)
	if resolved := turns.cooldown.path(); !filepath.IsAbs(resolved) {
		t.Fatalf("cooldown path %q is not daemon-absolute", resolved)
	}
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ds := NewDetachedSessions(cli, runtimeDir, binary)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		return newSession(id)
	}
	c, db, task := startPiFallbackController(t, cli, ds)
	spawn := func(label string) store.Actor {
		spawnCtx, stopSpawn := context.WithTimeout(t.Context(), 5*time.Second)
		status, err := c.Spawn(spawnCtx, WorkerSpec{Label: label, Prompt: "Use the model fixture.", TargetFiles: []string{label}})
		stopSpawn()
		if err != nil || status.State != store.ActorRunning {
			t.Fatalf("spawned %+v: %v", status, err)
		}
		actor, err := db.Actor(t.Context(), task.ID, status.WorkerID)
		if err != nil {
			t.Fatal(err)
		}
		return actor
	}

	// Worker A: tool effect runs once, the follow-up request hits a definite
	// 1302 limit, and the backup completes the turn successfully.
	a := spawn("fallback-a")
	awaitWorkerState(t, db, task, a.ID, store.ActorIdle)
	if got, err := os.ReadFile(filepath.Join(a.WorktreePath, "tool-count")); err != nil || string(got) != "once\n" {
		t.Fatalf("tool effect = %q, %v", got, err)
	}
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "fixture success") {
		t.Fatalf("Lead mailbox worker_finished summary = %q", summary)
	}
	if got := int(zaiRequests.Load()); got != 2 {
		t.Fatalf("primary requests = %d, want tool loop plus one armed attempt", got)
	}
	data, err := os.ReadFile(shared)
	if err != nil || !strings.Contains(string(data), "zai-coding-cn/glm-5.3-flash") {
		t.Fatalf("cooldown file = %s, %v", data, err)
	}

	// Worker B in the same daemon skips the cooled primary before any
	// inference and completes on the backup.
	before := int(zaiRequests.Load())
	b := spawn("fallback-b")
	awaitWorkerState(t, db, task, b.ID, store.ActorIdle)
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "fixture success") {
		t.Fatalf("Worker B Lead summary = %q", summary)
	}
	if got := int(zaiRequests.Load()); got != before {
		t.Fatalf("cooled primary consulted for Worker B: zai=%d", got)
	}

	// After the shared cooldown expires, Worker C prefers the recovered
	// primary.
	expired := fmt.Sprintf(`{"entries":{"zai-coding-cn/glm-5.3-flash":{"until":%d,"cause":"expired"}}}`, time.Now().Add(-time.Second).UnixMilli())
	if err := os.WriteFile(shared, []byte(expired), 0600); err != nil {
		t.Fatal(err)
	}
	cBefore := int(zaiRequests.Load())
	dBefore := int(deepseekRequests.Load())
	cc := spawn("fallback-c")
	awaitWorkerState(t, db, task, cc.ID, store.ActorIdle)
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "primary recovered") {
		t.Fatalf("Worker C Lead summary = %q; zai=%d->%d deepseek=%d->%d",
			summary, cBefore, zaiRequests.Load(), dBefore, deepseekRequests.Load())
	}
	if got := int(zaiRequests.Load()); got != cBefore+1 || int(deepseekRequests.Load()) != dBefore {
		t.Fatalf("expired cooldown routing zai=%d->%d deepseek=%d->%d", cBefore, zaiRequests.Load(), dBefore, deepseekRequests.Load())
	}
}

// TestWorkerPiFallbackTurnTimeoutStopsAndFreesSlot drives the controller's
// own event loop against a real Pi Worker whose loopback provider hangs in
// flight: the pre-start total turn deadline expires inside the controller's
// serial loop, which aborts the turn exactly once, delivers exactly one
// terminal stalled result to the Lead, makes no further inference, and lets
// a fresh Worker reuse the same PiTurns slot. The test never touches
// controller-owned state from its own goroutine.
func TestWorkerPiFallbackTurnTimeoutStopsAndFreesSlot(t *testing.T) {
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	release := make(chan struct{})
	var zaiRequests, deepseekRequests atomic.Int32
	zai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if zaiRequests.Add(1) == 1 {
			// Hold the first inference in flight until the deadline aborts it.
			<-release
		}
		writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
	}))
	defer zai.Close()
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		deepseekRequests.Add(1)
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	}))
	defer deepseek.Close()
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zai.URL+"/v1", deepseek.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	// A single PiTurns slot proves the fresh Worker reuses the timed-out
	// Worker's slot rather than a second one.
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ds := NewDetachedSessions(cli, runtimeDir, binary)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		return newSession(id)
	}
	// A short turn deadline is fixed before Run starts and stays immutable
	// while the controller's serial loop owns it; it must stay longer than
	// real Pi startup plus the first provider call.
	const turnTimeout = 8 * time.Second
	c, db, task := startPiFallbackController(t, cli, ds, func(c *TaskController) {
		c.workerTurnLimit = turnTimeout
	})

	spawnCtx, stopSpawn := context.WithTimeout(t.Context(), 5*time.Second)
	status, err := c.Spawn(spawnCtx, WorkerSpec{Label: "timeout", Prompt: "Use the model fixture.", TargetFiles: []string{"timeout"}})
	stopSpawn()
	if err != nil || status.State != store.ActorRunning {
		t.Fatalf("spawned %+v: %v", status, err)
	}
	// Wait only on the test-owned provider counter: the in-flight request
	// proves the turn started and the deadline is armed on the controller's
	// own loop, which fires it without any direct state access from here.
	deadline := time.Now().Add(40 * time.Second)
	for int(zaiRequests.Load()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("provider never saw the in-flight inference")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The controller's event loop expires the total turn deadline on its
	// own: the held inference keeps the turn running past turnTimeout while
	// the Lead stays well inside its idle reclaim window.
	awaitWorkerState(t, db, task, status.WorkerID, store.ActorFailed)

	// Exactly one terminal stalled result reached the Lead, and no provider
	// saw an additional attempt after the timeout.
	var stalled int
	messages, err := db.ListActorMessages(t.Context(), task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.ToActorID == store.LeadActorID(task.ID) && message.Kind == "worker_stalled" {
			stalled++
		}
	}
	if stalled != 1 {
		t.Fatalf("Lead stalled results = %d, want exactly one", stalled)
	}
	if got := int(zaiRequests.Load()); got != 1 || int(deepseekRequests.Load()) != 0 {
		t.Fatalf("attempts after timeout zai=%d deepseek=%d", got, deepseekRequests.Load())
	}

	// Release the provider and prove the slot was freed: a fresh Worker
	// completes through the same single PiTurns slot.
	close(release)
	spawnCtx2, stopSpawn2 := context.WithTimeout(t.Context(), 30*time.Second)
	nextStatus, err := c.Spawn(spawnCtx2, WorkerSpec{Label: "timeout-next", Prompt: "Use the model fixture.", TargetFiles: []string{"timeout-next"}})
	stopSpawn2()
	if err != nil || nextStatus.State != store.ActorRunning {
		t.Fatalf("fresh spawn %+v: %v", nextStatus, err)
	}
	awaitWorkerState(t, db, task, nextStatus.WorkerID, store.ActorIdle)
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "primary recovered") {
		t.Fatalf("fresh Worker Lead summary = %q", summary)
	}
}
