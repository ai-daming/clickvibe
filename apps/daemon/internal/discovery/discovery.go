package discovery

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// OverlapWindow is the clock-skew protection window applied to the discovery
// cursor on every scan (spec §4.1).
const OverlapWindow = 10 * time.Minute

// Issue is the normalized issue (or PR marker) returned by a Source.
type Issue = issue.Issue

// Source abstracts GitHub access so it can be mocked in tests.
// The config.Repo value is the identity for all GitHub calls; the adapter
// behind the interface routes credentials / policy by that identity.
type Source interface {
	ListIssues(ctx context.Context, repo config.Repo, createdSince time.Time) ([]Issue, error)
	GetIssue(ctx context.Context, repo config.Repo, issueKey string) (Issue, error)
	// GetIssueWithDependencies includes native dependencies for open issues.
	GetIssueWithDependencies(ctx context.Context, repo config.Repo, issueKey string) (Issue, error)
}

// Repository is the persistence side of discovery.
type Repository interface {
	// GetOrStartCursor returns the per-repo discovery cursor, initializing it
	// (started_at = now, cursor = now) on first sight of the repo.
	GetOrStartCursor(ctx context.Context, repo string, now time.Time) (store.Cursor, error)
	// GetDeferred returns the currently persisted deferred (opted-out) issue
	// keys for a repo.
	GetDeferred(ctx context.Context, repo string) ([]string, error)
	// CommitDiscovery transactionally upserts the admitted tasks
	// idempotently (existing tasks keep their state), stores the complete
	// current set of deferred issue keys and advances the cursor.
	CommitDiscovery(ctx context.Context, repo string, cursor time.Time, tasks []store.Task, deferred []string) error
	// WaitingTasks returns tasks currently in waiting_deps for a repo.
	WaitingTasks(ctx context.Context, repo string) ([]store.Task, error)
	// IsTaskMerged checks the local task record for a canonical dependency key.
	IsTaskMerged(ctx context.Context, issueKey string) (bool, error)
	// Unblock promotes a single waiting_deps task (by task ID) to queued. It
	// reports whether the task was promoted.
	Unblock(ctx context.Context, id string) (bool, error)
}

// Scanner performs one discovery pass for one repo.
type Scanner struct {
	Source Source
	Store  Repository
	Now    func() time.Time
}

// State literals used for tasks produced by discovery.
const (
	StateWaitingDeps = store.WaitingDeps
	StateQueued      = store.Queued
)

var (
	depLineRe = regexp.MustCompile(`(?im)^[ \t]*(?:[-*][ \t]+)?depends-on:[ \t]*([^\r\n]*)\r?$`)
	// depRefRe matches "#N" (same repo) or "owner/repo#N" (cross repo). The
	// number part is validated with strconv (positive) rather than arithmetic.
	depRefRe     = regexp.MustCompile(`^(?:([A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*))?#([0-9]+)$`)
	depRefsSplit = regexp.MustCompile(`[,\s]+`)
)

// issueKey normalizes an issue identity to "owner/repo#number". The repo part
// is lower-cased for case-insensitive dedup (spec §3.1 ①).
func issueKey(repo string, number int) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(repo), number)
}

// splitKey decomposes a canonical issue key into its repo and number parts.
func splitKey(key string) (string, int, bool) {
	idx := strings.LastIndexByte(key, '#')
	if idx < 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(key[idx+1:])
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return key[:idx], n, true
}

// normalizeRef converts a raw Depends-on reference ("#12" or "owner/repo#12")
// into a normalized issue key relative to the given repo.
func normalizeRef(repo, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	m := depRefRe.FindStringSubmatch(ref)
	if m == nil {
		return "", false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return "", false
	}
	r := strings.ToLower(repo)
	if m[1] != "" {
		r = strings.ToLower(m[1])
	}
	return issueKey(r, n), true
}

// ParseDependencies extracts Depends-on references from an issue body,
// merges the GitHub-native dependencies supplied by the Source, normalizes
// same-repo ("#N") and cross-repo ("owner/repo#N") forms and dedups them.
func ParseDependencies(repo string, body string, native []string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(key string) {
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	for _, line := range depLineRe.FindAllStringSubmatch(body, -1) {
		for _, raw := range depRefsSplit.Split(line[1], -1) {
			if raw == "" {
				continue
			}
			if key, ok := normalizeRef(repo, raw); ok {
				add(key)
			}
		}
	}
	for _, raw := range native {
		if key, ok := normalizeRef(repo, raw); ok {
			add(key)
		}
	}
	return out
}

// admits applies the opt-out / required-label admission rules (spec §4.2/§4.3).
// The required_label gate is evaluated first; the built-in opt-out labels
// then always exclude, honoring clickvibe:ignored as a case-insensitive
// alias of clickvibe:ignore so either canonical spelling blocks admission.
func admits(repo config.Repo, is Issue) bool {
	return Admits(repo, is)
}

func Admits(repo config.Repo, is Issue) bool {
	if repo.RequiredLabel != "" && !hasLabel(is.Labels, repo.RequiredLabel) {
		return false
	}
	for _, want := range [...]string{issue.IgnoreLabel, "clickvibe:ignored", "draft", "wontfix", "question"} {
		if hasLabel(is.Labels, want) {
			return false
		}
	}

	title := strings.ToLower(is.Title)
	return !strings.HasPrefix(title, "[wip]") && !strings.HasPrefix(title, "[draft]")
}

func hasLabel(labels []string, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return false
	}
	for _, l := range labels {
		if strings.ToLower(strings.TrimSpace(l)) == want {
			return true
		}
	}
	return false
}

func (s *Scanner) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

// fetchIssue reads an issue via the selected Source getter and verifies its canonical key.
func fetchIssue(ctx context.Context, repo config.Repo, key string, get func(context.Context, config.Repo, string) (Issue, error)) (Issue, error) {
	is, err := get(ctx, repo, key)
	if err != nil {
		return Issue{}, err
	}
	depRepo, depNum, ok := splitKey(key)
	if !ok || is.Number <= 0 {
		return Issue{}, fmt.Errorf("discovery: invalid identity for issue %s", key)
	}
	if is.Repo != "" && !strings.EqualFold(is.Repo, depRepo) {
		return Issue{}, fmt.Errorf("discovery: repo mismatch for issue %s: got %q", key, is.Repo)
	}
	if is.Number != depNum {
		return Issue{}, fmt.Errorf("discovery: number mismatch for issue %s: got #%d", key, is.Number)
	}
	return is, nil
}

// dependencyChecks shares results across new and waiting tasks in one scan.
type dependencyChecks struct {
	satisfied map[string]bool
	failures  []error
}

func (s *Scanner) depsSatisfied(ctx context.Context, repo config.Repo, key string, deps []string, checks *dependencyChecks) bool {
	for _, dep := range deps {
		if dep == key || ctx.Err() != nil {
			return false
		}
		satisfied, known := checks.satisfied[dep]
		if !known {
			merged, localErr := s.Store.IsTaskMerged(ctx, dep)
			if ctx.Err() != nil {
				return false
			}
			satisfied = localErr == nil && merged
			if !satisfied {
				issue, remoteErr := fetchIssue(ctx, repo, dep, s.Source.GetIssue)
				satisfied = remoteErr == nil && !issue.IsPullRequest && strings.EqualFold(issue.State, "closed")
				switch {
				case localErr != nil:
					diagnostic := fmt.Errorf("discovery: read local task state for dependency %s: %w", dep, localErr)
					if remoteErr != nil {
						diagnostic = fmt.Errorf("%w; check GitHub closure: %w", diagnostic, remoteErr)
					}
					checks.failures = append(checks.failures, diagnostic)
				case remoteErr != nil:
					// The local record read cleanly but proves no merge, and the
					// GitHub closure fallback failed: keep the dependency blocked
					// and surface the remote cause. Production GetIssue errors are
					// already single-line, secret-redacted and length-bounded by
					// github.Client.Command, so they are wrapped as-is here (no
					// duplicate sanitizer).
					checks.failures = append(checks.failures,
						fmt.Errorf("discovery: check GitHub closure for dependency %s: %w", dep, remoteErr))
				}
			}
			checks.satisfied[dep] = satisfied
		}
		if !satisfied {
			return false
		}
	}
	return true
}

// Scan discovers new issues, rechecks earlier opt-outs, and promotes waiting
// tasks whose dependencies have merged locally or closed on GitHub.
func (s *Scanner) Scan(ctx context.Context, repo config.Repo) error {
	now := s.now()

	cursor, err := s.Store.GetOrStartCursor(ctx, repo.Repo, now)
	if err != nil {
		return fmt.Errorf("discovery: cursor for %s: %w", repo.Repo, err)
	}

	since := cursor.Cursor.Add(-OverlapWindow)
	if cursor.StartedAt.After(since) {
		since = cursor.StartedAt
	}

	listed, err := s.Source.ListIssues(ctx, repo, since)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("discovery: list issues for %s: %w", repo.Repo, err)
	}

	repoKey := strings.ToLower(repo.Repo)
	admitted := map[string]Issue{}
	deferred := map[string]struct{}{}

	for _, is := range listed {
		if is.IsPullRequest || !strings.EqualFold(is.State, "open") || is.Number <= 0 {
			continue
		}
		// Identity: empty repo accepted for list results; a non-empty repo
		// must match the configured repo. The key is always built from the
		// configured repo.
		if is.Repo != "" && !strings.EqualFold(is.Repo, repo.Repo) {
			continue
		}
		// Created-at start floor: even if the Source ignored `since`, never
		// admit issues created before the repo's started_at.
		if is.CreatedAt.IsZero() || is.CreatedAt.Before(cursor.StartedAt) {
			continue
		}
		key := issueKey(repoKey, is.Number)
		if !admits(repo, is) {
			deferred[key] = struct{}{}
			continue
		}
		admitted[key] = is
	}

	// Re-check previously deferred issues by direct canonical-key refetch with
	// native dependencies, so re-admission keeps GitHub blocked_by edges. A
	// real read failure keeps the key deferred (fail closed, never lose
	// admission); cancellation aborts the whole scan preserving state.
	prevDeferred, err := s.Store.GetDeferred(ctx, repo.Repo)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("discovery: deferred for %s: %w", repo.Repo, err)
	}
	for _, key := range prevDeferred {
		if _, ok := deferred[key]; ok {
			continue // still opted out in this scan
		}
		if _, ok := admitted[key]; ok {
			continue // re-admitted in this scan's list
		}
		is, err := fetchIssue(ctx, repo, key, s.Source.GetIssueWithDependencies)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			deferred[key] = struct{}{}
			continue
		}
		if is.IsPullRequest {
			continue // no longer relevant as a deferrable issue
		}
		// Closed deferred decisions are retained: the issue stays in the
		// deferred set so a later reopen is reconsidered, while the
		// created-at floor prevents history resurfacing.
		if admits(repo, is) && strings.EqualFold(is.State, "open") && !is.CreatedAt.IsZero() && !is.CreatedAt.Before(cursor.StartedAt) {
			admitted[key] = is
		} else {
			deferred[key] = struct{}{}
		}
	}

	waiting, err := s.Store.WaitingTasks(ctx, repo.Repo)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("discovery: waiting tasks for %s: %w", repo.Repo, err)
	}
	checks := dependencyChecks{satisfied: make(map[string]bool)}
	tasks := make([]store.Task, 0, len(admitted))
	for key, is := range admitted {
		deps := ParseDependencies(repoKey, is.Body, is.Dependencies)
		state := StateWaitingDeps
		if s.depsSatisfied(ctx, repo, key, deps, &checks) {
			state = StateQueued
		}
		// Record the declared task-level base branch (issue #338): discovery
		// only parses the metadata; Git syntax and remote existence checks
		// stay in the execution phase. An empty branch with a non-empty
		// diagnostic marks a broken declaration for Attention at execution.
		baseBranch, baseBranchErr := issue.ParseBaseBranch(is.Body)
		var spec *store.DiscoverySpec
		if repo.RequireSpec {
			spec = &store.DiscoverySpec{Body: is.Body}
		}
		tasks = append(tasks, store.Task{
			SpecInput:       spec,
			DiscoveryBody:   is.Body,
			IssueKey:        key,
			Repo:            repo.Repo,
			IssueNumber:     is.Number,
			Title:           is.Title,
			State:           state,
			CreatedAt:       is.CreatedAt,
			DependsOn:       deps,
			BaseBranch:      baseBranch,
			BaseBranchError: baseBranchErr,
		})
	}

	var unblockIDs []string
	for _, wt := range waiting {
		if _, ignored := deferred[wt.IssueKey]; ignored {
			continue
		}
		// Re-admission refreshes dependencies in CommitDiscovery. Never undo
		// that decision using a waiting task's pre-scan dependencies.
		if _, refreshed := admitted[wt.IssueKey]; refreshed && (repo.RequireSpec || slices.Contains(prevDeferred, wt.IssueKey)) {
			continue
		}
		if s.depsSatisfied(ctx, repo, wt.IssueKey, wt.DependsOn, &checks) {
			unblockIDs = append(unblockIDs, wt.ID)
		}
	}

	deferredList := make([]string, 0, len(deferred))
	for key := range deferred {
		deferredList = append(deferredList, key)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	// Report failed dependency evidence (local read errors and GitHub closure
	// fallback failures) without discarding decisions supported by other
	// evidence or preventing unrelated issues from being discovered.
	diagnostics := errors.Join(checks.failures...)
	if err := s.Store.CommitDiscovery(ctx, repo.Repo, now, tasks, deferredList); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.Join(diagnostics, fmt.Errorf("discovery: commit for %s: %w", repo.Repo, err))
	}

	// Unblock only after CommitDiscovery, once per individually verified
	// waiting task ID.
	for _, id := range unblockIDs {
		if _, err := s.Store.Unblock(ctx, id); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errors.Join(diagnostics, fmt.Errorf("discovery: unblock task %s for %s: %w", id, repo.Repo, err))
		}
	}
	return diagnostics
}
