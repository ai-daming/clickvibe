package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

const (
	commentRef   = "github_comment"
	markerPrefix = "<!-- clickvibe:attention "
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
	sort.Slice(comments, func(i, j int) bool { return earlierComment(comments[i], comments[j]) })
	for i, comment := range comments {
		id := strconv.FormatInt(comment.ID, 10)
		if !strings.EqualFold(comment.Author, bot) || !hasMarkerLine(comment.Body, marker) ||
			(existingRef != "" && existingRef != "attempted" && existingRef != id) {
			continue
		}
		if existingRef != id {
			if err := p.Store.AttentionRef(ctx, attention.ID, commentRef, id); err != nil {
				return nil, err
			}
		}
		return firstResponse(attention, repo, bot, marker, comments[i+1:], task.PendingEffect), nil
	}
	if !shouldNotify || existingRef != "" {
		return nil, nil
	}
	return nil, p.Notify(ctx, attention, task)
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
		if current.ExternalRefs == nil {
			current.ExternalRefs = map[string]string{}
		}
		current.ExternalRefs[commentRef] = "attempted"
		raw, err := json.Marshal(current.ExternalRefs)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE attentions SET external_refs_json=? WHERE id=? AND status='open'", string(raw), attention.ID)
		claimed = err == nil
		return err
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
		instructions = reconcileInstructions(task)
	}
	body := attention.Prompt
	if attention.Kind == KindReconcileRequired {
		body = reconcile.Diagnostic(body)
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

func firstResponse(attention store.Attention, repo config.Repo, bot, marker string, comments []github.Comment, pendingEffect string) *HumanResponse {
	for _, comment := range comments {
		if !authorized(comment.Author, bot, repo.AuthorizedResponders) {
			continue
		}
		// Only a trailing marker line is stripped: a marker embedded inside
		// a command corrupts it, so such text is never an action.
		text := strings.TrimSpace(comment.Body)
		if hasMarkerLine(text, marker) {
			text = strings.TrimSpace(strings.TrimSuffix(text, marker))
		}
		if text == "" || strings.Contains(text, markerPrefix) {
			continue
		}
		action := commandFor(attention.Kind, text, pendingEffect)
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

func commandFor(kind, text, pendingEffect string) string {
	switch {
	case text == "/cancel":
		return reconcile.Cancel
	case kind == KindNeedsInput:
		return "reply"
	case kind == KindReadyToMerge && (text == "/approve" || text == "/merge"):
		return "approve_merge"
	case kind == KindReadyToMerge && strings.TrimSpace(text) != "":
		return "reply"
	case kind == KindReconcileRequired:
		// Exact command-to-intent interpretation is centralized in
		// apps/internal/reconcile: only a command the journaled operation
		// advertises is an action.
		if action, _, ok := reconcile.Parse(pendingEffect).Interpret(text); ok {
			return action
		}
	}
	return ""
}

// reconcileInstructions renders the actions the shared policy permits for
// the durable operation: /resume is always read-back only; the explicit
// delivery authorization is the literal /resume --confirm; /resolve-unmerged
// is explicit only for a recorded merge; an invalid record offers only
// inspection and cancellation.
func reconcileInstructions(task store.Task) string {
	stage := reconcileStageLabel(task)
	effect := reconcile.Parse(task.PendingEffect)
	confirm := effect.ConfirmCommand()
	switch {
	case effect.Allows(reconcile.ResolveUnmerged):
		return "Once prior runs are reconciled, reply with `/resume` to read back the recorded merge result in the paused " + stage + " stage. " +
			"After verifying the merge did not land and its target is usable, reply with `" + confirm + "` to explicitly authorize recovery of that merge. You can also reply with `/cancel`."
	case confirm != "":
		return "Once prior runs are reconciled, reply with `/resume` to read back the recorded result in the paused " + stage + " stage. " +
			"After verifying the operation did not complete and its target is usable, reply with `" + confirm + "` (exactly that command) to explicitly authorize recovery of that operation. You can also reply with `/cancel`."
	case effect.Kind == reconcile.VerifyMerge && effect.Allows(reconcile.Resume):
		return "The PR was observed merged. Once prior runs are reconciled, reply with `/resume` to verify the merge commit and finish delivery. You can also reply with `/cancel`."
	case effect.Kind == reconcile.CloseIssue && effect.Allows(reconcile.Resume):
		return "The PR has already merged. Once prior runs are reconciled, reply with `/resume` to recover the source issue closure and finish delivery. You can also reply with `/cancel`."
	case effect.Allows(reconcile.Resume):
		return "Once prior runs are reconciled, reply with `/resume` to continue the paused " + stage + " stage, or `/cancel` to cancel."
	default:
		return "Inspect the invalid operation record for the " + stage + " stage. Once prior runs are reconciled, reply with `/cancel` to cancel."
	}
}

// reconcileStageLabel names the stage a `/resume` will replay, so the
// phase-appropriate hint tells the human what continues after the command.
func reconcileStageLabel(task store.Task) string {
	switch recoveryStage(task) {
	case store.Running:
		return "development"
	case store.Reviewing:
		return "review"
	case store.Merging:
		return "merge"
	}
	return "execution"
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
