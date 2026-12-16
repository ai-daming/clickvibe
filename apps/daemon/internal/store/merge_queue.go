package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Merge queue states. queued items wait for their Git lane; publishing marks
// the in-flight merge with its base/candidate proof; merged and repair are
// terminal. A terminal entry can be replaced by re-enqueueing a new head.
const (
	MergeQueued     = "queued"
	MergePublishing = "publishing"
	MergeMerged     = "merged"
	MergeRepair     = "repair"
)

// mergeQueuePruneReason is the exact reason recorded when a queued managed
// entry loses the task authorization it was enqueued under.
const mergeQueuePruneReason = "task no longer authorizes this change"
const legacyMergeQueuePruneReason = "head moved: " + mergeQueuePruneReason

// MergeQueueEntry is one merge-queue identity in a Git lane. (Lane, TaskID)
// is the storage key; the lead verifies the full identity
// (Lane, TaskID, Ref, Head) against the remote. TaskID is the submitter's own
// label — the queue also serves standalone Git entries — so it carries no
// foreign key into tasks: bare Git entries are simply Managed=false. Managed
// is part of the immutable identity and must stay stable across reworks.
type MergeQueueEntry struct {
	Seq          int64
	Lane         string
	TaskID       string
	Ref          string
	Head         string
	Base         string
	Candidate    string
	State        string
	Reason       string
	Managed      bool
	DiagnosticID string // optional local log index, set only on check repair
}

// AuthorizationRevoked distinguishes a local authorization change from a
// moved Git ref or other integration failure, including older saved rows.
func (e MergeQueueEntry) AuthorizationRevoked() bool {
	return e.Managed && e.State == MergeRepair &&
		(e.Reason == mergeQueuePruneReason || e.Reason == legacyMergeQueuePruneReason)
}

// mergeQueueWaitingPhase matches the exact durable external-wait parking
// shape (issue #454): a task parked on queued with the merge phase pinned and
// a persisted overlay. Such a task holds its lane entry but authorizes no
// remote write: the scheduler must claim it from the wait — clearing the
// overlay — before any claim or replay may proceed on its behalf.
const mergeQueueWaitingPhase = "(state=? AND resume_state=? AND external_wait_json<>'')"

const mergeQueueAuthorizedPhase = "((state=? OR (state=? AND resume_state=?)) AND NOT " + mergeQueueWaitingPhase + ")"

// mergeQueueHeldPhase extends the authorizing phases with a task parked at
// ready_to_merge: it retains its queued lane row while a human approval
// decision is pending, but it never authorizes a publish claim. The waiting
// shape stays held by the queued hand-off clause — pruning must never
// mistake a parked external wait for a revoked authorization.
const mergeQueueHeldPhase = "((state=? OR (state=? AND resume_state=?)) OR state=?)"

func mergeQueueAuthorized(tx *Tx, entry MergeQueueEntry) (bool, error) {
	var authorized bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND reviewed_sha=? AND `+mergeQueueAuthorizedPhase+`)`,
		entry.TaskID, entry.Head, Merging, Queued, Merging, Queued, Merging).Scan(&authorized)
	if err != nil {
		return false, fmt.Errorf("merge queue authorization %s: %w", entry.TaskID, err)
	}
	return authorized, nil
}

// ErrMergeQueueWaiting reports that a managed entry's authorizing task is
// parked on a durable external wait. The entry is neither authorized to
// publish nor revoked: it keeps its identity, and the wait admission — not
// pruning — owns its outcome. It wraps ErrConflict so existing conflict
// handling still observes a refused claim.
var ErrMergeQueueWaiting = fmt.Errorf("%w: authorizing task is parked on an external wait", ErrConflict)

// mergeQueueAuthorization names the four outcomes a claim or replay must
// distinguish for one managed entry.
type mergeQueueAuthorization int

const (
	mergeQueueTaskAuthorizes mergeQueueAuthorization = iota
	mergeQueueTaskWaiting
	mergeQueueTaskPeerWaits
	mergeQueueTaskRevoked
)

// mergeQueueTaskAuthorization classifies one managed entry's authorizing
// task inside the caller's transaction: authorizing (active merging or a
// stage-drained queued hand-off), parked on a durable external wait for the
// exact head, parked there as a peer wait — the latest park answered a lane
// blockage caused by another task, not a new external failure — or lost
// (missing row, moved reviewed head, or any other state). Only the caller
// holding the exact recorded publishing batch may count a peer wait as
// retained authorization; every other gate sees a parked wait.
func mergeQueueTaskAuthorization(tx *Tx, entry MergeQueueEntry) (mergeQueueAuthorization, error) {
	task, err := readTask(tx.QueryRow(`SELECT `+taskFields+` FROM tasks WHERE id=?`, entry.TaskID))
	if errors.Is(err, ErrNotFound) {
		return mergeQueueTaskRevoked, nil
	}
	if err != nil {
		return mergeQueueTaskRevoked, fmt.Errorf("merge queue authorization %s: %w", entry.TaskID, err)
	}
	if task.ReviewedSHA != entry.Head {
		return mergeQueueTaskRevoked, nil
	}
	switch {
	case task.State == Merging:
		return mergeQueueTaskAuthorizes, nil
	case task.State == Queued && task.ResumeState == Merging && task.ExternalWait == nil:
		return mergeQueueTaskAuthorizes, nil
	case task.State == Queued && task.ResumeState == Merging && task.ExternalWait != nil:
		if task.WaitEpisode != nil && task.WaitEpisode.PeerWait {
			return mergeQueueTaskPeerWaits, nil
		}
		return mergeQueueTaskWaiting, nil
	}
	return mergeQueueTaskRevoked, nil
}

// AuthorizeMergeQueuePublish classifies, inside one read transaction, every
// managed entry of the exact recorded publishing batch against its
// authorizing task. It returns the task ids parked on a durable external
// wait of their own and the task ids whose authorization is lost; both empty
// means every managed entry still authorizes the recorded proof. A member
// parked as a peer wait — the latest park answered a lane blockage, not a
// new external failure — retains its authorization for this exact recorded
// candidate only and is listed in neither set; its queued entry stays
// ineligible for new work and a fresh claim still refuses it. The queue
// gates the final replay write on this classification: a waiting task
// defers the write while its recorded intent stays pending, and a lost
// authorization surfaces as an unknown publish instead of a remote write.
// Lost authorization wins the report — it never resolves on its own, while
// a wait does.
func (s *Store) AuthorizeMergeQueuePublish(ctx context.Context, entries []MergeQueueEntry) (waiting, revoked []string, err error) {
	err = s.Change(ctx, func(tx *Tx) error {
		for _, entry := range entries {
			if !entry.Managed {
				continue
			}
			switch auth, err := mergeQueueTaskAuthorization(tx, entry); {
			case err != nil:
				return err
			case auth == mergeQueueTaskWaiting:
				waiting = append(waiting, entry.TaskID)
			case auth == mergeQueueTaskRevoked:
				revoked = append(revoked, entry.TaskID)
			}
		}
		return nil
	})
	return waiting, revoked, err
}

const mergeQueueFields = `seq, lane, task_id, ref, head, base, candidate, state, reason, managed, diagnostic_id`

func scanMergeQueue(row rowScanner) (MergeQueueEntry, error) {
	entry := MergeQueueEntry{}
	err := row.Scan(&entry.Seq, &entry.Lane, &entry.TaskID, &entry.Ref, &entry.Head,
		&entry.Base, &entry.Candidate, &entry.State, &entry.Reason, &entry.Managed, &entry.DiagnosticID)
	return entry, ifMissing(err)
}

// insertQueuedMerge appends one entry at the lane's FIFO tail, always queued:
// caller-supplied state, proof and sequence are ignored.
func insertQueuedMerge(tx *Tx, entry MergeQueueEntry) (MergeQueueEntry, error) {
	result, err := tx.Exec(`INSERT INTO merge_queue
		(lane, task_id, ref, head, base, candidate, state, reason, managed)
		VALUES (?,?,?,?,'','',?,'',?)`,
		entry.Lane, entry.TaskID, entry.Ref, entry.Head, MergeQueued, entry.Managed)
	if err != nil {
		return MergeQueueEntry{}, fmt.Errorf("merge queue insert: %w", err)
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return MergeQueueEntry{}, fmt.Errorf("merge queue insert: %w", err)
	}
	return MergeQueueEntry{
		Seq: seq, Lane: entry.Lane, TaskID: entry.TaskID,
		Ref: entry.Ref, Head: entry.Head, State: MergeQueued, Managed: entry.Managed,
	}, nil
}

// EnqueueMerge records a merge request at the FIFO tail of its lane, always
// in queued state. Re-enqueueing the same (lane, task, ref, head) identity
// is idempotent and returns the stored entry; a Managed flip conflicts
// immediately — the flag is immutable, terminal head replacements included.
// A new head may replace a terminal entry. A pruned managed entry can also
// be replaced on the same head once authorized again. The old row is deleted
// inside the transaction so a rollback keeps it, and the replacement
// lands at the tail. A same-head/different-ref enqueue, or a rework of an
// active (queued, publishing) entry, conflicts.
func (s *Store) EnqueueMerge(ctx context.Context, entry MergeQueueEntry) (MergeQueueEntry, error) {
	if entry.Lane == "" || entry.TaskID == "" || entry.Ref == "" || entry.Head == "" {
		return MergeQueueEntry{}, fmt.Errorf("%w: merge queue entry needs a lane, task, ref and head", ErrConflict)
	}
	var stored MergeQueueEntry
	err := s.Change(ctx, func(tx *Tx) error {
		existing, err := scanMergeQueue(tx.QueryRow(`SELECT `+mergeQueueFields+`
			FROM merge_queue WHERE lane=? AND task_id=?`, entry.Lane, entry.TaskID))
		if errors.Is(err, ErrNotFound) {
			stored, err = insertQueuedMerge(tx, entry)
			return err
		}
		if err != nil {
			return fmt.Errorf("merge queue lookup: %w", err)
		}
		if existing.Managed != entry.Managed {
			return fmt.Errorf("%w: lane %s task %s is managed=%t, refusing %t",
				ErrConflict, entry.Lane, entry.TaskID, existing.Managed, entry.Managed)
		}
		if existing.Head == entry.Head {
			if existing.Ref != entry.Ref {
				return fmt.Errorf("%w: lane %s task %s holds head %s for ref %s, not %s",
					ErrConflict, entry.Lane, entry.TaskID, existing.Head, existing.Ref, entry.Ref)
			}
			if !existing.AuthorizationRevoked() {
				stored = existing
				return nil
			}
			authorized, err := mergeQueueAuthorized(tx, existing)
			if err != nil {
				return err
			}
			if !authorized {
				stored = existing
				return nil
			}
			// Reuse the terminal replacement path so stale claims cannot
			// touch a reauthorized entry even when its head is unchanged.
		}
		switch existing.State {
		case MergeMerged, MergeRepair:
			// terminal: the rework replaces it at the FIFO tail
			if _, err := tx.Exec(`DELETE FROM merge_queue WHERE seq=?`, existing.Seq); err != nil {
				return fmt.Errorf("merge queue replace seq %d: %w", existing.Seq, err)
			}
			stored, err = insertQueuedMerge(tx, entry)
			return err
		default:
			return fmt.Errorf("%w: lane %s task %s is %s on head %s and cannot be re-enqueued on %s",
				ErrConflict, entry.Lane, entry.TaskID, existing.State, existing.Head, entry.Head)
		}
	})
	if err != nil {
		return MergeQueueEntry{}, err
	}
	return stored, nil
}

// MergeQueueEntry reads one entry by its storage key; missing keys are
// ErrNotFound.
func (s *Store) MergeQueueEntry(ctx context.Context, lane, taskID string) (MergeQueueEntry, error) {
	if lane == "" || taskID == "" {
		return MergeQueueEntry{}, fmt.Errorf("%w: merge queue lookup needs a lane and task", ErrConflict)
	}
	entry, err := scanMergeQueue(s.db.QueryRowContext(ctx, `SELECT `+mergeQueueFields+`
		FROM merge_queue WHERE lane=? AND task_id=?`, lane, taskID))
	return entry, err
}

// MergeQueueEntries lists one lane in FIFO seq order, optionally filtered to
// a state. A limit of zero returns every match; negative limits are rejected.
func (s *Store) MergeQueueEntries(ctx context.Context, lane, state string, limit int) ([]MergeQueueEntry, error) {
	if lane == "" {
		return nil, fmt.Errorf("%w: merge queue listing needs a lane", ErrConflict)
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: merge queue limit must be non-negative, got %d", ErrConflict, limit)
	}
	query := `SELECT ` + mergeQueueFields + ` FROM merge_queue WHERE lane=?`
	args := []any{lane}
	if state != "" {
		query += ` AND state=?`
		args = append(args, state)
	}
	query += ` ORDER BY seq`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	return listMergeQueue(ctx, s.db, query, args)
}

// MergeQueueEligibleEntries lists one lane's queued entries that may join
// the next publishing batch, in FIFO seq order: unmanaged entries plus
// managed entries whose authorizing task is in the merging phase. A managed
// entry parked on an exact-head ready_to_merge task, and one whose task is
// parked on a durable external wait, holds its row and sequence while it
// cannot authorize work; both are excluded from eligible work and never
// consume window capacity — the limit counts eligible entries only, so a
// parked row cannot block later candidates. Eligibility never authorizes a
// publish: the queued->publishing claim re-checks the authorizing task
// inside its own transaction, distinguishing the waiting shape from a lost
// authorization.
func (s *Store) MergeQueueEligibleEntries(ctx context.Context, lane string, limit int) ([]MergeQueueEntry, error) {
	if lane == "" {
		return nil, fmt.Errorf("%w: merge queue listing needs a lane", ErrConflict)
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: merge queue limit must be non-negative, got %d", ErrConflict, limit)
	}
	query := `SELECT ` + mergeQueueFields + ` FROM merge_queue WHERE lane=? AND state=?
		AND (managed=0 OR EXISTS (
			SELECT 1 FROM tasks
			WHERE id=merge_queue.task_id AND reviewed_sha=merge_queue.head
				AND ` + mergeQueueAuthorizedPhase + `))`
	args := []any{lane, MergeQueued, Merging, Queued, Merging, Queued, Merging}
	query += ` ORDER BY seq`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	return listMergeQueue(ctx, s.db, query, args)
}

func listMergeQueue(ctx context.Context, db *sql.DB, query string, args []any) ([]MergeQueueEntry, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("merge queue list: %w", err)
	}
	defer rows.Close()
	var entries []MergeQueueEntry
	for rows.Next() {
		entry, err := scanMergeQueue(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// ReturnMergeQueueToReview atomically retires the checked lane entry and
// schedules fresh hosted CI for its exact reviewed head. Keep the verdict:
// green can resume without a second review or another human approval.
func (s *Store) ReturnMergeQueueToReview(ctx context.Context, entry MergeQueueEntry) error {
	return s.Change(ctx, func(tx *Tx) error {
		authorized, err := mergeQueueAuthorized(tx, entry)
		if err != nil {
			return err
		}
		if !authorized {
			return ErrConflict
		}
		task, err := tx.Task(entry.TaskID)
		if err != nil {
			return err
		}
		if task.PendingEffect != "" {
			return ErrConflict
		}
		result, err := tx.Exec("UPDATE merge_queue SET state=?,reason=? WHERE seq=? AND lane=? AND task_id=? AND head=? AND managed=1 AND state=?",
			MergeRepair, mergeQueuePruneReason, entry.Seq, entry.Lane, entry.TaskID, entry.Head, MergeQueued)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrConflict
		}
		task.State, task.ResumeState = Queued, Reviewing
		return tx.SaveTask(&task)
	})
}

// PruneMergeQueue moves every queued managed entry of the lane whose
// authorizing task row is gone or no longer matches (id, reviewed_sha=head,
// state merging, queued with resume_state merging, or parked at
// ready_to_merge on the exact head) to repair with the prune reason, in one
// atomic statement. A parked task only holds its row for the approval
// decision — it never authorizes publishing. Unmanaged entries, other
// lanes, and entries in any other state — including publishing — are
// untouched.
func (s *Store) PruneMergeQueue(ctx context.Context, lane string) error {
	if lane == "" {
		return fmt.Errorf("%w: merge queue pruning needs a lane", ErrConflict)
	}
	return s.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`UPDATE merge_queue
			SET state=?, base='', candidate='', reason=?
			WHERE lane=? AND state=? AND managed=1 AND NOT EXISTS (
				SELECT 1 FROM tasks
				WHERE id=merge_queue.task_id AND reviewed_sha=merge_queue.head
					AND `+mergeQueueHeldPhase+`)`,
			MergeRepair, mergeQueuePruneReason, lane, MergeQueued, Merging, Queued, Merging, ReadyToMerge); err != nil {
			return fmt.Errorf("merge queue prune %s: %w", lane, err)
		}
		return nil
	})
}

// validMergeQueueTransition gates the state machine: queued->publishing and
// publishing->merged settle work; repair needs a reason from either side;
// queued->merged is deliberately not offered this round — a queued entry
// that already landed on Git has no stored proof to settle against.
func validMergeQueueTransition(from, to, reason string) error {
	switch {
	case from == MergeQueued && to == MergePublishing:
	case from == MergeQueued && to == MergeRepair:
		if reason == "" {
			return fmt.Errorf("%w: merge queue repair from %s needs a reason", ErrConflict, from)
		}
	case from == MergePublishing && to == MergeMerged:
	case from == MergePublishing && to == MergeQueued:
	case from == MergePublishing && to == MergeRepair:
		if reason == "" {
			return fmt.Errorf("%w: merge queue repair from %s needs a reason", ErrConflict, from)
		}
	default:
		return fmt.Errorf("%w: merge queue cannot move %s to %s", ErrConflict, from, to)
	}
	return nil
}

// requirePublishingBatch verifies inside the transaction that the batch
// covers every publishing entry of the lane and that the caller's
// base/candidate match their common stored proof exactly. Settlement keys
// off seq, which survives a publishing->queued->publishing retry with the
// same attempt number, so only the exact current proof rules out settling a
// stale attempt.
func requirePublishingBatch(tx *Tx, lane string, stored []MergeQueueEntry, base, candidate string) error {
	var inflight int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM merge_queue WHERE lane=? AND state=?`,
		lane, MergePublishing).Scan(&inflight); err != nil {
		return fmt.Errorf("merge queue inflight count: %w", err)
	}
	if inflight != len(stored) {
		return fmt.Errorf("%w: lane %s has %d publishing entries, batch covers %d",
			ErrConflict, lane, inflight, len(stored))
	}
	commonBase, commonCandidate := stored[0].Base, stored[0].Candidate
	for _, entry := range stored[1:] {
		if entry.Base != commonBase || entry.Candidate != commonCandidate {
			return fmt.Errorf("%w: publishing proof differs across the batch (%q/%q vs %q/%q)",
				ErrConflict, commonBase, commonCandidate, entry.Base, entry.Candidate)
		}
	}
	if base != commonBase || candidate != commonCandidate {
		return fmt.Errorf("%w: settlement proof %q/%q does not match the stored %q/%q",
			ErrConflict, base, candidate, commonBase, commonCandidate)
	}
	return nil
}

// SetMergeQueueState atomically compare-and-sets one batch of same-lane
// entries from `from` to `to`. Every entry must match the stored Seq, Lane,
// TaskID, Ref, Head and Managed, and the stored state must be `from`; any
// mismatch, duplicate, or cross-lane entry rolls the whole batch back with
// ErrConflict.
//
// queued->publishing requires non-empty base/candidate proof, no other
// in-flight publishing entry in the lane — exactly one claim can start — and
// a live authorizing task row (id, reviewed_sha=head, state merging or
// queued with resume_state merging, e.g. parked by a stage drain) for every
// managed entry of the batch. Settlement from publishing
// (merged/queued/repair) requires the non-empty proof of every publishing
// entry of the lane, checked in one place by requirePublishingBatch.
// publishing->merged keeps the stored proof, publishing->queued drops proof
// and reason, and repair drops the proof and stores the reason so an
// unpublishable merge can be restarted with clear evidence.
func (s *Store) SetMergeQueueState(ctx context.Context, entries []MergeQueueEntry, from, to, base, candidate, reason string) error {
	return s.setMergeQueueState(ctx, entries, from, to, base, candidate, reason, nil)
}

// RecordMergeQueueCheckFailure attaches a diagnostic only while the managed
// task still authorizes this entry. The save callback runs inside the repair
// transaction, before terminal cleanup can see a canceled or merged task.
// It returns an empty index when diagnostic storage is unavailable.
func (s *Store) RecordMergeQueueCheckFailure(ctx context.Context, entry MergeQueueEntry, reason string, save func() string) error {
	return s.setMergeQueueState(ctx, []MergeQueueEntry{entry}, MergeQueued, MergeRepair, "", "", reason, save)
}

func (s *Store) setMergeQueueState(ctx context.Context, entries []MergeQueueEntry, from, to, base, candidate, reason string, save func() string) error {
	if err := validMergeQueueTransition(from, to, reason); err != nil {
		return err
	}
	if from == MergeQueued && to == MergePublishing && (base == "" || candidate == "") {
		return fmt.Errorf("%w: merge queue publishing needs a base and candidate", ErrConflict)
	}
	if from == MergePublishing && (base == "" || candidate == "") {
		return fmt.Errorf("%w: merge queue settlement needs the stored base and candidate", ErrConflict)
	}
	if len(entries) == 0 {
		return fmt.Errorf("%w: merge queue transition needs entries", ErrConflict)
	}
	return s.Change(ctx, func(tx *Tx) error {
		lane := entries[0].Lane
		seen := make(map[int64]struct{}, len(entries))
		for _, entry := range entries {
			if entry.Lane != lane {
				return fmt.Errorf("%w: merge queue batch spans lanes %s and %s", ErrConflict, lane, entry.Lane)
			}
			if _, dup := seen[entry.Seq]; dup {
				return fmt.Errorf("%w: merge queue batch repeats seq %d", ErrConflict, entry.Seq)
			}
			seen[entry.Seq] = struct{}{}
		}
		stored := make([]MergeQueueEntry, 0, len(entries))
		for _, want := range entries {
			got, err := scanMergeQueue(tx.QueryRow(`SELECT `+mergeQueueFields+`
				FROM merge_queue WHERE seq=?`, want.Seq))
			if errors.Is(err, ErrNotFound) {
				return fmt.Errorf("%w: merge queue seq %d is gone", ErrConflict, want.Seq)
			}
			if err != nil {
				return fmt.Errorf("merge queue load seq %d: %w", want.Seq, err)
			}
			if got.Lane != want.Lane || got.TaskID != want.TaskID || got.Ref != want.Ref ||
				got.Head != want.Head || got.Managed != want.Managed {
				return fmt.Errorf("%w: merge queue seq %d moved to %s/%s/%s/%s (managed %t)",
					ErrConflict, want.Seq, got.Lane, got.TaskID, got.Ref, got.Head, got.Managed)
			}
			if got.State != from {
				return fmt.Errorf("%w: merge queue seq %d is %s, want %s", ErrConflict, want.Seq, got.State, from)
			}
			stored = append(stored, got)
		}
		switch to {
		case MergePublishing:
			var inflight int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM merge_queue WHERE lane=? AND state=?`,
				lane, MergePublishing).Scan(&inflight); err != nil {
				return fmt.Errorf("merge queue inflight count: %w", err)
			}
			if inflight != 0 {
				return fmt.Errorf("%w: lane %s already has %d publishing entries", ErrConflict, lane, inflight)
			}
			var waitingTask, revokedTask MergeQueueEntry
			var haveWaiting, haveRevoked bool
			for _, got := range stored {
				if !got.Managed {
					continue
				}
				auth, err := mergeQueueTaskAuthorization(tx, got)
				if err != nil {
					return err
				}
				switch auth {
				case mergeQueueTaskWaiting, mergeQueueTaskPeerWaits:
					// a fresh claim may never start on a parked member —
					// peer-wait retention is bound to the recorded batch
					if !haveWaiting {
						waitingTask, haveWaiting = got, true
					}
				case mergeQueueTaskRevoked:
					if !haveRevoked {
						revokedTask, haveRevoked = got, true
					}
				}
			}
			if haveRevoked {
				return fmt.Errorf("%w: managed task %s no longer authorizes head %s",
					ErrConflict, revokedTask.TaskID, revokedTask.Head)
			}
			if haveWaiting {
				return fmt.Errorf("%w: task %s parks on an external wait for head %s and does not authorize the claim yet",
					ErrMergeQueueWaiting, waitingTask.TaskID, waitingTask.Head)
			}
			for _, got := range stored {
				if _, err := tx.Exec(`UPDATE merge_queue SET state=?, base=?, candidate=?, reason=''
					WHERE seq=?`, MergePublishing, base, candidate, got.Seq); err != nil {
					return fmt.Errorf("merge queue publish seq %d: %w", got.Seq, err)
				}
			}
		case MergeMerged:
			if err := requirePublishingBatch(tx, lane, stored, base, candidate); err != nil {
				return err
			}
			// the verified proof is the merge evidence and stays untouched
			for _, got := range stored {
				if _, err := tx.Exec(`UPDATE merge_queue SET state=?, reason=? WHERE seq=?`,
					MergeMerged, reason, got.Seq); err != nil {
					return fmt.Errorf("merge queue merge seq %d: %w", got.Seq, err)
				}
			}
		default:
			// queued and repair both leave an unpublished entry without proof;
			// only repair keeps a reason — ->queued clears it
			if from == MergePublishing {
				if err := requirePublishingBatch(tx, lane, stored, base, candidate); err != nil {
					return err
				}
			}
			storedReason := ""
			if to == MergeRepair {
				storedReason = reason
			}
			for _, got := range stored {
				var diagnosticID string
				if save != nil && got.Managed {
					authorized, err := mergeQueueAuthorized(tx, got)
					if err != nil {
						return err
					}
					if authorized {
						diagnosticID = save()
					}
				}
				if _, err := tx.Exec(`UPDATE merge_queue SET state=?, base='', candidate='', reason=?, diagnostic_id=?
					WHERE seq=?`, to, storedReason, diagnosticID, got.Seq); err != nil {
					return fmt.Errorf("merge queue move seq %d to %s: %w", got.Seq, to, err)
				}
			}
		}
		return nil
	})
}
