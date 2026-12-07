package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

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
	MergePolicy               string       `json:"merge_policy"`
	Roles                     config.Roles `json:"roles"`
	RequiredLabel             string       `json:"required_label"`
	GitHubCommentFeedback     bool         `json:"github_comment_feedback"`
	MaxWorkersPerTask         int          `json:"max_workers_per_task"`
	WorkerTurnTimeoutMinutes  int          `json:"worker_turn_timeout_minutes"`
	MaxConsecutiveDesignTrips int          `json:"max_consecutive_design_trips"`
	Enabled                   bool         `json:"enabled"`
}

func persistedConfig(repo config.Repo) ([]byte, error) {
	return json.Marshal(hotConfig{
		MergePolicy: repo.MergePolicy, Roles: repo.Roles, RequiredLabel: repo.RequiredLabel,
		GitHubCommentFeedback:     repo.GitHubCommentFeedback,
		MaxWorkersPerTask:         repo.MaxWorkersPerTask,
		WorkerTurnTimeoutMinutes:  repo.WorkerTurnTimeoutMinutes,
		MaxConsecutiveDesignTrips: repo.MaxConsecutiveDesignTrips,
		Enabled:                   repo.Enabled,
	})
}

func tag(payload []byte) string {
	hash := sha256.Sum256(payload)
	return fmt.Sprintf("\"%x\"", hash)
}

// IsStrongRepoETag reports whether s is a single strong HTTP entity tag.
// The syntax is byte-oriented and permits obs-text (0x80-0xff).
func IsStrongRepoETag(s string) bool {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		if b := s[i]; b <= ' ' || b == '"' || b == 0x7f {
			return false
		}
	}
	return true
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
	etag := override.ETag
	// Expose ASCII tags so clients can send the JSON value back byte-for-byte
	// in a Fetch If-Match header.
	if !IsStrongRepoETag(etag) || strings.IndexFunc(etag, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		etag = tag(override.Payload)
	}
	return repo, etag, err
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
	// The store compares the raw token, which may differ from the exposed tag.
	err = tx.PutOverride(base.Repo, overlay.ETag, store.Override{Payload: data, ETag: next})
	return updated, next, err
}

var ErrInvalidConfig = errors.New("invalid repository configuration")
