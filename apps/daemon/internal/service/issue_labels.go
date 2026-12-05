package service

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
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

// managedLabels is the machine-managed vocabulary: five mutually exclusive
// lifecycle labels. Only these are ever added to or removed from an issue.
var managedLabels = []labelDef{
	{"clickvibe:queued", "BFD4F2", "ClickVibe 任务等待依赖满足或排队领取"},
	{"clickvibe:in-progress", "0E8A16", "ClickVibe 任务正在执行、评审或合并"},
	{"clickvibe:ready-to-merge", "D93F0B", "ClickVibe 任务已通过评审，等待合并"},
	{"clickvibe:blocked", "E99695", "ClickVibe 任务阻塞：等待人工输入或恢复核对"},
	{"clickvibe:merged", "5319E7", "ClickVibe 任务已合并交付"},
}

// ignoreLabel is the canonical discovery opt-out, seeded alongside the
// lifecycle definitions for operator convenience. The clickvibe:ignored
// alias and every other manual label are never bootstrapped or mutated.
var ignoreLabel = labelDef{"clickvibe:ignore", "FFFFFF", "ClickVibe 忽略此 Issue：不自动准入与执行"}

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

// LabelProjector projects committed task states onto mutually exclusive
// GitHub lifecycle labels. A single runtime goroutine owns its cursor and
// attempt caches.
type LabelProjector struct {
	Client LabelClient
	Repos  Repos
	// Interval is the full-snapshot fallback and bootstrap-retry cadence;
	// zero selects the runtime poll interval (60s).
	Interval time.Duration
	// HintPoll is the committed-event poll cadence; zero selects 1s.
	HintPoll time.Duration
	// CallTimeout bounds each remote call; zero selects 30s.
	CallTimeout time.Duration
	// Now overrides wall time for retry gating in tests.
	Now func() time.Time

	cursor        int64
	attempts      map[string]string    // task id -> last attempted target (incl failures)
	bootstrapped  map[string]bool      // repo -> bootstrap complete for this enable episode
	nextBootstrap map[string]time.Time // repo -> earliest next bootstrap attempt after a failed list
}

func (p *LabelProjector) init() {
	if p.attempts == nil {
		p.attempts = make(map[string]string)
	}
	if p.bootstrapped == nil {
		p.bootstrapped = make(map[string]bool)
	}
	if p.nextBootstrap == nil {
		p.nextBootstrap = make(map[string]time.Time)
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

// logCause surfaces one failure as a bounded single-line redacted cause;
// run-context cancellation is expected shutdown and stays silent.
func logCause(ctx context.Context, format string, args ...any) {
	if ctx.Err() != nil {
		return
	}
	log.Printf("issue labels: "+format, args...)
}

// Run bootstraps every enabled repo, performs the startup snapshot backfill
// and then alternates prompt event-hint polling with the periodic fallback
// until ctx is cancelled.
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

// pass resolves the live enabled policy (bootstrapping due repos) and drains
// committed event pages. Idle ticks never read the task snapshot.
func (p *LabelProjector) pass(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	p.drain(ctx, p.resolvePolicy(ctx))
}

// fallback evaluates the authoritative snapshot without requiring hints.
func (p *LabelProjector) fallback(ctx context.Context) {
	p.fullPass(ctx, p.resolvePolicy(ctx))
}

// resolvePolicy resolves every configured repository with its live
// overrides. Enabled repos are returned for routing; each enabled repo not
// yet bootstrapped in its current enable episode is bootstrapped here unless
// a recent listing failed (rate-limited to once per fallback interval).
// Disabling a repo clears its episode so a later re-enable reconciles from
// a fresh repository list.
func (p *LabelProjector) resolvePolicy(ctx context.Context) map[string]config.Repo {
	p.init()
	enabled := make(map[string]config.Repo, len(p.Repos.Config.Repos))
	now := p.now()
	for _, base := range p.Repos.Config.Repos {
		if ctx.Err() != nil {
			break
		}
		repo, err := p.Repos.Resolve(ctx, base.Repo)
		if err != nil {
			logCause(ctx, "resolve repository %s: %s", base.Repo, github.SummarizeDiagnostic(err.Error()))
			continue
		}
		key := strings.ToLower(repo.Repo)
		if !repo.Enabled {
			delete(p.bootstrapped, key)
			delete(p.nextBootstrap, key)
			continue
		}
		enabled[key] = repo
		if p.bootstrapped[key] {
			continue
		}
		if at, ok := p.nextBootstrap[key]; ok && now.Before(at) {
			continue
		}
		if p.bootstrapRepo(ctx, repo) {
			p.bootstrapped[key] = true
			delete(p.nextBootstrap, key)
		} else {
			p.nextBootstrap[key] = now.Add(p.interval())
		}
	}
	return enabled
}

// bootstrapRepo reads the repository label list and creates exactly the
// missing definitions, one attempt each. It reports whether the list
// succeeded: a failed list never triggers a create, so the retry gated by
// the caller always reconciles from a fresh list.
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
	for _, def := range bootstrapDefs {
		if ctx.Err() != nil {
			break
		}
		if hasLabelFold(names, def.name) {
			continue // preserve the existing definition
		}
		callCtx, cancel := p.bounded(ctx)
		err := p.Client.EnsureLabel(callCtx, repo, def.name, def.color, def.description)
		cancel()
		if err != nil {
			logCause(ctx, "ensure label %s on %s: %s", def.name, repo.Repo, github.SummarizeDiagnostic(err.Error()))
		}
	}
	return true
}

// drain consumes committed event pages. Pages without task hints only
// advance the cursor through inspected ids and a full page is re-checked
// promptly so backlogs drain within one tick. A task.updated hint or a
// resync (retention gap) triggers one atomic snapshot evaluation.
func (p *LabelProjector) drain(ctx context.Context, enabled map[string]config.Repo) {
	// Finish the backlog visible at the start of this tick. New activity
	// must leave room for periodic snapshots and policy refreshes.
	var through int64
	for ctx.Err() == nil {
		events, latest, resync, err := p.Repos.Store.Events(ctx, p.cursor)
		if err != nil {
			logCause(ctx, "read committed events: %s", github.SummarizeDiagnostic(err.Error()))
			return
		}
		if resync {
			p.fullPass(ctx, enabled)
			return
		}
		if len(events) == 0 {
			p.cursor = latest
			return
		}
		for _, event := range events {
			if event.Type == "task.updated" && event.TaskID != "" {
				p.fullPass(ctx, enabled)
				return
			}
		}
		if through == 0 {
			through = latest
		}
		p.cursor = events[len(events)-1].ID
		if p.cursor >= through {
			return
		}
	}
}

// fullPass evaluates every task against one authoritative snapshot and, on
// success, advances the event cursor to the snapshot's own event id: every
// hint up to that id is subsumed by this evaluation.
func (p *LabelProjector) fullPass(ctx context.Context, enabled map[string]config.Repo) {
	tasks, snapshotID, err := p.Repos.Store.Tasks(ctx, store.Filter{})
	if err != nil {
		logCause(ctx, "read task snapshot: %s", github.SummarizeDiagnostic(err.Error()))
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		p.projectTask(ctx, enabled, task)
	}
	p.cursor = snapshotID
}

// projectTask routes one task to its configured repo and attempts its mapped
// target, deduped per task id including failures. Unknown states are skipped
// without recording an attempt.
func (p *LabelProjector) projectTask(ctx context.Context, enabled map[string]config.Repo, task store.Task) {
	repo, ok := enabled[strings.ToLower(strings.TrimSpace(task.Repo))]
	if !ok {
		return
	}
	target, known := lifecycleTarget(task.State)
	if !known {
		return
	}
	if last, seen := p.attempts[task.ID]; seen && last == target {
		return
	}
	p.attempts[task.ID] = target
	p.projectIssueLabels(ctx, repo, task, target)
}

// projectIssueLabels reconciles one issue toward the desired target with a
// fresh remote read: remove every obsolete managed label first, then add the
// desired label only if missing. A failed or uncertain removal always
// prevents the add. An empty target (cancelled) cleans managed labels and
// adds nothing; ignore, alias and other manual labels are never touched.
func (p *LabelProjector) projectIssueLabels(ctx context.Context, repo config.Repo, task store.Task, target string) {
	number := task.IssueNumber
	identity := fmt.Sprintf("%s#%d", repo.Repo, number)
	if ctx.Err() != nil {
		return
	}
	callCtx, cancel := p.bounded(ctx)
	current, err := p.Client.ListIssueLabels(callCtx, repo, number)
	cancel()
	if err != nil {
		logCause(ctx, "read labels %s: %s", identity, github.SummarizeDiagnostic(err.Error()))
		return
	}
	obsolete := obsoleteManaged(current, target)
	add := target != "" && !hasLabelFold(current, target)
	if len(obsolete) == 0 && !add {
		return
	}
	// The remote read may have been slow. Skip writes if a newer mapped
	// state has committed since this pass took its snapshot.
	if !p.targetIsCurrent(ctx, task.ID, target, identity) {
		return
	}
	for _, name := range obsolete {
		if ctx.Err() != nil {
			return
		}
		callCtx, cancel := p.bounded(ctx)
		err := p.Client.RemoveIssueLabel(callCtx, repo, number, name)
		cancel()
		if err != nil {
			// Failed or uncertain removal: never layer the add on top; the
			// next independently triggered evaluation reconciles.
			logCause(ctx, "remove label %s on %s: %s", name, identity, github.SummarizeDiagnostic(err.Error()))
			return
		}
	}
	if !add || (len(obsolete) > 0 && !p.targetIsCurrent(ctx, task.ID, target, identity)) {
		return
	}
	if ctx.Err() != nil {
		return
	}
	callCtx, cancel = p.bounded(ctx)
	err = p.Client.AddIssueLabel(callCtx, repo, number, target)
	cancel()
	if err != nil {
		logCause(ctx, "add label %s on %s: %s", target, identity, github.SummarizeDiagnostic(err.Error()))
	}
}

func (p *LabelProjector) targetIsCurrent(ctx context.Context, taskID, target, identity string) bool {
	task, err := p.Repos.Store.Task(ctx, taskID)
	if err != nil {
		logCause(ctx, "verify task state for %s: %s", identity, github.SummarizeDiagnostic(err.Error()))
		return false
	}
	current, known := lifecycleTarget(task.State)
	if !known || current != target {
		delete(p.attempts, taskID)
		return false
	}
	return true
}
