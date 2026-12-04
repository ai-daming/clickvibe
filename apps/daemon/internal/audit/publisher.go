// Package audit publishes terse milestone comments on GitHub issues so the
// engineering trail — independent review verdicts, merged PRs, reconcile
// pauses — survives outside local SQLite. It is a strictly non-blocking side
// channel: every failure degrades to a single redacted warning line and never
// changes the main state machine, and each milestone comment is claimed
// durably before its one POST so an uncertain outcome is never retried.
//
// The publisher is invoked only after the corresponding main-state
// persistence has committed, and it must never hold a SQLite transaction
// while talking to GitHub.
package audit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// MarkerPrefix identifies ClickVibe audit comments. Feedback pollers rely on
// it to ignore audit trails instead of parsing them as human replies.
const MarkerPrefix = "<!-- clickvibe:audit "

// publishTimeout bounds the whole side channel — the durable claim plus the
// single POST — so a stalled GitHub call can never delay a lifecycle step.
const publishTimeout = 5 * time.Second

// maxKeyFindings caps the headline findings; the full evidence is folded into
// the details section.
const maxKeyFindings = 3

// maxHistoryReplies bounds how many resolved attention responses join the
// privacy envelope for one task. The read probes one entry past the bound so
// a task sitting exactly at it still proves its history fully loaded; anything
// more is excessive history and fails closed (see historyEnvelope).
const maxHistoryReplies = 64

// Milestone kinds recorded in the audit journal.
const (
	kindReview    = "review"
	kindMerged    = "merged"
	kindReconcile = "reconcile"
)

// GitHub is the write surface the publisher needs. PostComment is an external
// write: neither the implementation nor the publisher may retry it, because a
// timeout may hide an accepted comment. Audit milestones are claimed durably
// instead and attempted exactly once.
type GitHub interface {
	PostComment(context.Context, config.Repo, int, string) (github.Comment, error)
}

// Publisher posts milestone audit comments. It is a bypass: a nil *Publisher
// and the zero value are safe no-ops, and every error path degrades to one
// redacted warning line.
type Publisher struct {
	Store  *store.Store
	GitHub GitHub

	// Resolve, when set, maps a pending row's stored repo slug back to the
	// live repo configuration at send time — a local SQLite configuration
	// read, never a remote call or a scheduling-only lookup. When nil the
	// POST falls back to the minimal routing identity (the repo slug alone).
	Resolve func(ctx context.Context, repo string) (config.Repo, error)

	// timeout overrides publishTimeout in tests; zero keeps the default.
	timeout time.Duration
	// logf receives one-line redacted warnings; production defaults to the
	// standard logger and tests capture it.
	logf func(format string, args ...any)
}

// Review publishes the independent review verdict for one reviewer run.
// runID — not the round — keys the milestone: WAIT can repeat at the same
// round, and each reviewer run is a distinct audit event. The comment speaks
// GitHub's vocabulary (CHANGES_REQUIRED is surfaced as REQUEST_CHANGES) and
// reports the actual PR HeadSHA, never a reviewer-claimed baseline.
func (p *Publisher) Review(ctx context.Context, repo config.Repo, task store.Task,
	round int, runID int64, pr merge.PullRequest, verdict *review.Verdict) {
	if !p.ready(task, repo) {
		return
	}
	if verdict == nil {
		p.warnf("task %s review round %d skipped: nil verdict", task.ID, round)
		return
	}
	envelope := p.taskEnvelope(ctx, task)
	body, key := renderReview(repo, task, round, runID, pr, verdict, envelope)
	p.publish(ctx, repo, task, kindReview, key, body, envelope, nil)
}

// Merged publishes the merged-awaiting-acceptance note and asks readers to
// verify the change before closing the issue. The PR number plus the merged
// HEAD SHA keys the milestone, so re-delivery of the same merge never
// duplicates the comment while a genuinely new merge (new HEAD) posts again.
func (p *Publisher) Merged(ctx context.Context, repo config.Repo, task store.Task, pr merge.PullRequest) {
	if !p.ready(task, repo) {
		return
	}
	body, key := renderMerged(repo, pr)
	p.publish(ctx, repo, task, kindMerged, key, body, p.taskEnvelope(ctx, task), nil)
}

// Reconcile publishes the paused-for-reconciliation audit note with a human
// phase and a sanitized, bounded cause — and no recovery commands, because
// recovery runs through the daemon lifecycle, not this thread. It is skipped
// entirely when the repo runs the GitHub comment feedback channel: the HITL
// bridge already posts reconcile_required prompts there, and two duplicate
// blocking comments would invite contradictory replies.
//
// The pause shares its single notification with the HITL comment channel, so
// the claim is attention-aware: one atomic SQLite claim keyed by task ID plus
// attention revision re-verifies the live open attention (also covering async
// runner dispatch after the pause commit) and refuses when a HITL prompt was
// already attempted or bound — in either configuration order.
func (p *Publisher) Reconcile(ctx context.Context, repo config.Repo, task store.Task,
	revision int64, phase string, cause error) {
	if !p.ready(task, repo) || repo.GitHubCommentFeedback {
		return
	}
	envelope := p.taskEnvelope(ctx, task)
	body, key := renderReconcile(task, revision, phase, cause, envelope)
	p.publish(ctx, repo, task, kindReconcile, key, body, envelope,
		func(ctx context.Context) (bool, error) {
			return p.Store.ClaimReconcileAuditComment(ctx, task.ID, revision)
		})
}

// ready reports whether a milestone can be attempted at all. Nil receivers
// and missing wiring are silent no-ops; anything else logs.
func (p *Publisher) ready(task store.Task, repo config.Repo) bool {
	if p == nil || p.Store == nil || p.GitHub == nil {
		return false
	}
	if task.ID == "" || task.IssueNumber <= 0 || strings.TrimSpace(repo.Repo) == "" {
		p.warnf("skipped: incomplete task %q or repo %q identity", singleLine(task.ID), singleLine(repo.Repo))
		return false
	}
	return true
}

// publish claims the milestone durably and then issues exactly one POST
// outside any SQLite transaction. On a claim error nothing is posted and no
// state changes; on a POST error the claim is retained on purpose — the write
// outcome is uncertain, so neither this process nor a restarted daemon may
// ever repost the milestone. A nil claim function defaults to the plain
// journal claim for the milestone key.
//
// envelope is the task's full privacy redactor (live reply and steering plus
// the durable resolved replies): callers that render untrusted body text pass
// the same envelope they rendered with, and a nil envelope loads one here.
// Warning lines redact their cause against it before any truncation, and
// identifiers stay single-line and control-free. The durable claim gates the
// polled reconcile path — a tick that finds nothing to claim returns before
// any envelope is used — so the per-poll loop never pays for pattern
// compilation on the common path.
func (p *Publisher) publish(ctx context.Context, repo config.Repo, task store.Task, kind, key, body string,
	envelope *redactor, claim func(ctx context.Context) (bool, error)) {
	timeout := p.timeout
	if timeout <= 0 {
		timeout = publishTimeout
	}
	side, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if claim == nil {
		claim = func(ctx context.Context) (bool, error) { return p.Store.ClaimAuditMarker(ctx, task.ID, key) }
	}
	if envelope == nil {
		envelope = p.taskEnvelope(ctx, task)
	}

	taskField, keyField := logField(task.ID), logField(key)
	claimed, err := claim(side)
	if err != nil {
		cause, _ := safeCause(envelope, err)
		p.warnf("task %s %s claim failed, comment skipped: %s", taskField, keyField, cause)
		return
	}
	if !claimed {
		return
	}
	if _, err := p.GitHub.PostComment(side, repo, task.IssueNumber, p.finalBody(task, kind, key, body)); err != nil {
		cause, _ := safeCause(envelope, err)
		p.warnf("task %s %s post failed, claim kept: %s", taskField, keyField, cause)
	}
}

// finalBody bounds the assembled body and appends the canonical hidden
// marker as the last line, so pollers can filter audit comments reliably.
func (p *Publisher) finalBody(task store.Task, kind, key, body string) string {
	return bound(body, maxBodyRunes) + "\n\n" + markerLine(task.ID, kind, key) + "\n"
}

// taskEnvelope builds the task's full private-transcript redactor: the live
// reply and steering entries from the task row plus the durable resolved
// attention responses (Store.ResolvedReplies) — earlier replies that
// hitl.Apply overwrote on the task row but that a prior review report can
// quote into the next reviewer transcript. The task value itself is never
// mutated: history joins the envelope only for outbound rendering, logging,
// and warning redaction, and nothing historical is persisted to audit_pending
// (durable milestones store the final sanitized body only).
func (p *Publisher) taskEnvelope(ctx context.Context, task store.Task) *redactor {
	var db *store.Store
	if p != nil {
		db = p.Store
	}
	return historyEnvelope(ctx, db, task.ID, task.ReplyText, task.Steering)
}

// historyEnvelope is the store-level envelope builder behind taskEnvelope and
// SanitizeTaskPrompt. Failure and excess fail closed while static safe
// metadata survives: a history read that errors (a store hiccup, a cancelled
// context) or that shows more entries than the bounded read loads cannot
// prove coverage of every quoted transcript, so the returned redactor is
// marked uncovered and every dynamic field renders as the withheld constant —
// allowlisted structured metadata (decision, PR link, HEAD, run id) never
// depends on the envelope. The same bounded verbatim caps in text.go guard
// oversized or too-numerous entries: excessive history degrades the same way
// instead of risking an uncovered excerpt.
// taskPrivacyEnvelope is the one task privacy lookup behind DeliverPending:
// it reads the task row and builds its full outbound envelope — the live
// reply and steering entries plus the durable resolved-reply history —
// through taskEnvelope. The eager startup snapshot and the recovery re-read
// inside the failure-warning closure both go through this helper, so a
// recovery read can never bypass history and quietly leak an overwritten
// reply. A cancelled context is refused outright — a cancelled context can
// no longer read SQLite, and the bounded shutdown typed diagnosis below
// covers that shape — and unavailability (a failed read, a store hiccup, or
// a torn-down handle) reports withheld, so suspect details stay out of the
// log while safe metadata still renders.
func (p *Publisher) taskPrivacyEnvelope(ctx context.Context, taskID string) (*redactor, bool) {
	if p == nil || p.Store == nil || ctx.Err() != nil {
		return nil, true
	}
	task, err := p.Store.Task(ctx, taskID)
	if err != nil {
		return nil, true
	}
	return p.taskEnvelope(ctx, task), false
}

func historyEnvelope(ctx context.Context, db *store.Store, taskID, reply string, steering []string) *redactor {
	var history []string
	known := false
	if db != nil && taskID != "" && ctx.Err() == nil {
		replies, err := db.ResolvedReplies(ctx, taskID, maxHistoryReplies+1)
		if err == nil {
			history, known = replies, true
		}
	}
	entries := make([]string, 0, len(steering)+len(history))
	entries = append(entries, steering...)
	entries = append(entries, history...)
	r := newRedactor(reply, entries)
	if !known || len(history) > maxHistoryReplies {
		// Unavailable or excessive history: quoted transcripts cannot be
		// proven covered, so dynamic text fails closed while the live reply
		// and steering still redact.
		r.uncovered = true
	}
	return r
}

// SanitizeTaskPrompt prepares one untrusted attention prompt for a public
// HITL comment body through exactly the publisher's quoting pipeline, over
// the task's full private envelope: the live reply and steering entries plus
// the durable resolved attention responses. It behaves like SanitizePrompt
// with the historical replies added, so a pause cause quoting an earlier
// (overwritten) reply fails closed the same way an audit comment would.
func SanitizeTaskPrompt(ctx context.Context, db *store.Store, task store.Task, text string) string {
	return quote(historyEnvelope(ctx, db, task.ID, task.ReplyText, task.Steering), text, causeLimit)
}

// SanitizeReconcilePrompt renders the comment channel's reconcile prompt —
// the substitute for the audit reconcile note while GitHub comment feedback
// is enabled — through the exact publisher pipeline: the shared trusted
// phase line (ReconcilePhase on the actual task, never text derived from
// the prompt) followed by the pause prompt, the untrusted dynamic cause,
// through one quote pass over the task's full private envelope. A known
// phase therefore survives even when the reply history is unavailable or
// over cap and the prompt itself fails closed, and the raw prompt is never
// appended behind its sanitized form.
func SanitizeReconcilePrompt(ctx context.Context, db *store.Store, task store.Task, prompt string) string {
	r := historyEnvelope(ctx, db, task.ID, task.ReplyText, task.Steering)
	var b strings.Builder
	b.WriteString(reconcilePhaseLine(ReconcilePhase(task, ""), r))
	if cause := quote(r, prompt, causeLimit); cause != "" {
		b.WriteString("\n\n" + cause)
	}
	return b.String()
}

// ReconcilePhase resolves the trusted phase input for one task paused for
// reconciliation: the caller-passed phase — both audit-note callers pass the
// stored original stage (the engine's pre-pause state and the poller's
// task.ResumeState) — falling back to task.ResumeState for the HITL
// substitute prompt, where no explicit phase is passed. Both reconciliation
// outlets then render the result through the one shared state-to-phase
// mapping, never from the pause cause or prompt text, so recovery rendering
// cannot invent or downgrade a known phase and stays independent of cause
// redaction.
func ReconcilePhase(task store.Task, phase string) string {
	if passed := strings.TrimSpace(phase); passed != "" {
		return passed
	}
	return strings.TrimSpace(task.ResumeState)
}

// markerLine composes the canonical hidden audit marker line shared by the
// published bodies and the HITL response anchor below.
func markerLine(taskID, kind, key string) string {
	return fmt.Sprintf("%stask=%s kind=%s key=%s -->", MarkerPrefix,
		canonicalMarkerField(taskID, markerTaskLimit), kind, canonicalMarkerField(key, markerKeyLimit))
}

// ReconcileMarkerKey is the shared audit journal key for one reconcile pause:
// the audit claim and the HITL comment claim both dedupe on it in SQLite, so
// the same pause can never surface as two comments.
func ReconcileMarkerKey(revision int64) string {
	return fmt.Sprintf("reconcile/rev=%d", revision)
}

// ReconcileMarkerLine returns the exact standalone trailing marker line the
// publisher writes on a reconcile audit note for one attention revision. The
// HITL poller uses it as a read-only response anchor when comment feedback is
// enabled over a pause whose audit note already posted, so an authorized
// /resume or /resolve-unmerged after the note is still consumed without a
// second POST.
func ReconcileMarkerLine(taskID string, revision int64) string {
	return markerLine(taskID, kindReconcile, ReconcileMarkerKey(revision))
}

// DeliverPending claims one durably pending review or merged milestone and
// issues its single POST outside any SQLite transaction. The claim shares
// the live milestones' attempt journal, so pending→claimed is one atomic
// SQLite transition (the pending row retires with the claim) and an
// uncertain POST outcome keeps the claim: neither this process nor a
// restarted daemon ever re-posts.
//
// Routing resolves at send time from the stored repo slug — a local
// configuration read, never a remote call. Only a definitively unroutable
// row (unknown repo, malformed identity) retires with one redacted warning;
// a resolve that fails for any other reason — a local store hiccup or a
// shutdown cancellation — retains the never-attempted row and reports the
// error so the dispatcher backs off and recovers, including across a
// restart.
//
// Failure lines redact against the same task privacy envelope as the
// synchronous milestones. The envelope lives on the task row — never in the
// outbox — so it is snapshotted once, up front through the unified
// taskPrivacyEnvelope helper, while the caller's context is still live:
// after a failed POST the context may already be cancelled (a bounded
// shutdown expiry), and a cancelled context can no longer read SQLite, so a
// lookup deferred to the warning would needlessly withhold the diagnostic
// the CLI wrote before dying. When even that snapshot fails — a transient
// local store hiccup — the warning closure retries once through the same
// helper, so a recovery re-read can never bypass the resolved-reply
// history; it never re-reads a cancelled context. If the envelope stays
// unavailable, suspect details stay withheld rather than printed unredacted
// — but the safe contextual cancellation/deadline reason still survives. A
// claim error leaves the row pending (nothing was attempted, so recovery
// stays possible) and is returned so the dispatcher can back off instead of
// refetching in a hot loop.
func (p *Publisher) DeliverPending(ctx context.Context, delivery store.AuditDelivery) error {
	if p == nil || p.Store == nil || p.GitHub == nil {
		return nil
	}
	taskField, keyField := logField(delivery.TaskID), logField(delivery.MarkerKey)
	// Snapshot the task privacy envelope once, up front, through the unified
	// taskPrivacyEnvelope helper: it redacts every failure path below and
	// always covers the resolved-reply history. This stays a plain local
	// task read — never a remote or scheduling lookup — and costs one row
	// per delivery attempt, which the once-only claim already bounds to one
	// per milestone.
	envelope, withheld := p.taskPrivacyEnvelope(ctx, delivery.TaskID)
	// cause builds one privacy-safe failure detail for the warning lines.
	// When the eager snapshot failed — a transient local store hiccup — it
	// retries once here, through the same helper, because the context may
	// have recovered by warning time and a recovery re-read must never
	// bypass the reply history; the helper refuses a cancelled context
	// outright. When the envelope is truly unavailable, suspect details
	// (GitHub stderr, local store errors) stay out of the log — but the
	// daemon-generated context reason is allowlisted verbatim, so a shutdown
	// cancellation or deadline still explains itself instead of degrading to
	// a bare withheld line.
	cause := func(failure error) string {
		if withheld {
			// ok is the withheld flag: false means the full envelope (live
			// reply, steering, and history) came back.
			if recovered, ok := p.taskPrivacyEnvelope(ctx, delivery.TaskID); !ok {
				envelope, withheld = recovered, false
			}
		}
		if !withheld {
			text, _ := safeCause(envelope, failure)
			return text
		}
		if label := typedContextCause(failure); label != "" {
			return label + "; details withheld: task privacy envelope unavailable"
		}
		return "details withheld: task privacy envelope unavailable"
	}
	if delivery.ID == 0 || delivery.TaskID == "" || delivery.IssueNumber <= 0 || strings.TrimSpace(delivery.Repo) == "" {
		if err := p.retirePending(ctx, delivery, "incomplete pending milestone identity"); err != nil {
			return err // the row survived the retire: back off instead of hot-spinning
		}
		return nil
	}
	repo := config.Repo{Repo: delivery.Repo}
	if p.Resolve != nil {
		resolved, err := p.Resolve(ctx, delivery.Repo)
		switch {
		case err == nil:
			repo = resolved
		case errors.Is(err, store.ErrNotFound):
			// Definitively unroutable: the repo no longer exists in the
			// configuration, so no future attempt could ever succeed.
			if retireErr := p.retirePending(ctx, delivery,
				"repo no longer configured: "+sanitizeCause(newRedactor("", nil), err)); retireErr != nil {
				return retireErr
			}
			return nil
		default:
			// Transient — a local store hiccup or a shutdown cancellation:
			// retain the never-attempted row for this drain and later restarts.
			p.warnf("task %s %s resolve failed, pending row kept: %s", taskField, keyField, cause(err))
			return err
		}
	}
	timeout := p.timeout
	if timeout <= 0 {
		timeout = publishTimeout
	}
	side, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, claimed, err := p.Store.ClaimAuditDelivery(side, delivery.ID)
	if err != nil {
		p.warnf("task %s %s claim failed, pending row kept: %s", taskField, keyField, cause(err))
		return err
	}
	if !claimed {
		return nil // already attempted elsewhere: never a second POST
	}
	if _, err := p.GitHub.PostComment(side, repo, delivery.IssueNumber, delivery.Body); err != nil {
		p.warnf("task %s %s post failed, claim kept: %s", taskField, keyField, cause(err))
	}
	return nil
}

// retirePending drops one definitively unroutable pending row and says so
// with one redacted line. Nothing was claimed or posted, and without the
// retire the row would re-enter every future drain. The delete error is
// returned so the caller can back off: a failed retire leaves the row in
// place, and immediately re-delivering it would only hot-spin.
func (p *Publisher) retirePending(ctx context.Context, delivery store.AuditDelivery, cause string) error {
	var retireErr error
	if _, err := p.Store.RetireAuditDelivery(ctx, delivery.ID); err != nil {
		retireErr = err
		cause += " (retire failed: " + sanitizeCause(newRedactor("", nil), err) + ")"
	}
	p.warnf("task %s %s pending milestone retired unroutable: %s",
		logField(delivery.TaskID), delivery.Kind, singleLine(cause))
	return retireErr
}

// Trusted, daemon-generated context reasons: they name Go stdlib sentinels
// the daemon itself produces, carry no error or transcript text, and
// therefore stay safe to print even when every suspect detail is withheld.
const (
	contextCanceledCause = "context canceled"
	contextDeadlineCause = "context deadline exceeded"
)

// typedContextCause reports the trusted daemon-generated label for a typed
// context interruption — matched via errors.Is, so wrapped errors count — or
// "" for anything else.
func typedContextCause(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return contextCanceledCause
	case errors.Is(err, context.DeadlineExceeded):
		return contextDeadlineCause
	}
	return ""
}

// safeCause is the publisher-level safe wrapper around sanitizeCause for
// outbound warning lines and reconcile causes. A normal sanitized cause is
// returned exactly as the sanitizer produced it — never duplicated behind a
// fallback. When the sanitizer withholds every detail (coverage unavailable
// or redaction unproven), a wrapped context.Canceled or
// context.DeadlineExceeded still names itself deterministically, with no raw
// error text; anything else stays at the withheld constant. Both shapes are
// terminal output of the single shared sanitize pass (constants only for the
// trusted fallback, matched via errors.Is): callers apply only presentation
// — escapeMarkdown plus the final bound — and never feed the result back
// through transcript matching, which would re-match the emitted [REDACTED]
// placeholders and degrade an already-safe diagnosis.
func safeCause(r *redactor, err error) (text string, trusted bool) {
	text = sanitizeCause(r, err)
	if text != withheldText {
		return text, false
	}
	if label := typedContextCause(err); label != "" {
		return label + "; details withheld", true
	}
	return text, false
}

// presentSanitized applies the public-comment presentation to text that has
// already left the one shared sanitize pass (sanitizeCause/safeCause or an
// allowlisted daemon constant): hostile markup is escaped and the final body
// bound applied. It deliberately never re-runs transcript or credential
// redaction — the emitted [REDACTED] placeholders and withhold markers are
// daemon-generated, not private text, and re-matching them (against a
// transcript that literally contains the placeholder) can only fail closed
// on coverage the first pass already proved.
func presentSanitized(text string, limit int) string {
	return bound(escapeMarkdown(text), limit)
}

func (p *Publisher) warnf(format string, args ...any) {
	if p == nil {
		return
	}
	logf := p.logf
	if logf == nil {
		logf = log.Printf
	}
	logf("clickvibe audit: "+format, args...)
}

// renderReview composes the review audit body from allowlisted structured
// verdict fields only — never the raw reviewer transcript. Terse conclusions
// and key findings lead; longer evidence folds into a details block.
func renderReview(repo config.Repo, task store.Task, round int, runID int64,
	pr merge.PullRequest, verdict *review.Verdict, r *redactor) (string, string) {
	key := fmt.Sprintf("review/run=%d", runID)

	var b strings.Builder
	b.WriteString("🤖 ClickVibe — independent review\n\n")
	fmt.Fprintf(&b, "Decision: %s (round %d)\n", externalDecision(verdict.Decision), round)
	fmt.Fprintf(&b, "PR: %s\n", prLink(repo.Repo, pr.Number))
	fmt.Fprintf(&b, "Reviewed HEAD: %s\n", canonicalSHA(pr.HeadSHA))
	fmt.Fprintf(&b, "Reviewer run: %d\n", runID)
	if gates := gateLine(r, verdict); gates != "" {
		b.WriteString(gates)
	}
	if brief := strings.TrimSpace(verdict.DecisionBrief); brief != "" {
		b.WriteString("\n" + quote(r, brief, headlineLimit) + "\n")
	} else if summary := strings.TrimSpace(verdict.Summary); summary != "" {
		b.WriteString("\n" + quote(r, summary, headlineLimit) + "\n")
	}
	if findings := keyFindings(verdict); len(findings) > 0 {
		b.WriteString("\nKey findings:\n")
		for _, finding := range findings {
			fmt.Fprintf(&b, "- %s\n", quote(r, finding, findingLimit))
		}
	}
	if details := detailSection(r, verdict); details != "" {
		// Fold the evidence in only up to the body budget remaining after the
		// headline, so whole-body bounding in finalBody can never cut between
		// the opening and closing tags.
		const (
			foldOpen  = "\n<details>\n<summary>Review evidence</summary>\n\n"
			foldClose = "\n</details>\n"
		)
		budget := maxBodyRunes - len([]rune(b.String())) -
			len([]rune(foldOpen)) - len([]rune(foldClose)) - len("...")
		if budget > 0 {
			b.WriteString(foldOpen + bound(details, budget) + foldClose)
		}
	}
	return b.String(), key
}

// externalDecision maps the internal reviewer vocabulary to GitHub's review
// decision names; the audit trail must speak the reader's language.
func externalDecision(decision string) string {
	switch strings.ToUpper(strings.TrimSpace(decision)) {
	case review.Approve:
		return "APPROVE"
	case review.ChangesRequired:
		return "REQUEST_CHANGES"
	case review.Wait:
		return "WAIT"
	default:
		return "UNKNOWN"
	}
}

// gateLine surfaces the structured approval gates only when they are worth
// a reader's attention (an unusual breaker or an explicit scope audit). The
// values are allowlisted but still model-generated, so they pass through the
// same escaping and bounding as every other quoted field.
func gateLine(r *redactor, verdict *review.Verdict) string {
	var parts []string
	if scope := strings.TrimSpace(verdict.ScopeAudit); scope != "" && !strings.EqualFold(scope, "NOT_REQUIRED") {
		parts = append(parts, "scope audit "+quote(r, scope, gateLimit))
	}
	if breaker := strings.TrimSpace(verdict.BreakerState); breaker != "" && !strings.EqualFold(breaker, "NORMAL") {
		parts = append(parts, "circuit breaker "+quote(r, breaker, gateLimit))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ") + "\n"
}

// keyFindings picks the headline findings: blocking and high-severity
// structured findings first, falling back to text findings — approvals
// included — when nothing structured is headline-worthy.
func keyFindings(verdict *review.Verdict) []string {
	var out []string
	seen := map[string]bool{}
	add := func(tag, text string) {
		text = strings.TrimSpace(text)
		if text == "" || seen[strings.ToLower(text)] || len(out) >= maxKeyFindings {
			return
		}
		seen[strings.ToLower(text)] = true
		if tag != "" {
			text = "[" + tag + "] " + text
		}
		out = append(out, text)
	}
	for _, finding := range verdict.StructuredFindings {
		severity := strings.ToUpper(strings.TrimSpace(finding.Severity))
		var tag string
		switch {
		case finding.Blocking:
			tag = "blocking"
		case severity == "CRITICAL", severity == "HIGH":
			tag = severity
		}
		if tag != "" {
			add(tag, finding.Summary)
		}
	}
	if len(out) == 0 {
		for _, finding := range verdict.Findings {
			add("", finding)
		}
	}
	return out
}

// detailSection folds the fuller evidence — the complete summary, every
// structured and text finding — into a bounded details block.
func detailSection(r *redactor, verdict *review.Verdict) string {
	var parts []string
	if summary := strings.TrimSpace(verdict.Summary); summary != "" {
		parts = append(parts, "Summary: "+quote(r, summary, detailLimit))
	}
	if len(verdict.StructuredFindings) > 0 {
		lines := make([]string, 0, len(verdict.StructuredFindings))
		for _, finding := range verdict.StructuredFindings {
			tag := strings.ToUpper(strings.TrimSpace(finding.Severity))
			if finding.Blocking {
				tag = strings.TrimSpace(tag + " BLOCKING")
			}
			text := strings.TrimSpace(tag + " " + finding.Summary)
			if text == "" {
				continue
			}
			lines = append(lines, "- "+quote(r, text, detailLimit))
		}
		if len(lines) > 0 {
			parts = append(parts, "Structured findings:\n"+strings.Join(lines, "\n"))
		}
	}
	if len(verdict.Findings) > 0 {
		lines := make([]string, 0, len(verdict.Findings))
		for _, finding := range verdict.Findings {
			if strings.TrimSpace(finding) == "" {
				continue
			}
			lines = append(lines, "- "+quote(r, finding, detailLimit))
		}
		if len(lines) > 0 {
			parts = append(parts, "Findings:\n"+strings.Join(lines, "\n"))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n")
}

// renderMerged composes the merged audit body. It carries no untrusted
// text, so it needs no redactor.
func renderMerged(repo config.Repo, pr merge.PullRequest) (string, string) {
	head := canonicalSHA(pr.HeadSHA)
	key := fmt.Sprintf("merge/pr=%d:head=%s", pr.Number, head)

	var b strings.Builder
	b.WriteString("🤖 ClickVibe — merged, awaiting acceptance\n\n")
	fmt.Fprintf(&b, "PR: %s\n", prLink(repo.Repo, pr.Number))
	fmt.Fprintf(&b, "Merged HEAD: %s\n", head)
	b.WriteString("\nThe pull request has been merged by the automation. " +
		"Please verify the change actually resolves this issue before closing it.\n")
	return b.String(), key
}

// renderReconcile composes the reconcile audit body: a human phase plus a
// sanitized bounded cause, and deliberately no recovery commands. The phase
// resolves through the shared ReconcilePhase mapping on the actual task —
// task.ResumeState is the stored original phase — and renders through the
// same reconcilePhaseLine helper the HITL substitute prompt uses, so both
// reconciliation outlets share one trusted state-to-phase mapping,
// independent of cause redaction. Trusted phase labels and typed context
// causes are fixed daemon vocabulary: they render — HTML-escaped — even
// when private coverage is unavailable, while untrusted values still go
// through the failing-closed quote path.
func renderReconcile(task store.Task, revision int64, phase string, cause error, r *redactor) (string, string) {
	key := ReconcileMarkerKey(revision)

	var b strings.Builder
	b.WriteString("🤖 ClickVibe — paused for reconciliation\n\n")
	b.WriteString(reconcilePhaseLine(ReconcilePhase(task, phase), r))
	b.WriteString("\n")
	if causeText, _ := safeCause(r, cause); causeText != "" {
		// safeCause output is terminal — trusted errors.Is context causes are
		// daemon constants, and untrusted text already left the single shared
		// sanitize pass. Only presentation remains; re-quoting here would feed
		// the emitted [REDACTED] markers back through transcript matching and
		// withhold an already-safe diagnosis.
		fmt.Fprintf(&b, "Cause: %s\n", presentSanitized(causeText, causeLimit))
	}
	b.WriteString("\nThis is an automated audit note; no reply is needed in this thread. " +
		"Recovery runs through the daemon lifecycle.\n")
	return b.String(), key
}

// reconcilePhaseLine renders the reader-facing "Phase:" line shared by both
// reconciliation outlets — the audit note (renderReconcile) and the HITL
// substitute prompt (SanitizeReconcilePrompt) — through the one trusted
// state-to-phase mapping (phaseLabel). Trusted labels are fixed daemon
// vocabulary with no task text, so they render — HTML-escaped — even when
// private-transcript coverage is unavailable. Any other value is not
// trusted: it falls back verbatim through the caller's quote path, which
// escapes it and fails closed to the withheld constant when coverage cannot
// be proven — never an invented phase name.
func reconcilePhaseLine(phase string, r *redactor) string {
	label, trusted := phaseLabel(phase)
	if trusted {
		// Trusted allowlisted metadata skips redaction entirely: the label is
		// fixed daemon vocabulary, so only presentation (escaping plus the
		// final bound) applies, and an uncovered envelope cannot re-withhold it.
		return "Phase: " + presentSanitized(label, headlineLimit)
	}
	// Untrusted raw phase text takes the one shared sanitize pass (quote:
	// normalize, redact, bound) exactly once.
	return "Phase: " + quote(r, label, headlineLimit)
}

// phaseLabel maps internal lifecycle states to reader-friendly phase labels
// through a closed allowlist of the phases the daemon itself generates (the
// store state constants plus their established aliases). Trusted labels are
// fixed daemon vocabulary with no task text, so they render regardless of
// private-transcript coverage. Any other value is not trusted: it falls back
// verbatim through the caller's quote path, which escapes it and fails closed
// to the withheld constant when coverage cannot be proven — never an invented
// phase name.
func phaseLabel(phase string) (label string, trusted bool) {
	switch strings.TrimSpace(strings.ToLower(phase)) {
	case "":
		return "unspecified", true
	case store.Queued:
		return "queued", true
	case store.Running, "lead", "worker":
		return "development", true
	case store.Reviewing, "review":
		return "independent review", true
	case store.Merging, "merge":
		return "merge delivery", true
	default:
		return strings.TrimSpace(phase), false
	}
}
