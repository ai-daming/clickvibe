package store

import (
	"context"
	"errors"
	"time"
)

type RepoLimit struct {
	Repo  string
	Limit int
}

const taskActive = "state IN ('running','reviewing','merging')"
const taskRunningWorkers = `EXISTS (SELECT 1 FROM task_actors
	WHERE task_id=tasks.id AND role='worker' AND state='running')`
const taskSlotHeld = "(" + taskActive + " OR (state='needs_input' AND " + taskRunningWorkers + "))"

func (tx *Tx) HasRunningWorkers(id string) (bool, error) {
	var active bool
	err := tx.QueryRow(`SELECT `+taskRunningWorkers+` FROM tasks WHERE id=?`, id).Scan(&active)
	return active, ifMissing(err)
}

func (s *Store) ActiveCount(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE "+taskSlotHeld).Scan(&count)
	return count, err
}

// Claim moves one task into an active state and charges both limits in the same transaction.
func (s *Store) Claim(ctx context.Context, capacity int, limits []RepoLimit) (Task, bool, error) {
	var selected Task
	err := s.Change(ctx, func(tx *Tx) error {
		var total int
		if err := tx.QueryRow("SELECT COUNT(*) FROM tasks WHERE " + taskSlotHeld).Scan(&total); err != nil {
			return err
		}
		if total >= capacity {
			return nil
		}
		var chosenRepo string
		var chosenActive int
		var chosenDispatched int64
		for _, limit := range limits {
			var active int
			var dispatched int64
			err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM tasks WHERE repo=c.repo AND `+taskSlotHeld+`),
				last_dispatched_at FROM discovery_cursors c WHERE c.repo=?
				AND EXISTS (SELECT 1 FROM tasks WHERE repo=c.repo AND state='queued')`, limit.Repo).
				Scan(&active, &dispatched)
			if errors.Is(ifMissing(err), ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if active >= limit.Limit {
				continue
			}
			if chosenRepo == "" || active < chosenActive || (active == chosenActive && dispatched < chosenDispatched) {
				chosenRepo, chosenActive, chosenDispatched = limit.Repo, active, dispatched
			}
		}
		if chosenRepo == "" {
			return nil
		}
		var err error
		selected, err = readTask(tx.QueryRow("SELECT "+taskFields+
			" FROM tasks WHERE repo=? AND state='queued' ORDER BY created_at,issue_number LIMIT 1", chosenRepo))
		if err != nil {
			return err
		}
		selected.State = Running
		if selected.ResumeState != "" {
			selected.State, selected.ResumeState = selected.ResumeState, ""
		}
		if selected.BudgetStartedAt.IsZero() {
			selected.RenewBudget(time.Now().UTC())
		}
		if err := tx.SaveTask(&selected); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE discovery_cursors SET last_dispatched_at=? WHERE repo=?",
			ns(time.Now().UTC()), chosenRepo)
		return err
	})
	return selected, err == nil && selected.ID != "", err
}
