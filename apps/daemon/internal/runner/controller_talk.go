package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Delivery outcomes reported by Talk. queued is the durable mailbox write the
// watcher will deliver to the recipient's turn; delivered is a replay of a
// request whose committed message was already acknowledged; uncertain is a
// lost acknowledgement, where the caller must not resend blindly.
const (
	talkDeliveryQueued    = "queued"
	talkDeliveryDelivered = "delivered"
)

// talkUncertainDelivery marks a lost acknowledgement: the write may have
// committed, so the caller must not resend blindly.
const talkUncertainDelivery = "uncertain"

// TalkReceipt is the JSON contract returned by the talk IPC endpoint.
type TalkReceipt struct {
	MessageID int64  `json:"message_id"`
	Delivery  string `json:"delivery"`
}

// TeamSnapshot is the team-visible view of the task's actors. It deliberately
// omits raw last summaries, worktree paths, sessions, and tool details.
type TeamSnapshot struct {
	Lead           TeamMember     `json:"lead"`
	Self           TeamMember     `json:"self"`
	Workers        []TeamMember   `json:"workers"`
	WorkerCount    int            `json:"worker_count"`
	WorkerCapacity WorkerCapacity `json:"worker_capacity"`
}

// WorkerCapacity reports the task's effective Worker concurrency cap and the
// currently active/available Worker slots. It is always emitted, including zero.
type WorkerCapacity struct {
	Limit     int `json:"limit"`
	Running   int `json:"running"`
	Available int `json:"available"`
}

// TeamMember is one team-visible actor row.
type TeamMember struct {
	ActorID    string `json:"actor_id"`
	Role       string `json:"role"`
	Label      string `json:"label"`
	State      string `json:"state"`
	LastAction string `json:"last_action,omitempty"`
}

// Talk queues an agent-to-agent message. A Worker may talk to the Lead or to
// another Worker of this task, and the Lead may only talk to a direct Worker
// of this task. Talking never changes task state; it reuses the controller
// mailbox queue so the watcher wakes the recipient. Empty sender ids resolve
// to the canonical Lead.
func (c *TaskController) Talk(ctx context.Context, fromActorID, toActorID, requestID, message string) (TalkReceipt, error) {
	result := c.callWorker(ctx, workerCall{
		action: "talk", from: fromActorID, to: toActorID, requestID: requestID, message: message,
	})
	return result.talk, result.err
}

// Team returns the team-visible snapshot for the requesting actor.
func (c *TaskController) Team(ctx context.Context, requesterActorID string) (TeamSnapshot, error) {
	result := c.callWorker(ctx, workerCall{action: "team", from: requesterActorID})
	return result.team, result.err
}

func (c *TaskController) handleTeamCall(call workerCall) workerResponse {
	switch call.action {
	case "team":
		snapshot, err := c.teamSnapshot(call.from)
		return workerResponse{team: snapshot, err: err}
	case "talk":
		receipt, err := c.deliverTalk(call)
		return workerResponse{talk: receipt, err: err}
	}
	return workerResponse{err: errors.New("unknown team operation")}
}

func (c *TaskController) deliverTalk(call workerCall) (TalkReceipt, error) {
	from, to := call.from, call.to
	if from == "" {
		from = c.leadID
	}
	if to == "lead" {
		to = c.leadID
	}
	if strings.TrimSpace(call.requestID) == "" {
		return TalkReceipt{}, errors.New("talk requires a request id")
	}
	if strings.TrimSpace(call.message) == "" {
		return TalkReceipt{}, errors.New("talk requires a message")
	}
	var result store.TalkResult
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		task, err := tx.Task(c.task.ID)
		if err != nil {
			return err
		}
		result, err = tx.EnqueueTalk(&task, from, to, store.TalkPayload{Message: call.message, RequestID: call.requestID})
		return err
	})
	if err != nil {
		if c.ctx.Err() != nil {
			// The write may have committed before the acknowledgement was
			// lost, so a resend cannot be proven safe.
			return TalkReceipt{Delivery: talkUncertainDelivery}, err
		}
		return TalkReceipt{}, talkError(err)
	}
	return TalkReceipt{MessageID: result.MessageID, Delivery: talkDelivery(result.Status)}, nil
}

// talkDelivery maps the persisted mailbox status to the receipt contract. A
// replayed request reports the current status of its committed row, so a
// dropped message stays uncertain even when the caller retries.
func talkDelivery(status string) string {
	switch status {
	case "pending":
		return talkDeliveryQueued
	case "delivered":
		return talkDeliveryDelivered
	default:
		return talkUncertainDelivery
	}
}

// teamSnapshot renders the team-visible view for a known, open requester.
func (c *TaskController) teamSnapshot(requesterActorID string) (TeamSnapshot, error) {
	if requesterActorID == "" {
		requesterActorID = c.leadID
	}
	actors, err := c.config.Store.Actors(c.ctx, c.task.ID)
	if err != nil {
		return TeamSnapshot{}, err
	}
	requester, ok := actorByID(actors, requesterActorID)
	if !ok {
		return TeamSnapshot{}, fmt.Errorf("team requester %q is not an actor of this task", requesterActorID)
	}
	if requester.State == store.ActorClosed {
		return TeamSnapshot{}, fmt.Errorf("team requester %q is closed", requesterActorID)
	}
	if requester.Role != "lead" && requester.Role != "worker" {
		return TeamSnapshot{}, fmt.Errorf("team requester %q has an unsupported role", requesterActorID)
	}
	return c.snapshotForActors(actors, teamMember(requester)), nil
}

// snapshotForActors builds the shared Lead/self/Worker view from one actors
// read plus the caller's own row. A worker that is not persisted yet (a new
// spawn) is added from self with its intended state.
func (c *TaskController) snapshotForActors(actors []store.Actor, self TeamMember) TeamSnapshot {
	snapshot := TeamSnapshot{
		Lead: TeamMember{ActorID: c.leadID, Role: "lead", Label: "lead", State: store.ActorIdle},
		Self: self, Workers: make([]TeamMember, 0),
	}
	seenSelf := false
	extraRunning := 0
	for _, actor := range actors {
		if actor.ID == c.leadID {
			snapshot.Lead = teamMember(actor)
			continue
		}
		if actor.Role != "worker" || actor.State == store.ActorClosed {
			continue
		}
		member := teamMember(actor)
		if member.ActorID == self.ActorID {
			member, seenSelf = self, true
		}
		snapshot.Workers = append(snapshot.Workers, member)
	}
	if self.ActorID != "" && self.ActorID != c.leadID && self.Role == "worker" &&
		self.State != store.ActorClosed && !seenSelf {
		snapshot.Workers = append(snapshot.Workers, self)
		if self.State == store.ActorRunning {
			extraRunning = 1
		}
	}
	slices.SortStableFunc(snapshot.Workers, func(a, b TeamMember) int {
		if order := strings.Compare(a.ActorID, b.ActorID); order != 0 {
			return order
		}
		return strings.Compare(a.Label, b.Label)
	})
	snapshot.WorkerCount = len(snapshot.Workers)
	snapshot.WorkerCapacity = c.workerCapacity("", extraRunning)
	return snapshot
}

// actorByID finds an actor in a task-scoped actors read.
func actorByID(actors []store.Actor, id string) (store.Actor, bool) {
	for _, actor := range actors {
		if actor.ID == id {
			return actor, true
		}
	}
	return store.Actor{}, false
}

func teamMember(actor store.Actor) TeamMember {
	return TeamMember{
		ActorID: actor.ID, Role: actor.Role, Label: actor.Label, State: actor.State,
		LastAction: teamVisibleText(actor.LastAction),
	}
}

// teamVisibleText bounds one team-visible field to a single redacted line.
func teamVisibleText(text string) string {
	return failureSummary(text)
}

// talkError renders a bounded, redacted cause for the IPC caller while keeping
// the semantic conflict/not-found classes detectable.
func talkError(err error) error {
	cause := failureSummary(err.Error())
	switch {
	case errors.Is(err, store.ErrConflict):
		return fmt.Errorf("%w: %s", store.ErrConflict, cause)
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: %s", store.ErrNotFound, cause)
	default:
		return errors.New(cause)
	}
}
