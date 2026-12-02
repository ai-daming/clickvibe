package budget

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var (
	ErrTaskDuration = errors.New("已达到任务总时长上限")
	ErrTaskTurns    = errors.New("已达到任务总轮次上限")
)

type cancelKey struct{}

func Start(ctx context.Context, remaining time.Duration) (context.Context, func()) {
	ctx, trip := context.WithCancelCause(ctx)
	ctx, closeTimer := context.WithTimeoutCause(ctx, remaining, ErrTaskDuration)
	ctx = context.WithValue(ctx, cancelKey{}, trip)
	return ctx, func() {
		closeTimer()
		trip(nil)
	}
}

func Trip(ctx context.Context, reason error) {
	if trip, ok := ctx.Value(cancelKey{}).(context.CancelCauseFunc); ok {
		trip(reason)
	}
}

func Exceeded(ctx context.Context) error {
	cause := context.Cause(ctx)
	for _, limit := range []error{ErrTaskDuration, ErrTaskTurns} {
		if errors.Is(cause, limit) {
			return limit
		}
	}
	return nil
}

func Pause(ctx context.Context, db *store.Store, task store.Task, cause error) error {
	runs, err := db.Runs(ctx, task.ID, false)
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf("%v。当前阶段为 %s。回复后可继续执行。", cause, task.State)
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].LogPath != "" {
			prompt += "\n最近一次日志：" + runs[i].LogPath
			if summary := strings.TrimSpace(runs[i].Summary); summary != "" {
				prompt += "\n最近进度：" + summary
			}
			break
		}
	}
	return db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		switch {
		case store.IsActive(current.State):
			current.ResumeState = current.State
		case current.State == store.NeedsInput:
			attention, err := tx.OpenAttention(current.ID)
			if err != nil {
				return err
			}
			if err := tx.ResolveAttention(attention, "daemon", cause.Error()); err != nil {
				return err
			}
		case current.State == store.Queued && current.ResumeState == store.Running:
		default:
			return nil
		}
		current.BudgetExceeded = cause.Error()
		kind := store.NeedsInput
		current.State = store.NeedsInput
		if current.PendingEffect != "" {
			kind = "reconcile_required"
			current.State = store.Reconcile
			prompt = fmt.Sprintf("%v。需要先核对远端操作 %s。", cause, current.PendingEffect)
			current.ReconcileReason = prompt
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		return tx.NewAttention(current, kind, prompt)
	})
}
