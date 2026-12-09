package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrLeadEditConflict reports a retargeting or conflicting duplicate against
// an already-journaled Lead GitHub metadata edit: the existing durable row
// binds a different authorization, candidate, remote identity or content,
// and the durable record always wins.
var ErrLeadEditConflict = errors.New("lead github edit conflicts with the durable record")

// Lead GitHub metadata edit fields. One durable row per (task, field):
// accepting a new plan for a field whose row already exists is idempotent
// only when it repeats the exact same authorization and content.
const (
	LeadEditIssueBody = "issue_body"
	LeadEditPRTitle   = "pr_title"
)

// LeadGitHubEdit is one durable write intent without its completion state:
// the full expected/desired data stays private to the store. BaselineProof
// is the opaque exact baseline proof captured from the identity-checked
// snapshot the Lead context delivered; it stays empty for legacy rows,
// which keep the exact-match delivery contract.
type LeadGitHubEdit struct {
	Field         string
	Expected      string
	Desired       string
	BaselineProof string
}

// LeadGitHubPlan is the typed durable edit plan persisted when a Lead
// outcome is accepted: it binds every edit to the authorizing attention id,
// the exact candidate commit and the remote identity, so execution can never
// apply an edit outside its exact authorization.
type LeadGitHubPlan struct {
	TaskID              string
	AttentionID         int64
	AuthorizationTurnID int64
	Repo                string
	Candidate           string
	PRNumber            int
	IssueNumber         int
	Edits               []LeadGitHubEdit
}

// LeadGitHubEditRow is one journaled edit with its durable completion state.
type LeadGitHubEditRow struct {
	LeadGitHubEdit
	AttentionID         int64
	AuthorizationTurnID int64
	Repo                string
	Candidate           string
	PRNumber            int
	IssueNumber         int
	State               string // "pending", "done" or "superseded"
	// ResolvedTargetDigest durably records the digest of the exact
	// reconstructed write payload bound immediately before the single
	// write: the read-back proves the landed write by digest comparison
	// alone, and an explicit recovery reconstructs the payload from the
	// proven baseline and compares digests before writing. No cleartext
	// copy of restored credential-like spans is persisted. Empty on rows
	// that were never bound to a write.
	ResolvedTargetDigest string
}

// PutLeadGitHubEdits journals the accepted plan inside the caller's
// transaction. Idempotency contract: re-persisting the same accepted plan
// (same attention, candidate, remote identity, expected and desired per
// field) succeeds without change and never resets a completed field; any
// retargeting — a different desired/expected content, a different
// authorization, candidate or remote identity for a journaled field — fails
// with ErrLeadEditConflict and writes nothing for that field.
func (tx *Tx) PutLeadGitHubEdits(plan LeadGitHubPlan) error {
	if plan.TaskID == "" || (plan.AttentionID <= 0 && plan.AuthorizationTurnID <= 0) {
		return fmt.Errorf("%w: plan requires a task identity and an authorization source", ErrLeadEditConflict)
	}
	now := ns(time.Now().UTC())
	for _, edit := range plan.Edits {
		switch edit.Field {
		case LeadEditIssueBody, LeadEditPRTitle:
		default:
			return fmt.Errorf("%w: unknown edit field %q", ErrLeadEditConflict, edit.Field)
		}
		var (
			attentionID, authorizationTurnID int64
			repo                             string
			candidate                        string
			prNumber, issueNumber            int
			expected, desired                string
			state, baselineProof             string
		)
		err := tx.QueryRow(`SELECT attention_id,candidate,pr_number,issue_number,expected,desired,state,authorization_turn_id,repo,baseline_proof
			FROM lead_github_edits WHERE task_id=? AND field=?`, plan.TaskID, edit.Field).
			Scan(&attentionID, &candidate, &prNumber, &issueNumber, &expected, &desired, &state, &authorizationTurnID, &repo, &baselineProof)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := tx.Exec(`INSERT INTO lead_github_edits
				(task_id,attention_id,field,expected,desired,candidate,pr_number,issue_number,state,created_at,updated_at,authorization_turn_id,repo,baseline_proof)
				VALUES (?,?,?,?,?,?,?,?,'pending',?,?,?,?,?)`,
				plan.TaskID, plan.AttentionID, edit.Field, edit.Expected, edit.Desired,
				plan.Candidate, plan.PRNumber, plan.IssueNumber, now, now, plan.AuthorizationTurnID, plan.Repo, edit.BaselineProof); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		// The stored candidate is bound separately at execution time. The
		// baseline proof is content-derived from the same snapshot the plan
		// was interpreted against, so it joins the acceptance idempotency
		// comparison: re-accepting identical content against a moved remote
		// baseline fails closed instead of silently rebinding the proof.
		same := attentionID == plan.AttentionID && prNumber == plan.PRNumber &&
			issueNumber == plan.IssueNumber && expected == edit.Expected && desired == edit.Desired &&
			authorizationTurnID == plan.AuthorizationTurnID && (repo == "" || repo == plan.Repo) &&
			baselineProof == edit.BaselineProof
		newer := plan.AttentionID > attentionID || plan.AuthorizationTurnID > authorizationTurnID
		sameAuthority := plan.AttentionID == attentionID && plan.AuthorizationTurnID == authorizationTurnID
		switch {
		case state == "done" && same:
			// The same accepted plan re-accepted after the field already
			// completed: idempotent, and the completion marker stays.
		case state == "done" && newer,
			state == "superseded" && (newer || sameAuthority):
			// Lead may revise an unsent plan against the live remote text
			// within the same authorization. A delivered edit needs a
			// newer authorization before the field can be edited again.
			if _, err := tx.Exec(`UPDATE lead_github_edits SET attention_id=?,expected=?,desired=?,candidate='',
				pr_number=?,issue_number=?,authorization_turn_id=?,repo=?,baseline_proof=?,resolved_target_digest='',state='pending',updated_at=? WHERE task_id=? AND field=?`,
				plan.AttentionID, edit.Expected, edit.Desired,
				plan.PRNumber, plan.IssueNumber, plan.AuthorizationTurnID, plan.Repo, edit.BaselineProof, now, plan.TaskID, edit.Field); err != nil {
				return err
			}
		case state == "pending" && same:
			if _, err := tx.Exec(`UPDATE lead_github_edits SET updated_at=? WHERE task_id=? AND field=?`,
				now, plan.TaskID, edit.Field); err != nil {
				return err
			}
		default:
			// A pending plan never retargets, and a completed plan is only
			// superseded by a strictly newer authorization: the same
			// authority with divergent content fails closed.
			return fmt.Errorf("%w: %s edit is already journaled with a different authorization, binding or content",
				ErrLeadEditConflict, edit.Field)
		}
	}
	return nil
}

// LeadGitHubEdits returns the task's journaled metadata edits, oldest id
// first. A task without a journal returns an empty slice, not an error.
func (tx *Tx) LeadGitHubEdits(taskID string) ([]LeadGitHubEditRow, error) {
	rows, err := tx.Query(`SELECT field,expected,desired,attention_id,candidate,pr_number,issue_number,state,authorization_turn_id,repo,baseline_proof,resolved_target_digest
		FROM lead_github_edits WHERE task_id=? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []LeadGitHubEditRow
	for rows.Next() {
		var row LeadGitHubEditRow
		if err := rows.Scan(&row.Field, &row.Expected, &row.Desired, &row.AttentionID,
			&row.Candidate, &row.PRNumber, &row.IssueNumber, &row.State, &row.AuthorizationTurnID, &row.Repo,
			&row.BaselineProof, &row.ResolvedTargetDigest); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// BindLeadGitHubEditCandidate pins a pending edit to the exact proven
// candidate commit immediately before its write. The initial binding
// (empty stored candidate) accepts any head; a retry must repeat the same
// head. Done rows are never rebound.
func (tx *Tx) BindLeadGitHubEditCandidate(taskID, field, candidate string) error {
	var bound, state string
	err := tx.QueryRow(`SELECT candidate,state FROM lead_github_edits WHERE task_id=? AND field=?`,
		taskID, field).Scan(&bound, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("bind %s edit candidate: %w", field, ErrNotFound)
	}
	if err != nil {
		return err
	}
	if state != "pending" {
		return fmt.Errorf("bind %s edit candidate: %w", field, ErrConflict)
	}
	if bound != "" && bound != candidate {
		return fmt.Errorf("%w: %s edit is bound to a different candidate", ErrLeadEditConflict, field)
	}
	if bound == candidate {
		return nil
	}
	if _, err := tx.Exec(`UPDATE lead_github_edits SET candidate=?, updated_at=? WHERE task_id=? AND field=?`,
		candidate, ns(time.Now().UTC()), taskID, field); err != nil {
		return err
	}
	return nil
}

// ResolveLeadGitHubEditTarget durably records the digest of the exact
// reconstructed write payload for a pending edit immediately before its
// single write: the read-back proves the landed write by digest comparison,
// and an uncertain-write recovery reconstructs the payload from the proven
// baseline and compares digests before writing. No cleartext copy of the
// payload is persisted. The row must still be pending; the resolution never
// touches the authorization or completion state.
func (tx *Tx) ResolveLeadGitHubEditTarget(taskID, field, digest string) error {
	result, err := tx.Exec(`UPDATE lead_github_edits SET resolved_target_digest=?, updated_at=?
		WHERE task_id=? AND field=? AND state='pending'`, digest, ns(time.Now().UTC()), taskID, field)
	if err != nil {
		return err
	}
	return requireOne(result)
}

// MarkLeadGitHubEditDone records the durable completion marker for one
// field. Idempotent: marking a completed field done again succeeds.
func (tx *Tx) MarkLeadGitHubEditDone(taskID, field string) error {
	result, err := tx.Exec(`UPDATE lead_github_edits SET state='done', updated_at=?
		WHERE task_id=? AND field=?`, ns(time.Now().UTC()), taskID, field)
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err != nil || rows == 0 {
		return fmt.Errorf("mark %s edit done: %w", field, ErrNotFound)
	}
	return nil
}

// RetireUnsentLeadGitHubEdits discards only the intents that have never had
// a write attempt bound. An uncertain write stays in the recovery journal.
func (tx *Tx) RetireUnsentLeadGitHubEdits(taskID string) (bool, error) {
	var attempted int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM lead_github_edits
		WHERE task_id=? AND state='pending' AND candidate<>''`, taskID).Scan(&attempted); err != nil {
		return false, err
	}
	if attempted != 0 {
		return false, nil
	}
	result, err := tx.Exec(`UPDATE lead_github_edits SET state='superseded', updated_at=?
		WHERE task_id=? AND state='pending' AND candidate=''`, ns(time.Now().UTC()), taskID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

func (tx *Tx) RetireReadBackLeadGitHubEdit(taskID, field, candidate string) error {
	result, err := tx.Exec(`UPDATE lead_github_edits SET state='superseded', updated_at=?
		WHERE task_id=? AND field=? AND state='pending' AND candidate=? AND candidate<>''`,
		ns(time.Now().UTC()), taskID, field, candidate)
	if err != nil {
		return err
	}
	return requireOne(result)
}
