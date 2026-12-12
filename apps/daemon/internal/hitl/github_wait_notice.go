package hitl

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// GitHub wait-notice publication (issue #455). A repo with
// github_comment_feedback enabled receives one informational comment per
// qualifying external-wait episode on the task's source Issue, after the
// episode's once-per-episode notice has fired. The comment carries the
// issue, the elapsed wait, the attempts, the scheduled next attempt (an
// in-progress attempt has none to schedule) and the statement that no
// action is needed; it invites no reply and names no commands. Automatic
// recovery stays silent: the delivery state rides the wait episode, so a
// recovered wait drops any delivery that has not happened, and a parked
// wait never produces a "paused for reconciliation" comment (a park
// creates no attention and enqueues no reconcile milestone).
//
// Delivery identity is the wait-notice marker line below, rendered from the
// task id and the episode's first-failure instant. The state machine is the
// episode's own bookkeeping (store.WaitEpisode.NoticeGithub), with the
// remote write budget bounded at one initial POST plus one replay:
//
//   - the initial write is claimed durably ("" -> attempted) before any
//     POST, and the claim returns the in-transaction snapshot the body
//     renders from — a claim miss (episode ended, moved, or already
//     claimed) or a claim read failure suppresses the write; there is no
//     fallback to a stale poll snapshot;
//   - an unknown initial outcome reconciles through the complete comment
//     read-back: a marker match settles without any duplicate POST;
//   - proven absence authorizes exactly one replay, claimed separately and
//     atomically (attempted -> replaying) after the live repository and
//     episode gates are re-checked past the slow read — the claim fences
//     overlapping reconciliation passes, and only the claiming pass ever
//     POSTs the replay;
//   - the replay's own unknown outcome is also reconciled by read-back:
//     found settles, and a conclusive absence parks the delivery
//     (replaying -> parked) without issuing further POSTs; inconclusive
//     reads keep the pure-read-only pause;
//   - only a positively identified deterministic refusal (complete typed
//     CLI evidence, gitexec.FailureClassOf) bypasses reconciliation; every
//     unclassified or waitable failure stays on the read-back path.
//
// A notification failure never touches the task's execution: this pass runs
// on the observe loop beside the response settlement, its errors are joined
// and reported, never propagated into any recovery path.

// waitNoticeMarkerPrefix opens the reserved marker line that anchors one
// episode's informational comment. Like the attention and audit markers it
// is reserved vocabulary: any comment embedding it is never reply prose,
// and the exact line grounds the read-back that deduplicates delivery.
const waitNoticeMarkerPrefix = "<!-- clickvibe:wait-notice "

// waitNoticeTaskIDPattern is the audit milestone's task-id bound applied
// defensively: the marker line must stay single-line and bounded even for
// an identity the store did not validate.
var waitNoticeTaskIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)

// waitNoticeMarker returns the exact standalone marker line identifying one
// episode's GitHub notice: the first-failure instant makes the identity
// stable across restarts and unique per episode, so a copied or edited
// comment can still be recognized while a new episode on the same issue
// always carries a different marker.
func waitNoticeMarker(task store.Task) string {
	if !waitNoticeTaskIDPattern.MatchString(task.ID) || task.WaitEpisode == nil ||
		task.WaitEpisode.FirstFailedAt.IsZero() {
		return ""
	}
	return fmt.Sprintf("%stask=%s failed=%d -->",
		waitNoticeMarkerPrefix, task.ID, task.WaitEpisode.FirstFailedAt.UnixNano())
}

// commentHasWaitNoticeMarker reports whether the body carries the exact
// marker as one standalone line, wherever it sits — the same whole-line
// evidence rule the audit read-back uses, so an edited or quoted comment
// can never turn proven absence into a duplicate POST.
func commentHasWaitNoticeMarker(body, marker string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// publishWaitNotices publishes one informational GitHub comment per
// qualifying episode. The pass is bounded by the store's episode selection;
// per-task failures are joined so one broken task cannot suppress the
// others.
func (p *Poller) publishWaitNotices(ctx context.Context) error {
	if p.GitHub == nil {
		return nil
	}
	tasks, err := p.Store.GitHubWaitNoticeDue(ctx)
	if err != nil {
		return p.feedbackError("list GitHub wait notices", err)
	}
	var errs []error
	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		if err := p.publishWaitNotice(ctx, task); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// publishWaitNotice delivers one task's episode notice. The repository gate
// is re-resolved on every pass: a disabled repository, a closed comment
// channel or a renamed slug keeps the delivery pending without any remote
// write, and re-enabling the channel mid-episode lets the pending notice
// publish once.
func (p *Poller) publishWaitNotice(ctx context.Context, task store.Task) error {
	if task.IssueNumber <= 0 || task.WaitEpisode == nil {
		return nil
	}
	repo, err := p.Resolve(ctx, task.Repo)
	if err != nil {
		return p.feedbackError("resolve repository for GitHub wait notice", err)
	}
	if !repo.Enabled || !repo.GitHubCommentFeedback || !strings.EqualFold(repo.Repo, task.Repo) {
		return nil
	}
	marker := waitNoticeMarker(task)
	if marker == "" {
		return nil
	}
	switch task.WaitEpisode.NoticeGithub {
	case store.WaitNoticeGithubReplaying:
		return p.reconcileWaitNoticeReplay(ctx, task, repo, marker)
	case store.WaitNoticeGithubAttempted:
		return p.reconcileWaitNotice(ctx, task, repo, marker)
	default:
		return p.attemptWaitNotice(ctx, task, repo, marker)
	}
}

// attemptWaitNotice claims the episode's unknown-outcome state durably and
// then POSTs once. The claim re-reads the episode inside the transaction and
// returns that in-transaction snapshot: a claim miss — the episode ended,
// moved to another episode, or another pass holds the claim — suppresses the
// write, and a claim read failure surfaces as a named redacted diagnostic.
// No poll snapshot is ever published past the claim.
func (p *Poller) attemptWaitNotice(ctx context.Context, task store.Task, repo config.Repo, marker string) error {
	firstFailedAt := task.WaitEpisode.FirstFailedAt
	current, claimed, err := p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
		"", store.WaitNoticeGithubAttempted)
	if err != nil {
		return p.feedbackError("claim GitHub wait notice delivery", err)
	}
	if !claimed {
		return nil
	}
	return p.postWaitNotice(ctx, current, repo, marker, firstFailedAt, store.WaitNoticeGithubAttempted)
}

// reconcileWaitNotice settles an unknown-outcome initial write. The complete
// comment listing is the conclusive read: a marker match settles without any
// POST — whether the daemon's own attempt landed or the exact notice was
// mirrored, the information is delivered and must never be duplicated — and
// proven absence over the complete read authorizes exactly one replay. The
// replay is claimed only after the live gates are re-checked past the slow
// read: the repository enable/feedback/identity gate is re-resolved, the
// episode identity is re-read fresh, and both suppress the write without
// spending the replay claim. The atomic claim (attempted -> replaying)
// fences overlapping reconciliation passes; the claiming pass performs the
// only replay POST and later passes reconcile by read-back alone.
func (p *Poller) reconcileWaitNotice(ctx context.Context, task store.Task, repo config.Repo, marker string) error {
	firstFailedAt := task.WaitEpisode.FirstFailedAt
	comments, err := p.GitHub.Comments(ctx, repo, task.IssueNumber)
	if err != nil {
		return p.feedbackError("read back GitHub wait notice", err)
	}
	for _, comment := range comments {
		if commentHasWaitNoticeMarker(comment.Body, marker) {
			if _, _, err := p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
				store.WaitNoticeGithubAttempted, strconv.FormatInt(comment.ID, 10)); err != nil {
				return p.feedbackError("settle GitHub wait notice", err)
			}
			return nil
		}
	}
	// Absence is proven over the complete read. The replay still answers the
	// live gates before any write: the repository gate is re-resolved — a
	// channel disabled or renamed during the lookup suppresses the replay
	// without spending its claim — and the episode is re-read fresh, so a
	// recovery or an episode change confirmed between the read-back and the
	// write drops the stale notice.
	fresh, err := p.Resolve(ctx, task.Repo)
	if err != nil {
		return p.feedbackError("re-resolve repository before GitHub wait notice replay", err)
	}
	if !fresh.Enabled || !fresh.GitHubCommentFeedback || !strings.EqualFold(fresh.Repo, task.Repo) {
		return nil
	}
	current, err := p.Store.Task(ctx, task.ID)
	if err != nil {
		return p.feedbackError("re-read task before GitHub wait notice replay", err)
	}
	if current.WaitEpisode == nil || current.WaitEpisode.NoticeGithub != store.WaitNoticeGithubAttempted ||
		!current.WaitEpisode.FirstFailedAt.Equal(firstFailedAt) {
		return nil
	}
	claimed, ok, err := p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
		store.WaitNoticeGithubAttempted, store.WaitNoticeGithubReplaying)
	if err != nil {
		return p.feedbackError("claim GitHub wait notice replay", err)
	}
	if !ok {
		// Another pass holds the replay claim, or the episode moved on: the
		// fence held, so this pass must not write.
		return nil
	}
	return p.postWaitNotice(ctx, claimed, fresh, marker, firstFailedAt, store.WaitNoticeGithubReplaying)
}

// reconcileWaitNoticeReplay reconciles a claimed replay by read-back alone:
// this state never issues a POST. A marker match settles the delivery; a
// conclusive absence means the replay did not deliver and its write budget
// is spent, so the delivery parks without issuing further POSTs; an
// inconclusive read keeps the pure-read-only pause for the next pass.
func (p *Poller) reconcileWaitNoticeReplay(ctx context.Context, task store.Task, repo config.Repo, marker string) error {
	firstFailedAt := task.WaitEpisode.FirstFailedAt
	comments, err := p.GitHub.Comments(ctx, repo, task.IssueNumber)
	if err != nil {
		return p.feedbackError("read back GitHub wait notice replay", err)
	}
	for _, comment := range comments {
		if commentHasWaitNoticeMarker(comment.Body, marker) {
			if _, _, err := p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
				store.WaitNoticeGithubReplaying, strconv.FormatInt(comment.ID, 10)); err != nil {
				return p.feedbackError("settle GitHub wait notice replay", err)
			}
			return nil
		}
	}
	if _, _, err := p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
		store.WaitNoticeGithubReplaying, store.WaitNoticeGithubParked); err != nil {
		return p.feedbackError("park GitHub wait notice replay", err)
	}
	return nil
}

// postWaitNotice performs the single POST of the current write stage and
// records its outcome. Only a positively identified deterministic refusal
// — complete typed CLI evidence — bypasses reconciliation and closes the
// delivery; every unknown, waitable or unclassified outcome leaves the
// from-state so the next pass reconciles through the marker read-back, and
// the replaying state never writes again regardless of its outcome. The
// return value never reaches a recovery path: a notification error is
// reported and the daemon's automatic recovery proceeds regardless.
func (p *Poller) postWaitNotice(ctx context.Context, task store.Task, repo config.Repo,
	marker string, firstFailedAt time.Time, fromState string) error {
	comment, err := p.GitHub.PostComment(ctx, repo, task.IssueNumber,
		renderWaitNotice(task, marker, time.Now().UTC()))
	if err != nil {
		if class, ok := gitexec.FailureClassOf(err); ok && class == gitexec.FailureDeterministic {
			if _, _, refuseErr := p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
				fromState, store.WaitNoticeGithubRefused); refuseErr != nil {
				return errors.Join(p.feedbackError("post GitHub wait notice", err), refuseErr)
			}
			// Positively refused — or the episode moved on and there is
			// nothing left to refuse. Either way the delivery is finished;
			// the post failure is reported once and the selection drops the
			// episode.
			return p.feedbackError("post GitHub wait notice", err)
		}
		// Unknown, waitable or unclassified outcome: the attempt is durable
		// even if GitHub accepted the comment before the failure, and the
		// from-state keeps the read-back reconciliation — for the replaying
		// state that reconciliation is read-back only, never another POST.
		return p.feedbackError("post GitHub wait notice", err)
	}
	if comment.ID <= 0 {
		// An ambiguous success is never trusted: the marker read-back
		// settles it on the next pass exactly like any unknown outcome.
		return errors.New("GitHub did not return a comment ID after posting the wait notice")
	}
	_, _, err = p.Store.StampWaitNoticeGithub(ctx, task.ID, firstFailedAt,
		fromState, strconv.FormatInt(comment.ID, 10))
	return err
}

// renderWaitNotice renders the informational comment: issue, phase, the
// redacted cause the episode already persists, elapsed wait, attempts, and
// the next attempt instant — or the explicit statement that an attempt is
// currently in progress and nothing is scheduled. Every field is bounded by
// construction — the store folds the cause into one line under its shared
// bound and the rest is fixed vocabulary and numbers — so the rendered body
// stays far below the GitHub comment limit without any truncation that
// could damage the reserved marker line. The notice closes with the
// no-action statement, names no commands and invites no reply, and ends
// with the marker that grounds the delivery dedupe.
func renderWaitNotice(task store.Task, marker string, now time.Time) string {
	episode := task.WaitEpisode
	var body strings.Builder
	body.WriteString("🤖 ClickVibe — external wait in progress\n\n")
	fmt.Fprintf(&body, "Issue: #%d\n", task.IssueNumber)
	if label := waitPhaseLabel(episode.Phase); label != "" {
		fmt.Fprintf(&body, "Phase: %s\n", label)
	}
	if episode.Reason != "" {
		fmt.Fprintf(&body, "Cause: %s\n", episode.Reason)
	}
	elapsed := now.Sub(episode.FirstFailedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	fmt.Fprintf(&body, "Waiting since: %s (elapsed %s)\n",
		episode.FirstFailedAt.UTC().Format(waitNoticeTimeLayout), formatWaitNoticeDuration(elapsed))
	fmt.Fprintf(&body, "Attempts: %d\n", episode.Attempts)
	if task.ExternalWait != nil && !task.ExternalWait.NextAttemptAt.IsZero() {
		fmt.Fprintf(&body, "Next attempt: %s\n",
			task.ExternalWait.NextAttemptAt.UTC().Format(waitNoticeTimeLayout))
	} else {
		body.WriteString("Next attempt: none scheduled — an attempt is currently in progress\n")
	}
	body.WriteString("\nThis is an automated progress notice. No action is needed — execution resumes automatically once the external failure clears.\n")
	if marker != "" {
		body.WriteString("\n" + marker + "\n")
	}
	return body.String()
}

// waitNoticeTimeLayout keeps every instant on one UTC line, readable
// without a locale.
const waitNoticeTimeLayout = "2006-01-02 15:04 UTC"

// formatWaitNoticeDuration renders the elapsed wait as whole days, hours
// and minutes.
func formatWaitNoticeDuration(d time.Duration) string {
	d = d.Round(time.Minute)
	days := int(d / (24 * time.Hour))
	hours := int(d/(time.Hour)) % 24
	minutes := int(d/time.Minute) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

// waitPhaseLabel names the parked phase with the same English labels the
// pause comments render.
func waitPhaseLabel(phase string) string {
	switch phase {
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
