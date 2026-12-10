package hitl

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type HumanResponse struct {
	TaskID      string
	AttentionID int64
	Revision    int64
	Action      string
	Text        string
	commentID   int64
	// reauth re-derives the accepted response against the current
	// repository authorization during the settlement phase. The GitHub
	// comment poller attaches it; nil keeps the response exactly as polled.
	reauth *pendingReauth
}

type FeedbackChannel interface {
	Name() string
	Notify(context.Context, store.Attention, store.Task) error
	PollResponses(context.Context) ([]HumanResponse, error)
}

// ControlAPI opens an attention and publishes it to SSE in the same
// transaction as the task transition. Its ingress pushes responses to Apply.
// A reconcile pause requires the caller's current task revision.
//
// ProduceReconcileEvidence, when set, binds fresh reconcile pause evidence
// inside the transition transaction: it receives the in-transaction task
// (already saved with its current revision) and the attention about to be
// created, and returns the reserved versioned cause-ref payload already
// rendered by the outbound audit layer (audit.BindPauseCause), or "" to
// keep the legacy metadata-only pause. It is never invoked for other
// attention kinds, and a nil producer keeps the plain legacy behavior.
type ControlAPI struct {
	Store                    *store.Store
	ProduceReconcileEvidence func(ctx context.Context, tx *store.Tx, task store.Task, attention store.Attention) (string, error)
}

func (ControlAPI) Name() string { return ChannelControlAPI }

func (c ControlAPI) Notify(ctx context.Context, att store.Attention, task store.Task) error {
	var waiting string
	switch att.Kind {
	case KindNeedsInput:
		waiting = store.NeedsInput
	case KindReadyToMerge:
		waiting = store.ReadyToMerge
	case KindReconcileRequired:
		waiting = store.Reconcile
	default:
		return ErrInvalid
	}
	if att.Kind != KindReconcileRequired {
		return c.Store.SetAttention(ctx, task.ID, task.State, waiting, att.Kind, att.Prompt)
	}
	if c.ProduceReconcileEvidence == nil {
		return c.Store.SetAttentionFrom(ctx, task, waiting, att.Kind, att.Prompt, nil)
	}
	produce := c.ProduceReconcileEvidence
	return c.Store.SetAttentionFrom(ctx, task, waiting, att.Kind, att.Prompt,
		func(tx *store.Tx, current store.Task) (string, error) {
			return produce(ctx, tx, current, att)
		})
}

// ReconcileCauseEvidence adapts one fresh pause cause into the
// ControlAPI.ProduceReconcileEvidence seam: inside the transition
// transaction it renders the cause through the outbound audit envelope
// (audit.BindPauseCause) and returns the reserved versioned payload bound
// to the attention's exact revision. A nil cause keeps the legacy
// metadata-only pause. The same adapter serves the startup recovery and the
// scheduler reconcile pauses; callers decide which causes carry explicit
// enough provenance to bind — sharing the adapter never widens what is
// trusted.
func ReconcileCauseEvidence(cause error) func(context.Context, *store.Tx, store.Task, store.Attention) (string, error) {
	return func(ctx context.Context, tx *store.Tx, task store.Task, _ store.Attention) (string, error) {
		if cause == nil {
			return "", nil
		}
		return audit.BindPauseCause(ctx, tx, task, cause), nil
	}
}

func (ControlAPI) PollResponses(context.Context) ([]HumanResponse, error) { return nil, nil }

// responseGate lets a channel re-check each polled response against the
// current configuration snapshot during the settlement phase, before any
// acceptance transaction. The GitHub comment poller implements it so a hot
// settings reload can never leave an operation accepted under a stale
// authorized_responders list.
type responseGate interface {
	// lockHotSettings acquires the service-owned hot settings guard so the
	// fresh authorization and the acceptance transactions serialize with
	// the snapshot swap. The implementation must never hold the guard
	// across remote I/O; a nil result keeps the unlocked legacy settlement.
	lockHotSettings() func()
	// reauthorize re-derives the response to accept under the current
	// repository settings. ok=false skips the response without consuming
	// its comment; the caller keeps later eligible comments reachable.
	reauthorize(ctx context.Context, response HumanResponse) (HumanResponse, bool, error)
}

func settleResponses(ctx context.Context, db *store.Store, channel FeedbackChannel, beforeResolve func(context.Context, *store.Tx, string) error) error {
	responses, pollErr := channel.PollResponses(ctx)
	errs := []error{pollErr}
	var gate responseGate
	if g, ok := channel.(responseGate); ok {
		gate = g
	}
	// Fresh authorization and every acceptance transaction run while the
	// service snapshot swap is excluded, so a concurrent reload cannot slip
	// between the authorization check and the persisted acceptance. Only
	// local work happens below: the comments were read during polling, so
	// the guard is never held across remote I/O.
	if gate != nil && len(responses) > 0 {
		if unlock := gate.lockHotSettings(); unlock != nil {
			defer unlock()
		}
	}
	accepted := make([]HumanResponse, 0, len(responses))
	for _, response := range responses {
		if gate != nil {
			fresh, ok, err := gate.reauthorize(ctx, response)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !ok {
				// The polled author lost authorization before acceptance:
				// the comment stays unconsumed and a later eligible comment
				// remains reachable on a following pass.
				continue
			}
			response = fresh
		}
		accepted = append(accepted, response)
	}
	for _, response := range accepted {
		input := payload{Text: response.Text}
		if response.AttentionID != 0 {
			input.AttentionID, input.Revision = &response.AttentionID, &response.Revision
		}
		raw, err := json.Marshal(input)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		err = db.Change(ctx, func(tx *store.Tx) error {
			if channel.Name() == ChannelGitHubComment && response.commentID > 0 {
				if response.AttentionID == 0 {
					current, err := tx.Task(response.TaskID)
					if err != nil {
						return err
					}
					if current.State != store.Running && current.State != store.Reviewing {
						return store.ErrConflict
					}
					if _, err := tx.OpenAttention(response.TaskID); !errors.Is(err, store.ErrNotFound) {
						if err != nil {
							return err
						}
						return store.ErrConflict
					}
				}
				fresh, err := tx.RecordGitHubTaskComment(response.TaskID, response.commentID)
				if err != nil || !fresh {
					return err
				}
				if response.AttentionID != 0 {
					fresh, err = tx.RecordAttentionComment(response.AttentionID, response.commentID)
					if err != nil || !fresh {
						return err
					}
				}
			}
			if beforeResolve != nil && (response.Action == "resume" || response.Action == "resolve_unmerged" || response.Action == "cancel" && attentionRequiresReconcile(tx, response.TaskID)) {
				if err := beforeResolve(ctx, tx, response.TaskID); err != nil {
					return err
				}
			}
			_, err := Apply(ctx, tx, response.TaskID, response.Action, channel.Name(), raw)
			return err
		})
		if err != nil && !errors.Is(err, store.ErrConflict) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

var _ FeedbackChannel = ControlAPI{}

func attentionRequiresReconcile(tx *store.Tx, id string) bool {
	task, err := tx.Task(id)
	return err == nil && task.State == store.Reconcile
}
