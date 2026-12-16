package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// A partial delivery is the human's decision that this round delivers only
// part of the source Issue: the PR is published without a closing line and a
// merge the daemon performs leaves the Issue open. The Lead records the
// decision on an answer bound to the delivered human reply, and declares the
// work that remains on every done verdict while the decision is in effect.

const (
	deliveryPartial  = "partial"
	deliveryComplete = "complete"

	maxDeferredEvidence      = 12
	maxDeferredEvidenceRunes = 200
)

// leadPartialDelivery is the done verdict's declaration of the acceptance
// work this round does not deliver.
type leadPartialDelivery struct {
	Remaining string `json:"remaining"`
}

// leadDeliveryDecision is the human's decision as the Lead recorded it on an
// answer: the mailbox input it is bound to and the Lead turn that consumed
// that reply, the task's Issue identity, and the declared evidence the human
// agreed not to require this round.
type leadDeliveryDecision struct {
	InputID  int64    `json:"input_id"`
	TurnID   int64    `json:"turn_id"`
	Repo     string   `json:"repo"`
	Issue    int      `json:"issue"`
	Partial  bool     `json:"partial"`
	Deferred []string `json:"deferred,omitempty"`
}

// errInvalidLeadDelivery marks a malformed or unauthorized delivery
// declaration: a property on the wrong verdict, a decision without a human
// reply, a withdrawal the human did not ask for, a done verdict that
// contradicts the recorded decision, or a candidate that would close the
// source Issue. It is a rejected request — nothing was journaled or written.
var errInvalidLeadDelivery = errors.New("invalid lead delivery declaration")

// errNoBoundHumanReply marks the one rejection a later turn may repair: the
// recording turn consumed no trusted human reply.
var errNoBoundHumanReply = errors.New("no delivered human reply is bound to the turn")

// errLeadCandidateUnavailable marks a controller that cannot read the
// candidate's history: a partial delivery is never published unread.
var errLeadCandidateUnavailable = errors.New("the candidate history cannot be read in this run")

// leadDeliveryRejectionError is one rejected delivery declaration: the fixed
// cause and, when a verdict shape corrects it, that shape.
type leadDeliveryRejectionError struct {
	reason string
	shape  string
	cause  error
}

func (e *leadDeliveryRejectionError) Error() string {
	return errInvalidLeadDelivery.Error() + ": " + e.reason
}

func (e *leadDeliveryRejectionError) Is(target error) bool {
	return target == errInvalidLeadDelivery
}

func (e *leadDeliveryRejectionError) Unwrap() error { return e.cause }

func (e *leadDeliveryRejectionError) nudge() string {
	message := "The delivery declaration was rejected: " + e.reason + "."
	if e.shape != "" {
		message += " Submit a decision with cv-worker decide: " + e.shape
	}
	return message
}

// issueClosingKeyword matches the keywords GitHub honors to close a
// referenced Issue once a pull request merges.
var issueClosingKeyword = regexp.MustCompile(`(?i)\b(?:close(?:s|d)?|fix(?:es|ed)?|resolve(?:s|d)?)\s*:?\s+#([0-9]+)`)

// closesSourceIssue reports whether text carries a closing keyword for the
// given Issue.
func closesSourceIssue(text string, issueNumber int) bool {
	for _, match := range issueClosingKeyword.FindAllStringSubmatch(text, -1) {
		if number, err := strconv.Atoi(match[1]); err == nil && number == issueNumber {
			return true
		}
	}
	return false
}

// validateLeadDeliveryProperties enforces the per-verdict rules of the
// delivery properties. Whether the human agreed is checked against the task
// when the verdict is accepted.
func validateLeadDeliveryProperties(res leadResult) error {
	if res.DeliveryDecision != "" && res.Status != "answer" {
		return &leadVerdictRejectionError{reason: "delivery_decision requires an answer verdict", shape: leadShapeAnswer}
	}
	switch res.DeliveryDecision {
	case "", deliveryPartial, deliveryComplete:
	default:
		// The raw value is model text: state the fixed rule only.
		return &leadVerdictRejectionError{reason: "delivery_decision must be partial or complete", shape: leadShapeAnswerPartial}
	}
	if len(res.DeferredEvidence) > 0 && res.DeliveryDecision != deliveryPartial {
		return &leadVerdictRejectionError{reason: "deferred_evidence requires delivery_decision partial", shape: leadShapeAnswerPartial}
	}
	if len(res.DeferredEvidence) > maxDeferredEvidence {
		return &leadVerdictRejectionError{reason: "deferred_evidence lists at most 12 names", shape: leadShapeAnswerPartial}
	}
	// A name is matched against the Issue's declarations exactly, so the
	// accepted verdict carries each name trimmed.
	seen := map[string]bool{}
	for i, name := range res.DeferredEvidence {
		name = strings.TrimSpace(name)
		if name == "" || len([]rune(name)) > maxDeferredEvidenceRunes {
			return &leadVerdictRejectionError{reason: "deferred_evidence rejects a blank or oversized name", shape: leadShapeAnswerPartial}
		}
		if seen[name] {
			return &leadVerdictRejectionError{reason: "deferred_evidence rejects a duplicate name", shape: leadShapeAnswerPartial}
		}
		seen[name] = true
		res.DeferredEvidence[i] = name
	}
	if res.PartialDelivery != nil && res.Status != "done" {
		return &leadVerdictRejectionError{reason: "partial_delivery requires a done verdict", shape: leadShapeDonePartial}
	}
	return nil
}

// captureDeliveryDecision binds the Lead's reading of the human's reply to
// the mailbox record of that reply and freezes the task's Issue identity
// itself. The agreement keeps the source Issue open, so it stands on the
// Lead's reading of the reply, like any other GitHub authorization. A
// withdrawal lets the next merge close the Issue again, so it stands only on
// the human's exact words. declared is the evidence the Issue declares; nil
// means this controller does not know the declarations, in which case a name
// nothing declares is kept and suspends nothing at the review gate.
func captureDeliveryDecision(tx *store.Tx, task store.Task, verdict leadResult, declared []review.Requirement) (*leadDeliveryDecision, error) {
	input, _, err := scopedHumanInput(tx, task.ID, verdict.turnID)
	if errors.Is(err, errMissingScopedInput) {
		return nil, &leadDeliveryRejectionError{
			reason: "a delivery decision requires a delivered human reply bound to the Lead turn; raise needs_input and wait for the human's reply before recording the decision",
			cause:  errNoBoundHumanReply,
		}
	}
	if err != nil {
		return nil, err
	}
	decision := &leadDeliveryDecision{
		InputID: input.ID, TurnID: verdict.turnID, Repo: task.Repo, Issue: task.IssueNumber,
		Partial: verdict.DeliveryDecision == deliveryPartial,
	}
	if !decision.Partial {
		var reply store.LeadReply
		if err := json.Unmarshal(input.Payload, &reply); err != nil {
			return nil, err
		}
		if !store.IsPartialDeliveryWithdrawal(reply.Message) {
			return nil, &leadDeliveryRejectionError{
				reason: "withdrawing a partial delivery lets the next merge close the source Issue, so it requires the human's reply bound to this turn to be exactly 取消部分交付; raise needs_input and ask for it if the human wants this round to close the Issue",
			}
		}
		return decision, nil
	}
	for _, name := range verdict.DeferredEvidence {
		name = strings.TrimSpace(name)
		if declared != nil && !slices.ContainsFunc(declared, func(requirement review.Requirement) bool {
			return requirement.Name == name
		}) {
			return nil, &leadDeliveryRejectionError{
				reason: fmt.Sprintf("deferred_evidence must name evidence the Issue declares (%s is not declared)", name),
				shape:  leadShapeAnswerPartial,
			}
		}
		decision.Deferred = append(decision.Deferred, name)
	}
	return decision, nil
}

// recordDeliveryDecision keeps the recorded decision on the task row: an
// agreement installs the record of this round, a withdrawal clears it. The
// record names the turn that carried the human's reply.
func recordDeliveryDecision(task *store.Task, decision *leadDeliveryDecision) {
	if !decision.Partial {
		task.PartialDelivery = nil
		return
	}
	task.PartialDelivery = &store.TaskPartialDelivery{TurnID: decision.TurnID, Deferred: decision.Deferred}
}

// checkLeadPartialDelivery matches a done verdict against the decision
// recorded on the task and, with persist set, stores the declared remaining
// work on the task for the PR description.
func checkLeadPartialDelivery(task *store.Task, verdict leadResult, persist bool) error {
	declared := verdict.PartialDelivery
	switch {
	case task.PartialDelivery == nil && declared == nil:
		return nil
	case task.PartialDelivery == nil:
		return &leadDeliveryRejectionError{
			reason: "no partial delivery is agreed for this task; deliver the full Issue without partial_delivery, or raise needs_input and record the human's decision on an answer to their reply",
		}
	case declared == nil:
		return &leadDeliveryRejectionError{
			reason: fmt.Sprintf("the human agreed in turn %d to a partial delivery; declare the acceptance work that remains", task.PartialDelivery.TurnID),
			shape:  leadShapeDonePartial,
		}
	}
	remaining := strings.TrimSpace(declared.Remaining)
	if remaining == "" {
		return &leadDeliveryRejectionError{
			reason: "partial_delivery.remaining is required: list the acceptance work this round does not deliver",
			shape:  leadShapeDonePartial,
		}
	}
	if closesSourceIssue(leadDoneBody(*task, verdict)+"\n"+remaining, task.IssueNumber) {
		return &leadDeliveryRejectionError{
			reason: fmt.Sprintf("pr_body or remaining closes the source Issue with a closing keyword; refer to #%d without one", task.IssueNumber),
			shape:  leadShapeDonePartial,
		}
	}
	if persist {
		task.PartialDelivery.Remaining = remaining
	}
	return nil
}

// checkClosingCommits rejects a done verdict whose candidate carries a commit
// that would close the source Issue once the PR merges. The daemon never
// force-pushes, so this is checked before anything is published.
func checkClosingCommits(commits []string, issueNumber int) error {
	if len(commits) == 0 {
		return nil
	}
	return &leadDeliveryRejectionError{
		reason: fmt.Sprintf("commit %s carries a closing keyword for the source Issue #%d, and a partial delivery leaves it open; "+
			"reword the unpublished commit messages to refer to #%d without one and report done again. "+
			"The daemon never rewrites a published history: when such a commit is already published, raise needs_input and put "+
			"the choice to the human, who can reply exactly 取消部分交付 so this round is delivered as a whole and its merge "+
			"closes the Issue, or decide how the published history is reworded",
			strings.Join(commits, ", "), issueNumber, issueNumber),
	}
}

// LeadClosingCommits lists, oldest first, the abbreviated SHA of each commit
// the workspace adds over base whose message carries a closing keyword for
// the Issue. It is a local Git read: nothing is fetched or contacted.
func (w *Worktrees) LeadClosingCommits(ctx context.Context, ws Workspace, base string, issueNumber int) ([]string, error) {
	if base == "" {
		return nil, errors.New("runner: a candidate needs its base commit to list commits")
	}
	cmd := gitexec.Command(ctx, "log", "--reverse", "--format=%h%x00%B%x1e", base+"..HEAD")
	cmd.Dir, cmd.Env = ws.Dir, w.operationEnv(nil)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("runner: list candidate commits: %w", err)
	}
	var closing []string
	for _, record := range strings.Split(strings.TrimSuffix(string(out), "\x1e"), "\x1e") {
		sha, message, _ := strings.Cut(record, "\x00")
		if closesSourceIssue(message, issueNumber) {
			closing = append(closing, strings.TrimSpace(sha))
		}
	}
	return closing, nil
}

// taskRequirements returns the evidence the Issue declares for this round.
// Under a recorded partial delivery the names the human agreed to defer are
// not required; they are required again once the decision is withdrawn.
func taskRequirements(task *store.Task, body string) []review.Requirement {
	requirements := review.Requirements(body)
	if task.PartialDelivery == nil {
		return requirements
	}
	return slices.DeleteFunc(requirements, func(requirement review.Requirement) bool {
		return task.PartialDelivery.Defers(requirement.Name)
	})
}
