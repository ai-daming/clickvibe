package runner

import (
	"context"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// effectBarrier spans the intent, external mutation and durable confirmation.
// Sealing does not cancel an operation already admitted.
type effectBarrier struct {
	mu     sync.Mutex
	active int
	done   chan struct{}
}

type effectContextKey struct{}

func (b *effectBarrier) enter(ctx context.Context) (context.Context, func(), error) {
	if ctx.Value(effectContextKey{}) == b {
		return ctx, func() {}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done != nil {
		return ctx, nil, ErrHotDetach
	}
	b.active++
	return context.WithValue(ctx, effectContextKey{}, b), b.leave, nil
}

func (b *effectBarrier) leave() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active--
	if b.active == 0 && b.done != nil {
		close(b.done)
	}
}

func (b *effectBarrier) seal() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done == nil {
		b.done = make(chan struct{})
		if b.active == 0 {
			close(b.done)
		}
	}
	return b.done
}

func (e *Engine) beginEffect(ctx context.Context) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	if e.Detached == nil {
		return ctx, func() {}, nil
	}
	return e.Detached.effects.enter(ctx)
}

func (e *Engine) StopEffects() <-chan struct{} {
	return e.Detached.effects.seal()
}

func (e *Engine) deliverLeadCandidate(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace, head, latest string,
	decision store.LeadDecision, sameHead bool) (err error) {
	claimGeneration := task.ExecutionGeneration
	var prepare func(*store.Task)
	if !sameHead {
		var leave func()
		ctx, leave, err = e.beginEffect(ctx)
		if err != nil {
			return err
		}
		defer leave()
		prepare = func(t *store.Task) {
			t.ResumeState, t.ReconcileReason, t.ReconcileAction = "", "", ""
			t.PendingEffect = "push:" + head
			t.ReviewedBaseSHA = latest
		}
	}
	ctx = context.WithValue(ctx, leadEffectTurnKey{}, decision.TurnID)
	if err := e.claimLeadDecision(ctx, task, decision, prepare); err != nil {
		return err
	}
	// Delivery advances task only through committed transactions that check
	// the previous generation. Carry the resulting generation even when a
	// read fails or delivery has moved on to a subsequent journal.
	defer func() {
		if err != nil && task.ExecutionGeneration != claimGeneration {
			err = store.EffectExecutionError{
				TaskID: task.ID, ClaimGeneration: claimGeneration,
				EffectGeneration: task.ExecutionGeneration, Cause: err,
			}
		}
	}()
	if !sameHead {
		if err := e.Worktrees.PushSHA(ctx, repo, ws, head); err != nil {
			return err
		}
	}
	return e.afterPush(ctx, task, repo, head)
}
