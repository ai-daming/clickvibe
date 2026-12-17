package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

// ErrDeferredReviewerCleanup marks a committed Reviewer CI handoff whose
// teardown must be settled by startup recovery. The task retains its successor.
var ErrDeferredReviewerCleanup = errors.New("committed detached Reviewer CI handoff cleanup deferred")

// ClaimExclusion names tasks the current dispatch lifetime keeps out of
// admission. Deferred tasks belong to committed detached Reviewer CI handoffs
// whose verified teardown failed locally: their durable rows await the
// restart settle path, so they neither re-enter admission (including the
// queued merge priority) nor hold a claim or fairness slot. Tracked tasks
// map to the task revision observed when the dispatch began tracking the
// live execution: a queued correlated Reviewer CI successor whose reply
// attention was created after that revision is still owned by the live
// settle path and must stay out of admission until it returns.
type ClaimExclusion struct {
	Deferred            map[string]bool
	Tracked             map[string]int64
	failedFinalizations map[string]int64
}

func (x ClaimExclusion) deferredPredicate() (string, []any) {
	condition, args := failedFinalizationPredicate(x.failedFinalizations)
	if len(x.Deferred) == 0 {
		return condition, args
	}
	encoded, _ := json.Marshal(x.Deferred)
	return condition + " AND NOT EXISTS (SELECT 1 FROM json_each(?) WHERE key=tasks.id AND value)", append(args, string(encoded))
}

func failedFinalizationPredicate(generations map[string]int64) (string, []any) {
	if len(generations) == 0 {
		return "", nil
	}
	encoded, _ := json.Marshal(generations)
	// A successor generation and any potentially live runner retain their slots.
	return ` AND NOT (EXISTS (SELECT 1 FROM json_each(?) WHERE key=tasks.id AND value=tasks.execution_generation)
		AND NOT ` + taskRunningWorkers + `
		AND NOT EXISTS (SELECT 1 FROM run_history WHERE task_id=tasks.id AND status IN ('starting','running')))`,
		[]any{string(encoded)}
}

// trackedReplyPredicate filters the exact queued correlated Reviewer CI
// reply successor of a tracked task: state queued with resume_state running,
// and the task's latest attention a resolved correlated CI handoff attention
// whose revision is newer than the tracked initial task revision (bound as
// one JSON object keyed by task id) and whose response equals the queued
// reply text. Attentions older than the tracked revision predate the live
// execution, so ordinary parked-Lead reclaims stay admittable.
func (x ClaimExclusion) trackedReplyPredicate() (string, []any) {
	if len(x.Tracked) == 0 {
		return "", nil
	}
	encoded, _ := json.Marshal(x.Tracked)
	return " AND NOT (tasks.resume_state='" + Running + "' AND EXISTS (SELECT 1 FROM json_each(?) j" +
			" WHERE j.key=tasks.id AND EXISTS (SELECT 1 FROM attentions a WHERE a.task_id=tasks.id" +
			" AND a.kind='" + NeedsInput + "' AND a.status='resolved' AND a.resolved_by_channel<>''" +
			" AND json_extract(a.external_refs_json,'$." + reviewerHandoffRef + "')<>''" +
			" AND a.response_text<>'' AND a.response_text=tasks.reply_text" +
			" AND a.revision > j.value" +
			" AND a.id=(SELECT MAX(b.id) FROM attentions b WHERE b.task_id=tasks.id))))",
		[]any{string(encoded)}
}

// IsActive reports whether the engine must keep driving the task. Merging
// stays active so Engine.Run still executes the daemon-owned merge phase;
// only slot accounting treats it differently (see taskSlotHeld).
func IsActive(state string) bool {
	return state == Running || state == Reviewing || state == Merging
}

// Slot accounting for the claim path is broader than the engine's coding
// activity: the effective max_concurrent_tasks limit (hot-upgrade.md §8.1)
// applies to every executing task — coding work (running, reviewing), an
// executing legacy merge, and needs_input tasks with a running Worker.
// Once admitted to the Git queue, candidate preparation and publication
// have their own limits; waiting for that lane releases the task slot.
const taskCodingActive = "state IN ('running','reviewing')"
const taskRunningWorkers = `EXISTS (SELECT 1 FROM task_actors
	WHERE task_id=tasks.id AND role='worker' AND state='running')`
const taskSlotHeld = "(" + taskCodingActive + " OR (state='needs_input' AND " + taskRunningWorkers + "))"
const taskWaitingForGitQueue = `EXISTS (SELECT 1 FROM merge_queue
	WHERE managed=1 AND task_id=tasks.id AND head=tasks.reviewed_sha AND state IN ('queued','publishing'))`
const taskSlotActive = "(" + taskCodingActive + " OR (state='" + Merging + "' AND NOT " +
	taskWaitingForGitQueue + ") OR (state='needs_input' AND " + taskRunningWorkers + "))"

// queuedMergeHandoff matches a queued task parked for the daemon-owned merge
// phase by approve_merge.
const queuedMergeHandoff = "state='queued' AND resume_state='" + Merging + "'"

// externalWaitDueGate is the admission due gate for the durable external
// wait (issue #454). A task without a wait (wait_next_attempt_at=0) is
// always admissible; a parked wait becomes admissible once its persisted
// next-attempt instant has passed. The gate parameter is the admission
// instant; the gate applies to every claim path that consumes the
// candidates condition, including the queued merge priority.
const externalWaitDueGate = " AND (tasks.wait_next_attempt_at=0 OR tasks.wait_next_attempt_at<=?)"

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
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	condition, args := failedFinalizationPredicate(s.failedFinalizations)
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE "+taskSlotActive+condition, args...).Scan(&count)
	unattached := s.loadUnattachedRunnerCounts()
	return count + unattached.tasks, unattached.runners, err
}

// HoldFailedFinalization releases capacity for an execution that has returned
// but whose final pause could not be persisted. Only this generation can be held.
// The durable recovery records are left for the normal startup settle path.
func (s *Store) HoldFailedFinalization(id string, generation int64) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	if s.failedFinalizations == nil {
		s.failedFinalizations = make(map[string]int64)
	}
	if previous, held := s.failedFinalizations[id]; !held || generation > previous {
		s.failedFinalizations[id] = generation
	}
}

// PausePersistenceError carries the generation for which the engine could not
// finalize, and diagnostics already made safe for logs.
type PausePersistenceError struct {
	ExecutionGeneration int64
	Diagnostic          string
}

func (e PausePersistenceError) Error() string { return e.Diagnostic }

// EffectExecutionError carries the originating claim generation and the
// generation reached by its committed delivery transactions. The scheduler
// checks both against its registered claim and the durable task respectively.
type EffectExecutionError struct {
	TaskID           string
	ClaimGeneration  int64
	EffectGeneration int64
	Cause            error
}

func (e EffectExecutionError) Error() string { return e.Cause.Error() }
func (e EffectExecutionError) Unwrap() error { return e.Cause }

// StorageDiagnostic reports only driver metadata. SQLite error messages can
// include stored values or the text supplied by a database trigger.
func StorageDiagnostic(err error) (string, bool) {
	var sqliteErr *sqlite.Error
	switch {
	case errors.As(err, &sqliteErr):
		return fmt.Sprintf("SQLite error (code %d)", sqliteErr.Code()), true
	case errors.Is(err, sql.ErrConnDone), errors.Is(err, sql.ErrTxDone):
		return "database connection or transaction ended", true
	default:
		return "", false
	}
}

func FinalizationDiagnostic(err error) string {
	if label, ok := StorageDiagnostic(err); ok {
		return label
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "database operation deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "database operation canceled"
	case errors.Is(err, ErrNotFound):
		return "task record missing"
	default:
		return "local persistence failed"
	}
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

// HoldTask excludes a task from admission and slot accounting. Startup
// rebuilds the process-local hold from the committed Reviewer CI handoff.
// Callers supply a redacted, bounded reason. Holding a task again updates it.
func (s *Store) HoldTask(id, reason string) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	if s.holds == nil {
		s.holds = make(map[string]string)
	}
	s.holds[id] = reason
}

// ReleaseTaskHold clears the hold after verified cleanup or a failed route
// commit. Process exit alone never clears a hold.
func (s *Store) ReleaseTaskHold(id string) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	delete(s.holds, id)
}

// TaskHold returns the retained redacted reason for a held task.
func (s *Store) TaskHold(id string) (string, bool) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	reason, held := s.holds[id]
	return reason, held
}

// RepoAdmission enables a repo for admission. A positive MaxActiveTasks limits
// its executing tasks. A non-positive value leaves the repo unlimited.
type RepoAdmission struct {
	Repo           string
	MaxActiveTasks int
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
	return s.ClaimExcluding(ctx, capacity, enabledRepos, ClaimExclusion{})
}

// ClaimExcluding admits one queued task like Claim while keeping the
// exclusion's tasks out of the same serialized transaction: deferred IDs
// are absent from the candidate, merge-priority, slot-total and per-repo
// fairness selections, and a tracked task's queued correlated CI reply is
// not admitted while the old execution is still tracked. The Store's
// synchronized task holds (HoldTask) are always merged into the deferred
// set, so a committed Reviewer CI handoff with an owed verified cleanup is
// excluded from Claim and ClaimExcluding alike. An empty exclusion behaves
// exactly like Claim. Every repo is admitted without a per-repo cap; use
// ClaimReposExcluding to bound individual repos.
func (s *Store) ClaimExcluding(ctx context.Context, capacity int, enabledRepos []string,
	exclude ClaimExclusion) (Task, bool, error) {
	admissions := make([]RepoAdmission, len(enabledRepos))
	for i, repo := range enabledRepos {
		admissions[i] = RepoAdmission{Repo: repo}
	}
	return s.ClaimReposExcluding(ctx, capacity, admissions, exclude)
}

// ClaimReposExcluding applies repo limits and the effective node capacity
// in the same claim transaction, with the same exclusions for both counts.
func (s *Store) ClaimReposExcluding(ctx context.Context, capacity int, admissions []RepoAdmission,
	exclude ClaimExclusion) (Task, bool, error) {
	return s.ClaimReposExcludingWith(ctx, capacity, func(*Tx) ([]RepoAdmission, error) {
		return admissions, nil
	}, exclude)
}

// ClaimReposExcludingWith resolves repo limits inside the claim transaction,
// after the node gates and merge-handoff probe. resolve must use the supplied
// Tx for database reads. Its result applies to both admission passes.
func (s *Store) ClaimReposExcludingWith(ctx context.Context, capacity int,
	resolve func(*Tx) ([]RepoAdmission, error), exclude ClaimExclusion) (Task, bool, error) {
	// The holds mutex spans the whole admission transaction, so a concurrent
	// HoldTask or ReleaseTaskHold can never slip between the exclusion and
	// the serialized claim. The caller's own Deferred entries are preserved
	// verbatim — including explicit false values, which stay admittable.
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	exclude.failedFinalizations = s.failedFinalizations
	if len(s.holds) != 0 {
		merged := make(map[string]bool, len(exclude.Deferred)+len(s.holds))
		for id, excluded := range exclude.Deferred {
			merged[id] = excluded
		}
		for id := range s.holds {
			merged[id] = true
		}
		exclude.Deferred = merged
	}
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
		deferredCond, deferredArgs := exclude.deferredPredicate()
		var total int
		if err := tx.QueryRow("SELECT COUNT(*) FROM tasks WHERE "+taskSlotActive+deferredCond,
			deferredArgs...).Scan(&total); err != nil {
			return err
		}
		if total >= limit {
			return nil
		}
		trackedCond, trackedArgs := exclude.trackedReplyPredicate()
		// The admission instant orders the due gate against the persisted
		// next-attempt times; parked external waits that are not yet due stay
		// out of both admission passes.
		now := s.nowUTC()
		candidatesCond := deferredCond + trackedCond + externalWaitDueGate + deferredIssueGate + specAdmissionGate + issueBindingAdmissionGate
		candidatesArgs := append(append(deferredArgs, trackedArgs...), ns(now))
		// The merge pass scans every enabled repo, so gate it on one global
		// existence probe: ordinary claims with no parked hand-off anywhere
		// skip the scan entirely. A probe hit is a DUE hand-off: the same
		// gate below keeps a not-yet-due one out of the merge pass.
		pending, err := tx.hasQueuedMergeHandoff(deferredCond, externalWaitDueGate,
			append([]any{ns(now)}, deferredArgs...)...)
		if err != nil {
			return err
		}
		admissions, err := resolve(tx)
		if err != nil {
			return err
		}
		if pending {
			task, err := admitQueued(tx, admissions, true, candidatesCond, candidatesArgs, deferredCond, deferredArgs, now)
			if err != nil {
				return err
			}
			if task.ID != "" {
				selected = task
				return nil
			}
		}
		task, err := admitQueued(tx, admissions, false, candidatesCond, candidatesArgs, deferredCond, deferredArgs, now)
		if err != nil {
			return err
		}
		selected = task
		return nil
	})
	return selected, err == nil && selected.ID != "", err
}

func (tx *Tx) hasQueuedMergeHandoff(deferredCond, dueCond string, args ...any) (bool, error) {
	var pending bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM discovery_cursors c
		WHERE EXISTS (SELECT 1 FROM tasks WHERE repo=c.repo AND `+queuedMergeHandoff+dueCond+deferredCond+`))`,
		args...).Scan(&pending)
	return pending, err
}

// A parked run or merge handoff can be queued again. Admission, spec
// preparation and rediscovery need the same definition of unstarted work.
const unstartedTask = `tasks.state IN ('queued','waiting_deps')
	AND tasks.branch='' AND tasks.resume_state='' AND tasks.session_id=''
	AND tasks.lead_session_id='' AND tasks.effective_base_branch='' AND tasks.pr_number=0`

const unadmittedTask = unstartedTask + `
	AND NOT EXISTS (SELECT 1 FROM issue_bindings b WHERE b.issue_key=tasks.issue_key AND b.admitted=1)
	AND NOT EXISTS (SELECT 1 FROM task_specs s WHERE s.issue_key=tasks.issue_key AND s.status='admitted')`

const deferredUnstartedIssue = `EXISTS (SELECT 1 FROM deferred_issues d
	WHERE d.repo=tasks.repo AND d.issue_key=tasks.issue_key AND ` + unadmittedTask + `)`

const deferredIssueGate = " AND NOT " + deferredUnstartedIssue

const issueBindingAdmissionGate = `
	AND NOT EXISTS (
		SELECT 1 FROM issue_bindings b
		WHERE b.issue_key=tasks.issue_key AND b.admitted=0
		AND (
			b.linking!=0
			OR EXISTS (
				SELECT 1 FROM intake_sessions src
				WHERE src.id=b.intake_id
					AND src.connector LIKE 'feishu:%'
					AND json_extract(CAST(src.data AS TEXT),'$.issue_reused')=1
					AND COALESCE(json_extract(CAST(src.data AS TEXT),'$.bound'),0)=0
			)
		)
	)`

// admitQueued selects one queued candidate across the enabled repos and
// transitions it out of the queue within the caller's transaction. With
// mergeOnly it considers only parked merge hand-offs (resume_state='merging');
// otherwise every queued task is a candidate. candidatesCond plus
// candidatesArgs keep the exclusion's tasks out of both the repo choice and
// the FIFO pick; deferredCond plus deferredArgs keep them out of the
// per-repo slot counts. Repo choice honors active-task limits, then uses
// coding slot counts and dispatch cursors to rank eligible repos. Tasks
// within a repo are taken FIFO by (created_at, issue_number). Only coding
// claims advance the repo's last_dispatched_at cursor.
func admitQueued(tx *Tx, admissions []RepoAdmission, mergeOnly bool,
	candidatesCond string, candidatesArgs []any, deferredCond string, deferredArgs []any, now time.Time) (Task, error) {
	candidates := "state='queued'" + candidatesCond
	if mergeOnly {
		candidates = queuedMergeHandoff + candidatesCond
	}
	var chosenRepo string
	var chosenActive int
	var chosenDispatched int64
	for _, admission := range admissions {
		repo := admission.Repo
		var active int
		var dispatched int64
		args := append(append([]any{}, deferredArgs...), repo)
		args = append(args, candidatesArgs...)
		capCond := ""
		if admission.MaxActiveTasks > 0 {
			capCond = " AND (SELECT COUNT(*) FROM tasks WHERE repo=c.repo AND " + taskSlotActive + deferredCond + ") < ?"
			args = append(args, deferredArgs...)
			args = append(args, admission.MaxActiveTasks)
		}
		err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM tasks WHERE repo=c.repo AND `+taskSlotHeld+deferredCond+`),
			last_dispatched_at FROM discovery_cursors c WHERE c.repo=?
			AND EXISTS (SELECT 1 FROM tasks WHERE repo=c.repo AND `+candidates+`)`+capCond, args...).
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
		" FROM tasks WHERE repo=? AND "+candidates+" ORDER BY created_at,issue_number LIMIT 1",
		append([]any{chosenRepo}, candidatesArgs...)...))
	if err != nil {
		return Task{}, err
	}
	selected.State = Running
	if selected.ResumeState != "" {
		selected.State, selected.ResumeState = selected.ResumeState, ""
	}
	// Admission consumes the parked external wait: the overlay and due stamp
	// are dropped so the active attempt is never exposed to clients as
	// currently waiting. The episode survives — a claim is an attempt, not
	// recovery — so a repeat failure continues the same escalation and the
	// once-per-episode notice clock, and a needs-human cause group keeps
	// listing this task until progress, a pause or a cause change ends it.
	// The parked hosted-CI wait (#515) is consumed the same way; its record
	// rides on the claim so the runner continues the episode (and advances
	// or clears it on proven progress).
	selected.ExternalWait = nil
	selected.WaitDue = time.Time{}
	if err := tx.admitIssue(&selected); err != nil {
		return Task{}, err
	}
	if _, err := tx.Exec(`UPDATE task_specs SET status='admitted' WHERE issue_key=? AND status='ready'`, selected.IssueKey); err != nil {
		return Task{}, err
	}
	if err := tx.SaveTask(&selected); err != nil {
		return Task{}, err
	}
	if !mergeOnly {
		// last_dispatched_at tracks coding dispatches only: a merge hand-off is
		// priority work that obeys the same global limit and must not reorder
		// coding fairness between equally loaded repos.
		if _, err := tx.Exec("UPDATE discovery_cursors SET last_dispatched_at=? WHERE repo=?",
			ns(now), chosenRepo); err != nil {
			return Task{}, err
		}
	}
	return selected, nil
}
