package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// reloadState is shared by every copy of a reloadable Repos. The mutex
// orders reloads against claims. Readers use the atomic baseline directly.
type reloadState struct {
	admissionMu sync.Mutex
	baseline    atomic.Pointer[config.Config]
}

type Repos struct {
	Config config.Config
	Store  *store.Store
	reload *reloadState // nil for static Repos
}

// NewRepos enables file-cap reloads for the returned Repos and its value copies.
func NewRepos(cfg config.Config, db *store.Store) Repos {
	return Repos{Config: cfg, Store: db, reload: new(reloadState)}
}

// PublishFileCaps replaces the baseline caps of the startup-managed repos.
// Repos constructed as literals retain their static configuration.
func (r Repos) PublishFileCaps(caps map[string]int) {
	if r.reload == nil {
		return
	}
	r.reload.admissionMu.Lock()
	defer r.reload.admissionMu.Unlock()
	r.publishFileCaps(caps)
}

// publishFileCaps performs the baseline swap. The caller holds admissionMu.
func (r Repos) publishFileCaps(caps map[string]int) {
	next := r.Config
	next.Repos = append([]config.Repo(nil), r.Config.Repos...)
	for i := range next.Repos {
		next.Repos[i].MaxActiveTasks = caps[strings.ToLower(strings.TrimSpace(next.Repos[i].Repo))]
	}
	r.reload.baseline.Store(&next)
}

// ApplyHotSettings applies validated settings to a reloadable Repos. Claims
// see the node capacity and file caps change together after a successful commit.
func (r Repos) ApplyHotSettings(ctx context.Context, settings config.HotSettings) error {
	if r.reload == nil {
		return errors.New("hot settings require Repos created by NewRepos")
	}
	// Both reloads and claims take admissionMu before entering SQLite.
	r.reload.admissionMu.Lock()
	defer r.reload.admissionMu.Unlock()
	if err := r.Store.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeCapacity(settings.Capacity) }); err != nil {
		return err
	}
	r.publishFileCaps(settings.RepoCaps)
	return nil
}

func (r Repos) fileConfig() config.Config {
	if r.reload != nil {
		if cfg := r.reload.baseline.Load(); cfg != nil {
			return *cfg
		}
	}
	return r.Config
}

func (r Repos) Get(ctx context.Context, name string) (config.Repo, string, error) {
	base, ok := r.fileConfig().FindRepo(name)
	if !ok {
		return config.Repo{}, "", store.ErrNotFound
	}
	overlay, err := r.Store.Override(ctx, base.Repo)
	hasOverride := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return config.Repo{}, "", fmt.Errorf("%w: %w", config.ErrRepoConfigStorage, err)
	}
	repo, etag, _, err := withOverride(base, overlay, err)
	if err != nil && hasOverride {
		err = fmt.Errorf("%w: %w", config.ErrInvalidSavedRepoOverride, err)
	}
	return repo, etag, err
}

func (r Repos) Resolve(ctx context.Context, name string) (config.Repo, error) {
	repo, _, err := r.Get(ctx, name)
	return repo, err
}

func (r Repos) All(ctx context.Context) ([]config.Repo, error) {
	return r.all(func(name string) (store.Override, error) { return r.Store.Override(ctx, name) })
}

func (r Repos) all(override func(string) (store.Override, error)) ([]config.Repo, error) {
	baselines := r.fileConfig().Repos
	repos := make([]config.Repo, 0, len(baselines))
	for _, base := range baselines {
		overlay, err := override(base.Repo)
		repo, _, _, err := withOverride(base, overlay, err)
		if err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

type hotConfig struct {
	BaseBranch                string       `json:"base_branch,omitempty"`
	MergePolicy               string       `json:"merge_policy"`
	Roles                     config.Roles `json:"roles"`
	RequiredLabel             string       `json:"required_label"`
	GitHubCommentFeedback     bool         `json:"github_comment_feedback"`
	MaxWorkersPerTask         int          `json:"max_workers_per_task"`
	MaxActiveTasks            *int         `json:"max_active_tasks,omitempty"`
	WorkerTurnTimeoutMinutes  int          `json:"worker_turn_timeout_minutes"`
	MaxConsecutiveDesignTrips int          `json:"max_consecutive_design_trips"`
	Enabled                   bool         `json:"enabled"`
}

func persistedConfig(repo config.Repo, fields config.RepoOverrideFields) ([]byte, error) {
	return json.Marshal(hotConfig{
		BaseBranch:  fields.BaseBranch,
		MergePolicy: repo.MergePolicy, Roles: repo.Roles, RequiredLabel: repo.RequiredLabel,
		GitHubCommentFeedback:     repo.GitHubCommentFeedback,
		MaxWorkersPerTask:         repo.MaxWorkersPerTask,
		MaxActiveTasks:            fields.MaxActiveTasks,
		WorkerTurnTimeoutMinutes:  repo.WorkerTurnTimeoutMinutes,
		MaxConsecutiveDesignTrips: repo.MaxConsecutiveDesignTrips,
		Enabled:                   repo.Enabled,
	})
}

func tag(payload []byte) string {
	hash := sha256.Sum256(payload)
	return fmt.Sprintf("\"%x\"", hash)
}

// Inherited settings can change the effective configuration without a write
// to the override row. The row's version is still the token used by SQLite.
func repoETag(version string, fields config.RepoOverrideFields, repo config.Repo) string {
	if fields.BaseBranch == "" {
		version = tag(fmt.Appendf(nil, "%s\x00base_branch=%s", version, repo.BaseBranch))
	}
	if fields.MaxActiveTasks == nil && repo.MaxActiveTasks > 0 {
		version = tag(fmt.Appendf(nil, "%s\x00max_active_tasks=%d", version, repo.MaxActiveTasks))
	}
	return version
}

func withOverride(base config.Repo, override store.Override, err error) (config.Repo, string, config.RepoOverrideFields, error) {
	var inherited config.RepoOverrideFields
	if errors.Is(err, store.ErrNotFound) {
		payload, err := persistedConfig(base, inherited)
		return base, repoETag(tag(payload), inherited, base), inherited, err
	}
	if err != nil {
		return config.Repo{}, "", inherited, err
	}
	repo, fields, err := base.WithOverrideFields(override.Payload)
	if err != nil {
		return config.Repo{}, "", inherited, err
	}
	etag := override.ETag
	// Expose ASCII tags so clients can send the JSON value back byte-for-byte
	// in a Fetch If-Match header.
	if !config.IsStrongRepoETag(etag) || strings.IndexFunc(etag, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		etag = tag(override.Payload)
	}
	return repo, repoETag(etag, fields, repo), fields, nil
}

func (r Repos) Update(_ context.Context, tx *store.Tx, name, expected string, payload []byte) (config.Repo, string, error) {
	base, ok := r.fileConfig().FindRepo(name)
	if !ok {
		return config.Repo{}, "", store.ErrNotFound
	}
	overlay, err := tx.Override(base.Repo)
	current, etag, fields, err := withOverride(base, overlay, err)
	if err != nil {
		return config.Repo{}, "", err
	}
	if etag != expected {
		return config.Repo{}, "", store.ErrConflict
	}
	updated, supplied, err := current.WithOverrideUpdate(payload)
	if err != nil {
		return config.Repo{}, "", fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if supplied.MaxActiveTasks != nil {
		fields.MaxActiveTasks = supplied.MaxActiveTasks
	}
	if supplied.BaseBranch != "" {
		fields.BaseBranch = supplied.BaseBranch
	}
	data, err := persistedConfig(updated, fields)
	if err != nil {
		return config.Repo{}, "", err
	}
	next := tag(data)
	// The store compares the raw token, which may differ from the exposed tag.
	err = tx.PutOverride(base.Repo, overlay.ETag, store.Override{Payload: data, ETag: next})
	return updated, repoETag(next, fields, updated), err
}

var ErrInvalidConfig = errors.New("invalid repository configuration")
