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

// Slot accounting for the claim path is broader than the engine's coding
// activity: the effective max_concurrent_tasks limit (hot-upgrade.md §8.1)
// applies to every executing task — coding work (running, reviewing), an
// executing merge, and needs_input tasks with a running Worker.
const taskCodingActive = "state IN ('running','reviewing')"
const taskRunningWorkers = `EXISTS (SELECT 1 FROM task_actors
	WHERE task_id=tasks.id AND role='worker' AND state='running')`
const taskSlotHeld = "(" + taskCodingActive + " OR (state='needs_input' AND " + taskRunningWorkers + "))"
const taskSlotActive = "(state IN ('running','reviewing','" + Merging + "') OR (state='needs_input' AND " + taskRunningWorkers + "))"

// queuedMergeHandoff matches a queued task parked for the daemon-owned merge
// phase by approve_merge.
const queuedMergeHandoff = "state='queued' AND resume_state='" + Merging + "'"

func (tx *Tx) HasRunningWorkers(id string) (bool, error) {
	var active bool
	err := tx.QueryRow(`SELECT `+taskRunningWorkers+` FROM tasks WHERE id=?`, id).Scan(&active)
	return active, ifMissing(err)
}

func (s *Store) ActiveCount(ctx context.Context) (int, error) {
	used, _, err := s.ActiveCountAndUnattachedRunners(ctx)
	return used, err
}

// ActiveCountAndUnattachedRunners returns slot usage and the runner count
// using the same snapshot of runners pending handoff.
func (s *Store) ActiveCountAndUnattachedRunners(ctx context.Context) (int, int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE "+taskSlotActive).Scan(&count)
	unattached := s.loadUnattachedRunnerCounts()
	return count + unattached.tasks, unattached.runners, err
}

type unattachedRunnerCounts struct {
	runners int
	tasks   int
}

func (s *Store) loadUnattachedRunnerCounts() unattachedRunnerCounts {
	if counts := s.unattachedRunners.Load(); counts != nil {
		return *counts
	}
	return unattachedRunnerCounts{}
}

// UnattachedRunners reports the current number of runner records pending handoff.
func (s *Store) UnattachedRunners() int {
	return s.loadUnattachedRunnerCounts().runners
}

// SetUnattachedRunners sets counts when each runner belongs to a different task.
func (s *Store) SetUnattachedRunners(count int) {
	s.SetUnattachedRunnerCounts(count, count)
}

// SetUnattachedRunnerCounts publishes runner and distinct task counts together.
// Claim stays paused while any unattached runners remain.
func (s *Store) SetUnattachedRunnerCounts(runners, tasks int) {
	s.unattachedRunners.Store(&unattachedRunnerCounts{runners: runners, tasks: tasks})
}

// Claim admits one queued task from the enabled repos under the effective
// node capacity: the persisted max_concurrent_tasks override when set, the
// caller's fallback otherwise. While the node is draining (hot-upgrade.md
// §8.2) nothing is admitted — not even queued merge hand-offs. The count
// against the limit covers every executing task, including executing merges
// and needs_input tasks with a running Worker. Queued merge hand-offs
// (resume_state='merging') keep priority: they are admitted first inside the
// same serialized transaction whenever any capacity remains. All other queued
// work — fresh, parked for running or parked for reviewing — consumes one
// slot under the limit, keeping the existing repo slot-fairness and in-repo
// FIFO ordering.
func (s *Store) Claim(ctx context.Context, capacity int, enabledRepos []string) (Task, bool, error) {
	var selected Task
	err := s.Change(ctx, func(tx *Tx) error {
		settings, err := tx.NodeOverride()
		if err != nil {
			return err
		}
		if settings.Draining || s.UnattachedRunners() > 0 {
			return nil
		}
		limit := capacity
		if settings.Capacity > 0 {
			limit = settings.Capacity
		}
		var total int
		if err := tx.QueryRow("SELECT COUNT(*) FROM tasks WHERE " + taskSlotActive).Scan(&total); err != nil {
			return err
		}
		if total >= limit {
			return nil
		}
		// The merge pass scans every enabled repo, so gate it on one global
		// existence probe: ordinary claims with no parked hand-off anywhere
		// skip the scan entirely.
		pending, err := tx.hasQueuedMergeHandoff()
		if err != nil {
			return err
		}
		if pending {
			task, err := admitQueued(tx, enabledRepos, true)
			if err != nil {
				return err
			}
			if task.ID != "" {
				selected = task
				return nil
			}
		}
		task, err := admitQueued(tx, enabledRepos, false)
		if err != nil {
			return err
		}
		selected = task
		return nil
	})
	return selected, err == nil && selected.ID != "", err
}

func (tx *Tx) hasQueuedMergeHandoff() (bool, error) {
	var pending bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM discovery_cursors c
		WHERE EXISTS (SELECT 1 FROM tasks WHERE repo=c.repo AND ` + queuedMergeHandoff + `))`).Scan(&pending)
	return pending, err
}

// admitQueued selects one queued candidate across the enabled repos and
// transitions it out of the queue within the caller's transaction. With
// mergeOnly it considers only parked merge hand-offs (resume_state='merging');
// otherwise every queued task is a candidate. Repo choice reuses the
// slot-fairness and dispatch-cursor ordering so merge claims stay deterministic
// and coding-claim fairness is untouched; tasks within a repo are taken FIFO
// by (created_at, issue_number). Only coding claims advance the repo's
// last_dispatched_at cursor, which therefore tracks coding dispatches.
func admitQueued(tx *Tx, enabledRepos []string, mergeOnly bool) (Task, error) {
	candidates := "state='queued'"
	if mergeOnly {
		candidates = queuedMergeHandoff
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
	if !mergeOnly {
		// last_dispatched_at tracks coding dispatches only: a merge hand-off is
		// priority work that obeys the same global limit and must not reorder
		// coding fairness between equally loaded repos.
		if _, err := tx.Exec("UPDATE discovery_cursors SET last_dispatched_at=? WHERE repo=?",
			ns(time.Now().UTC()), chosenRepo); err != nil {
			return Task{}, err
		}
	}
	return selected, nil
}
