package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

const (
	MarkerPrefix = "<!-- clickvibe:audit "
	pollInterval = time.Second
	postTimeout  = 5 * time.Second
	maxEvidence  = 8192
)

var (
	taskIDPattern       = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
	repoPattern         = regexp.MustCompile(`^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*/[a-zA-Z0-9_.-]+$`)
	headPattern         = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	mergeKey            = regexp.MustCompile(`^merge/pr=[1-9][0-9]*:head=([0-9a-f]{40}|unknown)$`)
	errAuditHeadChanged = errors.New("audit claim reached an unprepared event")
)

// GitHub is the issue comment write surface used by Publisher. Native
// reviews use the PR review capability of the same transport.
type GitHub interface {
	PostComment(context.Context, config.Repo, int, string) (codehost.Comment, error)
}

// Publisher writes safe milestones to SQLite and dispatches them from one
// caller-owned Run loop. Resolve, if supplied, must only read local configuration.
//
// ExternalBackoff is the production opt-in (issue #454) for durable
// redelivery: when non-nil, a claimed milestone opens durable attempt state
// before any POST and a waitable, needs-human or uncertain outcome defers
// the write stage to ExternalBackoff(attempt) — the same configured schedule
// the scheduler parks on (Config.ExternalBackoffDelay). The next attempt is
// always gated by the conclusive marker read-back during reconciliation;
// nil keeps the legacy single-shot delivery exactly as before. Wiring:
//
//	publisher.ExternalBackoff = cfg.ExternalBackoffDelay
//
// (main.go may instead close over its live baseline for hot reload; the
// signature is func(attempt int) time.Duration either way).
type Publisher struct {
	store   *store.Store
	github  GitHub
	resolve func(context.Context, string) (config.Repo, error)
	logger  *slog.Logger
	wake    chan struct{}
	// ExternalBackoff schedules the wait before the attempt numbered attempt
	// (1-based) on a deferred audit write stage. nil = legacy single-shot.
	ExternalBackoff func(attempt int) time.Duration
	// now is the reconciler's clock; tests pin it to drive deferral windows.
	now func() time.Time
}

func NewPublisher(db *store.Store, gh GitHub, resolve func(context.Context, string) (config.Repo, error), logger *slog.Logger) *Publisher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Publisher{store: db, github: gh, resolve: resolve, logger: logger, wake: make(chan struct{}, 1),
		now: func() time.Time { return time.Now().UTC() }}
}

type reconcileEvidence struct {
	Phase string `json:"phase"`
	Cause string `json:"cause,omitempty"`
}

func validRepo(slug string) bool {
	_, name, _ := strings.Cut(slug, "/")
	return len(slug) <= 140 && repoPattern.MatchString(slug) && name != "." && name != ".."
}

func validateTarget(task store.Task) error {
	if !taskIDPattern.MatchString(task.ID) || task.IssueNumber <= 0 || !validRepo(task.Repo) {
		return errors.New("invalid audit task or GitHub issue identity")
	}
	return nil
}

// EnqueueReview saves a milestone identified by the actual reviewer run.
// The outbound prose is judged by the stateless privacy policy before
// serialization; no task snapshot or reply history is read.
func (p *Publisher) EnqueueReview(ctx context.Context, task store.Task, runID int64, round, pr int, head string, verdict review.Verdict) error {
	event, err := buildReviewMilestone(task, runID, round, pr, head, verdict)
	if err != nil {
		return err
	}
	return p.enqueueEvent(ctx, event)
}

// EnqueueReviewTx appends the same validated review milestone inside the
// caller's accepted-verdict transaction, so the verdict state/attention
// write and its milestone commit or roll back together (issue #224). It is
// a package function on purpose: persistence depends only on SQLite, with
// no Publisher state, no transport, and no dispatcher wake — the producer
// wakes Run only after its transaction has committed, and the poll timer
// still drains rows written without a wake. A local enqueue failure
// is undone behind a savepoint and returned for the caller's best-effort
// handling. An identity the claim journal already holds, or a pending
// duplicate, is silently skipped, so a recovered or replayed verdict can
// never re-queue an attempted or already queued milestone.
func EnqueueReviewTx(tx *store.Tx, task store.Task, runID int64, round, pr int,
	head string, verdict review.Verdict) error {
	event, err := buildReviewMilestone(task, runID, round, pr, head, verdict)
	if err != nil {
		return err
	}
	return tx.EnqueueAuditEventIsolated(event)
}

// mergeMilestone builds the metadata-only merged milestone identity shared
// by both enqueue entries: the same task/issue validation and the same
// merge/pr=N:head=SHA marker, with the head normalized to lowercase hex.
func mergeMilestone(task store.Task, pr int, head string) (store.AuditEvent, error) {
	if err := validateTarget(task); err != nil {
		return store.AuditEvent{}, err
	}
	if pr <= 0 || !headPattern.MatchString(head) {
		return store.AuditEvent{}, errors.New("invalid audit merge metadata")
	}
	head = strings.ToLower(head)
	return store.AuditEvent{
		TaskID: task.ID, Kind: store.AuditMerge, Key: fmt.Sprintf("merge/pr=%d:head=%s", pr, head),
		PRNumber: pr, HeadSHA: head,
	}, nil
}

// EnqueueMerge saves a milestone identified by the PR and its merged head.
func (p *Publisher) EnqueueMerge(ctx context.Context, task store.Task, pr int, head string) error {
	event, err := mergeMilestone(task, pr, head)
	if err != nil {
		return err
	}
	return p.enqueue(ctx, event, struct{}{})
}

// EnqueueMergeTx appends the same validated metadata-only merged milestone
// inside the caller's transaction, so a terminal state write and its accepted
// milestone commit or roll back together (issue #224). It is a package
// function on purpose: persistence depends only on SQLite, with no Publisher
// state, no transport, and no dispatcher wake — the producer wakes Run only
// after its transaction has committed, and the poll timer still drains rows
// written without a wake. A local enqueue failure is undone behind a
// savepoint and returned for the caller's best-effort handling. An identity
// the claim journal already holds is silently skipped, so a recovered or
// re-entered terminal write can never re-queue an attempted milestone.
func EnqueueMergeTx(tx *store.Tx, task store.Task, pr int, head string) error {
	event, err := mergeMilestone(task, pr, head)
	if err != nil {
		return err
	}
	event, err = encodeEvidence(event, struct{}{})
	if err != nil {
		return err
	}
	return tx.EnqueueAuditEventIsolated(event)
}

// EnqueueReconcile is the only shared persisted-attention enqueue entry
// point: it reads the exact open reconcile attention for the requested
// revision and renders the centralized evidence (AttentionReconcileEvidence)
// that both HITL channel modes consume — the reserved versioned ref for
// fresh pauses, the metadata-only legacy fallback otherwise. There is no
// cause-taking bypass: a pause milestone is always rendered from what
// crossed SQLite atomically with the attention.
func (p *Publisher) EnqueueReconcile(ctx context.Context, task store.Task, revision int64) error {
	if err := validateTarget(task); err != nil {
		return err
	}
	if revision <= 0 {
		return errors.New("invalid audit reconciliation metadata")
	}
	attention, err := p.store.OpenAttention(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("read open attention for task %q: %w", task.ID, err)
	}
	if attention.Kind != store.AttentionReconcile || attention.Revision != revision {
		return fmt.Errorf("open attention %w: want reconcile revision %d, got %d", store.ErrConflict, revision, attention.Revision)
	}
	phase, cause := AttentionReconcileEvidence(task, attention)
	return p.enqueueReconcileEvidence(ctx, task, revision, phase, cause)
}

// enqueueReconcileEvidence persists one pause milestone for the exact
// attention revision from the already-centralized phase and Safe cause; an
// empty cause renders the metadata-only phase-only milestone.
func (p *Publisher) enqueueReconcileEvidence(ctx context.Context, task store.Task, revision int64, phase string, cause Safe) error {
	if revision <= 0 || phaseLabel(phase) == "" {
		return errors.New("invalid audit reconciliation metadata")
	}
	return p.enqueue(ctx, store.AuditEvent{
		TaskID: task.ID, Kind: store.AuditReconcile, Key: ReconcileMarkerKey(revision), Round: revision,
	}, reconcileEvidence{Phase: phase, Cause: cause.String()})
}

// encodeEvidence stamps the current evidence version and JSON-encodes the
// already-sanitized evidence document. Markdown escaping is left to
// presentation and JSON HTML expansion is disabled.
func encodeEvidence(event store.AuditEvent, evidence any) (store.AuditEvent, error) {
	var encoded strings.Builder
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(evidence); err != nil {
		return store.AuditEvent{}, err
	}
	event.Version = store.AuditEventVersion
	event.Evidence = strings.TrimSuffix(encoded.String(), "\n")
	return event, nil
}

func (p *Publisher) enqueue(ctx context.Context, event store.AuditEvent, evidence any) error {
	event, err := encodeEvidence(event, evidence)
	if err != nil {
		return err
	}
	return p.enqueueEvent(ctx, event)
}

// enqueueEvent persists an already-encoded milestone and wakes the
// dispatcher. The durable claim still limits every marker to one dispatch
// attempt regardless of how often it was enqueued.
func (p *Publisher) enqueueEvent(ctx context.Context, event store.AuditEvent) error {
	if err := p.store.EnqueueAuditEvent(ctx, event); err != nil {
		return err
	}
	p.Wake()
	return nil
}

// Wake nudges a running Run loop to drain the outbox immediately. It is
// non-blocking and safe to call once a milestone's transaction has committed;
// the fallback timer still picks up rows written without an in-process wake.
func (p *Publisher) Wake() {
	if p == nil {
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run drains the SQLite FIFO until ctx is cancelled, reconciling due audit
// attempts ahead of each pass: a settled or redelivered attempt wakes the
// loop immediately, and the fallback timer also picks up rows written
// without an in-process wake or deferred to a later instant.
func (p *Publisher) Run(ctx context.Context) {
	if p == nil || p.store == nil || p.github == nil {
		return
	}
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	for ctx.Err() == nil {
		if p.ReconcileDue(ctx) {
			continue
		}
		if p.dispatchNext(ctx) {
			continue
		}
		timer.Reset(pollInterval)
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		case <-timer.C:
		}
	}
}

func (p *Publisher) dispatchNext(ctx context.Context) bool {
	pending, err := p.store.AuditEvents(ctx, 1)
	if err != nil {
		p.warn("read queue", 0, err)
		return false
	}
	if len(pending) == 0 {
		return false
	}
	for event := pending[0]; ctx.Err() == nil; {
		stages, _, ready := p.prepare(ctx, event, false)
		if !ready || ctx.Err() != nil {
			return false
		}
		var claimed store.AuditEvent
		var ok bool
		err := p.store.Change(ctx, func(tx *store.Tx) error {
			var err error
			claimed, ok, err = tx.ClaimAuditMarker()
			if err != nil {
				return err
			}
			if ok && claimed.ID != event.ID {
				// The claim skipped a stale head. Roll it back so the next
				// event stays queued until its own preparation succeeds.
				return errAuditHeadChanged
			}
			if ok && len(stages) > 0 && p.ExternalBackoff != nil {
				// Durable claim: the milestone's write stages open their
				// attempt rows in the claim transaction, so the payload and
				// its crash window survive any restart.
				return tx.OpenAuditAttempts(claimed, stageNames(stages), p.now())
			}
			return nil
		})
		if errors.Is(err, errAuditHeadChanged) {
			event = claimed
			continue
		}
		if err != nil {
			p.warn("claim", event.ID, err)
			return false
		}
		if ok && len(stages) > 0 && ctx.Err() == nil {
			if p.ExternalBackoff != nil {
				p.runStages(ctx, claimed, stages)
			} else {
				// Legacy single-shot delivery: every stage posts once and its
				// outcome stays a best-effort log; self-warned stages already
				// emitted their richer diagnostic shape.
				for _, st := range stages {
					if ctx.Err() != nil {
						break
					}
					if err := st.write(ctx); err != nil && !st.warns {
						p.warn(st.phase, event.ID, err)
					}
				}
			}
		}
		return ok
	}
	return false
}

// prepare resolves local inputs before the durable attempt. A ready event
// with no stage is permanently invalid and can be retired; a ready event
// carries one stage per remote write, ordered by delivery, plus the local
// delivery target its read-back and write both resolve to. In reconciliation
// mode (reconcile) the companion review status resolves through the
// read-back instead of an in-memory write result.
func (p *Publisher) prepare(ctx context.Context, event store.AuditEvent, reconcile bool) ([]auditStage, deliveryTarget, bool) {
	task, err := p.store.Task(ctx, event.TaskID)
	if err != nil {
		p.warn("read task", event.ID, err)
		return nil, deliveryTarget{}, errors.Is(err, store.ErrNotFound)
	}
	if err := validateTarget(task); err != nil {
		p.logger.Warn("audit delivery skipped: invalid task or issue identity", "event", event.ID)
		return nil, deliveryTarget{}, true
	}

	repo := config.Repo{Repo: task.Repo}
	if p.resolve != nil {
		repo, err = p.resolve(ctx, task.Repo)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				p.logger.Warn("audit delivery skipped: repository is not configured", "event", event.ID)
				return nil, deliveryTarget{}, true
			}
			p.warn("resolve repository", event.ID, err)
			return nil, deliveryTarget{}, false
		}
	}
	if !validRepo(repo.Repo) || !strings.EqualFold(repo.Repo, task.Repo) {
		p.logger.Warn("audit delivery skipped: invalid repository routing", "event", event.ID)
		return nil, deliveryTarget{}, true
	}
	target := deliveryTarget{repo: repo, issue: task.IssueNumber}
	if event.Kind == store.AuditReview {
		return p.prepareReview(ctx, event, repo, task.IssueNumber, reconcile), target, true
	}
	body := renderEvent(event, task, repo.Repo)
	if body == "" {
		return nil, target, true
	}
	marker := MarkerLine(event.TaskID, event.Kind, event.Key)
	return []auditStage{{
		stage: store.AuditStageComment, phase: "post comment", readPhase: "audit comment read-back",
		write: func(ctx context.Context) error {
			return p.postStageComment(ctx, repo, task.IssueNumber, body, "post comment")
		},
		read: func(ctx context.Context) (bool, error) {
			return p.readBackComment(ctx, repo, task.IssueNumber, marker)
		},
	}}, target, true
}

func (p *Publisher) warn(phase string, id int64, err error) {
	cause := Privacy{}.Diagnostic(err)
	p.logger.Warn("audit delivery failed", "phase", phase, "event", id, "cause", cause.String(), "withheld", cause.Reason())
}

func decisionLabel(decision string) string {
	switch decision {
	case store.AuditApprove:
		return "APPROVE"
	case store.AuditChangesRequired:
		return "REQUEST_CHANGES"
	case store.AuditWait:
		return "WAIT"
	default:
		return ""
	}
}

// MarkerLine returns the canonical trailing marker for a valid event identity.
// The merge journal kind and the historical comment spelling are distinct.
func MarkerLine(taskID, kind, key string) string {
	if !taskIDPattern.MatchString(taskID) {
		return ""
	}
	switch kind {
	case store.AuditReview, store.AuditReconcile:
		// These keys are checked against their numeric row identity before delivery.
		prefix := "review/run="
		if kind == store.AuditReconcile {
			prefix = "reconcile/rev="
		}
		if !strings.HasPrefix(key, prefix) || !positiveMarkerNumber(strings.TrimPrefix(key, prefix)) {
			return ""
		}
	case store.AuditMerge, "merged":
		if !mergeKey.MatchString(key) {
			return ""
		}
		kind = "merged"
	default:
		return ""
	}
	return fmt.Sprintf("%stask=%s kind=%s key=%s -->", MarkerPrefix, taskID, kind, key)
}

func positiveMarkerNumber(value string) bool {
	number, err := strconv.ParseInt(value, 10, 64)
	return err == nil && number > 0 && strconv.FormatInt(number, 10) == value
}

func ReconcileMarkerKey(revision int64) string {
	return fmt.Sprintf("reconcile/rev=%d", revision)
}

func ReconcileMarkerLine(taskID string, revision int64) string {
	return MarkerLine(taskID, store.AuditReconcile, ReconcileMarkerKey(revision))
}

// ReconcilePhase returns the known execution phase from task state.
func ReconcilePhase(task store.Task) string {
	phase := task.State
	if phase == store.Reconcile {
		phase = task.ResumeState
	}
	if phaseLabel(phase) == "" {
		return ""
	}
	return phase
}

func phaseLabel(phase string) string {
	switch phase {
	case store.Queued:
		return "Queued"
	case store.Running:
		return "Development"
	case store.Reviewing:
		return "Code review"
	case store.Merging:
		return "Merge"
	default:
		return ""
	}
}

// ReconcileCause judges a fresh diagnostic or a provenance-less legacy error.
func ReconcileCause(cause error) Safe {
	return Privacy{}.Diagnostic(cause)
}

// pauseCauseVersion versions the payload bound into the reserved attention
// cause ref. Readers treat any other version — and any payload they cannot
// fully validate — as metadata-only.
const pauseCauseVersion = 2

// maxPauseCauseRefRunes bounds the whole reserved-ref payload. The writer
// bounds the cause to maxCauseRunes; anything larger or unparseable is
// refused by the reader.
const maxPauseCauseRefRunes = 1024

// pauseCausePayload is the versioned document bound under the reserved
// attention cause ref (store.AttentionCauseRef) in the same transaction
// that creates the attention: the exact task/revision identity, the
// execution phase the pause replays, the bounded already-safe cause
// rendered by the outbound privacy envelope, and — when the cause carries
// external-failure evidence (gitexec.FailureClassOf) — the failure class
// that says what has to change before the same external call can succeed.
type pauseCausePayload struct {
	Version  int                  `json:"v"`
	TaskID   string               `json:"task"`
	Revision int64                `json:"rev"`
	Phase    string               `json:"phase"`
	Cause    string               `json:"cause,omitempty"`
	Class    gitexec.FailureClass `json:"class,omitempty"`
}

// BindPauseCause renders one fresh pause cause through the stateless
// outbound privacy policy and returns the value for the reserved attention
// cause ref. Callers bind it INSIDE their transition transaction, so the
// pause evidence stays atomic with the attention row (the payload is bound
// to the task row's current revision and resume phase). It never fails: the
// rendering is stateless and the ref then carries the typed cause, or the
// empty metadata-only payload for a nil cause.
func BindPauseCause(task store.Task, cause error) string {
	payload := pauseCausePayload{
		Version:  pauseCauseVersion,
		TaskID:   task.ID,
		Revision: task.Revision,
		Phase:    ReconcilePhase(task),
		Cause:    bound(Privacy{}.Diagnostic(cause).String(), maxCauseRunes),
	}
	if class, ok := gitexec.FailureClassOf(cause); ok {
		payload.Class = class
	}
	return encodePauseCause(payload)
}

func encodePauseCause(payload pauseCausePayload) string {
	var encoded strings.Builder
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return ""
	}
	return strings.TrimSuffix(encoded.String(), "\n")
}

// PauseEvidence is the single durable reader for a reconcile pause: it reads
// the phase and bounded already-safe cause bound to the attention's exact
// revision via the reserved immutable ref. The payload must be one bounded,
// single-line, complete, current-version JSON document whose task/revision
// identity matches the attention exactly; ok is false — and every consumer
// (Publisher enqueue, both HITL modes, after restarts and mode changes)
// must then render metadata-only — otherwise. Prose trust is never inferred
// from the stored prompt or its labels.
func PauseEvidence(attention store.Attention) (phase string, cause Safe, ok bool) {
	payload, ok := parsePauseCause(attention)
	if !ok {
		return "", Safe{}, false
	}
	return payload.Phase, Safe{text: payload.Cause}, true
}

// PauseFailureClass reads the durable external failure class bound beside the
// pause cause (gitexec.FailureClassOf at bind time): what has to change before
// the same external call can succeed again. ok is false when the stored
// document carries no class — an unclassified cause, or any payload that
// fails validation, including an unknown class value, which renders
// metadata-only like every other unparseable document. The phase and cause
// evidence keeps flowing through PauseEvidence.
func PauseFailureClass(attention store.Attention) (gitexec.FailureClass, bool) {
	payload, ok := parsePauseCause(attention)
	if !ok || payload.Class == "" {
		return "", false
	}
	return payload.Class, true
}

// parsePauseCause is the single validator behind PauseEvidence and
// PauseFailureClass: one bounded, single-line, complete, current-version JSON
// document whose task/revision identity matches the attention exactly and
// whose class, when present, is one of the known failure classes.
func parsePauseCause(attention store.Attention) (pauseCausePayload, bool) {
	raw := attention.ExternalRefs[store.AttentionCauseRef]
	if raw == "" || utf8.RuneCountInString(raw) > maxPauseCauseRefRunes ||
		strings.ContainsAny(raw, "\n\r") {
		return pauseCausePayload{}, false
	}
	var payload pauseCausePayload
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return pauseCausePayload{}, false
	}
	// Complete: exactly one document, no trailing bytes.
	if decoder.Decode(&struct{}{}) != io.EOF {
		return pauseCausePayload{}, false
	}
	if payload.Version != pauseCauseVersion || payload.TaskID != attention.TaskID ||
		payload.Revision != attention.Revision || payload.Revision <= 0 ||
		phaseLabel(payload.Phase) == "" || utf8.RuneCountInString(payload.Cause) > maxCauseRunes+len("...") ||
		strings.ContainsAny(payload.Cause, "\n\r") ||
		payload.Class != "" && !validPauseFailureClass(payload.Class) {
		return pauseCausePayload{}, false
	}
	return payload, true
}

func validPauseFailureClass(class gitexec.FailureClass) bool {
	switch class {
	case gitexec.FailureDeterministic, gitexec.FailureWaitable, gitexec.FailureNeedsHuman:
		return true
	}
	return false
}

// AttentionReconcileEvidence is the centralized pause-evidence reader shared
// by the Publisher enqueue and both HITL channel modes: a fresh pause reads
// the reserved versioned ref written atomically with the attention; a legacy
// attention (older stored prompts and producers without fresh evidence) falls
// back to the metadata-only withheld label with the established safe numeric
// HTTP/exit metadata retained — prompt prose is never trusted or rendered.
func AttentionReconcileEvidence(task store.Task, attention store.Attention) (string, Safe) {
	if phase, cause, ok := PauseEvidence(attention); ok {
		return phase, cause
	}
	legacy := Safe{text: labelPersisted, reason: reasonPersisted}
	if status := safeStatus(attention.Prompt); status != "" {
		legacy = Safe{text: labelPersisted + " (" + status + ")", reason: reasonPersisted}
	}
	return ReconcilePhase(task), legacy
}

// RenderReconcile renders the shared phase and already-safe cause for HITL.
func RenderReconcile(phase string, cause Safe) string {
	label := phaseLabel(phase)
	if label == "" {
		label = "Unknown"
	}
	body := "🤖 ClickVibe — paused for reconciliation\n\nPhase: " + label + "\n"
	if cause.String() != "" {
		body += "Cause: " + cause.Markdown() + "\n"
	}
	return body
}

func decodeEvidence(event store.AuditEvent, dst any) bool {
	// Historical rows retain their metadata, but only the current version
	// carries evidence the publisher may interpret or use for routing.
	raw := event.Evidence
	if event.Version != store.AuditEventVersion || utf8.RuneCountInString(raw) > maxEvidence ||
		!strings.HasPrefix(strings.TrimSpace(raw), "{") || !json.Valid([]byte(raw)) {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst) == nil
}

func renderEvent(event store.AuditEvent, task store.Task, repo string) string {
	marker := MarkerLine(event.TaskID, event.Kind, event.Key)
	if marker == "" {
		return ""
	}
	var body strings.Builder
	switch event.Kind {
	case store.AuditMerge:
		head := event.HeadSHA
		if head == "" {
			head = "unknown"
		}
		if event.PRNumber <= 0 || event.Key != fmt.Sprintf("merge/pr=%d:head=%s", event.PRNumber, head) {
			return ""
		}
		if external := task.ExternalMerge; external != nil && external.Source == store.ExternalMergeSource &&
			event.PRNumber == task.PRNumber && head == external.CandidateSHA && merge.ValidCommitOID(external.MergeCommitSHA) {
			fmt.Fprintf(&body, "🤖 ClickVibe — external merge observed, awaiting acceptance\n\nPR: https://github.com/%s/pull/%d\nMerge commit: %s\n",
				repo, event.PRNumber, external.MergeCommitSHA)
		} else {
			fmt.Fprintf(&body, "🤖 ClickVibe — merged, awaiting acceptance\n\nPR: https://github.com/%s/pull/%d\n", repo, event.PRNumber)
		}
		if head != "unknown" {
			fmt.Fprintf(&body, "Merged HEAD: %s\n", head)
		}
		// Source closure can precede audit delivery and the Running-phase
		// convergence never reads the issue, so the milestone cannot know the
		// source issue's live state. The acceptance reminder is therefore
		// conditional: an open issue can be closed once the delivery is
		// accepted, or left open while the problem persists; a closed issue
		// can be reopened if the problem persists.
		body.WriteString("\nPlease verify the delivered change resolves this issue. " +
			"If the issue is open, close it once you accept the delivery, or leave it open if the problem persists. " +
			"If the issue is already closed, reopen it if the problem persists.\n")
	case store.AuditReconcile:
		if event.Round <= 0 || event.Key != ReconcileMarkerKey(event.Round) {
			return ""
		}
		phase := ReconcilePhase(task)
		var cause Safe
		var evidence reconcileEvidence
		if decodeEvidence(event, &evidence) && phaseLabel(evidence.Phase) != "" {
			phase, cause = evidence.Phase, Safe{text: evidence.Cause}
		}
		body.WriteString(RenderReconcile(phase, cause))
		body.WriteString("\nCheck the pending operation before resuming the task.\n")
	}
	return body.String() + "\n" + marker + "\n"
}
