package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	commentRef   = store.AttentionCommentRef
	markerPrefix = "<!-- clickvibe:attention "
)

var githubRepoSlug = regexp.MustCompile(`^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*/[a-zA-Z0-9_.-]+$`)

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
	Publisher     *audit.Publisher
	Resolve       func(context.Context, string) (config.Repo, error)
	BeforeResolve func(context.Context, *store.Tx, string) error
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
	if !shouldNotify && existingRef == "" {
		if repo.Enabled && p.Publisher != nil && attention.Kind == KindReconcileRequired &&
			task.State == store.Reconcile && audit.ReconcilePhase(task) != "" {
			return nil, p.Publisher.EnqueueReconcile(ctx, task, attention.Revision, errors.New(attention.Prompt))
		}
		return nil, nil
	}
	if p.GitHub == nil {
		return nil, nil
	}
	bot, err := p.GitHub.Actor(ctx, repo)
	if err != nil {
		return nil, p.pollError(ctx, attention, task, "resolve GitHub comment actor", err)
	}
	if bot == "" {
		return nil, errors.New("GitHub comment actor is not known")
	}
	comments, err := p.GitHub.Comments(ctx, repo, task.IssueNumber)
	if err != nil {
		return nil, p.pollError(ctx, attention, task, "read GitHub issue comments", err)
	}
	marker := attentionMarker(attention)
	var auditMarker string
	if attention.Kind == KindReconcileRequired {
		auditMarker = audit.ReconcileMarkerLine(task.ID, attention.Revision)
	}
	sort.Slice(comments, func(i, j int) bool { return earlierComment(comments[i], comments[j]) })
	for i, comment := range comments {
		id := strconv.FormatInt(comment.ID, 10)
		if comment.ID <= 0 || !strings.EqualFold(comment.Author, bot) ||
			(!hasMarkerLine(comment.Body, marker) && (auditMarker == "" || !hasMarkerLine(comment.Body, auditMarker))) ||
			(existingRef != "" && existingRef != store.AttentionRefAttempted && existingRef != id) {
			continue
		}
		if existingRef != id {
			var bound bool
			err := p.Store.Change(ctx, func(tx *store.Tx) error {
				current, err := matchingAttention(tx, attention)
				if err != nil || current.ID == 0 {
					return err
				}
				ref := current.ExternalRefs[commentRef]
				if ref != "" && ref != store.AttentionRefAttempted && ref != id {
					return nil
				}
				bound = true
				return writeCommentRef(tx, current, id)
			})
			if err != nil || !bound {
				return nil, err
			}
		}
		return firstResponse(attention, repo, bot, canResolveUnmerged(task), comments[i+1:]), nil
	}
	if !shouldNotify || existingRef != "" {
		return nil, nil
	}
	return nil, p.ask(ctx, attention, repo, task)
}

func attentionMarker(attention store.Attention) string {
	return fmt.Sprintf("%sid=%d rev=%d kind=%s -->", markerPrefix, attention.ID, attention.Revision, attention.Kind)
}

func (p *Poller) Notify(ctx context.Context, attention store.Attention, task store.Task) error {
	repo, err := p.Resolve(ctx, task.Repo)
	if err != nil {
		return err
	}
	if p.GitHub == nil || !repo.Enabled || !repo.GitHubCommentFeedback {
		return nil
	}
	return p.ask(ctx, attention, repo, task)
}

func (p *Poller) ask(ctx context.Context, attention store.Attention, repo config.Repo, task store.Task) error {
	var claimed bool
	if err := p.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := matchingAttention(tx, attention)
		if err != nil || current.ID == 0 {
			return err
		}
		if current.Kind == KindReconcileRequired {
			task, err = tx.Task(current.TaskID)
			if err != nil || task.State != store.Reconcile {
				return err
			}
			ok, err := tx.ClaimReconcileAuditMarker(current.TaskID, current.Revision)
			if err != nil || !ok {
				return err
			}
		} else if current.ExternalRefs[commentRef] != "" {
			return nil
		}
		attention = current
		claimed = true
		return writeCommentRef(tx, current, store.AttentionRefAttempted)
	}); err != nil || !claimed {
		return err
	}

	body := attention.Prompt
	link := task.PRURL
	var instructions string
	var privacy *audit.Privacy
	switch attention.Kind {
	case KindNeedsInput:
		instructions = "Reply here with your answer."
	case KindReadyToMerge:
		instructions = "Reply with `/approve` or `/merge` to approve, or leave feedback here to request changes."
	case KindReconcileRequired:
		// One pre-write snapshot (after the durable claim, before the POST) judges both the rendered cause and any post warning.
		privacy, _ = audit.LoadPrivacy(ctx, p.Store, task)
		body = strings.TrimRight(audit.RenderReconcile(audit.ReconcilePhase(task),
			privacy.Diagnostic(errors.New(attention.Prompt))), "\n")
		link = reconcilePRLink(task, repo)
		instructions = "After checking the result, reply with `/resume`."
		if canResolveUnmerged(task) {
			instructions = "After checking the result, reply with `/resume`, or use `/resolve-unmerged` if you confirmed the pull request is unmerged."
		}
	}
	if link != "" {
		body += "\n\n" + link
	}
	body += "\n\n" + instructions + "\n\n" + attentionMarker(attention)
	comment, err := p.GitHub.PostComment(ctx, repo, task.IssueNumber, body)
	if err != nil {
		// The attempt is durable even if GitHub accepted the comment before
		// the failure. A later poll may bind its marker to resume parsing.
		if privacy != nil {
			return safeReconcileError("post reconciliation comment", privacy, err)
		}
		return err
	}
	if comment.ID <= 0 {
		return errors.New("GitHub did not return a comment ID after posting")
	}
	return p.Store.AttentionRef(ctx, attention.ID, commentRef, strconv.FormatInt(comment.ID, 10))
}

func matchingAttention(tx *store.Tx, expected store.Attention) (store.Attention, error) {
	current, err := tx.OpenAttention(expected.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Attention{}, nil
	}
	if err != nil || current.ID != expected.ID || current.Revision != expected.Revision || current.Kind != expected.Kind {
		return store.Attention{}, err
	}
	return current, nil
}

func writeCommentRef(tx *store.Tx, attention store.Attention, ref string) error {
	if attention.ExternalRefs == nil {
		attention.ExternalRefs = map[string]string{}
	}
	attention.ExternalRefs[commentRef] = ref
	raw, err := json.Marshal(attention.ExternalRefs)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE attentions SET external_refs_json=? WHERE id=? AND status='open'", string(raw), attention.ID)
	return err
}

func canResolveUnmerged(task store.Task) bool {
	head, pendingMerge := strings.CutPrefix(task.PendingEffect, "merge:")
	return pendingMerge && head != ""
}

func reconcilePRLink(task store.Task, repo config.Repo) string {
	_, name, _ := strings.Cut(task.Repo, "/")
	if task.PRNumber <= 0 || !strings.EqualFold(task.Repo, repo.Repo) || len(task.Repo) > 140 ||
		!githubRepoSlug.MatchString(task.Repo) || name == "." || name == ".." {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", task.Repo, task.PRNumber)
}

type reconcileDiagnosticError struct {
	diagnostic string
	contextErr error
}

func (e reconcileDiagnosticError) Error() string { return e.diagnostic }
func (e reconcileDiagnosticError) Unwrap() error { return e.contextErr }

func (p *Poller) pollError(ctx context.Context, attention store.Attention, task store.Task, operation string, err error) error {
	if attention.Kind != KindReconcileRequired {
		return err
	}
	// A read can expire during backoff. Give the local privacy lookup a
	// bounded context of its own so the final diagnostic can retain safe
	// evidence from the failed attempt.
	privacyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	privacy, _ := audit.LoadPrivacy(privacyCtx, p.Store, task)
	return safeReconcileError(operation, privacy, err)
}

func safeReconcileError(operation string, privacy *audit.Privacy, err error) error {
	safe := reconcileDiagnosticError{diagnostic: operation + ": " + privacy.Diagnostic(err).String()}
	switch {
	case errors.Is(err, context.Canceled):
		safe.contextErr = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		safe.contextErr = context.DeadlineExceeded
	}
	return safe
}

func firstResponse(attention store.Attention, repo config.Repo, bot string, allowResolveUnmerged bool, comments []github.Comment) *HumanResponse {
	for _, comment := range comments {
		if !authorized(comment.Author, bot, repo.AuthorizedResponders) {
			continue
		}
		text := strings.TrimSpace(comment.Body)
		line := strings.TrimSpace(text[strings.LastIndex(text, "\n")+1:])
		reservedMarker := strings.HasSuffix(line, " -->") &&
			(strings.HasPrefix(line, markerPrefix) || strings.HasPrefix(line, audit.MarkerPrefix))
		if text == "" || reservedMarker {
			continue
		}
		action := commandFor(attention.Kind, text)
		if action != "" && (action != "resolve_unmerged" || allowResolveUnmerged) {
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
