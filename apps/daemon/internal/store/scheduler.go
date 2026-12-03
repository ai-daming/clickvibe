package store

import (
	"context"
	"errors"
	"time"
)

// IsActive reports whether the engine must keep driving the task. Merging
// stays active so Engine.Run still executes the daemon-owned merge phase;
// only slot accounting treats it differently (see taskSlotHeld).
func IsActive(state string) bool {
	return state == Running || state == Reviewing || state == Merging
}

// Slot accounting is separate from engine activity: only coding work
// (running, reviewing) and needs_input tasks with a running Worker hold a
// global max_concurrent_tasks slot. An executing merge and a queued merge
// hand-off (resume_state='merging') hold none.
const taskActive = "state IN ('running','reviewing')"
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

// Claim admits one queued task from the enabled repos. Queued merge hand-offs
// (resume_state='merging') are admitted first inside the same serialized
// transaction and bypass the global coding capacity, because their merge phase
// holds no slot. All other queued work — fresh, parked for running or parked
// for reviewing — consumes one slot under the capacity limit, keeping the
// existing repo slot-fairness and in-repo FIFO ordering.
func (s *Store) Claim(ctx context.Context, capacity int, enabledRepos []string) (Task, bool, error) {
	var selected Task
	err := s.Change(ctx, func(tx *Tx) error {
		task, err := admitQueued(tx, enabledRepos, true)
		if err != nil {
			return err
		}
		if task.ID != "" {
			selected = task
			return nil
		}
		var total int
		if err := tx.QueryRow("SELECT COUNT(*) FROM tasks WHERE " + taskSlotHeld).Scan(&total); err != nil {
			return err
		}
		if total >= capacity {
			return nil
		}
		selected, err = admitQueued(tx, enabledRepos, false)
		return err
	})
	return selected, err == nil && selected.ID != "", err
}

// admitQueued selects one queued candidate across the enabled repos and
// transitions it out of the queue within the caller's transaction. With
// mergeOnly it considers only parked merge hand-offs (resume_state='merging');
// otherwise every queued task is a candidate. Repo choice reuses the
// slot-fairness and dispatch-cursor ordering so merge claims stay deterministic
// and coding-claim fairness is untouched; tasks within a repo are taken FIFO
// by (created_at, issue_number).
func admitQueued(tx *Tx, enabledRepos []string, mergeOnly bool) (Task, error) {
	candidates := "state='queued'"
	if mergeOnly {
		candidates += " AND resume_state='" + Merging + "'"
	}
	var chosenRepo string
	var chosenActive int
	var chosenDispatched int64
	for _, repo := range enabledRepos {
		var active int
		var dispatched int64
		err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM tasks WHERE repo=c.repo AND `+taskSlotHeld+`),
			last_dispatched_at FROM discovery_cursors c WHERE c.repo=?
			AND EXISTS (SELECT 1 FROM tasks WHERE repo=c.repo AND `+candidates+`)`, repo).
			Scan(&active, &dispatched)
		if errors.Is(ifMissing(err), ErrNotFound) {
			continue
		}
		if err != nil {
			return Task{}, err
		}
		if chosenRepo == "" || active < chosenActive || (active == chosenActive && dispatched < chosenDispatched) {
			chosenRepo, chosenActive, chosenDispatched = repo, active, dispatched
		}
	}
	if chosenRepo == "" {
		return Task{}, nil
	}
	selected, err := readTask(tx.QueryRow("SELECT "+taskFields+
		" FROM tasks WHERE repo=? AND "+candidates+" ORDER BY created_at,issue_number LIMIT 1", chosenRepo))
	if err != nil {
		return Task{}, err
	}
	selected.State = Running
	if selected.ResumeState != "" {
		selected.State, selected.ResumeState = selected.ResumeState, ""
	}
	if err := tx.SaveTask(&selected); err != nil {
		return Task{}, err
	}
	_, err = tx.Exec("UPDATE discovery_cursors SET last_dispatched_at=? WHERE repo=?",
		ns(time.Now().UTC()), chosenRepo)
	return selected, err
}
