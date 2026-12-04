package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	commentRef   = "github_comment"
	markerPrefix = "<!-- clickvibe:attention "
	// auditMarkerPrefix identifies machine-generated audit comments by their
	// standalone trailing line. It is the shared audit package constant so
	// this poller and the audit publisher can never drift apart on the wire
	// format used to tell audit trails apart from human responses.
	auditMarkerPrefix = audit.MarkerPrefix
	markerSuffix      = "-->"
)

// GHClient is the GitHub issue comment surface used by the poller.
type GHClient interface {
	Comments(context.Context, config.Repo, int) ([]github.Comment, error)
	PostComment(context.Context, config.Repo, int, string) (github.Comment, error)
	Actor(context.Context, config.Repo) (string, error)
}

// Poller drives the issue comment channel when enabled or previously notified.
type Poller struct {
	Store         *store.Store
	GitHub        GHClient
	Resolve       func(context.Context, string) (config.Repo, error)
	BeforeResolve func(context.Context, *store.Tx, string) error

	// Audit is the milestone sink for the startup/scheduler recovery
	// reconcile note (see publishReconcileAudit). Production wires the same
	// daemon-owned audit.Dispatcher the engine holds, so a stalled audit
	// POST enqueues without blocking this observer tick or another eligible
	// attention behind it. A nil sink — fixtures and deterministic tests —
	// falls back to the synchronous publisher with unchanged behavior.
	Audit audit.Sink
}

func (p *Poller) Name() string { return ChannelGitHubComment }

func (p *Poller) Tick(ctx context.Context) error {
	return settleResponses(ctx, p.Store, p, p.BeforeResolve)
}

func (p *Poller) PollResponses(ctx context.Context) ([]HumanResponse, error) {
	attentions, err := p.Store.OpenAttentions(ctx)
	if err != nil {
		return nil, err
	}
	var responses []HumanResponse
	var errs []error
	for _, attention := range attentions {
		response, err := p.pollAttention(ctx, attention)
		if err != nil {
			errs = append(errs, fmt.Errorf("attention %d: %w", attention.ID, err))
		} else if response != nil {
			responses = append(responses, *response)
		}
	}
	return responses, errors.Join(errs...)
}

func (p *Poller) pollAttention(ctx context.Context, attention store.Attention) (*HumanResponse, error) {
	task, err := p.Store.Task(ctx, attention.TaskID)
	if err != nil {
		return nil, err
	}
	repo, err := p.Resolve(ctx, task.Repo)
	if err != nil {
		return nil, err
	}
	existingRef := attention.ExternalRefs[commentRef]
	shouldNotify := repo.Enabled && repo.GitHubCommentFeedback
	// Startup recovery and scheduler fallback open reconcile attentions through
	// the ControlAPI, so this observer pass is their only audit surface when
	// the repo runs with GitHub comment feedback disabled. Publish the paused
	// audit note at most once: the durable claim is keyed by the attention
	// revision — the same key Engine claims — so repeated ticks, including
	// after an uncertain POST outcome, never repost. The publisher is a
	// non-blocking bypass: it performs no GitHub GETs, mutates no task or
	// attention state, and feedback-enabled repos keep the HITL prompt below
	// as the only blocking comment.
	if attention.Kind == KindReconcileRequired && task.State == store.Reconcile &&
		existingRef == "" && !repo.GitHubCommentFeedback {
		p.publishReconcileAudit(ctx, repo, task, attention)
	}
	if p.GitHub == nil || (!shouldNotify && existingRef == "") {
		return nil, nil
	}
	bot, err := p.GitHub.Actor(ctx, repo)
	if err != nil {
		return nil, err
	}
	if bot == "" {
		return nil, errors.New("GitHub comment actor is not known")
	}
	comments, err := p.GitHub.Comments(ctx, repo, task.IssueNumber)
	if err != nil {
		return nil, err
	}
	marker := attentionMarker(attention)
	// A reconcile pause whose audit note already won the shared claim is
	// audit-owned: the note itself is the response anchor, and the HITL
	// prompt must never be posted on top of it. Ownership survives the bind
	// (the ref then points at the note), so later ticks keep parsing
	// authorized responses after the note without a second POST.
	auditOwned := false
	if attention.Kind == KindReconcileRequired {
		claimed, err := p.Store.AuditMarkerClaimed(ctx, task.ID, audit.ReconcileMarkerKey(attention.Revision))
		if err != nil {
			return nil, err
		}
		auditOwned = claimed
	}
	anchor := audit.ReconcileMarkerLine(task.ID, attention.Revision)
	sort.Slice(comments, func(i, j int) bool { return earlierComment(comments[i], comments[j]) })
	for i, comment := range comments {
		id := strconv.FormatInt(comment.ID, 10)
		annotated := hasMarkerLine(comment.Body, marker) ||
			(auditOwned && hasMarkerLine(comment.Body, anchor))
		if !strings.EqualFold(comment.Author, bot) || !annotated ||
			(existingRef != "" && existingRef != "attempted" && existingRef != id) {
			continue
		}
		if existingRef != id {
			if err := p.Store.AttentionRef(ctx, attention.ID, commentRef, id); err != nil {
				return nil, err
			}
		}
		return firstResponse(attention, repo, bot, marker, comments[i+1:]), nil
	}
	if !shouldNotify || existingRef != "" || auditOwned {
		return nil, nil
	}
	return nil, p.Notify(ctx, attention, task)
}

func attentionMarker(attention store.Attention) string {
	return fmt.Sprintf("%sid=%d rev=%d kind=%s -->", markerPrefix, attention.ID, attention.Revision, attention.Kind)
}

// publishReconcileAudit hands the paused audit note for one open reconcile
// attention to the configured milestone sink. The injected sink enqueues
// without blocking on external I/O, so a held GitHub POST can never delay
// the rest of this observer tick — another eligible attention behind this
// one still settles in the same pass.
//
// A cheap local journal read first skips the sink call once the pause's
// shared claim exists — held either by the audit note or by the HITL
// prompt — because no later call could ever post then and repeated observer
// ticks would otherwise enqueue a doomed job every pass. The check is a
// SQLite read, never a GitHub GET, so feedback-disabled repos keep polling
// with zero comment fetches. A failed read is not fatal and mutates
// nothing: the sink's durable claim still guards the POST, and a claim
// failure there is surfaced by the publisher's own redacted warning line.
func (p *Poller) publishReconcileAudit(ctx context.Context, repo config.Repo, task store.Task, attention store.Attention) {
	claimed, err := p.Store.AuditMarkerClaimed(ctx, task.ID, audit.ReconcileMarkerKey(attention.Revision))
	if err == nil && claimed {
		return
	}
	if p.Audit != nil {
		p.Audit.Reconcile(ctx, repo, task, attention.Revision, task.ResumeState,
			errors.New(attention.Prompt))
		return
	}
	publisher := audit.Publisher{Store: p.Store, GitHub: p.GitHub}
	publisher.Reconcile(ctx, repo, task, attention.Revision, task.ResumeState,
		errors.New(attention.Prompt))
}

func (p *Poller) Notify(ctx context.Context, attention store.Attention, task store.Task) error {
	repo, err := p.Resolve(ctx, task.Repo)
	if err != nil {
		return err
	}
	if p.GitHub == nil || !repo.Enabled || !repo.GitHubCommentFeedback {
		return nil
	}
	return p.ask(ctx, attention, repo, task, attentionMarker(attention))
}

func (p *Poller) ask(ctx context.Context, attention store.Attention, repo config.Repo, task store.Task, marker string) error {
	var claimed bool
	if err := p.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.OpenAttention(attention.TaskID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.ID != attention.ID || current.Revision != attention.Revision || current.ExternalRefs[commentRef] != "" {
			return nil
		}
		shared := current.Kind == KindReconcileRequired
		if shared {
			// The reconcile pause dedupes through the shared audit journal:
			// an audit note that already claimed this attention revision owns
			// the notification, and the HITL prompt must not duplicate it.
			taken, err := tx.AuditMarkerClaimed(attention.TaskID, audit.ReconcileMarkerKey(current.Revision))
			if err != nil {
				return err
			}
			if taken {
				return nil
			}
		}
		if current.ExternalRefs == nil {
			current.ExternalRefs = map[string]string{}
		}
		current.ExternalRefs[commentRef] = "attempted"
		raw, err := json.Marshal(current.ExternalRefs)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE attentions SET external_refs_json=? WHERE id=? AND status='open'", string(raw), attention.ID)
		if err != nil {
			return err
		}
		if shared {
			// Persist the shared claim with the attempted ref in this one
			// transaction, so the audit note can never fire for this pause
			// whatever the prompt POST outcome turns out to be.
			if _, err := tx.ClaimAuditMarker(attention.TaskID, audit.ReconcileMarkerKey(current.Revision)); err != nil {
				return err
			}
		}
		claimed = true
		return nil
	}); err != nil || !claimed {
		return err
	}

	var instructions string
	switch attention.Kind {
	case KindNeedsInput:
		instructions = "Reply here with your answer."
	case KindReadyToMerge:
		instructions = "Reply with `/approve` or `/merge` to approve, or leave feedback here to request changes."
	case KindReconcileRequired:
		// resolve_unmerged only re-attempts the recorded merge (runner
		// recovery for a merge: effect), so it may be offered solely while
		// such an effect is pending. Every other reconciliation offers only
		// the universally valid /resume (AGENTS.md: phase-appropriate
		// recovery actions).
		if strings.HasPrefix(task.PendingEffect, "merge:") {
			instructions = "After checking the result, reply with `/resume` or `/resolve-unmerged`."
		} else {
			instructions = "After checking the result, reply with `/resume`."
		}
	}
	body := attention.Prompt
	if attention.Kind == KindReconcileRequired {
		// The reconcile prompt is the comment channel's substitute for the
		// audit note, so it renders through the publisher's shared
		// reconciliation formatter: the trusted phase line — resolved from
		// the actual task's stored original phase (task.ResumeState), never
		// derived from the prompt text — followed by the prompt itself
		// through the one-pass privacy pipeline over this task's full
		// private envelope (the live reply and steering texts plus the
		// durable resolved attention responses). A known phase therefore
		// survives even when the reply history is unavailable or over cap
		// and the prompt fails closed, and the raw prompt is never appended
		// behind its sanitized form.
		body = audit.SanitizeReconcilePrompt(ctx, p.Store, task, attention.Prompt)
	}
	if task.PRURL != "" {
		body += "\n\n" + task.PRURL
	}
	body += "\n\n" + instructions + "\n\n" + marker
	comment, err := p.GitHub.PostComment(ctx, repo, task.IssueNumber, body)
	if err != nil {
		// The persisted attempt prevents a duplicate write. A later poll can
		// still find the marker if GitHub accepted the comment before timing out.
		return err
	}
	return p.Store.AttentionRef(ctx, attention.ID, commentRef, strconv.FormatInt(comment.ID, 10))
}

func firstResponse(attention store.Attention, repo config.Repo, bot, marker string, comments []github.Comment) *HumanResponse {
	for _, comment := range comments {
		if !authorized(comment.Author, bot, repo.AuthorizedResponders) {
			continue
		}
		if generatedAuditComment(comment.Body) {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(comment.Body, marker, ""))
		if text == "" || strings.Contains(text, markerPrefix) {
			continue
		}
		action := commandFor(attention.Kind, text)
		if action != "" {
			return &HumanResponse{TaskID: attention.TaskID, AttentionID: attention.ID,
				Revision: attention.Revision, Action: action, Text: text}
		}
	}
	return nil
}

func authorized(author, bot string, responders []string) bool {
	if author == "" || strings.EqualFold(author, bot) {
		return false
	}
	for _, responder := range responders {
		if strings.EqualFold(author, responder) {
			return true
		}
	}
	return false
}

func commandFor(kind, text string) string {
	switch {
	case text == "/cancel":
		return "cancel"
	case kind == KindNeedsInput:
		return "reply"
	case kind == KindReadyToMerge && (text == "/approve" || text == "/merge"):
		return "approve_merge"
	case kind == KindReadyToMerge && strings.TrimSpace(text) != "":
		return "reply"
	case kind == KindReconcileRequired && text == "/resume":
		return "resume"
	case kind == KindReconcileRequired && text == "/resolve-unmerged":
		return "resolve_unmerged"
	default:
		return ""
	}
}

func earlierComment(a, b github.Comment) bool {
	if a.CreatedAt.Equal(b.CreatedAt) {
		return a.ID < b.ID
	}
	return a.CreatedAt.Before(b.CreatedAt)
}

func hasMarkerLine(body, marker string) bool {
	body = strings.TrimSpace(body)
	lastLine := body[strings.LastIndex(body, "\n")+1:]
	return strings.TrimSpace(lastLine) == marker
}

// generatedAuditComment reports whether a comment body ends with a standalone
// audit marker line (<!-- clickvibe:audit ... -->). Generated comments carry
// that trailing line as part of the wire format, so such a comment is machine
// output rather than a human response — even when its author is an authorized
// responder other than the current bot. A marker mentioned anywhere other than
// the trailing standalone line (for example, quoted inline while discussing
// the marker syntax) keeps the comment eligible as a human response.
func generatedAuditComment(body string) bool {
	body = strings.TrimSpace(body)
	line := strings.TrimSpace(body[strings.LastIndex(body, "\n")+1:])
	return strings.HasPrefix(line, auditMarkerPrefix) && strings.HasSuffix(line, markerSuffix)
}
