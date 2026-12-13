package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var errUnauthorizedNoChanges = errors.New("Lead reported no_changes without an authorized human reply")

// leadDecisionPlan is the private payload of the accepted actor turn. Before
// is the workspace HEAD recorded at controller entry, including on takeover.
// Baselines records the per-field snapshot proofs accepted with the plan, so
// the journal can re-verify the exact authorization baseline at delivery
// even from a later daemon process.
type leadDecisionPlan struct {
	Verdict     leadResult            `json:"verdict"`
	Before      string                `json:"before,omitempty"`
	GitHubScope *leadGitHubScope      `json:"github_scope,omitempty"`
	Delivery    *leadDeliveryDecision `json:"delivery,omitempty"`
	Baselines   map[string]string     `json:"baselines,omitempty"`
}

// publicLeadReply renders one Lead summary for the public reply surface: the
// stateless outbound privacy policy redacts credential and path shapes and
// bounds the text; quoted human text renders like any other field.
func publicLeadReply(summary string) string {
	return summarizeExecutionError((audit.Privacy{}).Text(summary).String())
}

func (c *TaskController) acceptLeadDecision(rt *controllerActor, event SessionEvent, verdict leadResult) error {
	verdict.turnID = rt.turn.ID
	// The corrected decision of the turn right after a recording attempt that
	// was refused or superseded may bind to the reply that attempt consumed.
	// The slot is spent here; only a refused or superseded recording passes
	// it on, so a turn that does not restate the recording ends it.
	retryTurn := c.deliveryRetryTurn
	c.deliveryRetryTurn = 0
	plan := leadDecisionPlan{Verdict: verdict, Before: c.config.LeadBefore}
	summary := verdict.Summary
	if strings.TrimSpace(summary) == "" {
		summary = "A human decision is required."
	}
	event.Text = publicLeadReply(summary)

	disposition, actorAction := store.LeadDecisionPending, leadDone
	if verdict.Status == "answer" || verdict.Status == "needs_input" {
		disposition, actorAction = store.LeadDecisionCompleted, leadWaiting
	}
	if verdict.Status == "done" && verdict.GitHubEdits != nil {
		baselines, err := corroborateLeadSnapshotBaselines(c.task.ID, verdict.GitHubEdits)
		if err != nil {
			return c.rejectLeadDecision(rt, event, err, "GitHub metadata delivery was rejected. "+
				summarizeExecutionError(err.Error())+" Cite the snapshot proof delivered with the current GitHub text, or explain the specific decision needed.")
		}
		plan.Baselines = baselines
	}
	var settledState string
	// A partial-delivery candidate must not publish a commit that would
	// close the source Issue. The history is read before the turn settles,
	// so the Lead can reword an unpublished history himself; a history that
	// cannot be read is never published, and the verdict is asked for again.
	var closing []string
	if c.task.PartialDelivery != nil && verdict.Status == "done" {
		var scan []string
		var err error
		if c.config.LeadClosingCommits == nil {
			err = errLeadCandidateUnavailable
		} else {
			scan, err = c.config.LeadClosingCommits(c.ctx, c.config.Workspace.BaseSHA, c.task.IssueNumber)
		}
		if err != nil {
			err = fmt.Errorf("inspect the commits of a partial delivery: %w", err)
			return c.rejectLeadDecision(rt, event, err, "The done verdict was not accepted: the candidate's commits could not be "+
				"checked against the recorded partial delivery. "+summarizeExecutionError(err.Error())+
				" Report done again; if this keeps failing, raise needs_input and state the cause.")
		}
		closing = scan
	}
	err := c.finishTurn(c.ctx, rt, event, store.ActorIdle, actorAction, func(tx *store.Tx) error {
		task, err := tx.Task(c.task.ID)
		if err != nil {
			return err
		}
		if task.State != store.Running || task.PendingEffect != "" {
			c.task = task
			return store.ErrConflict
		}
		pending, err := tx.PendingActorMessages(task.ID, c.leadID)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			return errUndeliveredLeadInput
		}
		if verdict.GitHubAuthorization != nil {
			scope, err := captureGitHubScope(tx, task, verdict)
			if err != nil {
				return err
			}
			plan.GitHubScope = scope
		}
		if verdict.DeliveryDecision != "" {
			decision, err := captureDeliveryDecision(tx, task, verdict, c.config.DeclaredEvidence)
			if err != nil && retryTurn != 0 && errors.Is(err, errNoBoundHumanReply) {
				retried := verdict
				retried.turnID = retryTurn
				decision, err = captureDeliveryDecision(tx, task, retried, c.config.DeclaredEvidence)
			}
			if err != nil {
				return err
			}
			plan.Delivery = decision
		}
		switch verdict.Status {
		case "answer":
			if plan.GitHubScope != nil && plan.GitHubScope.reviewHandoff && len(plan.GitHubScope.Fields) > 0 {
				// Continue the automatic review handoff with the authorization
				// recorded. The normal nudge starts the edit proposal turn.
				break
			}
			if c.config.Answer == nil {
				return errors.New("answer callback is unavailable")
			}
			err = c.config.Answer(tx, verdict)
		case "needs_input":
			if c.config.NeedsInput == nil {
				return errors.New("needs_input callback is unavailable")
			}
			err = c.config.NeedsInput(tx, verdict)
		case "done":
			err = checkLeadGitHubEdits(tx, task, verdict.GitHubEdits, verdict.turnID, false, plan.Baselines)
			if err == nil {
				err = checkLeadPartialDelivery(&task, verdict, false)
			}
			if err == nil {
				err = checkClosingCommits(closing, task.IssueNumber)
			}
		case "no_changes":
			err = authorizeNoChanges(tx, task, verdict.turnID)
		}
		if err != nil {
			return err
		}
		if plan.Delivery != nil {
			// The answer callback may have parked the task on its blocker
			// again: the decision is recorded on the row as the callback
			// left it. No journal write can be pending at a Lead verdict.
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if current.PendingEffect != "" {
				return store.ErrConflict
			}
			recordDeliveryDecision(&current, plan.Delivery)
			if err := tx.SaveTask(&current); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		accepted := store.LeadDecision{
			TaskID: task.ID, TurnID: verdict.turnID, Action: verdict.Status, Decision: raw, Status: disposition,
		}
		if disposition == store.LeadDecisionCompleted {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			settledState = current.State
			accepted.Outcome = settledState
		}
		if err := tx.AcceptLeadDecision(accepted, publicLeadReply(summary)); err != nil {
			return err
		}
		if verdict.Status == "answer" && settledState == store.Running && len(c.runningWorkerIDs()) == 0 {
			message := "The answer was recorded. Continue the work: spawn or steer workers, integrate and verify, then report done when the issue is complete."
			if plan.GitHubScope != nil {
				message = fmt.Sprintf("GitHub authorization interpretation was recorded in turn %d. For an authorized edit, cite that turn as authorization_turn_id in github_edits on done. Continue within the human direction, or report needs_input if a human decision is needed.", verdict.turnID)
			}
			if plan.Delivery != nil {
				decision := fmt.Sprintf("The human withdrew the partial-delivery decision in turn %d; later done verdicts must not declare partial_delivery.", verdict.turnID)
				if plan.Delivery.Partial {
					decision = fmt.Sprintf("The human's partial-delivery decision was recorded in turn %d. Every later done verdict must declare partial_delivery with the acceptance work that remains; the daemon then publishes the PR without a closing line and leaves the source Issue open after the merge.", verdict.turnID)
				}
				message += " " + decision
			}
			return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]string{"message": message})
		}
		return nil
	})
	switch {
	case errors.Is(err, errUndeliveredLeadInput):
		// New input supersedes the verdict. The turn that input starts may
		// restate a recording against the reply this turn consumed.
		c.offerDeliveryRetry(verdict, retryTurn)
		return c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, nil)
	case errors.Is(err, errLeadTakeOverGate):
		return c.rejectLeadDecision(rt, event, errors.New("take_over cannot clear a formal human gate"),
			"The take_over verdict was rejected: this ask is a merge approval or an independent review submission "+
				"that only a human can resolve. Use answer without take_over for dialogue, or wait for the formal human decision.")
	case errors.Is(err, errInvalidLeadGitHubEdits):
		// One answer may carry a GitHub authorization and a recording. The
		// authorization is checked first, so its rejection also leaves the
		// recording unprocessed: the reply stays available to the next turn.
		c.offerDeliveryRetry(verdict, retryTurn)
		nudge := "GitHub metadata delivery was rejected. " + summarizeExecutionError(err.Error()) +
			" Adjust the proposal to the confirmed scope or explain the specific decision needed."
		if verdict.DeliveryDecision != "" {
			nudge += " The delivery_decision on the same answer was not recorded either: the next turn may record it alone " +
				"against the same human reply. A GitHub authorization is recorded only on a turn that carries a human reply."
		}
		return c.rejectLeadDecision(rt, event, err, nudge)
	case errors.Is(err, errInvalidLeadDelivery):
		c.offerDeliveryRetry(verdict, retryTurn)
		var rejected *leadDeliveryRejectionError
		if errors.As(err, &rejected) {
			return c.rejectLeadDecision(rt, event, err, rejected.nudge())
		}
		return c.rejectLeadDecision(rt, event, err, "The delivery declaration was rejected: "+summarizeExecutionError(err.Error()))
	case errors.Is(err, errUnauthorizedNoChanges):
		return c.rejectLeadDecision(rt, event, errors.New("Lead reported unauthorized no_changes three times"),
			"The no_changes verdict was rejected: this turn needs a fresh needs_input reply of exactly 无需继续改动，结单 or 暂不修复. Continue the work and report done, or report needs_input if a human decision is required.")
	case err != nil:
		return err
	}
	if disposition == store.LeadDecisionPending {
		c.result = &ControllerResult{Verdict: verdict, LeadTurnID: verdict.turnID}
		return nil
	}
	if err := c.reloadTask(); err != nil {
		return err
	}
	if verdict.Status == "answer" && c.task.State != store.Running {
		if c.task.State == store.NeedsInput {
			// Preserve Worker worktrees owned by this controller at a wait.
			for _, actor := range c.actors {
				if actor.actor.Role == "worker" && actor.actor.State != store.ActorClosed {
					return nil
				}
			}
		}
		c.result = &ControllerResult{Verdict: verdict, LeadTurnID: verdict.turnID}
	}
	return nil
}

// offerDeliveryRetry keeps the reply available to the turn that follows a
// recording attempt that needs another try: the attempt was refused, also
// when a GitHub authorization on the same answer was refused first, or new
// input superseded it before it was processed. The slot names a turn that
// carried the reply: this one when it did, otherwise the earlier slot a
// refused retry is spending. So the reply follows recording after recording
// until one is accepted or a turn does not restate it.
func (c *TaskController) offerDeliveryRetry(verdict leadResult, earlier int64) {
	if verdict.DeliveryDecision == "" {
		return
	}
	c.deliveryRetryTurn = verdict.turnID
	if retryErr := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		_, _, err := scopedHumanInput(tx, c.task.ID, verdict.turnID)
		return err
	}); retryErr != nil {
		c.deliveryRetryTurn = earlier
	}
}

func (c *TaskController) rejectLeadDecision(rt *controllerActor, event SessionEvent, terminal error, nudge string) error {
	exhausted := false
	err := c.finishTurn(c.ctx, rt, event, store.ActorIdle, leadWaiting, func(tx *store.Tx) error {
		pending, err := tx.PendingActorMessages(c.task.ID, c.leadID)
		if err != nil || len(pending) != 0 {
			return err
		}
		c.noProgress++
		if c.noProgress >= 3 {
			exhausted = true
			return nil
		}
		return c.enqueueTx(tx, c.leadID, "", "system_nudge", false, map[string]string{"message": nudge})
	})
	if err == nil && exhausted {
		return terminal
	}
	return err
}

// corroborateLeadSnapshotBaselines validates each cited baseline proof
// against the latest proof this process's eligible context reads delivered
// for the field — that in-process set is the only authoritative context for
// a citation. A daemon restart clears it: a proof cited from an earlier
// process cannot be corroborated by anything on record and fails closed,
// with a usable re-propose path (the next turn whose context read delivers
// the current GitHub text re-publishes a fresh proof). An uncited plan
// keeps the exact-match contract and needs no proof.
func corroborateLeadSnapshotBaselines(taskID string, edits *leadGitHubEdits) (map[string]string, error) {
	baselines := make(map[string]string)
	cite := func(field string, edit *githubTextEdit) error {
		if edit == nil || edit.Baseline == "" {
			return nil
		}
		if !isLeadBaselineProof(edit.Baseline) {
			return fmt.Errorf("%w: the %s edit cites a malformed snapshot proof", errInvalidLeadGitHubEdits, field)
		}
		latest := latestLeadSnapshotProof(taskID, field)
		if latest == "" {
			return fmt.Errorf("%w: no %s snapshot proof was delivered in this session; propose the edit again on a turn whose context read delivers the current GitHub text, or submit the exact current text uncited",
				errInvalidLeadGitHubEdits, field)
		}
		if latest != edit.Baseline {
			return fmt.Errorf("%w: the %s edit cites a stale snapshot proof; cite the proof delivered with the current GitHub text",
				errInvalidLeadGitHubEdits, field)
		}
		baselines[field] = edit.Baseline
		return nil
	}
	if err := cite(store.LeadEditIssueBody, edits.IssueBody); err != nil {
		return nil, err
	}
	if err := cite(store.LeadEditPRTitle, edits.PRTitle); err != nil {
		return nil, err
	}
	if len(baselines) == 0 {
		return nil, nil
	}
	return baselines, nil
}

// isLeadBaselineProof reports whether value looks like a snapshot proof:
// 64 lowercase hexadecimal digits (a SHA-256 digest).
func isLeadBaselineProof(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

var errLeadDecisionNotClaimed = errors.New("Lead decision is no longer available to claim")

func decodeLeadDecision(decision store.LeadDecision) (leadDecisionPlan, error) {
	var plan leadDecisionPlan
	if err := json.Unmarshal(decision.Decision, &plan); err != nil || plan.Verdict.Status != decision.Action {
		return leadDecisionPlan{}, errors.New("stored Lead decision cannot be decoded")
	}
	plan.Verdict.turnID = decision.TurnID
	return plan, nil
}
