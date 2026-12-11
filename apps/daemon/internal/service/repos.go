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

// reloadState is shared by every copy of a reloadable Repos. hotMu guards
// hot configuration reads that must stay consistent across a final write
// admission; admissionMu keeps the scheduler's existing ordering against the
// single SQLite connection. Readers use the atomic baseline directly.
type reloadState struct {
	// hotMu is the hot read/write guard. Publishers take the write lock;
	// consumers settling a final write admission or a feedback decision take
	// the read lock before resolving or entering SQLite, never from inside a
	// store transaction, and never across an actual remote write.
	hotMu sync.RWMutex
	// admissionMu serializes publications and scheduler claims around the
	// single SQLite connection.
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
// Repos constructed as literals retain their static configuration. The swap
// builds on the current effective baseline, so an earlier hot snapshot's
// protection lists and queue tuning survive.
func (r Repos) PublishFileCaps(caps map[string]int) {
	if r.reload == nil {
		return
	}
	// Lock order matches ApplyHotSettings: hot write guard first, then the
	// scheduler admission mutex, preserving the historical ordering in which
	// claims never interleave with a caps publication.
	r.reload.hotMu.Lock()
	defer r.reload.hotMu.Unlock()
	r.reload.admissionMu.Lock()
	defer r.reload.admissionMu.Unlock()
	r.publishFileCaps(caps)
}

// publishFileCaps performs the baseline swap. The caller holds the hot
// write guard (hotMu); the exported entries also hold admissionMu so the
// publication keeps its historical ordering against scheduler claims.
// The swap builds on the current effective baseline, so protected lists and
// queue tuning published by an earlier hot snapshot survive a later
// caps-only publication.
func (r Repos) publishFileCaps(caps map[string]int) {
	current := r.fileConfig()
	next := current
	next.Repos = append([]config.Repo(nil), current.Repos...)
	for i := range next.Repos {
		next.Repos[i].MaxActiveTasks = caps[strings.ToLower(strings.TrimSpace(next.Repos[i].Repo))]
	}
	r.reload.baseline.Store(&next)
}

// ApplyHotSettings applies validated settings to a reloadable Repos. Claims
// see the node capacity, file caps, protection lists and queue tuning change
// together after a successful commit; a persistence failure publishes
// nothing, so the prior full in-memory effective configuration survives; a
// settings.Baseline snapshot, when present, is published as-is before the
// guards are released.
//
// Lock order: hot write guard first, then the scheduler admission mutex, and
// only then the single SQLite connection. Consumers hold the hot read guard
// alone before SQLite, and claims hold the admission mutex alone, so no path
// ever acquires the two guards in the opposite order.
func (r Repos) ApplyHotSettings(ctx context.Context, settings config.HotSettings) error {
	if r.reload == nil {
		return errors.New("hot settings require Repos created by NewRepos")
	}
	r.reload.hotMu.Lock()
	defer r.reload.hotMu.Unlock()
	// Both reloads and claims take admissionMu before entering SQLite.
	r.reload.admissionMu.Lock()
	defer r.reload.admissionMu.Unlock()
	if err := r.Store.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeCapacity(settings.Capacity) }); err != nil {
		return err
	}
	if settings.Baseline != nil {
		r.reload.baseline.Store(settings.Baseline)
		return nil
	}
	r.publishFileCaps(settings.RepoCaps)
	return nil
}

// Baseline returns the effective configuration snapshot that hot reloads
// resolve against and ApplyHotSettings publishes atomically. The value must
// be treated as immutable.
func (r Repos) Baseline() config.Config {
	return r.fileConfig()
}

// MergeQueueSettings reports the node-level merge-queue check budget and the
// repo's queue tuning from one immutable baseline read. It never queries the
// database or remotes, so it is safe to call while a hot guard is held or a
// store transaction is open. The returned queue is a private copy; a repo
// without a pinned queue reports nil. Callers that need the values to stay
// fixed across further reads or through a final write admission take
// LockHotSettings first.
func (r Repos) MergeQueueSettings(repo string) (int, *config.GitMergeQueue) {
	cfg := r.fileConfig()
	base, ok := cfg.FindRepo(repo)
	if !ok || base.GitMergeQueue == nil {
		return cfg.GitMergeQueueMaxChecks, nil
	}
	queue := *base.GitMergeQueue
	return cfg.GitMergeQueueMaxChecks, &queue
}

// LockHotSettings locks the hot configuration against concurrent reloads and
// returns the unlock function. It shares the hot read guard that publishers
// exclude with their write lock, so several consumers may settle final write
// admissions or feedback decisions concurrently while a reload waits. Take
// the guard before resolving repositories or entering SQLite, never from
// inside a store transaction (the single connection must stay
// deadlock-free), and release it before admitting an actual remote write —
// scheduler claims do not take this guard, so holding it never blocks or
// serializes admissions. Repos without reload state return a no-op.
func (r Repos) LockHotSettings() func() {
	if r.reload == nil {
		return func() {}
	}
	r.reload.hotMu.RLock()
	return r.reload.hotMu.RUnlock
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
