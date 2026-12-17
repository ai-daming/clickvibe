package intake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Issue-create dispatch and recovery.
//
// Everything that a retry or a resume needs is persisted BEFORE any POST:
// the canonical per-operation marker line, the exact approved payload, the
// validated target identity, the approving authorization and the first
// dispatch timestamp. The dispatch-in-progress boundary (Writing +
// WritePhase) is part of the same transaction. After the single POST the
// outcome settles durably:
//
//   - a positively typed pre-send failure (github.ErrIntakeIssueUnsent) is
//     the only basis for one automatic same-marker retry after a short,
//     drain-aware backoff; the budget is per operation and never grows;
//   - every ambiguous outcome (generic transport failure such as a TLS
//     handshake timeout, received HTTP errors, lost or malformed receipts,
//     interruption between dispatch and settlement) enters write_unknown
//     with no autonomous POST;
//   - write_unknown recovery performs at most one bounded read-only marker
//     lookup with the exact recorded repository, marker and timestamp, and
//     binds only an exactly-one verified identity under CAS. Lookup errors,
//     zero or multiple matches and incomplete identities stay in
//     write_unknown with the original write cause preserved; restarts never
//     replay the read (LookedUp) or the POST.

const (
	// maxUnsentAutoRetries is the dedicated per-write budget of additional
	// automatic attempts after a positively proven-unsent dispatch. The
	// initial dispatch never counts against it; exhaustion pauses the
	// session for an explicit requester resume instead of a third dispatch.
	maxUnsentAutoRetries = 1
	// createUnsentRetryDelay is the short, drain-aware backoff before the
	// single automatic retry; admission is rechecked when it fires.
	createUnsentRetryDelay = 3 * time.Second
	// createLookupDelay defers the automated reconciliation read a moment
	// past the failed dispatch.
	createLookupDelay = 5 * time.Second
	// createLookupBudget bounds the reconciliation GET. The marker lookup is
	// a pure read with its own bounded internal retries; this context budget
	// is the outer bound.
	createLookupBudget = 45 * time.Second
)

// createMarkerPattern is the exact canonical shape of the persisted marker
// line, mirroring the GitHub adapter's whole-line matcher: one standalone
// opaque HTML comment carrying 32 lowercase hex characters. The daemon state
// generates, appends and persists the line; the adapter only ever matches it.
var createMarkerPattern = regexp.MustCompile(`^<!-- clickvibe-intake-create:([0-9a-f]{32}) -->$`)

// createPayloadOverhead is the constant marker overhead added to an approved
// body when the exact POST payload is assembled, so size checks before any
// write already include it.
const createPayloadOverhead = len("\n\n<!-- clickvibe-intake-create:00000000000000000000000000000000 -->")

// newIntakeMarker returns a fresh canonical one-per-create marker line.
func newIntakeMarker() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate intake create marker: %w", err)
	}
	return "<!-- clickvibe-intake-create:" + hex.EncodeToString(buf) + " -->", nil
}

// trustworthyIntakeMarker reports whether marker is exactly a canonical
// marker line. Anything else cannot ground an automated reconciliation.
func trustworthyIntakeMarker(marker string) bool {
	return createMarkerPattern.MatchString(marker)
}

// joinCreatePayload assembles the exact POST body from the approved body and
// the operation marker: the marker rides as one final standalone line. The
// join is deterministic, so every attempt of one operation POSTs identical
// bytes, and rotating the marker never changes the approved content.
func joinCreatePayload(body, marker string) string {
	return body + "\n\n" + marker
}

// validCreateJournal reports whether the pending create journal is complete
// enough to ground an automated reconciliation of an unknown outcome: it
// additionally requires the persisted dispatch timestamp the marker lookup
// needs. Records from before the journal existed stay on the manual path.
func validCreateJournal(r record) bool {
	return hasCreateJournal(r) && r.CreateDispatchedAt > 0
}

// hasCreateJournal reports whether a dispatchable approved payload is
// journalled. The dispatch timestamp may still be pending for a freshly
// rotated operation; it is persisted before that operation's first POST.
func hasCreateJournal(r record) bool {
	return trustworthyIntakeMarker(r.CreateMarker) && r.CreateTitle != "" &&
		r.CreateBody != "" && r.CreateRepo != "" && r.CreateBranch != ""
}

// createTargetUnchanged reports whether the recorded journal target still
// matches the resolved repository and the session's branch decision. Any
// drift re-clarifies instead of dispatching under the old authorization.
func createTargetUnchanged(repo config.Repo, r record) bool {
	if !strings.EqualFold(repo.Repo, r.CreateRepo) {
		return false
	}
	if r.ExplicitBranch {
		return r.Branch == r.CreateBranch
	}
	return repo.BaseBranch == r.CreateBranch
}

// clearCreateJournal drops the pending operation. Completed writes,
// reopened unknowns, scope changes and re-clarified scopes must not leave a
// dispatchable payload.
func clearCreateJournal(r *record) {
	r.CreateMarker, r.CreateTitle, r.CreateBody = "", "", ""
	r.CreateRepo, r.CreateBranch, r.CreateDispatchedAt = "", "", 0
	r.CreateApprovedID, r.CreateApprovedRevision = "", 0
	r.CreateAttempts, r.CreateUnsent, r.LookedUp = 0, false, false
}

// createJournalMatchesApproval reports whether the dispatchable journal
// still belongs to the session's current originating approval. Any other
// approval — in particular a fresh one after a scope change — invalidates
// the journaled payload.
func createJournalMatchesApproval(r record) bool {
	return r.CreateApprovedID != "" && r.CreateApprovedID == r.ApprovedID &&
		r.CreateApprovedRevision == r.ApprovedRevision
}

// beginCreate journals and dispatches a freshly approved draft. It generates
// the operation marker, folds it into the exact payload, persists the whole
// journal plus the dispatch-in-progress boundary in one transaction, and
// only then performs one POST.
func (s *Service) beginCreate(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo, title, body string) error {
	marker, err := newIntakeMarker()
	if err != nil {
		return s.failRead(ctx, row, "准备建单标记", err, false)
	}
	payload := joinCreatePayload(body, marker)
	if len(payload) > issueBodyLimit {
		return s.failRead(ctx, row, "建单摘要", errors.New("Issue 正文超过长度限制，请精简需求或附件说明"), false)
	}
	if !admitting(ctx, o) {
		return nil
	}
	writing, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
		if !r.validApproval() || r.Writing || r.Pending != pendingSummary {
			return store.ErrConflict
		}
		clearCreateJournal(r)
		r.Writing, r.WritePhase = true, writeIssue
		r.CreateMarker, r.CreateTitle, r.CreateBody = marker, title, body
		r.CreateRepo, r.CreateBranch, r.CreateDispatchedAt = repo.Repo, r.Branch, nowMilli()
		r.CreateApprovedID, r.CreateApprovedRevision = r.ApprovedID, r.ApprovedRevision
		row.NextAt = nowMilli()
		return nil
	})
	if err != nil {
		return err
	}
	return s.postCreate(ctx, o, writing, r, repo, title, payload)
}

// resumeCreate dispatches the exact journaled payload for an operation that
// positively never began (automatic retry after the unsent backoff, or the
// requester resume following an administrator-confirmed reopen). It
// revalidates the approval and the effective target right before the POST;
// any drift re-clarifies with no POST under the prior authorization.
func (s *Service) resumeCreate(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record) error {
	if !admitting(ctx, o) {
		return nil
	}
	if r.CreateDispatchedAt > 0 && !r.CreateUnsent {
		// Fail closed: this operation already recorded a dispatch whose
		// outcome carries no positive proof of never having been sent. It is
		// an unknown outcome and must reconcile, never re-POST. Reachable
		// only through incoherent state, but never through a POST.
		_, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
			setWriteUnknown(row, r, errors.New("建单日志缺少未发送证明"))
			return nil
		})
		return err
	}
	repo, err := s.Resolve(ctx, r.Repo)
	if err != nil || !repo.Enabled {
		if err == nil {
			err = errors.New("目标仓库当前不可用")
		}
		return s.failRead(ctx, row, "核对建单目标", err, errors.Is(err, context.DeadlineExceeded))
	}
	if !r.validApproval() || !hasCreateJournal(r) || !createJournalMatchesApproval(r) || !createTargetUnchanged(repo, r) {
		// The prior approval no longer covers this dispatch: re-clarify,
		// never POST the journaled payload under stale authorization.
		return s.restartCreateScope(ctx, row, repo)
	}
	payload := joinCreatePayload(r.CreateBody, r.CreateMarker)
	writing, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
		if !r.validApproval() || r.Writing || r.Pending != pendingSummary || !hasCreateJournal(*r) ||
			!createJournalMatchesApproval(*r) {
			return store.ErrConflict
		}
		r.Writing, r.WritePhase = true, writeIssue
		if r.CreateDispatchedAt == 0 {
			r.CreateDispatchedAt = nowMilli()
		}
		row.NextAt = nowMilli()
		return nil
	})
	if err != nil {
		return err
	}
	return s.postCreate(ctx, o, writing, r, repo, r.CreateTitle, payload)
}

// restartCreateScope re-clarifies after the journal's authorization or
// target stopped matching: the payload is dropped, the approval is cleared
// and the session returns to ordinary scope discussion. Never POSTs. The
// explicit branch selection is reset together with the branch so the pair
// stays coherent.
func (s *Service) restartCreateScope(ctx context.Context, row store.IntakeRow, repo config.Repo) error {
	_, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
		clearCreateJournal(r)
		clearApproval(r)
		r.Branch, r.ExplicitBranch, r.Pending = repo.BaseBranch, false, pendingDiscussion
		r.Status, r.Error = statusProcessing, ""
		r.Preflight, r.PreflightAt = false, 0
		r.Writing, r.WritePhase, r.UploadKey = false, "", ""
		r.clearOffer()
		appendAssistant(r, "建单目标已变化，之前的写入授权不再适用。请重新说明建单范围，确认后可以再次建单。")
		row.NextAt = nowMilli()
		return nil
	})
	return err
}

// The approved draft survives retries. Its labels describe the one create
// request, never the admission policy of a linked issue.
func (r record) draftLabels() []string {
	if r.LeadDraft == nil {
		return nil
	}
	return r.LeadDraft.Labels
}

func (r record) checkCreatedLabels(labels []string) error {
	for _, want := range r.draftLabels() {
		if !slices.ContainsFunc(labels, func(got string) bool { return strings.EqualFold(got, want) }) {
			return fmt.Errorf("GitHub 未确认建单标签 %s，请核对 Issue 标签", want)
		}
	}
	return nil
}

// postCreate performs the single POST of one dispatch and settles durably.
// Clearing the write boundary before the POST is safe only because nothing
// has been sent: the journal stays and a later due run resumes it.
func (s *Service) postCreate(ctx context.Context, o WorkerOptions, row store.IntakeRow, pending record, repo config.Repo, title, payload string) error {
	if !admitting(ctx, o) {
		return s.releaseUnsentBoundary(ctx, row)
	}
	issue, writeErr := o.GitHub.CreateIntakeIssue(ctx, repo, title, payload, pending.draftLabels()...)
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if writeErr == nil && (issue.Number <= 0 || issue.URL == "") {
		// An unusable receipt is an unknown outcome, never a success.
		writeErr = errors.New("GitHub 未返回有效的建单回执")
	}
	if writeErr == nil {
		writeErr = pending.checkCreatedLabels(issue.Labels)
	}
	if writeErr == nil {
		_, err := s.mutate(settle, row, func(row *store.IntakeRow, r *record) error {
			finishIssue(row, r, issue.Number, issue.URL, issue.Labels...)
			return nil
		})
		if err == nil && o.Scan != nil {
			o.Scan(repo.Repo)
		}
		return err
	}
	if errors.Is(writeErr, github.ErrIntakeIssueUnsent) {
		return s.settleUnsentCreate(settle, row, writeErr)
	}
	_, err := s.mutate(settle, row, func(row *store.IntakeRow, r *record) error {
		setWriteUnknown(row, r, writeErr)
		return nil
	})
	return err
}

// settleUnsentCreate records the positively proven-unsent outcome. Within
// budget it schedules exactly one automatic same-marker retry; once the
// budget is exhausted it pauses with phase-appropriate actions and never
// dispatches a third time autonomously.
func (s *Service) settleUnsentCreate(ctx context.Context, row store.IntakeRow, cause error) error {
	_, err := s.mutate(ctx, row, func(next *store.IntakeRow, r *record) error {
		r.Writing, r.WritePhase = false, ""
		if r.CreateAttempts < maxUnsentAutoRetries {
			r.CreateAttempts++
			r.CreateUnsent = true
			r.Status, r.Error = statusRetrying,
				"创建 Issue 未发出（"+github.SummarizeDiagnostic(cause.Error())+"），稍后自动重试一次"
			next.NextAt = time.Now().Add(createUnsentRetryDelay).UnixMilli()
			return nil
		}
		r.Status, r.Error = statusPaused,
			"创建 Issue 未发出（"+github.SummarizeDiagnostic(cause.Error())+"），自动重试仍未发出，已暂停"
		next.NextAt = 0
		return nil
	})
	return err
}

// releaseUnsentBoundary clears the dispatch-in-progress boundary while the
// journal stays. Only called before any POST of this dispatch: admission
// stopped it, so nothing has been sent and the journal keeps its positive
// unsent proof for the later resume.
func (s *Service) releaseUnsentBoundary(ctx context.Context, row store.IntakeRow) error {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.mutate(settle, row, func(_ *store.IntakeRow, r *record) error {
		r.Writing, r.WritePhase = false, ""
		r.CreateUnsent = true
		return nil
	})
	return err
}

// lookupCreateOutcome is the single automated reconciliation read of one
// unknown create outcome. It uses the exact recorded repository, marker and
// dispatch timestamp under a bounded context, and binds only an exactly-one
// verified identity under CAS. Anything else — lookup failure, zero,
// multiple or incomplete matches — stays in write_unknown with the original
// write cause preserved and operator-only guidance.
//
// The observation is durably marked as attempted BEFORE the read runs: any
// interruption of the first lookup leaves the episode marked and unscheduled,
// so neither a live worker nor a restart can loop the read, and only the
// operator reconciliation path remains for that outcome.
func (s *Service) lookupCreateOutcome(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record) error {
	marking, err := s.mutate(ctx, row, func(next *store.IntakeRow, r *record) error {
		if r.Status != statusWriteUnknown || r.Writing || r.LookedUp {
			return store.ErrConflict
		}
		r.LookedUp = true
		next.NextAt = 0
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil
		}
		return err
	}
	repo, err := s.Resolve(ctx, r.CreateRepo)
	if err != nil {
		return s.settleCreateLookup(ctx, marking, err)
	}
	if !strings.EqualFold(repo.Repo, r.CreateRepo) {
		// The configured repository no longer resolves to the recorded slug:
		// the historical marker must never be searched in a different
		// repository, so no GitHub call happens and the operator decides.
		return s.settleCreateLookupNote(ctx, marking,
			"记录的目标仓库与当前配置不一致，请管理员核对")
	}
	lookup, cancel := context.WithTimeout(ctx, createLookupBudget)
	defer cancel()
	found, err := o.GitHub.FindIntakeIssuesForReconciliation(lookup, repo, r.CreateMarker, time.UnixMilli(r.CreateDispatchedAt))
	if err != nil {
		return s.settleCreateLookup(ctx, marking, err)
	}
	if len(found) == 1 && found[0].Number > 0 && found[0].URL != "" {
		if err := r.checkCreatedLabels(found[0].Labels); err != nil {
			return s.settleCreateLookup(ctx, marking, err)
		}
		return s.bindFoundCreate(ctx, o, marking, r, found[0])
	}
	var note string
	switch {
	case len(found) == 1:
		note = "自动核对未确认 Issue 身份"
	case len(found) > 1:
		note = "自动核对发现多条匹配，请管理员人工核对"
	default:
		note = "自动核对未发现匹配的 Issue，请管理员确认未创建后恢复"
	}
	return s.settleCreateLookupNote(ctx, marking, note)
}

// bindFoundCreate binds the uniquely verified issue with ordinary finish
// behavior. The CAS update only settles the exact unknown state it observed:
// an administrator who settled or reopened concurrently wins, and the
// automated bind quietly stands down.
func (s *Service) bindFoundCreate(ctx context.Context, o WorkerOptions, row store.IntakeRow, observed record, issue github.IntakeIssue) error {
	_, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
		if r.Status != statusWriteUnknown || r.Writing || r.CreateMarker != observed.CreateMarker {
			return store.ErrConflict
		}
		finishIssue(row, r, issue.Number, issue.URL, issue.Labels...)
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil // A concurrent operator decision outranks the bind.
		}
		return err
	}
	if o.Scan != nil {
		o.Scan(observed.Repo)
	}
	return nil
}

// settleCreateLookup records a failed automated lookup: the session stays in
// write_unknown with the original write cause and the redacted lookup cause,
// and no further automated read runs for this outcome.
func (s *Service) settleCreateLookup(ctx context.Context, row store.IntakeRow, cause error) error {
	return s.settleCreateLookupNote(ctx, row,
		"自动核对失败（"+github.SummarizeDiagnostic(cause.Error())+"），请管理员人工核对")
}

func (s *Service) settleCreateLookupNote(ctx context.Context, row store.IntakeRow, note string) error {
	_, err := s.mutate(ctx, row, func(_ *store.IntakeRow, r *record) error {
		if r.Status != statusWriteUnknown || r.Writing {
			return store.ErrConflict
		}
		r.LookedUp = true
		r.Error = github.SummarizeDiagnostic(r.Error + "；" + note)
		row.NextAt = 0
		return nil
	})
	return err
}
