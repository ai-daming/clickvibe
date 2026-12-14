package intake

import (
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	statusCollecting           = "collecting"
	statusAwaitingConfirmation = "awaiting_confirmation"
	statusAwaitingPreflight    = "awaiting_preflight"
	statusAwaitingDuplicate    = "awaiting_duplicate"
	statusRetrying             = "retrying"
	statusPaused               = "paused"
)

var chatActions = map[string]string{
	"确认建单": "confirm", "确认创建 issue": "confirm", "就按这个范围建单": "confirm",
	"按这个范围新建 issue": "confirm", "按刚才说的范围建 issue": "confirm", "confirm issue creation": "confirm",
	"沿用": "reuse", "沿用已有 issue": "reuse", "新建": "new", "新建 issue": "new",
	"继续处理": "resume", "暂停": "pause",
}

func viewActions(r record) []string {
	if r.Status == statusCompleted && r.SpecStatus == store.SpecQuestion && r.IssueEdit != nil && r.IssueEdit.Authorization == "" {
		return []string{"approve_issue_edit"}
	}
	if r.Writing {
		return nil
	}
	switch r.Status {
	case statusAwaitingConfirmation:
		return []string{"confirm", "cancel"}
	case statusAwaitingDuplicate:
		if r.BindingConflict {
			return []string{"new", "cancel"}
		}
		return []string{"reuse", "new", "cancel"}
	case statusProcessing, statusRetrying:
		return []string{"pause", "cancel"}
	case statusPaused:
		if r.Pending != "" {
			return []string{"resume", "cancel"}
		}
		return []string{"cancel"}
	case statusCollecting, statusAwaitingPreflight:
		return []string{"cancel"}
	default:
		return nil
	}
}

func resetReusedIssue(r *record, row *store.IntakeRow) {
	r.IssueKey, r.IssueURL, r.DuplicateChoice, r.Error = "", "", "", ""
	r.IssueReused = false
	r.ApprovedID, r.ApprovedRevision, r.Pending = "", 0, ""
	r.SpecStatus, r.SpecSummary, r.SpecQuestion = "", "", ""
	r.BindingConflict, row.NextAt = true, 0
	offer(r, statusAwaitingDuplicate, "这个 Issue 已绑定到其他会话。仍需建单时请回复「新建」，也可以取消当前需求。")
}

func applyInput(r *record, row *store.IntakeRow, in Input, bearer bool) error {
	if r.Origin == nil || in.Actor == "" {
		return ErrInvalid
	}
	if in.Kind == "artifact_receipt" {
		if !bearer || in.Actor != r.Origin.Requester || len(in.Decisions) != 0 || in.ReplacesMessageID != "" {
			return store.ErrConflict
		}
		return r.applyArtifactReceipt(in)
	}
	if !validPlatformAnchor(in.ReplacesMessageID) {
		return ErrInvalid
	}
	if len(in.Decisions) > 0 || in.ReplacesMessageID != "" {
		if r.Writing || r.Status == statusWriteUnknown || isTerminal(r.Status) {
			return store.ErrConflict
		}
		if err := r.applyEvidence(in); err != nil {
			return err
		}
		return addDiscussionInput(r, row, in, bearer)
	}
	switch in.Kind {
	case "delivered":
		if !bearer || in.Actor != r.Origin.Requester || in.DeliveryID == "" ||
			in.DeliveryID != r.DeliveryID || r.OfferAt <= 0 || in.SentAt < r.OfferAt ||
			in.SentAt > nowMilli()+30000 {
			return store.ErrConflict
		}
		if r.DeliveredAt == 0 {
			r.DeliveredAt = in.SentAt
		}
		if r.DeliveredMessageID == "" {
			r.DeliveredMessageID = in.DeliveredMessageID
		}
		r.appendDecision(DecisionRecord{Kind: decisionReceipt, Basis: in.ID, Actor: in.Actor, DeliveryID: in.DeliveryID, DeliveredMessageID: r.DeliveredMessageID})
		return nil
	case "bound":
		if !bearer || in.Actor != r.Origin.Requester || r.Status != statusCompleted || r.IssueKey == "" {
			return store.ErrConflict
		}
		r.Bound = true
		r.recordDecision(decisionExternal, "", 0, in.ID, in.Actor)
		return nil
	case "binding_conflict":
		if !bearer || !strings.HasPrefix(r.Origin.Connector, "feishu:") || in.Actor != r.Origin.Requester || r.Bound ||
			in.Revision != r.Revision || r.Status != statusCompleted || !r.IssueReused || r.DuplicateChoice != "reuse" ||
			r.DuplicateNumber <= 0 || r.IssueKey == "" {
			return store.ErrConflict
		}
		resetReusedIssue(r, row)
		return nil
	}
	if r.Writing || r.Status == statusWriteUnknown || isTerminal(r.Status) {
		return store.ErrConflict
	}
	if !bearer {
		in.SentAt = nowMilli()
	}
	if in.Kind == "message" && bearer && len(in.Attachments) == 0 {
		text := normalizeDecisionText(in.Text)
		if intakeagent.ExplicitCancellation(text) {
			in.Kind, in.Revision = "cancel", r.Revision
		} else if kind := chatActions[text]; kind != "" {
			in.Kind, in.Revision = kind, r.Revision
		} else if r.Status == statusAwaitingConfirmation && strings.HasPrefix(r.Origin.Connector, "feishu:") &&
			approvesDisplayedScope(text) {
			// An unambiguous natural-language approval of the displayed
			// scope selects the confirm action only. It is bound to Feishu
			// origins, whose events the bridge verifies; other connectors
			// keep the fixed confirmation map. Every authorization check
			// stays in applyDecision.
			in.Kind, in.Revision = "confirm", r.Revision
		}
	}
	if in.Kind == "message" {
		return addDiscussionInput(r, row, in, bearer)
	}
	return applyDecision(r, row, in, bearer)
}

func addDiscussionInput(r *record, row *store.IntakeRow, in Input, bearer bool) error {
	if len(r.Messages) >= 200 {
		return ErrInvalid
	}
	bytes := 0
	for _, m := range r.Messages {
		for _, a := range m.Attachments {
			bytes += len(a.DataBase64)
		}
	}
	for _, a := range in.Attachments {
		bytes += len(a.DataBase64)
	}
	// Limits the cumulative serialized bytes copied by session persistence.
	if bytes > 56<<20 {
		return ErrInvalid
	}
	// Park the still-usable offer or approval before the follow-up clears
	// the live state, so an unchanged-scope analysis can restore it.
	r.captureProposal()
	branch, selected, malformed := intakeagent.ParseTargetBranch(in.Text)
	if selected {
		if in.Actor != r.Origin.Requester {
			return store.ErrConflict
		}
		if malformed {
			return ErrInvalid
		}
		r.Branch, r.ExplicitBranch = branch, branch != ""
		r.Preflight, r.PreflightAt = false, 0
		// A branch switch retires the parked proposal: its offer or
		// approval was made for the previous target.
		r.Proposal = proposalSnapshot{}
	} else if r.Status == statusAwaitingPreflight {
		if in.Actor != r.Origin.Requester || (bearer && !r.followsDelivery(in)) {
			return store.ErrConflict
		}
		r.Preflight = true
		r.PreflightAt = r.OfferAt
		if bearer {
			r.PreflightAt = r.DeliveredAt
		}
	}
	r.Messages = append(r.Messages, inputMessage(in))
	// A replacement input supersedes any in-flight attempt durably before the
	// revision increments, keeping its recorded interruption timestamps stable.
	r.closeRunningRuns(runInterrupted, "已收到新的需求输入，上次尝试未完成")
	// A new discussion turn is a scope change: the previously approved
	// create operation loses its dispatchable journal together with its
	// approval, so no later approval can ever send the old persisted body.
	clearCreateJournal(r)
	r.Revision++
	r.SpecRevision++
	r.UnanalyzedInputs++
	r.markMaterialVersions(in)
	r.Status, r.Pending, r.Error = statusProcessing, pendingDiscussion, ""
	r.ApprovedID, r.ApprovedRevision = "", 0
	r.DuplicateNumber, r.DuplicateChoice = 0, ""
	r.BindingConflict = false
	r.clearOffer()
	r.Attempts = 0
	row.NextAt = nowMilli()
	return nil
}

func (r *record) clearOffer() {
	r.DeliveryID, r.DeliveredAt, r.OfferAt, r.DeliveredMessageID = "", 0, 0, ""
}

func (r record) followsDelivery(in Input) bool {
	return r.DeliveryID != "" && r.DeliveredAt > 0 && in.SentAt > r.DeliveredAt && in.SentAt <= nowMilli()+30000
}

// confirmsCurrentPrompt keeps explicit reply anchors honest: a non-empty
// parent must name the prompt that is currently awaiting confirmation, so a
// quote of any superseded or unknown message cannot authorize the displayed
// scope. An empty parent is an ordinary same-thread reply — and the only
// form legacy bridges send — and stays usable.
func confirmsCurrentPrompt(r *record, in Input) bool {
	for _, message := range r.Messages {
		if message.ID != r.DeliveryID || message.Role != intakeagent.RoleAssistant {
			continue
		}
		for _, file := range message.Attachments {
			if file.DeliveryState != "" && file.DeliveryState != ArtifactDelivered {
				return false
			}
		}
	}
	return in.ParentMessageID == "" || in.ParentMessageID == r.DeliveredMessageID
}

func applyDecision(r *record, row *store.IntakeRow, in Input, bearer bool) error {
	if in.Actor != r.Origin.Requester || in.Revision != r.Revision {
		return store.ErrConflict
	}
	switch in.Kind {
	case "confirm":
		if in.CreateOnly && !r.SpecEnabled {
			return ErrInvalid
		}
		if r.Status != statusAwaitingConfirmation || (bearer && !r.followsDelivery(in)) ||
			!confirmsCurrentPrompt(r, in) {
			return store.ErrConflict
		}
		if _, err := publicationKeys(*r, in.PublishMaterialIDs); err != nil {
			return err
		}
		r.PublishMaterialIDs = append([]string(nil), in.PublishMaterialIDs...)
		r.CreateOnly = r.CreateOnly || in.CreateOnly
		r.Pending = pendingSummary
		r.ScopeRevision++
		r.SpecRevision++
		r.authorizeScope(in.ID, in.Actor)
	case "reuse", "new":
		if r.Status != statusAwaitingDuplicate || r.DuplicateNumber <= 0 || (in.Kind == "reuse" && r.BindingConflict) ||
			(bearer && !r.followsDelivery(in)) {
			return store.ErrConflict
		}
		r.DuplicateChoice = in.Kind
		r.BindingConflict = false
		r.authorizeScope(in.ID, in.Actor)
		r.Pending = pendingSummary
		if in.Kind == "reuse" {
			r.Pending = pendingReuse
		}
	case "cancel":
		if bearer && r.Status == statusAwaitingPreflight && !r.followsDelivery(in) {
			return store.ErrConflict
		}
		r.Status, r.Pending, r.Error = statusCancelled, "", ""
		r.ApprovedID, r.ApprovedRevision = "", 0
		r.Proposal = proposalSnapshot{}
		clearCreateJournal(r)
		if id, ok := r.activeAuthorization(); ok {
			r.revokeDecision(id, in.ID, in.Actor)
		}
		r.clearOffer()
		row.NextAt = 0
		return nil
	case "pause":
		if r.Status != statusProcessing && r.Status != statusRetrying {
			return store.ErrConflict
		}
		r.Status, row.NextAt = statusPaused, 0
		return nil
	case "resume":
		if r.Status != statusPaused || r.Pending == "" ||
			(r.Pending != pendingDiscussion && (r.ApprovedID == "" || r.ApprovedRevision != r.Revision)) {
			return store.ErrConflict
		}
		r.Status, r.Error, r.Attempts, row.NextAt = statusProcessing, "", 0, nowMilli()
		return nil
	default:
		return ErrInvalid
	}
	if strings.TrimSpace(in.Text) == "" {
		in.Text = map[string]string{"confirm": "确认建单", "reuse": "沿用", "new": "新建"}[in.Kind]
	}
	r.Messages = append(r.Messages, inputMessage(in))
	r.UnanalyzedInputs = 0
	r.ApprovedID, r.ApprovedRevision = in.ID, r.Revision
	r.Status, r.Error, r.Attempts = statusProcessing, "", 0
	r.clearOffer()
	row.NextAt = nowMilli()
	return nil
}
