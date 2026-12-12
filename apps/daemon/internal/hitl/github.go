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
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// ProtectedPathsApprovalPrefix identifies the daemon-generated first line of a
// ready_to_merge prompt. Feishu bridge recognizes the same wire prefix.
const ProtectedPathsApprovalPrefix = "保护路径审批 · "

const (
	commentRef   = store.AttentionCommentRef
	markerPrefix = "<!-- clickvibe:attention "
)

var githubRepoSlug = regexp.MustCompile(`^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*/[a-zA-Z0-9_.-]+$`)

// GHClient is the GitHub issue comment surface used by the poller.
type GHClient interface {
	Comments(context.Context, config.Repo, int) ([]codehost.Comment, error)
	PostComment(context.Context, config.Repo, int, string) (codehost.Comment, error)
	Actor(context.Context, config.Repo) (string, error)
}

// Poller drives the issue comment channel when enabled or previously notified.
type Poller struct {
	Store         *store.Store
	GitHub        GHClient
	Publisher     *audit.Publisher
	Resolve       func(context.Context, string) (config.Repo, error)
	BeforeResolve func(context.Context, *store.Tx, string) error
	// LockHotSettings optionally acquires the service-owned guard that
	// excludes hot settings reloads. While set, the settlement phase holds
	// it across the fresh repository authorization and the acceptance
	// transactions, so a concurrent authorized_responders snapshot swap
	// cannot slip between the two. The guard is owned by the service
	// layer, is never held across remote I/O, and a nil field keeps the
	// unlocked legacy settlement.
	LockHotSettings func() func()
}

func (p *Poller) Name() string { return ChannelGitHubComment }

func (p *Poller) Tick(ctx context.Context) error {
	// The response settlement and the informational wait-notice publication
	// are independent passes on the same observe loop: a failure in the
	// feedback poll never suppresses the notice pass, and both errors are
	// joined. Neither error is ever applied to a task: notification and
	// settlement failures cannot impede the daemon's automatic recovery.
	pollErr := settleResponses(ctx, p.Store, p, p.BeforeResolve)
	return errors.Join(pollErr, p.publishWaitNotices(ctx))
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
	active, err := p.Store.GitHubActiveFeedbackTasks(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, task := range active {
		response, err := p.pollActiveTask(ctx, task)
		if err != nil {
			errs = append(errs, p.feedbackError("GitHub active task feedback", err))
		} else if response != nil {
			responses = append(responses, *response)
		}
	}
	return responses, errors.Join(errs...)
}

// Poll only the task's source Issue. A command requiring an Attention
// still follows the Attention path, including its trusted marker and revision.
func (p *Poller) pollActiveTask(ctx context.Context, task store.Task) (*HumanResponse, error) {
	if p.GitHub == nil {
		return nil, nil
	}
	repo, err := p.Resolve(ctx, task.Repo)
	if err != nil || !repo.Enabled || !repo.GitHubCommentFeedback || !strings.EqualFold(repo.Repo, task.Repo) {
		return nil, err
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
	sort.Slice(comments, func(i, j int) bool { return earlierComment(comments[i], comments[j]) })
	receipts, err := p.commentReceipts(ctx, task, repo, bot, comments)
	if err != nil {
		return nil, err
	}
	candidates := feedbackCandidates(task, receipts, comments)
	if response := activeTaskResponse(task, bot, repo, candidates); response != nil {
		// Authorization is re-derived from the current settings during the
		// settlement phase; the comment list itself stays the polled one.
		response.reauth = &pendingReauth{
			repo: task.Repo, gated: true, comments: candidates,
			selectResponse: func(fresh config.Repo, comments []github.Comment) *HumanResponse {
				return activeTaskResponse(task, bot, fresh, comments)
			},
		}
		return response, nil
	}
	return nil, nil
}

func (p *Poller) pollAttention(ctx context.Context, attention store.Attention) (*HumanResponse, error) {
	if attention.Kind == store.AttentionReviewTakeover {
		return nil, nil
	}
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
			// The disabled fallback publishes through the same shared
			// persisted-attention entry point the daemon-wide fail path uses.
			return nil, p.Publisher.EnqueueReconcile(ctx, task, attention.Revision)
		}
		return nil, nil
	}
	if p.GitHub == nil {
		return nil, nil
	}
	bot, err := p.GitHub.Actor(ctx, repo)
	if err != nil {
		return nil, p.pollError(ctx, attention, "resolve GitHub comment actor", err)
	}
	if bot == "" {
		return nil, errors.New("GitHub comment actor is not known")
	}
	comments, err := p.GitHub.Comments(ctx, repo, task.IssueNumber)
	if err != nil {
		return nil, p.pollError(ctx, attention, "read GitHub issue comments", err)
	}
	marker := attentionMarker(attention)
	sort.Slice(comments, func(i, j int) bool { return earlierComment(comments[i], comments[j]) })
	if i := attentionPromptIndex(attention, bot, marker, comments); i >= 0 {
		id := strconv.FormatInt(comments[i].ID, 10)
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
		receipts, err := p.commentReceipts(ctx, task, repo, bot, comments)
		if err != nil {
			return nil, p.feedbackError("recover GitHub attention comment receipts", err)
		}
		var candidates []github.Comment
		for _, comment := range comments[i+1:] {
			if _, seen := receipts[comment.ID]; !seen {
				candidates = append(candidates, comment)
			}
		}
		if response := firstResponse(attention, repo, bot, marker, candidates, task.PendingEffect); response != nil {
			// A reply is accepted only under the current settings: the
			// settlement phase re-derives the authorization before any
			// receipt or apply transaction.
			response.reauth = &pendingReauth{
				repo: task.Repo, comments: candidates,
				selectResponse: func(fresh config.Repo, comments []github.Comment) *HumanResponse {
					return firstResponse(attention, fresh, bot, marker, comments, task.PendingEffect)
				},
			}
			return response, nil
		}
		return nil, nil
	}
	if !shouldNotify || existingRef != "" {
		return nil, nil
	}
	return nil, p.ask(ctx, attention, repo, task)
}

// pendingReauth carries the polled candidate comments and their binding
// context so the settlement phase can re-derive the first response accepted
// under the current authorized_responders without any new remote read.
type pendingReauth struct {
	repo string
	// gated mirrors the active-task poll gate: when set, a repository that
	// became disabled, closed comment feedback, or was renamed before
	// settlement drops the response exactly as the poll would.
	gated bool
	// comments lists the polled candidates in poll order after the
	// snapshot-independent filters (receipts, comment identity, task
	// creation cutoff, reserved markers). Authorization is the only
	// snapshot-dependent predicate and is re-applied at settlement.
	comments []github.Comment
	// selectResponse maps the first response accepted under the given
	// repository snapshot, or nil when nothing is currently eligible.
	selectResponse func(repo config.Repo, comments []github.Comment) *HumanResponse
}

// lockHotSettings returns the service-owned hot settings guard, or nil
// when the poller settles without one.
func (p *Poller) lockHotSettings() func() {
	if p.LockHotSettings == nil {
		return nil
	}
	return p.LockHotSettings()
}

// reauthorize re-resolves the current repository settings and re-derives
// the response to accept. It runs in the settlement phase — after every
// remote read, before the acceptance transaction, and never inside one —
// so a reload during the Actor or Comments reads or between polling and
// settlement cannot accept an operation under a stale responders list.
// A removed author is skipped without consuming the comment: no receipt
// is written, and a later still-eligible comment settles in the same pass.
func (p *Poller) reauthorize(ctx context.Context, response HumanResponse) (HumanResponse, bool, error) {
	reauth := response.reauth
	if reauth == nil {
		return response, true, nil
	}
	repo, err := p.Resolve(ctx, reauth.repo)
	if err != nil {
		return HumanResponse{}, false, p.feedbackError("re-check repository authorization", err)
	}
	if reauth.gated && (!repo.Enabled || !repo.GitHubCommentFeedback || !strings.EqualFold(repo.Repo, reauth.repo)) {
		return HumanResponse{}, false, nil
	}
	fresh := reauth.selectResponse(repo, reauth.comments)
	if fresh == nil {
		return HumanResponse{}, false, nil
	}
	return *fresh, true, nil
}

// feedbackCandidates filters polled comments by the snapshot-independent
// predicates: not consumed yet, a real GitHub comment, created after the
// task, and free of reserved attention or audit markers.
func feedbackCandidates(task store.Task, receipts map[int64]struct{}, comments []github.Comment) []github.Comment {
	var candidates []github.Comment
	for _, comment := range comments {
		if _, seen := receipts[comment.ID]; seen || comment.ID <= 0 || !comment.CreatedAt.After(task.CreatedAt) ||
			embedsFeedbackMarker(comment.Body) {
			continue
		}
		candidates = append(candidates, comment)
	}
	return candidates
}

// embedsFeedbackMarker reports whether the body carries a reserved anchor
// anywhere, so it is never treated as source-Issue reply prose.
func embedsFeedbackMarker(body string) bool {
	text := strings.TrimSpace(body)
	return strings.Contains(text, markerPrefix) || strings.Contains(text, audit.MarkerPrefix) ||
		strings.Contains(text, waitNoticeMarkerPrefix)
}

// activeTaskResponse maps the first currently authorized source-Issue
// control comment into a response under the given repository snapshot.
func activeTaskResponse(task store.Task, bot string, repo config.Repo, candidates []github.Comment) *HumanResponse {
	for _, comment := range candidates {
		if !authorized(comment.Author, bot, repo.AuthorizedResponders) {
			continue
		}
		text := strings.TrimSpace(comment.Body)
		action := "reply"
		switch {
		case text == "/cancel":
			if task.State != store.Running || task.PendingEffect != "" {
				continue
			}
			action = reconcile.Cancel
		case strings.HasPrefix(text, "/steer "):
			text = strings.TrimSpace(strings.TrimPrefix(text, "/steer "))
		case strings.HasPrefix(text, "/reply "):
			text = strings.TrimSpace(strings.TrimPrefix(text, "/reply "))
		case strings.HasPrefix(text, "/"):
			continue
		}
		if text != "" {
			return &HumanResponse{TaskID: task.ID, Action: action, Text: text, commentID: comment.ID}
		}
	}
	return nil
}

// commentReceipts recovers one consumed comment per legacy resolution before
// offering any new response. Reusing attention receipts makes the inferred ID
// stable across polls and restarts, including when another copy of the text is
// visible later. All comments are already sorted in the original poll order.
func (p *Poller) commentReceipts(ctx context.Context, task store.Task, repo config.Repo, bot string, comments []codehost.Comment) (map[int64]struct{}, error) {
	var receipts map[int64]struct{}
	err := p.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		receipts, err = tx.GitHubTaskCommentReceipts(task.ID)
		if err != nil {
			return err
		}
		legacy, err := tx.LegacyGitHubCommentAttentions(task.ID, ChannelGitHubComment)
		if err != nil {
			return err
		}
		for _, attention := range legacy {
			marker := attentionMarker(attention)
			for _, comment := range legacyReplyWindow(attention, task.CreatedAt, bot, marker, comments) {
				if comment.CreatedAt.After(*attention.ResolvedAt) {
					break
				}
				if _, seen := receipts[comment.ID]; seen || comment.ID <= 0 ||
					!authorized(comment.Author, bot, repo.AuthorizedResponders) ||
					attentionCommentText(comment.Body, marker) != attention.Response {
					continue
				}
				if _, err := tx.RecordAttentionComment(attention.ID, comment.ID); err != nil {
					return err
				}
				receipts[comment.ID] = struct{}{}
				break
			}
		}
		return nil
	})
	return receipts, err
}

// legacyReplyWindow uses the same trusted prompt boundary as the v14 poller.
// If the row has no bound prompt, the task creation cutoff is the fallback.
func legacyReplyWindow(attention store.Attention, taskCreatedAt time.Time, bot, marker string, comments []codehost.Comment) []codehost.Comment {
	if i := attentionPromptIndex(attention, bot, marker, comments); i >= 0 {
		return comments[i+1:]
	}
	ref := attention.ExternalRefs[commentRef]
	if ref != "" && ref != store.AttentionRefAttempted {
		// The original prompt may have been deleted or edited. Its ordering
		// boundary cannot be reconstructed safely from text alone.
		return nil
	}
	start := sort.Search(len(comments), func(i int) bool { return comments[i].CreatedAt.After(taskCreatedAt) })
	return comments[start:]
}

func attentionPromptIndex(attention store.Attention, bot, marker string, comments []codehost.Comment) int {
	ref := attention.ExternalRefs[commentRef]
	bound := ref != "" && ref != store.AttentionRefAttempted
	var auditMarker string
	if attention.Kind == KindReconcileRequired {
		auditMarker = audit.ReconcileMarkerLine(attention.TaskID, attention.Revision)
	}
	for i, comment := range comments {
		if comment.ID > 0 && strings.EqualFold(comment.Author, bot) &&
			(!bound || ref == strconv.FormatInt(comment.ID, 10)) &&
			(hasMarkerLine(comment.Body, marker) || (auditMarker != "" && hasMarkerLine(comment.Body, auditMarker))) {
			return i
		}
	}
	return -1
}

func attentionMarker(attention store.Attention) string {
	return fmt.Sprintf("%sid=%d rev=%d kind=%s -->", markerPrefix, attention.ID, attention.Revision, attention.Kind)
}

// maxGitHubCommentBytes keeps a posted comment safely under GitHub's hard
// comment size limit.
const maxGitHubCommentBytes = 60_000

const protectedApprovalPrompt = "审查已通过，请确认是否合并。"

var githubPathEscapes = strings.NewReplacer("<", `\u003c`, ">", `\u003e`)

// renderProtectedPathsApproval reserves the footer and retrieval notice
// before adding full literal paths. GitHub renders indented lines as code.
func renderProtectedPathsApproval(paths []string, attention store.Attention, task store.Task, budget int) string {
	retrieval := fmt.Sprintf("完整列表可使用已有的 Control API 凭据查询 `GET /api/v1/tasks/%s/approval-paths/%d`。",
		task.ID, attention.Revision)
	summary := func(shown int) string {
		text := fmt.Sprintf("\n共 %d 条命中路径。\n", len(paths))
		if omitted := len(paths) - shown; omitted > 0 {
			text += fmt.Sprintf("评论省略 %d 条。%s\n", omitted, retrieval)
		}
		return text + "\n" + protectedApprovalPrompt
	}

	var body strings.Builder
	fmt.Fprintf(&body, "%s命中受保护路径\n\n", ProtectedPathsApprovalPrefix)
	remaining := budget - body.Len() - len(summary(0))
	shown := 0
	for _, path := range paths {
		line := "    " + githubPathEscapes.Replace(strconv.QuoteToGraphic(github.RedactDiagnostic(path))) + "\n"
		if len(line) > remaining {
			break
		}
		body.WriteString(line)
		remaining -= len(line)
		shown++
	}
	body.WriteString(summary(shown))
	return body.String()
}

func renderLegacyProtectedApproval(line string) string {
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return '�'
		}
		return r
	}, github.RedactDiagnostic(line))
	if runes := []rune(line); len(runes) > 540 {
		line = string(runes[:539]) + "…"
	}
	body := "    " + line + "\n\n" + protectedApprovalPrompt
	if strings.HasPrefix(line, ProtectedPathsApprovalPrefix+"命中受保护路径") {
		body += "\n\n历史审批的路径列表可能不完整。"
	}
	return body
}

func (p *Poller) Notify(ctx context.Context, attention store.Attention, task store.Task) error {
	if attention.Kind == store.AttentionReviewTakeover {
		return nil
	}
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
	if attention.Kind == store.AttentionReviewTakeover {
		return nil
	}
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
	switch attention.Kind {
	case KindNeedsInput:
		instructions = "Reply here with your answer."
	case KindReadyToMerge:
		instructions = "Reply with `/approve` or `/merge` to approve, or leave feedback here to request changes."
		if paths := attention.ProtectedPaths(); len(paths) > 0 {
			footer := "\n\n" + link + "\n\n" + instructions + "\n\n" + attentionMarker(attention)
			body = renderProtectedPathsApproval(paths, attention, task, maxGitHubCommentBytes-len(footer))
		} else if line, _, _ := strings.Cut(body, "\n"); strings.HasPrefix(line, ProtectedPathsApprovalPrefix) {
			body = renderLegacyProtectedApproval(line)
		}
	case KindReconcileRequired:
		// The prompt body renders through the single centralized evidence
		// reader — the reserved versioned ref for fresh pauses, the
		// metadata-only legacy fallback otherwise; prose trust is never
		// inferred from the prompt or its labels.
		phase, cause := audit.AttentionReconcileEvidence(task, attention)
		body = strings.TrimRight(audit.RenderReconcile(phase, cause), "\n")
		link = reconcilePRLink(task, repo)
		instructions = reconcileInstructions(task)
	}
	if link != "" {
		body += "\n\n" + link
	}
	body += "\n\n" + instructions + "\n\n" + attentionMarker(attention)
	comment, err := p.GitHub.PostComment(ctx, repo, task.IssueNumber, body)
	if err != nil {
		// The attempt is durable even if GitHub accepted the comment before
		// the failure. A later poll may bind its marker to resume parsing.
		if attention.Kind == KindReconcileRequired {
			return safeReconcileError("post reconciliation comment", err)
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

func (p *Poller) pollError(ctx context.Context, attention store.Attention, operation string, err error) error {
	if attention.Kind != KindReconcileRequired {
		return err
	}
	return p.feedbackError(operation, err)
}

func (p *Poller) feedbackError(operation string, err error) error {
	return safeReconcileError(operation, err)
}

func safeReconcileError(operation string, err error) error {
	safe := reconcileDiagnosticError{diagnostic: operation + ": " + (audit.Privacy{}).Diagnostic(err).String()}
	switch {
	case errors.Is(err, context.Canceled):
		safe.contextErr = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		safe.contextErr = context.DeadlineExceeded
	}
	return safe
}

func firstResponse(attention store.Attention, repo config.Repo, bot, marker string, comments []codehost.Comment, pendingEffect string) *HumanResponse {
	for _, comment := range comments {
		if !authorized(comment.Author, bot, repo.AuthorizedResponders) {
			continue
		}
		text := attentionCommentText(comment.Body, marker)
		if text == "" {
			continue
		}
		action := commandFor(attention.Kind, text, pendingEffect)
		if action == "reply" && strings.HasPrefix(text, "/reply ") {
			text = strings.TrimSpace(strings.TrimPrefix(text, "/reply "))
		}
		if action != "" && text != "" {
			return &HumanResponse{TaskID: attention.TaskID, AttentionID: attention.ID,
				Revision: attention.Revision, Action: action, Text: text, commentID: comment.ID}
		}
	}
	return nil
}

// attentionCommentText normalizes a comment body into reply prose: the
// exact live attention marker is a quoted anchor that strips for reconcile
// and ordinary replies alike, and the reply prose is then judged normally.
// Any other reserved suffix — a foreign attention anchor, an audit marker
// or a wait-notice anchor — is never reply prose, and neither is empty
// prose nor a body embedding a reserved anchor. An empty result means the
// comment is rejected.
func attentionCommentText(body, marker string) string {
	text := strings.TrimSpace(body)
	start := strings.LastIndex(text, "\n") + 1
	line := strings.TrimSpace(text[start:])
	if line == marker {
		text = strings.TrimSpace(text[:start])
	} else if strings.HasSuffix(line, " -->") &&
		(strings.HasPrefix(line, markerPrefix) || strings.HasPrefix(line, audit.MarkerPrefix) ||
			strings.HasPrefix(line, waitNoticeMarkerPrefix)) {
		return ""
	}
	if text == "" || strings.Contains(text, markerPrefix) || strings.Contains(text, waitNoticeMarkerPrefix) {
		return ""
	}
	return text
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
	case (kind == KindNeedsInput || kind == KindReadyToMerge) && strings.HasPrefix(text, "/reply "):
		return "reply"
	case text == reconcile.RetryMergeCommand && kind != KindReconcileRequired:
		return ""
	case kind == KindNeedsInput:
		return "reply"
	case kind == KindReadyToMerge && (text == "/approve" || text == "/merge"):
		return "approve_merge"
	case kind == KindReadyToMerge && strings.TrimSpace(text) != "":
		return "reply"
	case kind == KindReconcileRequired:
		if action, _, ok := reconcile.Parse(pendingEffect).Interpret(text); ok {
			return action
		}
	}
	return ""
}

// reconcileInstructions renders the actions available for the durable operation.
func reconcileInstructions(task store.Task) string {
	stage := reconcileStageLabel(task)
	effect := reconcile.Parse(task.PendingEffect)
	switch {
	case effect.Allows(reconcile.ResolveUnmerged):
		return "Once prior runs are reconciled, reply with `/resume` to read back the recorded merge result in the paused " + stage + " stage. " +
			"After verifying the merge did not land and the matching PR is still open, reply with `" + reconcile.RetryMergeCommand + "` to retry the merge. You can also reply with `/cancel`."
	case effect.Kind == reconcile.UpdateGitHubMetadata:
		return "Reply with `/resume` to check the recorded GitHub update. If the update is confirmed absent and the same authorized edit should continue, reply with `/resume --confirm`. You can also reply with `/cancel`."
	case effect.Kind == reconcile.Push || effect.Kind == reconcile.CreatePR || effect.Kind == reconcile.UpdatePRBody:
		return "Once prior runs are reconciled, reply with `/resume` to check the recorded result in the paused " + stage + " stage and continue delivery when the checks pass. You can also reply with `/cancel`."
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

func earlierComment(a, b codehost.Comment) bool {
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
