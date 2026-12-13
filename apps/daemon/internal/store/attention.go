package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"
)

type Attention struct {
	ID                int64             `json:"id"`
	TaskID            string            `json:"task_id"`
	Kind              string            `json:"kind"`
	Revision          int64             `json:"revision"`
	Prompt            string            `json:"prompt_text"`
	Status            string            `json:"status"`
	ResolvedByChannel string            `json:"resolved_by_channel,omitempty"`
	Response          string            `json:"response_text,omitempty"`
	ExternalRefs      map[string]string `json:"external_refs"`
	CreatedAt         time.Time         `json:"created_at"`
	ResolvedAt        *time.Time        `json:"resolved_at,omitempty"`
}

// LeadReplyPhase maps a dialogue blocker to the originating task phase.
func (a Attention) LeadReplyPhase() string {
	switch a.Kind {
	case NeedsInput, AttentionReviewTakeover:
		return NeedsInput
	case AttentionReadyToMerge:
		return ReadyToMerge
	default:
		return ""
	}
}

const attentionFields = `id,task_id,kind,revision,prompt_text,status,resolved_by_channel,response_text,
	external_refs_json,created_at,resolved_at`

func readAttention(row rowScanner) (Attention, error) {
	var attention Attention
	var refs string
	var created, resolved int64
	err := row.Scan(&attention.ID, &attention.TaskID, &attention.Kind, &attention.Revision,
		&attention.Prompt, &attention.Status, &attention.ResolvedByChannel, &attention.Response,
		&refs, &created, &resolved)
	if err != nil {
		return attention, ifMissing(err)
	}
	attention.CreatedAt = fromNS(created)
	if resolved != 0 {
		instant := fromNS(resolved)
		attention.ResolvedAt = &instant
	}
	err = decode("attention external refs", refs, &attention.ExternalRefs)
	return attention, err
}

func (tx *Tx) OpenAttention(id string) (Attention, error) {
	return readAttention(tx.QueryRow("SELECT "+attentionFields+
		" FROM attentions WHERE task_id=? AND status='open'", id))
}

func (tx *Tx) LatestAttention(taskID string) (Attention, error) {
	return readAttention(tx.QueryRow("SELECT "+attentionFields+
		" FROM attentions WHERE task_id=? ORDER BY id DESC LIMIT 1", taskID))
}

func (tx *Tx) Attention(taskID string, id int64) (Attention, error) {
	return readAttention(tx.QueryRow("SELECT "+attentionFields+" FROM attentions WHERE task_id=? AND id=?", taskID, id))
}

// LatestLeadGitHubAttention returns the newest attention relevant to Lead
// metadata authorization. Newer open attentions and structured takeover
// verdicts supersede earlier replies. Recovery bookkeeping is skipped so
// /resume can reconcile a write under its original authorization.
func (tx *Tx) LatestLeadGitHubAttention(taskID string) (Attention, error) {
	return readAttention(tx.QueryRow("SELECT "+attentionFields+
		" FROM attentions WHERE task_id=? AND kind IN (?,?,?) ORDER BY id DESC LIMIT 1",
		taskID, NeedsInput, AttentionReadyToMerge, AttentionReviewTakeover))
}

func (s *Store) OpenAttention(ctx context.Context, id string) (Attention, error) {
	return readAttention(s.db.QueryRowContext(ctx, "SELECT "+attentionFields+
		" FROM attentions WHERE task_id=? AND status='open'", id))
}

// scanResolvedReplies drains bounded reply rows, newest first.
func scanResolvedReplies(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var replies []string
	for rows.Next() {
		var reply string
		if err := rows.Scan(&reply); err != nil {
			return nil, err
		}
		replies = append(replies, reply)
	}
	return replies, rows.Err()
}

// resolvedRepliesQuery includes both resolved replies and typed dialogue
// linked to a retained blocker. Legacy duplicates with identical response
// text are represented by the Attention row. The result is newest-first
// with a stable tie-break and a trailing limit.
const resolvedRepliesQuery = `SELECT reply FROM (
	SELECT response_text AS reply, resolved_at AS ts, id, 0 AS mbox FROM attentions
		WHERE task_id=? AND status='resolved' AND response_text<>''
	UNION ALL
	SELECT json_extract(m.payload_json,'$.message') AS reply, m.created_at AS ts, m.id, 1 AS mbox
		FROM actor_mailbox m
		WHERE m.task_id=? AND m.to_actor_id=m.task_id||':lead' AND m.kind='human_reply'
			AND json_extract(m.payload_json,'$.message')<>''
			AND json_extract(m.payload_json,'$.phase') IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM attentions a WHERE a.task_id=m.task_id
				AND a.id=json_extract(m.payload_json,'$.attention_id') AND a.status='resolved'
				AND a.response_text=json_extract(m.payload_json,'$.message'))
	)
	ORDER BY ts DESC, id DESC, mbox DESC LIMIT ?`

// ResolvedReplies returns the private human reply texts recorded on the
// task's resolved attentions plus the retained Lead-mailbox human replies,
// newest first, bounded to limit entries. This is the narrowly scoped local
// read backing the metadata write-authorization screen: a historical reply
// quoted back by a later proposed edit must never be written to GitHub.
// A pure local read of existing rows — no scheduling semantics, no remote
// calls — it never returns open attention prompts and never mutates
// anything. The caller bounds usage: a result of exactly limit entries says
// nothing about older rows beyond the cut.
func (s *Store) ResolvedReplies(ctx context.Context, taskID string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	return scanResolvedReplies(s.db.QueryContext(ctx, resolvedRepliesQuery, taskID, taskID, limit))
}

func (s *Store) OpenAttentions(ctx context.Context) ([]Attention, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+attentionFields+" FROM attentions WHERE status='open' ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Attention
	for rows.Next() {
		attention, err := readAttention(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, attention)
	}
	return result, rows.Err()
}

const reviewerHandoffRef = "reviewer_ci_handoff"

func (a Attention) HasReviewerCIHandoff() bool {
	return a.ExternalRefs[reviewerHandoffRef] != ""
}

// NewAttention creates an attention without external refs.
func (tx *Tx) NewAttention(task Task, kind, prompt string) error {
	return tx.newAttention(task, kind, prompt, map[string]string{})
}

const AttentionBaseBranchCorrectionRef = "issue_base_branch_correction"

// NewReconcileAttention is the narrow constructor for a reconcile pause: it
// fixes the kind, requires a resumable reconcile state, and accepts only the
// reserved pause-cause and invalid Issue target refs, which the pause
// producer binds in this same transaction.
func (tx *Tx) NewReconcileAttention(task Task, prompt string, refs map[string]string) error {
	if task.State != Reconcile || task.ResumeState == "" {
		return errors.New("reconcile attention requires a resumable reconcile state")
	}
	for key, value := range refs {
		if key != AttentionCauseRef && (key != AttentionBaseBranchCorrectionRef || value != "1" ||
			task.ResumeState != Running || !task.CanCorrectBaseBranch()) {
			return fmt.Errorf("reserved attention ref %q is not accepted here", key)
		}
	}
	return tx.newAttention(task, AttentionReconcile, prompt, refs)
}

// protectedPathsRef stores the redacted list in the attention transaction.
const (
	protectedPathsRef     = "protected_paths_v1"
	protectedBranchRef    = "protected_branch"
	AttentionReadyToMerge = "ready_to_merge"
)

func (tx *Tx) NewProtectedPathsAttention(task Task, prompt string, paths []string) error {
	if task.State != ReadyToMerge || len(paths) == 0 {
		return errors.New("protected paths require a merge approval with matching evidence")
	}
	raw, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	return tx.newAttention(task, AttentionReadyToMerge, prompt, map[string]string{protectedPathsRef: string(raw)})
}

// NewProtectedBranchAttention records a redacted target with an approval request.
func (tx *Tx) NewProtectedBranchAttention(task Task, prompt, redactedBranch string) error {
	if task.State != ReadyToMerge || task.ReviewedSHA == "" || redactedBranch == "" {
		return errors.New("protected branch requires a merge approval with a reviewed head and target")
	}
	return tx.newAttention(task, AttentionReadyToMerge, prompt, map[string]string{protectedBranchRef: redactedBranch})
}

func (a Attention) ProtectedPaths() []string {
	var paths []string
	if a.Kind == AttentionReadyToMerge && json.Unmarshal([]byte(a.ExternalRefs[protectedPathsRef]), &paths) == nil {
		return paths
	}
	return nil
}

// WithoutProtectedPaths omits the full evidence from ordinary attention payloads.
func (a Attention) WithoutProtectedPaths() Attention {
	if a.Status == "open" {
		// Reopened legacy dialogue blockers keep their private resolution
		// provenance for deduplication without exposing it on the open card.
		a.Response, a.ResolvedByChannel, a.ResolvedAt = "", "", nil
	}
	if _, ok := a.ExternalRefs[protectedPathsRef]; ok {
		a.ExternalRefs = maps.Clone(a.ExternalRefs)
		delete(a.ExternalRefs, protectedPathsRef)
	}
	return a
}

func (s *Store) ApprovalAttention(ctx context.Context, taskID string, revision int64) (Attention, error) {
	return readAttention(s.db.QueryRowContext(ctx, "SELECT "+attentionFields+
		" FROM attentions WHERE task_id=? AND revision=? AND kind=? ORDER BY id DESC LIMIT 1",
		taskID, revision, AttentionReadyToMerge))
}

// NewReviewerCIAttention binds the attention to the exact frozen reviewer handoff.
func (tx *Tx) NewReviewerCIAttention(task Task, prompt, handoff string) error {
	return tx.newAttention(task, NeedsInput, prompt, map[string]string{reviewerHandoffRef: handoff})
}

func (tx *Tx) newAttention(task Task, kind, prompt string, refs map[string]string) error {
	// Nobody is left to answer a finished task, and saveTask closes what it
	// still asked, so none opens on one either: a caller that ends a task and
	// asks in the same transaction fails here instead of leaving the question
	// behind for good.
	if task.State == Merged || task.State == Cancelled {
		return ErrConflict
	}
	// A substantive transition replaces only an older blocker. Retiring it
	// with an empty channel and reply preserves history without human consent.
	open, err := tx.OpenAttention(task.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil {
		if open.Revision >= task.Revision {
			return ErrConflict
		}
		if err := tx.ResolveAttention(open, "", ""); err != nil {
			return err
		}
	}
	attention := Attention{
		TaskID: task.ID, Kind: kind, Prompt: prompt, Status: "open", Revision: task.Revision,
		CreatedAt: time.Now().UTC(), ExternalRefs: refs,
	}
	encoded, err := encode(refs)
	if err != nil {
		return err
	}
	result, err := tx.Exec(`INSERT INTO attentions(task_id,kind,revision,prompt_text,created_at,external_refs_json)
		VALUES (?,?,?,?,?,?)`, task.ID, kind, attention.Revision, prompt, ns(attention.CreatedAt), encoded)
	if err != nil {
		return err
	}
	attention.ID, err = result.LastInsertId()
	if err != nil {
		return err
	}
	return tx.Event("attention.changed", task.ID, attention.WithoutProtectedPaths())
}

func (tx *Tx) ResolveAttention(attention Attention, channel, reply string) error {
	return tx.resolveAttention(attention, channel, reply, true)
}

// ResolveLeadDecisionAttention keeps the selected reply as private evidence
// for the existing delivery gate while publishing only the blocker change.
func (tx *Tx) ResolveLeadDecisionAttention(attention Attention, channel, reply string) error {
	return tx.resolveAttention(attention, channel, reply, false)
}

func (tx *Tx) resolveAttention(attention Attention, channel, reply string, publishReply bool) error {
	now := time.Now().UTC()
	result, err := tx.Exec(`UPDATE attentions SET status='resolved',resolved_by_channel=?,response_text=?,
		resolved_at=? WHERE id=? AND status='open'`, channel, reply, ns(now), attention.ID)
	if err != nil {
		return err
	}
	if err := requireOne(result); err != nil {
		return err
	}
	attention.Status, attention.ResolvedByChannel = "resolved", channel
	attention.Response = ""
	if publishReply {
		attention.Response = reply
	}
	attention.ResolvedAt = &now
	return tx.Event("attention.changed", attention.TaskID, attention.WithoutProtectedPaths())
}

// ReopenLeadReplyAttention repairs a legacy reply that closed its blocker
// on delivery. The original row and refs are kept, and no prompt is republished.
func (tx *Tx) ReopenLeadReplyAttention(attention Attention, reply LeadReply) error {
	if reply.AttentionID == nil || *reply.AttentionID != attention.ID ||
		reply.Phase != attention.LeadReplyPhase() || attention.Status != "resolved" ||
		attention.ResolvedAt == nil || attention.Response != reply.Message {
		return ErrConflict
	}
	// A finished task is never asked again either.
	result, err := tx.Exec(`UPDATE attentions SET status='open'
		WHERE id=? AND task_id=? AND status='resolved'
		AND NOT EXISTS (SELECT 1 FROM attentions WHERE task_id=? AND status='open')
		AND EXISTS (SELECT 1 FROM tasks WHERE id=? AND state NOT IN (?,?))`,
		attention.ID, attention.TaskID, attention.TaskID, attention.TaskID, Merged, Cancelled)
	if err != nil {
		return err
	}
	return requireOne(result)
}

// RefreshReviewTakeoverRevision preserves the frozen evidence and the original
// attention ID while invalidating submissions from before the Lead dialogue.
// The task update already prompts clients to refresh the detail snapshot.
func (tx *Tx) RefreshReviewTakeoverRevision(task Task, attention Attention) error {
	if task.ID != attention.TaskID || task.State != NeedsInput || task.ResumeState != Reviewing ||
		attention.Kind != AttentionReviewTakeover || task.Revision <= attention.Revision {
		return ErrConflict
	}
	result, err := tx.Exec(`UPDATE attentions SET revision=? WHERE id=? AND task_id=? AND revision=? AND status='open'`,
		task.Revision, attention.ID, task.ID, attention.Revision)
	if err != nil {
		return err
	}
	return requireOne(result)
}

// RetireLeadBlocker settles an open dialogue blocker when the task commits a
// substantive transition. Its resolution carries no human authorization.
func (tx *Tx) RetireLeadBlocker(taskID string) error {
	attention, err := tx.OpenAttention(taskID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if attention.LeadReplyPhase() == "" {
		return ErrConflict
	}
	return tx.ResolveAttention(attention, "", "")
}

// closeTerminalAttention settles whatever a merged or cancelled task still
// asked. Nobody is left to answer such a question, and an open one keeps
// every reader of open attentions working for a task that has ended. Like a
// retired blocker it carries no human authorization and no reply.
func (tx *Tx) closeTerminalAttention(taskID string) error {
	attention, err := tx.OpenAttention(taskID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return tx.ResolveAttention(attention, "", "")
}

// ReviewerCIAttention finds the exact attention independently of later task updates.
func (s *Store) ReviewerCIAttention(ctx context.Context, taskID, handoff string) (Attention, error) {
	return readAttention(s.db.QueryRowContext(ctx, "SELECT "+attentionFields+`
		FROM attentions WHERE task_id=? AND kind=? AND json_extract(external_refs_json, '$.reviewer_ci_handoff')=?
		AND 1=(SELECT COUNT(*) FROM attentions WHERE task_id=? AND json_extract(external_refs_json, '$.reviewer_ci_handoff')=?)`,
		taskID, NeedsInput, handoff, taskID, handoff))
}

// LegacyReviewerCIAttention supplies the latest attention only when its
// historical CI prompt is unique within this run's execution window.
func (s *Store) LegacyReviewerCIAttention(ctx context.Context, taskID, promptPrefix string, since time.Time) (Attention, error) {
	return readAttention(s.db.QueryRowContext(ctx, "SELECT "+attentionFields+`
		FROM attentions WHERE id=(SELECT MAX(id) FROM attentions WHERE task_id=?)
		AND kind=? AND created_at>=? AND instr(prompt_text,?)=1
		AND 1=(SELECT COUNT(*) FROM attentions WHERE task_id=? AND kind=? AND created_at>=? AND instr(prompt_text,?)=1)`,
		taskID, NeedsInput, ns(since), promptPrefix, taskID, NeedsInput, ns(since), promptPrefix))
}

func (s *Store) AttentionRef(ctx context.Context, id int64, key, value string) error {
	if key == reviewTakeoverRef || key == reviewVerificationRef || key == reviewerHandoffRef || key == AttentionCauseRef || key == protectedPathsRef || key == protectedBranchRef {
		// Evidence and handoff refs are immutable after creation.
		return ErrConflict
	}
	return s.Change(ctx, func(tx *Tx) error {
		attention, err := readAttention(tx.QueryRow("SELECT "+attentionFields+
			" FROM attentions WHERE id=?", id))
		if err != nil {
			return err
		}
		attention.ExternalRefs[key] = value
		refs, err := encode(attention.ExternalRefs)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE attentions SET external_refs_json=? WHERE id=?", refs, id)
		return err
	})
}

// UpdateTask reloads the task in the transaction so a concurrent Steering request is preserved.
func (s *Store) UpdateTask(ctx context.Context, id, expectedState string, update func(*Task) error) (Task, error) {
	var task Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		task, err = tx.Task(id)
		if err != nil {
			return err
		}
		if task.State != expectedState {
			return ErrConflict
		}
		if err := update(&task); err != nil {
			return err
		}
		return tx.SaveTask(&task)
	})
	return task, err
}

// SetAttention is the legacy attention transition: the attention row is
// created without fresh evidence, so a reconcile pause it creates renders
// through the centralized metadata-only fallback. Fresh pause producers
// use SetAttentionEvidence.
func (s *Store) SetAttention(ctx context.Context, id, expectedState, newState, kind, prompt string) error {
	return s.SetAttentionEvidence(ctx, id, expectedState, newState, kind, prompt, nil)
}

// SetAttentionEvidence is SetAttention with a narrow producer seam for
// reconcile pause evidence (issue #224): produce runs INSIDE the same
// transaction after the task save and receives the post-save task, so the
// evidence it returns is bound to the attention's exact (current) revision
// atomically. It returns the reserved AttentionCauseRef payload already
// rendered by the outbound audit layer — store never imports audit, and
// the payload string is the only value this seam accepts — or "" to keep
// the legacy metadata-only pause. A producer error aborts the whole
// transition; the producer itself never fails on a privacy read (the
// envelope fails closed instead).
func (s *Store) SetAttentionEvidence(ctx context.Context, id, expectedState, newState, kind, prompt string,
	produce func(tx *Tx, task Task) (string, error)) error {
	return s.setAttention(ctx, id, expectedState, newState, kind, prompt, nil, produce)
}

// SetAttentionFrom requires the exact task snapshot observed by a producer.
func (s *Store) SetAttentionFrom(ctx context.Context, expected Task, newState, kind, prompt string,
	produce func(tx *Tx, task Task) (string, error)) error {
	return s.setAttention(ctx, expected.ID, expected.State, newState, kind, prompt, &expected, produce)
}

func (s *Store) setAttention(ctx context.Context, id, expectedState, newState, kind, prompt string,
	expected *Task, produce func(tx *Tx, task Task) (string, error)) error {
	return s.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(id)
		if err != nil {
			return err
		}
		if task.State != expectedState || expected != nil && (task.Revision != expected.Revision ||
			task.PendingEffect != expected.PendingEffect || task.ReconcileAction != expected.ReconcileAction) {
			return ErrConflict
		}
		return tx.SetAttention(task, newState, kind, prompt, produce)
	})
}

// SetAttention mutates the caller's fresh in-transaction task snapshot to
// newState, saves it, and creates the attention in the same transaction. A
// reconcile transition parks the prior state as ResumeState, and a non-nil
// produce binds the reserved cause-ref evidence (or "" for the legacy
// metadata-only pause); any producer error aborts the whole transition.
func (tx *Tx) SetAttention(task Task, newState, kind, prompt string,
	produce func(tx *Tx, task Task) (string, error)) error {
	if newState == Reconcile {
		task.ReconcileReason = prompt
		task.ResumeState = task.State
	}
	task.State = newState
	if err := tx.SaveTask(&task); err != nil {
		return err
	}
	if produce == nil {
		return tx.NewAttention(task, kind, prompt)
	}
	if newState != Reconcile || kind != AttentionReconcile {
		return errors.New("attention evidence producer requires a reconcile pause")
	}
	payload, err := produce(tx, task)
	if err != nil {
		return err
	}
	refs := map[string]string{}
	if payload != "" {
		refs[AttentionCauseRef] = payload
	}
	return tx.NewReconcileAttention(task, prompt, refs)
}

type Override struct {
	Payload []byte
	ETag    string
}

func (s *Store) Override(ctx context.Context, repo string) (Override, error) {
	return readOverride(s.db.QueryRowContext(ctx, "SELECT config_json,etag FROM repo_overrides WHERE repo=?", repo))
}

func (tx *Tx) Override(repo string) (Override, error) {
	return readOverride(tx.QueryRow("SELECT config_json,etag FROM repo_overrides WHERE repo=?", repo))
}

func readOverride(row rowScanner) (Override, error) {
	var override Override
	err := row.Scan(&override.Payload, &override.ETag)
	return override, ifMissing(err)
}

func (tx *Tx) PutOverride(repo, expectedTag string, override Override) error {
	var current string
	err := tx.QueryRow("SELECT etag FROM repo_overrides WHERE repo=?", repo).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if expectedTag != current {
		return ErrConflict
	}
	_, err = tx.Exec(`INSERT INTO repo_overrides(repo,config_json,etag,updated_at) VALUES (?,?,?,?)
		ON CONFLICT(repo) DO UPDATE SET config_json=excluded.config_json,etag=excluded.etag,updated_at=excluded.updated_at`,
		repo, override.Payload, override.ETag, ns(time.Now().UTC()))
	return err
}

// RecordAttentionComment deduplicates GitHub's source identity in the same
// transaction as HITL admission. A rejected action does not consume it.
func (tx *Tx) RecordAttentionComment(attentionID, commentID int64) (bool, error) {
	result, err := tx.Exec(`INSERT INTO attention_comment_receipts(attention_id,comment_id)
		VALUES (?,?) ON CONFLICT(attention_id,comment_id) DO NOTHING`, attentionID, commentID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Store) AttentionCommentReceipts(ctx context.Context, attentionID int64) (map[int64]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT comment_id FROM attention_comment_receipts WHERE attention_id=?", attentionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	receipts := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		receipts[id] = struct{}{}
	}
	return receipts, rows.Err()
}
