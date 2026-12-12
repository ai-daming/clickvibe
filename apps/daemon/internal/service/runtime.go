package service

import (
	"context"
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	pollInterval           = 60 * time.Second
	externalMergeTimeout   = 15 * time.Second
	externalMergePassLimit = 45 * time.Second
	// waitNoticeHorizon is the accumulated wait that earns the once-per-
	// episode informational notice (issue #454). The store stamps the notice
	// inside the episode, so restarts and intervening attempts never repeat
	// it; the episode's end (progress, terminal or pause) closes the period.
	waitNoticeHorizon = time.Hour
)

type Runtime struct {
	ObserveExternalMerge func(context.Context, store.Task) error

	Repos               Repos
	Discover            func(context.Context, config.Repo) error
	Feedback            func(context.Context) error
	CheckReviewTakeover func(context.Context, store.Task, store.ReviewBinding) (store.ReviewObservation, error)
	Execute             func(context.Context, store.Task) error
	Maintain            func(context.Context)
	Labels              *LabelProjector
	MaxConcurrentTasks  int
	Interval            time.Duration
	scanSignals         map[string]chan struct{}
	wake                chan struct{}
	executing           atomic.Int64
	// noticeHorizon overrides the wait-notice threshold in tests; zero keeps
	// the production hour.
	noticeHorizon time.Duration

	liveTasks            sync.Map // task ID to live execution
	externalMergeAfterID string
	externalMergeAfterAt time.Time
}

func NewRuntime(repos Repos) *Runtime {
	rt := &Runtime{
		Repos: repos, MaxConcurrentTasks: repos.Config.MaxConcurrentTasks,
		Interval:    pollInterval,
		scanSignals: make(map[string]chan struct{}, len(repos.Config.Repos)),
		wake:        make(chan struct{}, 1),
	}
	for _, repo := range repos.Config.Repos {
		rt.scanSignals[strings.ToLower(repo.Repo)] = make(chan struct{}, 1)
	}
	return rt
}

func (rt *Runtime) RequestScan(repo string) {
	for name, signal := range rt.scanSignals {
		if repo != "" && !strings.EqualFold(repo, name) {
			continue
		}
		select {
		case signal <- struct{}{}:
		default:
		}
	}
}

// RequestWake nudges the scheduler for an immediate admission pass. The
// per-runtime channel is buffered and the send never blocks: one pending wake
// already makes the next pass observe current state.
func (rt *Runtime) RequestWake() {
	select {
	case rt.wake <- struct{}{}:
	default:
	}
}

// DrainMode resolves the persisted drain state with the configured fallback
// capacity; runners consult it at stage and turn boundaries.
func (rt *Runtime) DrainMode(ctx context.Context) (string, error) {
	settings, err := rt.Repos.Store.NodeSettings(ctx, rt.MaxConcurrentTasks)
	if err != nil {
		return "", err
	}
	if !settings.Draining {
		return "", nil
	}
	return settings.DrainMode, nil
}

// ActiveRunners reports the larger of the claimed-slot count (which includes
// needs_input tasks with running workers) and the number of live execution
// goroutines and runner processes, so operators can wait for a clean close
// during drain: both counters must reach zero before shutdown is safe.
func (rt *Runtime) ActiveRunners(ctx context.Context) (int, error) {
	claimed, err := rt.Repos.Store.ActiveCount(ctx)
	if err != nil {
		return 0, err
	}
	live := int(rt.executing.Load())
	runs, err := rt.Repos.Store.LegacyRuns(ctx, "", true)
	if err != nil {
		return 0, err
	}
	for _, run := range runs {
		if recovery.ProcessMayBeLive(ctx, run.PID, run.ProcessStartTime) {
			live++
		}
	}
	if claimed > live {
		return claimed, nil
	}
	return live, nil
}

func (rt *Runtime) Start(ctx context.Context) <-chan struct{} {
	return rt.StartOwned(ctx, ctx, nil)
}

func (rt *Runtime) TrackExecution(run func() error) error {
	rt.executing.Add(1)
	defer rt.executing.Add(-1)
	return run()
}

func (rt *Runtime) StartOwned(ctx, runCtx context.Context, adopted []scheduler.Adopted) <-chan struct{} {
	var group sync.WaitGroup
	dispatch := rt.Execute
	if dispatch != nil {
		wrapped := dispatch
		dispatch = func(ctx context.Context, task store.Task) error {
			rt.liveTasks.Store(task.ID, true)
			defer rt.liveTasks.Delete(task.ID)
			return rt.TrackExecution(func() error { return wrapped(ctx, task) })
		}
	}
	// Forward each adopted result so observation stops excluding the task as
	// soon as its execution exits, while dispatch still receives the result.
	owned := make([]scheduler.Adopted, 0, len(adopted))
	for _, execution := range adopted {
		id := execution.Task.ID
		rt.liveTasks.Store(id, true)
		done := make(chan error, 1)
		owned = append(owned, scheduler.Adopted{Task: execution.Task, Done: done})
		group.Add(1)
		go func() {
			defer group.Done()
			err := <-execution.Done
			rt.liveTasks.Delete(id)
			done <- err
			close(done)
		}()
	}
	for name, signal := range rt.scanSignals {
		group.Add(1)
		go func() {
			defer group.Done()
			rt.scanRepo(ctx, name, signal)
		}()
	}
	group.Add(2)
	go func() {
		defer group.Done()
		scheduler.DispatchOwnedWithClaim(ctx, runCtx, rt.Repos.Store, rt.claim, dispatch, rt.wake, owned, rt.ExternalBackoff)
	}()
	go func() {
		defer group.Done()
		rt.observe(ctx)
	}()
	if rt.Maintain != nil {
		group.Add(1)
		go func() {
			defer group.Done()
			rt.Maintain(ctx)
		}()
	}
	if rt.Labels != nil {
		group.Add(1)
		go func() {
			defer group.Done()
			rt.Labels.Run(ctx)
		}()
	}
	done := make(chan struct{})
	go func() {
		group.Wait()
		close(done)
	}()
	return done
}

func (rt *Runtime) scanRepo(ctx context.Context, name string, signal <-chan struct{}) {
	ticker := time.NewTicker(rt.Interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		repo, err := rt.Repos.Resolve(ctx, name)
		if err == nil && repo.Enabled {
			err = rt.Discover(ctx, repo)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("discovery %s: %v", name, err)
		}
		select {
		case <-ticker.C:
		case <-signal:
		case <-ctx.Done():
			return
		}
	}
}

func (rt *Runtime) claim(ctx context.Context, exclude store.ClaimExclusion) (store.Task, bool, error) {
	// ApplyHotSettings holds the same mutex from before its SQLite transaction
	// until after publishing the new baseline.
	if reload := rt.Repos.reload; reload != nil {
		reload.admissionMu.Lock()
		defer reload.admissionMu.Unlock()
	}
	return rt.Repos.Store.ClaimReposExcludingWith(ctx, rt.MaxConcurrentTasks, rt.repoAdmissions, exclude)
}

// ExternalBackoff resolves the wait before one parked external failure's
// next attempt from the committed hot baseline, so a reload moves the
// schedule for the scheduler's parking and the runner's parks alike.
func (rt *Runtime) ExternalBackoff(attempt int) time.Duration {
	return rt.Repos.Baseline().ExternalBackoffDelay(attempt)
}

func (rt *Runtime) repoAdmissions(tx *store.Tx) ([]store.RepoAdmission, error) {
	repos, err := rt.Repos.all(tx.Override)
	if err != nil {
		return nil, err
	}
	enabled := make([]store.RepoAdmission, 0, len(repos))
	for _, repo := range repos {
		if repo.Enabled {
			enabled = append(enabled, store.RepoAdmission{Repo: repo.Repo, MaxActiveTasks: repo.MaxActiveTasks})
		}
	}
	return enabled, nil
}

func (rt *Runtime) observe(ctx context.Context) {
	ticker := time.NewTicker(rt.Interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		rt.waitNotices(ctx)
		rt.pollExternalMerges(ctx)
		if rt.Feedback != nil {
			if err := rt.Feedback(ctx); err != nil && ctx.Err() == nil {
				log.Printf("human feedback: %v", err)
			}
		}
		if err := rt.heartbeat(ctx); err != nil && ctx.Err() == nil {
			log.Printf("heartbeat: %v", err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// waitNotices emits the once-per-episode informational notice for every wait
// that accumulated its horizon (issue #454). The trigger runs on the observe
// loop, which knows neither capacity nor drain: a parked wait holds no slot
// and no drain state changes who has been waiting, and the store's episode
// stamp keeps restarts and event replays from repeating the notice. Live
// executions keep their ownership — the notice reads and stamps episodes and
// never claims, parks or cancels anything.
func (rt *Runtime) waitNotices(ctx context.Context) {
	noticed, err := rt.Repos.Store.NoticeDueExternalWaits(ctx, time.Now().UTC(), rt.waitNoticeHorizon())
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("external wait notices: %s", github.SummarizeDiagnostic(err.Error()))
		}
		return
	}
	for _, task := range noticed {
		log.Printf("task %s: external wait notice after %s: %s", task.ID,
			task.WaitEpisode.Phase, github.SummarizeDiagnostic(task.WaitEpisode.Reason))
	}
}

// waitNoticeHorizon reports the notice threshold; the field indirection keeps
// the default honest while tests pin a shorter horizon with a real clock.
func (rt *Runtime) waitNoticeHorizon() time.Duration {
	if rt.noticeHorizon > 0 {
		return rt.noticeHorizon
	}
	return waitNoticeHorizon
}

func (rt *Runtime) pollExternalMerges(ctx context.Context) {
	if rt.ObserveExternalMerge == nil {
		return
	}
	passCtx, stopPass := context.WithTimeout(ctx, externalMergePassLimit)
	defer stopPass()
	readCtx, cancel := context.WithTimeout(passCtx, externalMergeTimeout)
	tasks, err := rt.Repos.Store.ExternalMergeCandidates(readCtx)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("external merge polling: list waiting tasks: %s", github.SummarizeDiagnostic(err.Error()))
		}
		return
	}
	// A pass that exhausts its time budget resumes after the last candidate
	// visited, so slow reads at the start cannot starve later tasks.
	afterID, afterAt := rt.externalMergeAfterID, rt.externalMergeAfterAt
	start := sort.Search(len(tasks), func(i int) bool {
		return tasks[i].CreatedAt.After(afterAt) ||
			(tasks[i].CreatedAt.Equal(afterAt) && tasks[i].ID > afterID)
	})
	for offset := range tasks {
		if passCtx.Err() != nil {
			return
		}
		task := tasks[(start+offset)%len(tasks)]
		rt.externalMergeAfterID, rt.externalMergeAfterAt = task.ID, task.CreatedAt
		if _, live := rt.liveTasks.Load(task.ID); live {
			continue
		}
		pollCtx, cancel := context.WithTimeout(passCtx, externalMergeTimeout)
		err := rt.ObserveExternalMerge(pollCtx, task)
		cancel()
		if err != nil && !errors.Is(err, store.ErrConflict) && ctx.Err() == nil {
			log.Printf("external merge polling for %s: %s", task.ID, github.SummarizeDiagnostic(err.Error()))
		}
	}
}

// heartbeat uses the same resolved slot settings as the scheduler and the
// node-info API: the persisted max_concurrent_tasks override when set, the
// configured fallback otherwise, and zero effective capacity while draining.
func (rt *Runtime) heartbeat(ctx context.Context) error {
	used, err := rt.Repos.Store.ActiveCount(ctx)
	if err != nil {
		return err
	}
	settings, err := rt.Repos.Store.NodeSettings(ctx, rt.MaxConcurrentTasks)
	if err != nil {
		return err
	}
	capacity := settings.Capacity
	if settings.Draining {
		capacity = 0
	}
	return rt.Repos.Store.AppendEvent(ctx, "node.heartbeat", "", map[string]any{
		"node_id": rt.Repos.Config.NodeID, "healthy": true,
		"slots":      map[string]int{"used": used, "capacity": capacity},
		"draining":   settings.Draining,
		"drain_mode": settings.DrainMode,
		"ts":         time.Now().UTC(),
	})
}
