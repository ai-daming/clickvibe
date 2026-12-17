package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Task struct {
	DiscoveryBody string         `json:"-"`
	SpecInput     *DiscoverySpec `json:"-"`

	ID                     string    `json:"id"`
	IssueKey               string    `json:"issue_key"`
	Repo                   string    `json:"repo"`
	IssueNumber            int       `json:"issue_number"`
	Title                  string    `json:"title"`
	State                  string    `json:"state"`
	DependsOn              []string  `json:"depends_on"`
	Branch                 string    `json:"branch,omitempty"`
	BaseBranch             string    `json:"base_branch"`
	BaseBranchError        string    `json:"base_branch_error,omitempty"`
	EffectiveBaseBranch    string    `json:"effective_base_branch,omitempty"`
	PRNumber               int       `json:"pr_number,omitempty"`
	PRURL                  string    `json:"pr_url,omitempty"`
	PRBody                 string    `json:"-"`
	ReviewedSHA            string    `json:"reviewed_sha,omitempty"`
	ReviewRounds           int       `json:"review_rounds"`
	BaseDriftRounds        int       `json:"base_drift_rounds"`
	CIRepairRounds         int       `json:"ci_repair_rounds"`
	ConsecutiveDesignTrips int       `json:"consecutive_design_trips"`
	Steering               []string  `json:"steering"`
	ReconcileReason        string    `json:"reconcile_reason,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
	Revision               int64     `json:"revision"`
	ExecutionGeneration    int64     `json:"-"`
	ResumeState            string    `json:"-"`
	LeadSessionID          string    `json:"lead_session_id,omitempty"`
	PendingEffect          string    `json:"pending_effect,omitempty"`
	ReviewedBaseSHA        string    `json:"reviewed_base_sha,omitempty"`
	ReviewedIssueDigest    string    `json:"-"`
	ReplyText              string    `json:"-"`
	ReviewReport           string    `json:"review_report,omitempty"`
	ApprovedSHA            string    `json:"-"`
	ReconcileAction        string    `json:"-"`
	SetupComplete          bool      `json:"-"`

	// ExternalWait is the durable overlay of a task parked on a waitable
	// external failure (issue #454). It is present only while the task is
	// parked in the legacy queued state: admission clears it so an active
	// attempt is never exposed to clients as currently waiting.
	ExternalWait *ExternalWait `json:"external_wait,omitempty"`
	// CIWait is the durable hosted-CI wait record (issue #515). Present
	// only while the task is parked in the queued state awaiting pending
	// hosted checks; admission clears it like the external-wait overlay.
	// It is internal bookkeeping (json:"-"): no public projection exists,
	// and it never produces notices or needs-human groups. An external-
	// failure park (#454) takes over only the DUE schedule: a CI record
	// whose binding still matches the parked row (same phase, PR, candidate;
	// no pending write intent) survives the interlude with its clock and
	// any validated deferred approval, so a classified outage never resets
	// the episode or forces a second Reviewer turn. Obsolete bindings,
	// pending write intents (reconciliation priority), terminal and manual
	// pauses retire it atomically; admission revalidates the full binding
	// before reuse. Returning to healthy pending parks the CI wait again
	// and retires the concluded external episode's bookkeeping without
	// resetting the CI clock.
	CIWait *CIWait `json:"-"`
	// WaitEpisode and WaitDue are internal wait bookkeeping (json:"-").
	// The episode {class,cause,attempts,first_failed_at,notice_at} survives
	// admission — a claim is an attempt, not recovery — so consecutive
	// failures escalate the configured backoff and the once-per-episode
	// notice clock keeps running; it clears on real progress, terminal
	// states and deterministic pauses. WaitDue is the persisted claim-path
	// due gate, consumed by admission.
	WaitEpisode *WaitEpisode `json:"-"`
	WaitDue     time.Time    `json:"-"`

	ExternalMerge        *ExternalMerge        `json:"external_merge,omitempty"`
	ReviewerVerification *ReviewerVerification `json:"-"`
	// PartialDelivery is present while the human-agreed partial delivery of
	// this round is in effect and stays on the merged task as its record.
	PartialDelivery *TaskPartialDelivery `json:"partial_delivery,omitempty"`
	// DeliveryHistory records every finished partial-delivery round of this
	// task, oldest first. Round numbers are one-based, so the round in
	// flight is len(DeliveryHistory)+1.
	DeliveryHistory []TaskDeliveryRound `json:"delivery_history,omitempty"`

	// CIRerunJSON is the opaque, durable CI rerun recovery journal owned by
	// the runner stage (issue #517). The store persists and returns it
	// verbatim through the ordinary task paths; it is hidden from the CLI,
	// control and event task shape. Legacy rows read empty.
	CIRerunJSON string `json:"-"`
}

const taskFields = `id, issue_key, repo, issue_number, title, state, depends_on_json,
	branch, pr_number, pr_url, reviewed_sha, review_rounds, base_drift_rounds,
	ci_repair_rounds, consecutive_design_trips, steering_json,
	reconcile_reason, created_at, updated_at, revision, resume_state, lead_session_id,
	pending_effect, reviewed_base_sha, reply_text, review_report, approved_sha, reconcile_action,
	setup_complete, pr_body, base_branch, base_branch_error, effective_base_branch,
	reviewed_issue_digest, external_merge_json, reviewer_verification_json, execution_generation,
	external_wait_json, wait_episode_json, ci_wait_json, wait_next_attempt_at, partial_delivery_json,
	delivery_history_json, ci_rerun_json`

type rowScanner interface {
	Scan(...any) error
}

func readTask(row rowScanner) (Task, error) {
	task := Task{}
	var createdAt, updatedAt int64
	var dependencies, steering, externalMerge, reviewerVerification string
	var externalWait, waitEpisode, ciWait, partialDelivery, deliveryHistory, ciRerun string
	var waitDue int64
	err := row.Scan(&task.ID, &task.IssueKey, &task.Repo, &task.IssueNumber,
		&task.Title, &task.State, &dependencies, &task.Branch, &task.PRNumber, &task.PRURL,
		&task.ReviewedSHA, &task.ReviewRounds, &task.BaseDriftRounds, &task.CIRepairRounds,
		&task.ConsecutiveDesignTrips, &steering, &task.ReconcileReason,
		&createdAt, &updatedAt, &task.Revision, &task.ResumeState, &task.LeadSessionID, &task.PendingEffect,
		&task.ReviewedBaseSHA, &task.ReplyText, &task.ReviewReport, &task.ApprovedSHA,
		&task.ReconcileAction, &task.SetupComplete, &task.PRBody,
		&task.BaseBranch, &task.BaseBranchError, &task.EffectiveBaseBranch,
		&task.ReviewedIssueDigest, &externalMerge, &reviewerVerification,
		&task.ExecutionGeneration,
		&externalWait, &waitEpisode, &ciWait, &waitDue, &partialDelivery, &deliveryHistory, &ciRerun)
	if err != nil {
		return Task{}, ifMissing(err)
	}
	task.CreatedAt, task.UpdatedAt = fromNS(createdAt), fromNS(updatedAt)
	task.WaitDue = fromNS(waitDue)
	if err := decode("task dependencies", dependencies, &task.DependsOn); err != nil {
		return Task{}, err
	}
	if err := decode("task steering", steering, &task.Steering); err != nil {
		return Task{}, err
	}
	if externalWait != "" {
		if err := decode("task external wait", externalWait, &task.ExternalWait); err != nil {
			return Task{}, err
		}
	}
	if waitEpisode != "" {
		if err := decode("task wait episode", waitEpisode, &task.WaitEpisode); err != nil {
			return Task{}, err
		}
	}
	if ciWait != "" {
		if err := decode("task CI wait", ciWait, &task.CIWait); err != nil {
			return Task{}, err
		}
	}
	if externalMerge != "" {
		if err := decode("external merge", externalMerge, &task.ExternalMerge); err != nil {
			return Task{}, err
		}
	}
	if reviewerVerification != "" {
		if err := decode("reviewer verification", reviewerVerification, &task.ReviewerVerification); err != nil {
			return Task{}, err
		}
	}
	if partialDelivery != "" {
		if err := decode("partial delivery", partialDelivery, &task.PartialDelivery); err != nil {
			return Task{}, err
		}
	}
	if deliveryHistory != "" {
		if err := decode("delivery history", deliveryHistory, &task.DeliveryHistory); err != nil {
			return Task{}, err
		}
	}
	task.CIRerunJSON = ciRerun
	return task, nil
}

func (s *Store) Task(ctx context.Context, id string) (Task, error) {
	return readTask(s.db.QueryRowContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE id=?", id))
}

func (tx *Tx) Task(id string) (Task, error) {
	return readTask(tx.QueryRow("SELECT "+taskFields+" FROM tasks WHERE id=?", id))
}

func (s *Store) TaskDetails(ctx context.Context, id string) (Task, []Run, *Attention, error) {
	var task Task
	var runs []Run
	var attention *Attention
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		task, err = tx.Task(id)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+runFields+" FROM run_history WHERE task_id=? ORDER BY id", id)
		if err != nil {
			return err
		}
		runs, err = collectRuns(rows)
		if err != nil {
			return err
		}
		open, err := tx.OpenAttention(id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		attention = &open
		return nil
	})
	return task, runs, attention, err
}

type Filter struct {
	Repo           string
	State          string
	NeedsAttention *bool
}

func (s *Store) Tasks(ctx context.Context, filter Filter) ([]Task, int64, error) {
	var tasks []Task
	var eventID int64
	err := s.Change(ctx, func(tx *Tx) error {
		query := "SELECT " + taskFields + " FROM tasks WHERE 1=1"
		args := make([]any, 0, 2)
		if filter.Repo != "" {
			query += " AND repo=?"
			args = append(args, filter.Repo)
		}
		if filter.State != "" {
			query += " AND state=?"
			args = append(args, filter.State)
		}
		if filter.NeedsAttention != nil {
			query += " AND EXISTS(SELECT 1 FROM attentions WHERE status='open' AND task_id=tasks.id)=?"
			args = append(args, *filter.NeedsAttention)
		}
		rows, err := tx.Query(query+" ORDER BY created_at, repo, issue_number", args...)
		if err != nil {
			return err
		}
		tasks, err = collectTasks(rows)
		if err != nil {
			return err
		}
		return tx.QueryRow("SELECT COALESCE(MAX(id),0) FROM api_events").Scan(&eventID)
	})
	return tasks, eventID, err
}

func collectTasks(rows *sql.Rows) ([]Task, error) {
	defer rows.Close()
	tasks := make([]Task, 0)
	for rows.Next() {
		task, err := readTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (tx *Tx) insertTask(task Task, now time.Time) error {
	task.IssueKey = strings.ToLower(task.IssueKey)
	hash := sha256.Sum256([]byte(task.IssueKey))
	task.ID = fmt.Sprintf("t-%x", hash[:16])
	task.Revision, task.UpdatedAt = 1, now
	if task.DependsOn == nil {
		task.DependsOn = []string{}
	}
	task.Steering = []string{}
	task.CIRepairRounds = task.ciRepairRoundsForSave()
	// Discovery cannot bind: the effective branch stays unbound, and any
	// transient value is cleared before the discovery event is emitted.
	task.EffectiveBaseBranch = ""
	dependencies, err := encode(task.DependsOn)
	if err != nil {
		return err
	}
	result, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,depends_on_json,
		created_at,updated_at,ci_repair_rounds,base_branch,base_branch_error)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(issue_key) DO NOTHING`,
		task.ID, task.IssueKey, task.Repo, task.IssueNumber, task.Title, task.State,
		dependencies, ns(task.CreatedAt), ns(now), task.CIRepairRounds,
		task.BaseBranch, task.BaseBranchError)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if strings.Contains(task.DiscoveryBody, "<!-- clickvibe-intake-create:") {
		_, err := tx.Exec(`INSERT OR IGNORE INTO issue_bindings(issue_key,intake_id,linking,require_spec)
			SELECT ?,id,1,?
			FROM intake_sessions
			WHERE repo=? COLLATE NOCASE
				AND json_extract(CAST(data AS TEXT),'$.create_dispatched_at')>0
				AND length(json_extract(CAST(data AS TEXT),'$.create_marker'))>0
				AND instr(char(10)||replace(?,char(13),'')||char(10),char(10)||json_extract(CAST(data AS TEXT),'$.create_marker')||char(10))>0
				AND (json_extract(CAST(data AS TEXT),'$.create_body') IS NULL OR ? = json_extract(CAST(data AS TEXT),'$.create_body') || char(10)||char(10)||json_extract(CAST(data AS TEXT),'$.create_marker'))`, task.IssueKey, task.SpecInput != nil, task.Repo, task.DiscoveryBody, task.DiscoveryBody)
		if err != nil {
			return err
		}
	}
	if task.SpecInput != nil {
		if err := tx.discoverSpec(task, rows > 0); err != nil {
			return err
		}
	}
	if rows == 0 && task.SpecInput == nil {
		// CommitDiscovery replaces deferred_issues after this loop. On re-admission
		// refresh dependencies without changing the original branch or task identity.
		fresh, err := readTask(tx.QueryRow(`UPDATE tasks SET state=?,depends_on_json=?,revision=revision+1,updated_at=?
 WHERE issue_key=? AND (state!=? OR depends_on_json!=?) AND `+deferredUnstartedIssue+`
 RETURNING `+taskFields, task.State, dependencies, ns(now), task.IssueKey, task.State, dependencies))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return tx.Event("task.updated", fresh.ID, fresh)
	}
	if rows == 0 {
		return nil
	}
	return tx.Event("task.updated", task.ID, task)
}

func (task *Task) ciRepairRoundsForSave() int {
	if task.State == Merged || task.State == Cancelled {
		return 0
	}
	return task.CIRepairRounds
}

// HumanReply is display metadata for the task update that accepts a reply.
type HumanReply struct {
	Source  string `json:"source,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type saveTransition int

const (
	genericSave saveTransition = iota
	leadWaitSave
	retainedReplySave
)

type taskUpdatedEvent struct {
	*Task
	HumanReply *HumanReply `json:"human_reply,omitempty"`
}

func (tx *Tx) SaveTask(task *Task) error {
	return tx.saveTask(task, nil, genericSave)
}

func (tx *Tx) SaveTaskWithHumanReply(task *Task, reply HumanReply) error {
	return tx.saveTask(task, &reply, genericSave)
}

// SaveLeadWait preserves ownership when a Lead verdict waits for input
// within the running stage. Other phase and operation changes use the
// normal generation rules.
func (tx *Tx) SaveLeadWait(task *Task) error {
	return tx.saveTask(task, nil, leadWaitSave)
}

// SaveRetainedWorkerReply saves a reply whose caller verified a running
// Worker in this transaction. Resuming the running stage uses the existing
// slot and execution generation. A legacy wait can have an empty resume state.
func (tx *Tx) SaveRetainedWorkerReply(task *Task, reply HumanReply) error {
	return tx.saveTask(task, &reply, retainedReplySave)
}

func (tx *Tx) saveTask(task *Task, reply *HumanReply, transition saveTransition) error {
	// Reload branch fields for the task and its event. Only discovery and the
	// guarded correction write the declaration, and BindBaseBranch pins it.
	steering, err := encode(task.Steering)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	ciRepairRounds := task.ciRepairRoundsForSave()
	externalMerge := ""
	if task.ExternalMerge != nil {
		externalMerge, err = encode(task.ExternalMerge)
		if err != nil {
			return err
		}
	}
	reviewerVerification := ""
	if task.ReviewerVerification != nil {
		reviewerVerification, err = encode(task.ReviewerVerification)
		if err != nil {
			return err
		}
	}
	// A hosted-CI wait record (#515) only survives while the row still
	// carries the exact candidate/base/branch/phase it was parked for. Any
	// binding change (a moved head or base, a phase transition, a redispatched
	// contract, or an uncertain pending write) retires the record in the same
	// save that moves the row, so stale wait evidence can never ride a new
	// operation.
	if task.CIWait != nil {
		record := task.CIWait
		target := task.EffectiveBaseBranch
		if target == "" {
			target = task.BaseBranch
		}
		stale := record.PRNumber != task.PRNumber || record.BaseSHA != task.ReviewedBaseSHA ||
			(target != "" && record.BaseBranch != target) || task.PendingEffect != ""
		if record.Phase == Merging && record.HeadSHA != task.ReviewedSHA {
			stale = true
		}
		if task.State != Queued && task.State != record.Phase {
			stale = true
		}
		if task.State == Queued && (task.ResumeState == "" || task.ResumeState != record.Phase) {
			stale = true
		}
		if stale {
			task.CIWait = nil
			if task.ExternalWait == nil {
				task.WaitDue = time.Time{}
			}
		}
	}
	// A terminal state or a deterministic reconcile pause ends every wait
	// episode (issue #454): the overlay, episode and due stamp are dropped
	// and a needs-human group membership leaves in this transaction, so a
	// cancelled, merged or human-handed task never stays in a cause group.
	// A hosted-CI wait (#515) ends with the same transitions: the record is
	// dropped so a cancelled, merged or reconcile-paused task never carries
	// stale wait evidence.
	if task.State == Merged || task.State == Cancelled || task.State == Reconcile {
		if err := tx.clearEpisodeForPause(task); err != nil {
			return err
		}
		// A due stamp without an episode (the CI rerun park, issue #517) ends
		// the same way: a terminal or deterministic row never keeps a claim
		// gate that could otherwise leak into a later admission.
		task.WaitDue = time.Time{}
		task.CIWait = nil
	}
	// A merged or cancelled task has nothing left to ask, whichever path ends
	// it: the merge finalizations, a no-changes verdict and the Lead that
	// starts on an already-merged pull request all come through here. The
	// open attention closes in the same transaction as the state, or the
	// question a person just answered outlives the task and keeps being polled.
	if task.State == Merged || task.State == Cancelled {
		if err := tx.closeTerminalAttention(task.ID); err != nil {
			return err
		}
	}
	externalWait := ""
	if task.ExternalWait != nil {
		externalWait, err = encode(task.ExternalWait)
		if err != nil {
			return err
		}
	}
	waitEpisode := ""
	if task.WaitEpisode != nil {
		waitEpisode, err = encode(task.WaitEpisode)
		if err != nil {
			return err
		}
	}
	ciWaitJSON := ""
	if task.CIWait != nil {
		ciWaitJSON, err = encode(task.CIWait)
		if err != nil {
			return err
		}
	}
	partialDelivery := ""
	if task.PartialDelivery != nil {
		partialDelivery, err = encode(task.PartialDelivery)
		if err != nil {
			return err
		}
	}
	// An empty history column is a task without finished rounds, matching the
	// migration default; an omitted round list is never persisted as "null".
	deliveryHistory := ""
	if len(task.DeliveryHistory) > 0 {
		deliveryHistory, err = encode(task.DeliveryHistory)
		if err != nil {
			return err
		}
	}
	// A claim, phase transition, or pending operation change invalidates
	// earlier execution snapshots, including round trips to the same values.
	// The Lead wait and retained reply also keep ownership when they only
	// change the wait status within the running stage. Both endpoints are
	// checked as part of this revision-CAS save.
	leadWait := transition == leadWaitSave && task.State == NeedsInput && task.ResumeState == Running
	retainedReply := transition == retainedReplySave && task.State == Running && task.ResumeState == ""
	err = tx.QueryRow(`UPDATE tasks SET state=?,branch=?,pr_number=?,pr_url=?,reviewed_sha=?,
		review_rounds=?,base_drift_rounds=?,ci_repair_rounds=?,consecutive_design_trips=?,
		steering_json=?,reconcile_reason=?,updated_at=?,revision=revision+1,
		resume_state=?,lead_session_id=?,pending_effect=?,reviewed_base_sha=?,reply_text=?,
		review_report=?,approved_sha=?,reconcile_action=?,setup_complete=?,pr_body=?,
		reviewed_issue_digest=?,external_merge_json=?,reviewer_verification_json=?,
		external_wait_json=?,wait_episode_json=?,ci_wait_json=?,wait_next_attempt_at=?,partial_delivery_json=?,
		delivery_history_json=?,ci_rerun_json=?,
		execution_generation=execution_generation+CASE
			WHEN pending_effect<>? OR reconcile_action<>? THEN 1
			WHEN ? AND state=? AND resume_state='' THEN 0
			WHEN ? AND state=? AND resume_state IN (?, '') THEN 0
			WHEN state<>? OR resume_state<>? THEN 1
			ELSE 0 END
		WHERE id=? AND revision=?
		RETURNING base_branch, base_branch_error, effective_base_branch, execution_generation`,
		task.State, task.Branch, task.PRNumber, task.PRURL, task.ReviewedSHA, task.ReviewRounds,
		task.BaseDriftRounds, ciRepairRounds, task.ConsecutiveDesignTrips, steering, task.ReconcileReason, ns(now),
		task.ResumeState, task.LeadSessionID, task.PendingEffect, task.ReviewedBaseSHA, task.ReplyText, task.ReviewReport,
		task.ApprovedSHA, task.ReconcileAction, task.SetupComplete, task.PRBody,
		task.ReviewedIssueDigest, externalMerge, reviewerVerification,
		externalWait, waitEpisode, ciWaitJSON, ns(task.WaitDue), partialDelivery, deliveryHistory, task.CIRerunJSON,
		task.PendingEffect, task.ReconcileAction,
		leadWait, Running, retainedReply, NeedsInput, Running,
		task.State, task.ResumeState, task.ID, task.Revision).
		Scan(&task.BaseBranch, &task.BaseBranchError, &task.EffectiveBaseBranch, &task.ExecutionGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	task.Revision++
	task.UpdatedAt = now
	task.CIRepairRounds = ciRepairRounds
	eventTask := *task
	if len(task.Steering) > 0 {
		// Merge-queue replies remain steering for execution and are durable in
		// Attention. Exclude those reply texts from the SSE projection even
		// when a later task update carries the accumulated steering.
		eventTask.Steering, err = tx.eventSteering(task.ID, steering)
		if err != nil {
			return err
		}
	}
	return tx.Event("task.updated", task.ID, taskUpdatedEvent{Task: &eventTask, HumanReply: reply})
}

const ResumeBaseBranchCorrection = "resume_base_branch_correction"

// CanCorrectBaseBranch checks the task fields before reading the Issue.
// The transaction also checks durable history before changing the declaration.
func (task Task) CanCorrectBaseBranch() bool {
	return task.EffectiveBaseBranch == "" && task.Branch == "" && task.PendingEffect == "" &&
		task.PRNumber == 0 && task.PRURL == "" && task.PRBody == "" &&
		task.LeadSessionID == "" && !task.SetupComplete && task.ReviewRounds == 0 &&
		task.CIRepairRounds == 0 && task.ConsecutiveDesignTrips == 0 &&
		task.ReviewedSHA == "" && task.ReviewedBaseSHA == "" && task.ApprovedSHA == "" && task.ReviewReport == ""
}

func (tx *Tx) CanCorrectBaseBranch(task Task) (bool, error) {
	if !task.CanCorrectBaseBranch() {
		return false, nil
	}
	var pristine bool
	err := tx.QueryRow(`SELECT NOT (
		EXISTS (SELECT 1 FROM task_runs WHERE task_id=?) OR
		EXISTS (SELECT 1 FROM task_actors WHERE task_id=?) OR
		EXISTS (SELECT 1 FROM merge_queue WHERE task_id=?))`, task.ID, task.ID, task.ID).Scan(&pristine)
	return pristine, err
}

// CorrectBaseBranch replaces an invalid declaration on the admission that
// authorized the Issue re-read. The caller has already validated the name,
// including the repository fallback if the Issue now omits its declaration.
func (s *Store) CorrectBaseBranch(ctx context.Context, expected Task, branch string) (Task, error) {
	var corrected Task
	err := s.Change(ctx, func(tx *Tx) error {
		current, err := tx.Task(expected.ID)
		if err != nil {
			return err
		}
		if current.Revision != expected.Revision || current.State != Running ||
			current.ReconcileAction != ResumeBaseBranchCorrection {
			return ErrConflict
		}
		pristine, err := tx.CanCorrectBaseBranch(current)
		if err != nil {
			return err
		}
		if !pristine {
			return ErrConflict
		}
		result, err := tx.Exec(`UPDATE tasks SET base_branch=?,base_branch_error=''
			WHERE id=? AND revision=? AND effective_base_branch='' AND pending_effect=''`,
			branch, current.ID, current.Revision)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
		current.ReconcileAction = "resume"
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		corrected = current
		return nil
	})
	return corrected, err
}

// BindBaseBranch pins the validated target and commits the task update event
// in the same transaction. The caller supplies BaseBranch when declared or
// the repository default when omitted. Subsequent calls with a nonblank
// candidate return the stored target even if the default has changed.
func (s *Store) BindBaseBranch(ctx context.Context, id, branch string) (string, error) {
	var effective string
	err := s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(id)
		if err != nil {
			return err
		}
		if strings.TrimSpace(branch) == "" {
			return ErrBaseBranchRequired
		}
		if task.EffectiveBaseBranch != "" {
			effective = task.EffectiveBaseBranch
			return nil
		}
		if task.BaseBranchError != "" {
			return ErrBaseBranchMetadata
		}
		if task.BaseBranch != "" && task.BaseBranch != branch {
			return ErrBaseBranchMismatch
		}
		result, err := tx.Exec(`UPDATE tasks SET effective_base_branch=?
			WHERE id=? AND effective_base_branch=''`, branch, id)
		if err != nil {
			return err
		}
		if err := requireOne(result); err != nil {
			return err
		}
		effective = branch
		return tx.SaveTask(&task)
	})
	if err != nil {
		return "", err
	}
	return effective, nil
}

func (tx *Tx) eventSteering(taskID, steering string) ([]string, error) {
	rows, err := tx.Query(`SELECT s.value FROM json_each(?) s
		WHERE s.value NOT IN (SELECT response_text FROM attentions WHERE task_id=? AND kind=?
			AND status='resolved' AND response_text<>'')
		AND s.value NOT IN (SELECT json_extract(payload_json,'$.message') FROM actor_mailbox
			WHERE task_id=? AND to_actor_id=? AND kind=? AND json_extract(payload_json,'$.phase')=?
			AND json_extract(payload_json,'$.message') IS NOT NULL)
		ORDER BY s.key`, steering, taskID, ReadyToMerge, taskID, LeadActorID(taskID), MailboxHumanReply, ReadyToMerge)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func requireOne(result sql.Result) error {
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrConflict
	}
	return err
}
