package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// LabelClient is the narrow GitHub surface the lifecycle-label projector
// needs; the production adapter is *github.Client. Every method is a bounded,
// cancellation-aware remote call owned by the projector goroutine — never
// made inside store transactions or on scheduler/runner hot paths, and write
// outcomes are never blindly retried.
type LabelClient interface {
	ListRepositoryLabels(ctx context.Context, repo config.Repo) ([]string, error)
	EnsureLabel(ctx context.Context, repo config.Repo, name, color, description string) error
	ListIssueLabels(ctx context.Context, repo config.Repo, number int) ([]string, error)
	AddIssueLabel(ctx context.Context, repo config.Repo, number int, label string) error
	RemoveIssueLabel(ctx context.Context, repo config.Repo, number int, label string) error
}

type labelDef struct {
	name        string
	color       string
	description string
}

// managedLabels is the machine-managed vocabulary: seven mutually exclusive
// lifecycle labels. Only these are ever added to or removed from an issue.
var managedLabels = []labelDef{
	{"clickvibe:queued", "BFD4F2", "ClickVibe 任务等待依赖满足或排队领取"},
	{"clickvibe:in-progress", "0E8A16", "ClickVibe 任务正在执行、评审或合并"},
	{"clickvibe:ready-to-merge", "D93F0B", "ClickVibe 任务已通过评审，等待合并"},
	{"clickvibe:blocked", "E99695", "ClickVibe 任务阻塞：等待人工输入或恢复核对"},
	{"clickvibe:merged", "5319E7", "ClickVibe 任务已合并交付"},
	externalMergedLabel,
	partialDeliveryLabel,
}

// externalMergedLabel marks Merged tasks whose pull request was merged
// outside the daemon delivery flow.
var externalMergedLabel = labelDef{"clickvibe:externally-merged", "006B75", "关联 PR 已在 ClickVibe 交付流程之外合并"}

// partialDeliveryLabel marks Merged tasks whose round delivered only part of
// the Issue by the human's decision: the source Issue stays open.
var partialDeliveryLabel = labelDef{"clickvibe:partial", "FBCA04", "ClickVibe 部分交付：PR 已合并，Issue 保持打开"}

// ignoreLabel is the canonical discovery opt-out, seeded alongside the
// lifecycle definitions for operator convenience. The clickvibe:ignored
// alias and every other manual label are never bootstrapped or mutated.
var ignoreLabel = labelDef{issue.IgnoreLabel, "FFFFFF", "ClickVibe 忽略此 Issue：不自动准入与执行"}

var bootstrapDefs = append(append([]labelDef(nil), managedLabels...), ignoreLabel)

// lifecycleTarget maps a committed task state to its exclusive managed
// label. known=false marks states outside the contract vocabulary: the task
// is skipped entirely (no attempt, no cleanup, no remote read). The
// cancelled terminal state maps to an empty target: managed labels are
// removed and nothing is added.
func lifecycleTarget(state string) (target string, known bool) {
	switch state {
	case store.WaitingDeps, store.Queued:
		return "clickvibe:queued", true
	case store.Running, store.Reviewing, store.Merging:
		return "clickvibe:in-progress", true
	case store.ReadyToMerge:
		return "clickvibe:ready-to-merge", true
	case store.NeedsInput, store.Reconcile:
		return "clickvibe:blocked", true
	case store.Merged:
		return "clickvibe:merged", true
	case store.Cancelled:
		return "", true
	default:
		return "", false
	}
}

func taskLifecycleTarget(task store.Task) (string, bool) {
	// A partial delivery is the one merged task whose Issue stays open, so
	// its label wins over how the PR was merged.
	if task.State == store.Merged && task.PartialDelivery != nil {
		return partialDeliveryLabel.name, true
	}
	if task.State == store.Merged && task.ExternalMerge != nil && task.ExternalMerge.Source == store.ExternalMergeSource {
		return externalMergedLabel.name, true
	}
	return lifecycleTarget(task.State)
}

func isManagedLabel(name string) bool {
	for _, def := range managedLabels {
		if strings.EqualFold(name, def.name) {
			return true
		}
	}
	return false
}

func hasLabelFold(names []string, want string) bool {
	if want == "" {
		return false
	}
	for _, name := range names {
		if strings.EqualFold(name, want) {
			return true
		}
	}
	return false
}

// obsoleteManaged returns the managed lifecycle labels currently present
// (remote spelling preserved for the removal call) except the target itself.
func obsoleteManaged(present []string, target string) []string {
	var obsolete []string
	for _, name := range present {
		if isManagedLabel(name) && !strings.EqualFold(name, target) {
			obsolete = append(obsolete, name)
		}
	}
	return obsolete
}

type labelAttempt struct {
	target               string
	confirmed            bool
	waitingForDefinition bool
	retryAfter           time.Time
}

// LabelProjector projects committed task states onto mutually exclusive
// GitHub lifecycle labels. One goroutine owns all mutable state.
type LabelProjector struct {
	Client LabelClient
	Repos  Repos
	// Interval controls snapshot and policy refreshes. Zero selects 60s.
	Interval time.Duration
	// HintPoll controls committed-event polling. Zero selects 1s.
	HintPoll time.Duration
	// CallTimeout bounds each remote call and store read; zero selects 30s.
	CallTimeout time.Duration
	// Now overrides wall time for retry gating in tests.
	Now func() time.Time

	cursor        int64
	attempts      map[string]labelAttempt    // task id -> last projection attempt state
	nextBootstrap map[string]time.Time       // repo -> earliest refresh for unresolved definitions
	enabled       map[string]config.Repo     // repo key -> last resolved policy (fallback cadence)
	defs          map[string]map[string]bool // repo -> confirmed labels for the current enable episode
}

func (p *LabelProjector) init() {
	if p.attempts == nil {
		p.attempts = make(map[string]labelAttempt)
	}
	if p.nextBootstrap == nil {
		p.nextBootstrap = make(map[string]time.Time)
	}
	if p.defs == nil {
		p.defs = make(map[string]map[string]bool)
	}
}

func (p *LabelProjector) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *LabelProjector) interval() time.Duration {
	if p.Interval > 0 {
		return p.Interval
	}
	return pollInterval
}

func (p *LabelProjector) hintPoll() time.Duration {
	if p.HintPoll > 0 {
		return p.HintPoll
	}
	return time.Second
}

func (p *LabelProjector) callTimeout() time.Duration {
	if p.CallTimeout > 0 {
		return p.CallTimeout
	}
	return 30 * time.Second
}

func (p *LabelProjector) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, p.callTimeout())
}

// deferIssueRetry paces reconciliation of the same target after a failure.
func (p *LabelProjector) deferIssueRetry(taskID, target string) {
	p.attempts[taskID] = labelAttempt{target: target, retryAfter: p.now().Add(p.interval())}
}

// logCause surfaces one failure as a bounded single-line redacted cause;
// run-context cancellation is expected shutdown and stays silent.
func logCause(ctx context.Context, format string, args ...any) {
	if ctx.Err() != nil {
		return
	}
	log.Printf("issue labels: "+format, args...)
}

// Run bootstraps every enabled repo, performs the startup snapshot backfill
// and then alternates committed-event hint draining with the periodic
// fallback until ctx is cancelled.
func (p *LabelProjector) Run(ctx context.Context) {
	hints := time.NewTicker(p.hintPoll())
	defer hints.Stop()
	fallback := time.NewTicker(p.interval())
	defer fallback.Stop()
	p.fallback(ctx)
	for ctx.Err() == nil {
		select {
		case <-hints.C:
			p.pass(ctx)
		case <-fallback.C:
			p.fallback(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (p *LabelProjector) fallback(ctx context.Context) {
	p.resolvePolicy(ctx)
	p.fullPass(ctx)
}

// resolvePolicy refreshes routing and reconciles unresolved definitions for
// each enabled repository, including repositories with no tasks.
func (p *LabelProjector) resolvePolicy(ctx context.Context) {
	p.init()
	enabled := make(map[string]config.Repo, len(p.Repos.Config.Repos))
	for _, base := range p.Repos.Config.Repos {
		if ctx.Err() != nil {
			break
		}
		callCtx, cancel := p.bounded(ctx)
		repo, err := p.Repos.Resolve(callCtx, base.Repo)
		cancel()
		if err != nil {
			logCause(ctx, "resolve repository %s: %s", base.Repo, github.SummarizeDiagnostic(err.Error()))
			continue
		}
		key := strings.ToLower(repo.Repo)
		if !repo.Enabled {
			delete(p.nextBootstrap, key)
			delete(p.defs, key)
			continue
		}
		enabled[key] = repo
		if len(p.defs[key]) == len(bootstrapDefs) {
			continue
		}
		if at, ok := p.nextBootstrap[key]; ok && p.now().Before(at) {
			continue
		}
		if p.bootstrapRepo(ctx, repo) {
			delete(p.nextBootstrap, key)
		} else {
			p.nextBootstrap[key] = p.now().Add(p.interval())
		}
	}
	p.enabled = enabled
}

// bootstrapRepo retains confirmed definitions and creates unresolved ones
// that a fresh repository list shows to be absent.
func (p *LabelProjector) bootstrapRepo(ctx context.Context, repo config.Repo) bool {
	if ctx.Err() != nil {
		return false
	}
	callCtx, cancel := p.bounded(ctx)
	names, err := p.Client.ListRepositoryLabels(callCtx, repo)
	cancel()
	if err != nil {
		logCause(ctx, "list repository labels %s: %s", repo.Repo, github.SummarizeDiagnostic(err.Error()))
		return false
	}
	key := strings.ToLower(repo.Repo)
	confirmed := p.defs[key]
	if confirmed == nil {
		confirmed = make(map[string]bool, len(bootstrapDefs))
		p.defs[key] = confirmed
	}
	for _, def := range bootstrapDefs {
		if ctx.Err() != nil {
			break
		}
		if confirmed[def.name] || hasLabelFold(names, def.name) {
			confirmed[def.name] = true
			continue
		}
		callCtx, cancel := p.bounded(ctx)
		err := p.Client.EnsureLabel(callCtx, repo, def.name, def.color, def.description)
		cancel()
		if err != nil {
			logCause(ctx, "ensure label %s on %s: %s", def.name, repo.Repo, github.SummarizeDiagnostic(err.Error()))
			continue
		}
		confirmed[def.name] = true
	}
	return len(confirmed) == len(bootstrapDefs)
}

// pass collects task hints through the first page's watermark before
// projecting them. Commit the cursor only once those tasks have been read.
func (p *LabelProjector) pass(ctx context.Context) {
	after := p.cursor
	var through int64
	var touched []string
	seen := make(map[string]struct{})
	for ctx.Err() == nil {
		callCtx, cancel := p.bounded(ctx)
		events, latest, resync, err := p.Repos.Store.Events(callCtx, after)
		cancel()
		if err != nil {
			logCause(ctx, "read committed events: %s", github.SummarizeDiagnostic(err.Error()))
			return
		}
		if resync {
			p.fullPass(ctx)
			return
		}
		if through == 0 {
			through = latest
		}
		if len(events) == 0 {
			break
		}
		for _, event := range events {
			if event.ID > through {
				break
			}
			after = event.ID
			if _, found := seen[event.TaskID]; !found && event.Type == "task.updated" && event.TaskID != "" {
				seen[event.TaskID] = struct{}{}
				touched = append(touched, event.TaskID)
			}
		}
		if events[len(events)-1].ID >= through {
			break
		}
	}
	if !p.projectTouched(ctx, touched) || ctx.Err() != nil {
		return
	}
	p.cursor = after
}

// projectTouched reads each hinted task and projects its current state. A
// deleted task is skipped; any other read failure reports false and leaves
// the cursor pending so the next tick re-drains the same ids.
func (p *LabelProjector) projectTouched(ctx context.Context, ids []string) bool {
	for _, id := range ids {
		if ctx.Err() != nil {
			return false
		}
		callCtx, cancel := p.bounded(ctx)
		task, err := p.Repos.Store.Task(callCtx, id)
		cancel()
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			logCause(ctx, "read task %s: %s", id, github.SummarizeDiagnostic(err.Error()))
			return false
		}
		p.projectTask(ctx, task)
	}
	return true
}

// fullPass evaluates every task against one authoritative snapshot and, on
// success under a live context, advances the cursor to the snapshot's own
// event id: hints up to it are subsumed by this evaluation, while later
// commits keep higher ids and stay pending for the drain.
func (p *LabelProjector) fullPass(ctx context.Context) {
	callCtx, cancel := p.bounded(ctx)
	tasks, snapshotID, err := p.Repos.Store.Tasks(callCtx, store.Filter{})
	cancel()
	if err != nil {
		logCause(ctx, "read task snapshot: %s", github.SummarizeDiagnostic(err.Error()))
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		p.projectTask(ctx, task)
	}
	if ctx.Err() != nil {
		return
	}
	p.cursor = snapshotID
}

func (p *LabelProjector) projectTask(ctx context.Context, task store.Task) {
	repo, ok := p.enabled[strings.ToLower(strings.TrimSpace(task.Repo))]
	if !ok {
		return
	}
	target, known := taskLifecycleTarget(task)
	if !known {
		return
	}
	available := p.defs[strings.ToLower(repo.Repo)][target]
	if last, seen := p.attempts[task.ID]; seen && last.target == target {
		if last.confirmed || (last.waitingForDefinition && !available) ||
			(!last.retryAfter.IsZero() && p.now().Before(last.retryAfter)) {
			return
		}
	} else if seen {
		// A reversal must reconcile even if this new target was once confirmed.
		delete(p.attempts, task.ID)
	}
	if p.projectIssueLabels(ctx, repo, task, target, available) {
		p.attempts[task.ID] = labelAttempt{target: target, confirmed: true}
	}
}

// projectIssueLabels plans from a fresh issue read and reports whether the
// target was confirmed.
func (p *LabelProjector) projectIssueLabels(ctx context.Context, repo config.Repo, task store.Task, target string, available bool) bool {
	number := task.IssueNumber
	identity := fmt.Sprintf("%s#%d", repo.Repo, number)
	if ctx.Err() != nil {
		return false
	}
	callCtx, cancel := p.bounded(ctx)
	current, err := p.Client.ListIssueLabels(callCtx, repo, number)
	cancel()
	if err != nil {
		logCause(ctx, "read labels %s: %s", identity, github.SummarizeDiagnostic(err.Error()))
		p.deferIssueRetry(task.ID, target)
		return false
	}
	obsolete := obsoleteManaged(current, target)
	add := target != "" && !hasLabelFold(current, target)
	if len(obsolete) == 0 && !add {
		return true
	}
	if add && !available {
		// Keep the current labels until bootstrap confirms the replacement.
		p.attempts[task.ID] = labelAttempt{target: target, waitingForDefinition: true}
		return false
	}
	if !p.writeAllowed(ctx, task.ID, repo, target, identity) {
		return false
	}
	for _, name := range obsolete {
		if ctx.Err() != nil {
			return false
		}
		callCtx, cancel := p.bounded(ctx)
		err := p.Client.RemoveIssueLabel(callCtx, repo, number, name)
		cancel()
		if err != nil {
			logCause(ctx, "remove label %s on %s: %s", name, identity, github.SummarizeDiagnostic(err.Error()))
			p.deferIssueRetry(task.ID, target)
			return false
		}
	}
	if !add {
		return true
	}
	if len(obsolete) > 0 && !p.writeAllowed(ctx, task.ID, repo, target, identity) {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	callCtx, cancel = p.bounded(ctx)
	err = p.Client.AddIssueLabel(callCtx, repo, number, target)
	cancel()
	if err != nil {
		logCause(ctx, "add label %s on %s: %s", target, identity, github.SummarizeDiagnostic(err.Error()))
		p.deferIssueRetry(task.ID, target)
		return false
	}
	return true
}

// Check live policy and task state after the remote read and before writes.
func (p *LabelProjector) writeAllowed(ctx context.Context, taskID string, repo config.Repo, target, identity string) bool {
	key := strings.ToLower(repo.Repo)
	callCtx, cancel := p.bounded(ctx)
	resolved, err := p.Repos.Resolve(callCtx, repo.Repo)
	cancel()
	if err != nil {
		logCause(ctx, "resolve repository %s: %s", repo.Repo, github.SummarizeDiagnostic(err.Error()))
		p.deferIssueRetry(taskID, target)
		return false
	}
	if !resolved.Enabled {
		delete(p.enabled, key)
		delete(p.defs, key)
		delete(p.nextBootstrap, key)
		delete(p.attempts, taskID)
		return false
	}
	p.enabled[key] = resolved
	callCtx, cancel = p.bounded(ctx)
	task, err := p.Repos.Store.Task(callCtx, taskID)
	cancel()
	if err != nil {
		logCause(ctx, "verify task state for %s: %s", identity, github.SummarizeDiagnostic(err.Error()))
		p.deferIssueRetry(taskID, target)
		return false
	}
	current, known := taskLifecycleTarget(task)
	if !known || current != target {
		delete(p.attempts, taskID)
		return false
	}
	return true
}
