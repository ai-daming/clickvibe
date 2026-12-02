package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type Repos struct {
	Config config.Config
	Store  *store.Store
}

func (r Repos) Get(ctx context.Context, name string) (config.Repo, string, error) {
	base, ok := r.Config.FindRepo(name)
	if !ok {
		return config.Repo{}, "", store.ErrNotFound
	}
	overlay, err := r.Store.Override(ctx, base.Repo)
	return withOverride(base, overlay, err)
}

func (r Repos) Resolve(ctx context.Context, name string) (config.Repo, error) {
	repo, _, err := r.Get(ctx, name)
	return repo, err
}

func (r Repos) All(ctx context.Context) ([]config.Repo, error) {
	repos := make([]config.Repo, 0, len(r.Config.Repos))
	for _, base := range r.Config.Repos {
		repo, err := r.Resolve(ctx, base.Repo)
		if err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

type hotConfig struct {
	MergePolicy              string           `json:"merge_policy"`
	Roles                    config.Roles     `json:"roles"`
	Admission                config.Admission `json:"admission"`
	FeedbackChannels         []string         `json:"feedback_channels"`
	MaxConcurrencyPerRepo    int              `json:"max_concurrency_per_repo"`
	MaxWorkersPerTask        int              `json:"max_workers_per_task"`
	MaxTaskDurationMinutes   int              `json:"max_task_duration_minutes"`
	MaxTaskTurns             int              `json:"max_task_turns"`
	WorkerIdleTimeoutMinutes int              `json:"worker_idle_timeout_minutes"`
	WorkerTurnTimeoutMinutes int              `json:"worker_turn_timeout_minutes"`
	Enabled                  bool             `json:"enabled"`
}

func persistedConfig(repo config.Repo) ([]byte, error) {
	return json.Marshal(hotConfig{
		MergePolicy: repo.MergePolicy, Roles: repo.Roles, Admission: repo.Admission,
		FeedbackChannels: repo.FeedbackChannels, MaxConcurrencyPerRepo: repo.MaxConcurrencyPerRepo,
		MaxWorkersPerTask:        repo.MaxWorkersPerTask,
		MaxTaskDurationMinutes:   repo.MaxTaskDurationMinutes,
		MaxTaskTurns:             repo.MaxTaskTurns,
		WorkerIdleTimeoutMinutes: repo.WorkerIdleTimeoutMinutes,
		WorkerTurnTimeoutMinutes: repo.WorkerTurnTimeoutMinutes,
		Enabled:                  repo.Enabled,
	})
}

func tag(payload []byte) string {
	hash := sha256.Sum256(payload)
	return fmt.Sprintf("\"%x\"", hash)
}

func withOverride(base config.Repo, override store.Override, err error) (config.Repo, string, error) {
	if errors.Is(err, store.ErrNotFound) {
		payload, err := persistedConfig(base)
		return base, tag(payload), err
	}
	if err != nil {
		return config.Repo{}, "", err
	}
	repo, err := base.WithOverride(override.Payload)
	return repo, override.ETag, err
}

func (r Repos) Update(_ context.Context, tx *store.Tx, name, expected string, payload []byte) (config.Repo, string, error) {
	base, ok := r.Config.FindRepo(name)
	if !ok {
		return config.Repo{}, "", store.ErrNotFound
	}
	overlay, err := tx.Override(base.Repo)
	current, etag, err := withOverride(base, overlay, err)
	if err != nil {
		return config.Repo{}, "", err
	}
	if etag != expected {
		return config.Repo{}, "", store.ErrConflict
	}
	updated, err := current.WithOverride(payload)
	if err != nil {
		return config.Repo{}, "", fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	data, err := persistedConfig(updated)
	if err != nil {
		return config.Repo{}, "", err
	}
	next := tag(data)
	err = tx.PutOverride(base.Repo, overlay.ETag, store.Override{Payload: data, ETag: next})
	return updated, next, err
}

var ErrInvalidConfig = errors.New("invalid repository configuration")
