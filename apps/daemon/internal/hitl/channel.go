package hitl

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type HumanResponse struct {
	TaskID      string
	AttentionID int64
	Revision    int64
	Action      string
	Text        string
}

type FeedbackChannel interface {
	Name() string
	Notify(context.Context, store.Attention, store.Task) error
	PollResponses(context.Context) ([]HumanResponse, error)
}

// ControlAPI opens an attention and publishes it to SSE in the same
// transaction as the task transition. Its ingress pushes responses to Apply.
type ControlAPI struct {
	Store *store.Store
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
	return c.Store.SetAttention(ctx, task.ID, task.State, waiting, att.Kind, att.Prompt)
}

func (ControlAPI) PollResponses(context.Context) ([]HumanResponse, error) { return nil, nil }

func settleResponses(ctx context.Context, db *store.Store, channel FeedbackChannel, beforeResolve func(context.Context, *store.Tx, string) error) error {
	responses, pollErr := channel.PollResponses(ctx)
	errs := []error{pollErr}
	for _, response := range responses {
		raw, err := json.Marshal(payload{Text: response.Text, AttentionID: &response.AttentionID, Revision: &response.Revision})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		err = db.Change(ctx, func(tx *store.Tx) error {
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
