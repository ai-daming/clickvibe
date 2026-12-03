package service

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type Runtime struct {
	Repos              Repos
	Discover           func(context.Context, config.Repo) error
	Feedback           func(context.Context) error
	Execute            func(context.Context, store.Task) error
	Maintain           func(context.Context)
	MaxConcurrentTasks int
	Interval           time.Duration
	scanSignals        map[string]chan struct{}
}

func NewRuntime(repos Repos) *Runtime {
	rt := &Runtime{
		Repos: repos, MaxConcurrentTasks: repos.Config.MaxConcurrentTasks,
		Interval:    time.Duration(repos.Config.PollIntervalSeconds) * time.Second,
		scanSignals: make(map[string]chan struct{}, len(repos.Config.Repos)),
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

func (rt *Runtime) Start(ctx context.Context) <-chan struct{} {
	var group sync.WaitGroup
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
		scheduler.Dispatch(ctx, rt.Repos.Store, rt.MaxConcurrentTasks, rt.repoLimits, rt.Execute)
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

func (rt *Runtime) repoLimits(ctx context.Context) ([]store.RepoLimit, error) {
	repos, err := rt.Repos.All(ctx)
	if err != nil {
		return nil, err
	}
	limits := make([]store.RepoLimit, 0, len(repos))
	for _, repo := range repos {
		if repo.Enabled {
			limits = append(limits, store.RepoLimit{Repo: repo.Repo, Limit: repo.MaxConcurrencyPerRepo})
		}
	}
	return limits, nil
}

func (rt *Runtime) observe(ctx context.Context) {
	ticker := time.NewTicker(rt.Interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if rt.Feedback != nil {
			if err := rt.Feedback(ctx); err != nil && ctx.Err() == nil {
				log.Printf("human feedback: %v", err)
			}
		}
		if rt.Repos.Config.ControlAPI.Enabled {
			err := rt.heartbeat(ctx)
			if err != nil && ctx.Err() == nil {
				log.Printf("heartbeat: %v", err)
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (rt *Runtime) heartbeat(ctx context.Context) error {
	used, err := rt.Repos.Store.ActiveCount(ctx)
	if err != nil {
		return err
	}
	return rt.Repos.Store.AppendEvent(ctx, "node.heartbeat", "", map[string]any{
		"node_id": rt.Repos.Config.NodeID, "healthy": true,
		"slots": map[string]int{"used": used, "capacity": rt.MaxConcurrentTasks},
		"ts":    time.Now().UTC(),
	})
}
