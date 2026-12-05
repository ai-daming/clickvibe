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

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	MarkerPrefix = "<!-- clickvibe:audit "
	pollInterval = time.Second
	postTimeout  = 5 * time.Second
	maxFindings  = 5
	// Fields are folded before encoding, so JSON escapes at most double
	// their size. These bounds leave room for metadata and truncation suffixes.
	maxSummary  = 140
	maxFinding  = 160
	maxDetail   = 450
	maxEvidence = 8192
)

var (
	taskIDPattern       = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
	repoPattern         = regexp.MustCompile(`^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*/[a-zA-Z0-9_.-]+$`)
	headPattern         = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	mergeKey            = regexp.MustCompile(`^merge/pr=[1-9][0-9]*:head=([0-9a-f]{40}|unknown)$`)
	errAuditHeadChanged = errors.New("audit claim reached an unprepared event")
)

// GitHub is the issue comment write surface used by Publisher.
type GitHub interface {
	PostComment(context.Context, config.Repo, int, string) (github.Comment, error)
}

// Publisher writes safe milestones to SQLite and dispatches them from one
// caller-owned Run loop. Resolve, if supplied, must only read local configuration.
type Publisher struct {
	store   *store.Store
	github  GitHub
	resolve func(context.Context, string) (config.Repo, error)
	logger  *slog.Logger
	wake    chan struct{}
}

func NewPublisher(db *store.Store, gh GitHub, resolve func(context.Context, string) (config.Repo, error), logger *slog.Logger) *Publisher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Publisher{store: db, github: gh, resolve: resolve, logger: logger, wake: make(chan struct{}, 1)}
}

// reviewEvidence is the v1 presentation schema. Round is the displayed
// logical round, while AuditEvent.Round holds the actual run ID.
type reviewEvidence struct {
	Round    int      `json:"round"`
	PR       int      `json:"pr"`
	Head     string   `json:"head"`
	Summary  string   `json:"summary,omitempty"`
	Findings []string `json:"findings,omitempty"`
	Details  []string `json:"details,omitempty"`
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

// buildReviewMilestone serializes the sanitized outbound review evidence
// shared by both enqueue entries: the durable accepted-verdict transaction
// and the legacy replay enqueue. privacy must already be judged over the
// latest persisted task row and its resolved reply history — inside the
// verdict transaction for the durable entry, from one store snapshot for
// the replay — so a stale runner snapshot can never leak steering or
// replies the envelope did not observe. A privacy read failure fails
// closed: both entries then carry the same unreadable envelope and only
// the typed metadata stays available.
func buildReviewMilestone(privacy *Privacy, task store.Task, runID int64, round, pr int,
	head string, verdict review.Verdict) (store.AuditEvent, error) {
	if err := validateTarget(task); err != nil {
		return store.AuditEvent{}, err
	}
	if runID <= 0 || round <= 0 || pr <= 0 || !headPattern.MatchString(head) || decisionLabel(verdict.Decision) == "" {
		return store.AuditEvent{}, errors.New("invalid audit review metadata")
	}
	event := store.AuditEvent{
		TaskID: task.ID, Kind: store.AuditReview, Key: fmt.Sprintf("review/run=%d", runID),
		Round: runID, Decision: verdict.Decision,
	}
	safeLine := func(text string) string {
		return foldLine(privacy.Text(text).String())
	}
	summary, brief := safeLine(verdict.Summary), safeLine(verdict.DecisionBrief)
	if brief == "" {
		brief = summary
	}
	evidence := reviewEvidence{Round: round, PR: pr, Head: strings.ToLower(head), Summary: bound(brief, maxSummary)}
	if summary != "" && summary != evidence.Summary {
		evidence.Details = append(evidence.Details, bound(summary, maxDetail))
	} else if brief != evidence.Summary {
		evidence.Details = append(evidence.Details, bound(brief, maxDetail))
	}
	addFinding := func(text string) {
		safe := safeLine(text)
		if safe == "" {
			return
		}
		finding := bound(safe, maxFinding)
		evidence.Findings = append(evidence.Findings, finding)
		if finding != safe {
			evidence.Details = append(evidence.Details, bound(safe, maxDetail))
		}
	}
	for _, finding := range verdict.StructuredFindings {
		if len(evidence.Findings) == maxFindings {
			break
		}
		addFinding(finding.Summary)
	}
	for _, finding := range verdict.Findings {
		if len(evidence.Findings) == maxFindings {
			break
		}
		addFinding(finding)
	}
	return encodeEvidence(event, evidence)
}

// EnqueueReview saves a milestone identified by the actual reviewer run.
// The outbound envelope is judged against the LATEST persisted task row and
// its resolved reply history, read in ONE local SQLite snapshot, so a stale
// runner task snapshot can never leak steering or replies stored after the
// snapshot was taken. A snapshot read failure fails closed and the dynamic
// fields are withheld; typed review metadata stays available.
func (p *Publisher) EnqueueReview(ctx context.Context, task store.Task, runID int64, round, pr int, head string, verdict review.Verdict) error {
	privacy, err := p.envelopeSnapshot(ctx, task.ID)
	if err != nil {
		// Any snapshot failure — including a commit failure after an already
		// loaded envelope — fails closed with the unreadable provenance; the
		// typed review metadata stays available.
		privacy = &Privacy{suspect: reasonUnreadable}
	}
	event, err := buildReviewMilestone(privacy, task, runID, round, pr, head, verdict)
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
// still drains rows written without a wake. The privacy envelope is loaded
// INSIDE the transaction from the post-mutation task row and its resolved
// reply history before any evidence is serialized. A local enqueue failure
// is undone behind a savepoint and returned for the caller's best-effort
// handling. An identity the claim journal already holds, or a pending
// duplicate, is silently skipped, so a recovered or replayed verdict can
// never re-queue an attempted or already queued milestone.
func EnqueueReviewTx(ctx context.Context, tx *store.Tx, task store.Task, runID int64, round, pr int,
	head string, verdict review.Verdict) error {
	privacy, err := LoadPrivacy(ctx, tx, task)
	if err != nil {
		// The same unreadable envelope the replay entry uses on any privacy
		// read failure, so evidence redaction stays consistent between paths.
		privacy = &Privacy{suspect: reasonUnreadable}
	}
	event, err := buildReviewMilestone(privacy, task, runID, round, pr, head, verdict)
	if err != nil {
		return err
	}
	return tx.EnqueueAuditEventIsolated(event)
}

// envelopeSnapshot loads the latest persisted task and its resolved reply
// history in ONE local SQLite transaction, so the outbound envelope is
// judged against exactly the state a concurrent steering write can no longer
// race ahead of.
func (p *Publisher) envelopeSnapshot(ctx context.Context, taskID string) (*Privacy, error) {
	var privacy *Privacy
	err := p.store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(taskID)
		if err != nil {
			return err
		}
		privacy, err = LoadPrivacy(ctx, tx, current)
		return err
	})
	if err != nil {
		if privacy == nil {
			privacy = &Privacy{suspect: reasonUnreadable}
		}
		return privacy, err
	}
	return privacy, nil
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
// dispatcher. The durable claim still limits every marker to one POST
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

// Run drains the SQLite FIFO until ctx is cancelled. The fallback timer
// also picks up rows written without an in-process wake.
func (p *Publisher) Run(ctx context.Context) {
	if p == nil || p.store == nil || p.github == nil {
		return
	}
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	for ctx.Err() == nil {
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
		p.warn("read queue", 0, &Privacy{suspect: reasonUnreadable}, err)
		return false
	}
	if len(pending) == 0 {
		return false
	}
	for event := pending[0]; ctx.Err() == nil; {
		post, ready := p.prepare(ctx, event)
		if !ready || ctx.Err() != nil {
			return false
		}
		var claimed store.AuditEvent
		var ok bool
		err := p.store.Change(ctx, func(tx *store.Tx) error {
			var err error
			claimed, ok, err = tx.ClaimAuditMarker()
			if err == nil && ok && claimed.ID != event.ID {
				// The claim skipped a stale head. Roll it back so the next
				// event stays queued until its own preparation succeeds.
				return errAuditHeadChanged
			}
			return err
		})
		if errors.Is(err, errAuditHeadChanged) {
			event = claimed
			continue
		}
		if err != nil {
			p.warn("claim", event.ID, &Privacy{suspect: reasonUnreadable}, err)
			return false
		}
		if ok && post != nil && ctx.Err() == nil {
			post()
		}
		return ok
	}
	return false
}

// prepare resolves local inputs before the durable attempt. A ready event
// with no POST is permanently invalid and can be retired.
func (p *Publisher) prepare(ctx context.Context, event store.AuditEvent) (post func(), ready bool) {
	task, err := p.store.Task(ctx, event.TaskID)
	if err != nil {
		p.warn("read task", event.ID, &Privacy{suspect: reasonUnreadable}, err)
		return nil, errors.Is(err, store.ErrNotFound)
	}
	if err := validateTarget(task); err != nil {
		p.logger.Warn("audit delivery skipped: invalid task or issue identity", "event", event.ID)
		return nil, true
	}
	privacy, err := LoadPrivacy(ctx, p.store, task)
	if err != nil && privacy.suspect == reasonUnreadable {
		p.warn("read reply history", event.ID, privacy, err)
		return nil, false
	}

	repo := config.Repo{Repo: task.Repo}
	if p.resolve != nil {
		repo, err = p.resolve(ctx, task.Repo)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				p.logger.Warn("audit delivery skipped: repository is not configured", "event", event.ID)
				return nil, true
			}
			p.warn("resolve repository", event.ID, privacy, err)
			return nil, false
		}
	}
	if !validRepo(repo.Repo) || !strings.EqualFold(repo.Repo, task.Repo) {
		p.logger.Warn("audit delivery skipped: invalid repository routing", "event", event.ID)
		return nil, true
	}
	body := renderEvent(event, task, repo.Repo)
	if body == "" {
		return nil, true
	}
	return func() {
		postCtx, cancel := context.WithTimeout(ctx, postTimeout)
		defer cancel()
		if _, err := p.github.PostComment(postCtx, repo, task.IssueNumber, body); err != nil {
			p.warn("post comment", event.ID, privacy, err)
		}
	}, true
}

func (p *Publisher) warn(phase string, id int64, privacy *Privacy, err error) {
	cause := privacy.Diagnostic(err)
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
		// These keys are checked against their numeric row identity by renderEvent.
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
func ReconcileCause(ctx context.Context, db ReplySource, task store.Task, cause error) Safe {
	privacy, _ := LoadPrivacy(ctx, db, task)
	return privacy.Diagnostic(cause)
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
// execution phase the pause replays, and the bounded already-safe cause
// rendered by the outbound privacy envelope.
type pauseCausePayload struct {
	Version  int    `json:"v"`
	TaskID   string `json:"task"`
	Revision int64  `json:"rev"`
	Phase    string `json:"phase"`
	Cause    string `json:"cause,omitempty"`
}

// BindPauseCause renders one fresh pause cause through the outbound privacy
// envelope and returns the value for the reserved attention cause ref. The
// envelope is loaded INSIDE the caller's transaction from the latest task
// row (post-mutation, so its resume phase is bound) and the resolved reply
// history, making the pause evidence atomic with the attention row. It never
// fails: a privacy read failure fails the envelope closed without aborting
// the transition, and the ref then carries the typed metadata-only label.
func BindPauseCause(ctx context.Context, tx ReplySource, task store.Task, cause error) string {
	privacy, _ := LoadPrivacy(ctx, tx, task)
	return encodePauseCause(pauseCausePayload{
		Version:  pauseCauseVersion,
		TaskID:   task.ID,
		Revision: task.Revision,
		Phase:    ReconcilePhase(task),
		Cause:    bound(privacy.Diagnostic(cause).String(), maxCauseRunes),
	})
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
	raw := attention.ExternalRefs[store.AttentionCauseRef]
	if raw == "" || utf8.RuneCountInString(raw) > maxPauseCauseRefRunes ||
		strings.ContainsAny(raw, "\n\r") {
		return "", Safe{}, false
	}
	var payload pauseCausePayload
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return "", Safe{}, false
	}
	// Complete: exactly one document, no trailing bytes.
	if decoder.Decode(&struct{}{}) != io.EOF {
		return "", Safe{}, false
	}
	if payload.Version != pauseCauseVersion || payload.TaskID != attention.TaskID ||
		payload.Revision != attention.Revision || payload.Revision <= 0 ||
		phaseLabel(payload.Phase) == "" || utf8.RuneCountInString(payload.Cause) > maxCauseRunes+len("...") ||
		strings.ContainsAny(payload.Cause, "\n\r") {
		return "", Safe{}, false
	}
	return payload.Phase, Safe{text: payload.Cause}, true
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
	// Only the current evidence schema is parsed. Every prior version — the
	// migrated legacy rows (version 0, from the removed dispatcher and the
	// schema v9/v10 lineages) and the reset's own version 1 — stays
	// metadata-only: claims, version, ordering and the archive are
	// preserved, but stored documents are never rendered.
	if event.Version != store.AuditEventVersion || utf8.RuneCountInString(event.Evidence) > maxEvidence ||
		!strings.HasPrefix(strings.TrimSpace(event.Evidence), "{") || !json.Valid([]byte(event.Evidence)) {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(event.Evidence))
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
	case store.AuditReview:
		if event.Round <= 0 || event.Key != fmt.Sprintf("review/run=%d", event.Round) {
			return ""
		}
		body.WriteString("🤖 ClickVibe — independent review\n\n")
		var evidence reviewEvidence
		decision := decisionLabel(event.Decision)
		if decision != "" && decodeEvidence(event, &evidence) && evidence.Round > 0 && evidence.PR > 0 &&
			headPattern.MatchString(evidence.Head) && len(evidence.Findings) <= maxFindings && len(evidence.Details) <= maxFindings+1 {
			fmt.Fprintf(&body, "Decision: %s (round %d)\nPR: https://github.com/%s/pull/%d\nReviewed HEAD: %s\n",
				decision, evidence.Round, repo, evidence.PR, evidence.Head)
			fmt.Fprintf(&body, "Reviewer run: %d\n", event.Round)
			if evidence.Summary != "" {
				fmt.Fprintf(&body, "\n**Summary:** %s\n", renderReviewProse(evidence.Summary))
			}
			if len(evidence.Findings) != 0 {
				body.WriteString("\nFindings:\n")
				for _, finding := range evidence.Findings {
					fmt.Fprintf(&body, "- %s\n", renderReviewProse(finding))
				}
			}
			if len(evidence.Details) != 0 {
				body.WriteString("\n<details>\n<summary>Engineering evidence</summary>\n\n")
				for _, detail := range evidence.Details {
					fmt.Fprintf(&body, "- %s\n", renderReviewProse(detail))
				}
				body.WriteString("\n</details>\n")
			}
		} else {
			if decision != "" {
				fmt.Fprintf(&body, "Decision: %s\n", decision)
			}
			fmt.Fprintf(&body, "Reviewer run: %d\n", event.Round)
		}
	case store.AuditMerge:
		head := event.HeadSHA
		if head == "" {
			head = "unknown"
		}
		if event.PRNumber <= 0 || event.Key != fmt.Sprintf("merge/pr=%d:head=%s", event.PRNumber, head) {
			return ""
		}
		fmt.Fprintf(&body, "🤖 ClickVibe — merged, awaiting acceptance\n\nPR: https://github.com/%s/pull/%d\n", repo, event.PRNumber)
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

func renderReviewProse(text string) string {
	// Also neutralize tilde fences inside Markdown list items.
	return strings.ReplaceAll(escapeMarkdown(foldLine(text)), "~", "&#126;")
}
