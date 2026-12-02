package store

import (
	"context"
	"time"
)

func IsActive(state string) bool {
	return state == Running || state == Reviewing || state == Merging
}

func (task Task) activeMilliseconds(now time.Time) int64 {
	if task.ActiveSince.IsZero() {
		return task.ActiveMS
	}
	return task.ActiveMS + max(0, now.Sub(task.ActiveSince).Milliseconds())
}

func (task Task) ActiveTime(now time.Time) time.Duration {
	return time.Duration(max(0, task.activeMilliseconds(now)-task.BudgetBaseMS)) * time.Millisecond
}

// RenewBudget records human authorization for another interval after a limit pauses the task.
func (task *Task) RenewBudget(now time.Time) {
	task.BudgetStartedAt = now
	task.BudgetBaseMS = task.activeMilliseconds(now)
	task.BudgetExceeded = ""
}

// CheckpointActive persists elapsed activity across a daemon failure.
func (s *Store) CheckpointActive(ctx context.Context, now time.Time) error {
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET active_ms=active_ms+(MAX(0, ?-active_since)/1000000), active_since=?
			WHERE active_since>0 AND `+taskSlotHeld, ns(now), ns(now))
		return err
	})
}

// ClearActiveClock prevents a restart from counting time when no daemon was running.
func (s *Store) ClearActiveClock(ctx context.Context) error {
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE tasks SET active_since=0 WHERE active_since>0")
		return err
	})
}

// Sync the budget clock when the first Worker starts or the last Worker stops
// while the Lead is waiting for human input.
func (tx *Tx) syncWaitingWorkerClock(taskID string, now time.Time) error {
	ts := ns(now)
	result, err := tx.Exec(`UPDATE tasks
		SET active_ms=active_ms+CASE WHEN active_since>0 THEN MAX(0,?-active_since)/1000000 ELSE 0 END,
			active_since=CASE WHEN `+taskRunningWorkers+` THEN ? ELSE 0 END
		WHERE id=? AND state='needs_input'
			AND ((active_since>0) <> `+taskRunningWorkers+`)`, ts, ts, taskID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if changed != 0 {
		tx.signalTask(taskID)
	}
	return err
}
