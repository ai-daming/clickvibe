// Package config implements JSON configuration loading for the ClickVibe
// daemon: top-level defaults, per-repo member-level overrides, named
// environment-variable secret resolution, and startup skill validation.
//
// Configuration parsing is deliberately separated from filesystem startup
// validation: Parse/Load only interpret JSON; ValidateSkills checks that the
// canonical reviewer skill directory exists when the service starts, and
// ControlConfig.ValidateStartup enforces that the control API token is
// present when the control API is enabled.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Backend names accepted for role configuration.
const (
	BackendPi     = "pi"
	BackendCodex  = "codex"
	BackendClaude = "claude"
	BackendACP    = "acp"
)

// validBackends is the set of allowed role backend values.
var validBackends = map[string]bool{
	BackendPi: true, BackendCodex: true, BackendClaude: true, BackendACP: true,
}

// Canonical reviewer skill directory name required at startup.
const ReviewerSkillDir = "clickvibe-pr-analyze"

// Valid enumerated values.
var (
	validMergePolicies = map[string]bool{
		"manual":        true,
		"auto-if-green": true,
	}
	validAdmissionModes = map[string]bool{
		"all_open": true,
		"label":    true,
	}
	validFeedbackChannels = map[string]bool{
		"control_api":    true,
		"github_comment": true,
	}
)

// Default control API settings used when the control_api section is omitted.
const (
	DefaultControlHost    = "127.0.0.1"
	DefaultControlPort    = 7857
	DefaultTokenEnv       = "CLICKVIBE_DAEMON_TOKEN"
	DefaultEventRetention = 10000
)

// Role selects a backend/model pair for one agent role.
type Role struct {
	Backend string `json:"backend"`
	Model   string `json:"model"`
}

// Roles assigns backends to the three agent roles.
type Roles struct {
	Lead     Role `json:"lead"`
	Worker   Role `json:"worker"`
	Reviewer Role `json:"reviewer"`
}

// rolesDoc reads existing configuration and persisted overrides from v1.
type rolesDoc struct {
	Roles
	Orchestrator Role `json:"orchestrator"`
}

// Admission controls which issues the daemon picks up.
type Admission struct {
	Mode                string   `json:"mode"`
	RequiredLabel       string   `json:"required_label,omitempty"`
	IgnoreLabels        []string `json:"ignore_labels"`
	IgnoreTitlePrefixes []string `json:"ignore_title_prefixes"`
	IgnoreBodyMarker    string   `json:"ignore_body_marker"`
}

// Repo is the fully-resolved per-repository configuration. Defaults are
// applied on top of the top-level "defaults" block; repo entries may
// sparsely override any member.
type Repo struct {
	Repo                     string    `json:"repo"`
	GHConfigDir              string    `json:"gh_config_dir,omitempty"`
	BaseBranch               string    `json:"base_branch"`
	MergePolicy              string    `json:"merge_policy"`
	Enabled                  bool      `json:"enabled"`
	MaxConcurrencyPerRepo    int       `json:"max_concurrency_per_repo"`
	MaxWorkersPerTask        int       `json:"max_workers_per_task"`
	MaxTaskDurationMinutes   int       `json:"max_task_duration_minutes"`
	MaxTaskTurns             int       `json:"max_task_turns"`
	WorkerIdleTimeoutMinutes int       `json:"worker_idle_timeout_minutes"`
	WorkerTurnTimeoutMinutes int       `json:"worker_turn_timeout_minutes"`
	WorktreeSetupCmd         string    `json:"worktree_setup_cmd,omitempty"`
	MaxReviewRounds          int       `json:"max_review_rounds"`
	Admission                Admission `json:"admission"`
	FeedbackChannels         []string  `json:"feedback_channels"`
	AuthorizedResponders     []string  `json:"authorized_responders"`
	Roles                    Roles     `json:"roles"`
}

// ControlConfig configures the control HTTP API. Token is resolved from the
// named environment variable and is never serialized back to JSON.
type ControlConfig struct {
	Enabled        bool   `json:"enabled"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	TokenEnv       string `json:"token_env"`
	EventRetention int    `json:"event_retention"`

	// Token is resolved from the environment variable named by TokenEnv.
	// It is excluded from JSON responses and persisted settings.
	Token string `json:"-"`
}

// ValidateStartup enforces runtime requirements for the control API entry
// point. It is called explicitly by the daemon startup path; Parse/Load do
// not require the token so that --status and offline CLI tooling can decode
// configuration without the secret. The error reports the environment
// variable name only, never any secret value.
func (c ControlConfig) ValidateStartup() error {
	if !c.Enabled {
		return nil
	}
	if c.TokenEnv == "" {
		return fmt.Errorf("config: control_api.token_env is required when enabled")
	}
	if c.Token == "" {
		return fmt.Errorf("config: control_api enabled but environment variable %s is not set or empty", c.TokenEnv)
	}
	return nil
}

// Config is the top-level daemon configuration.
type Config struct {
	NodeID              string        `json:"node_id"`
	Database            string        `json:"database"`
	WorkRoot            string        `json:"work_root"`
	LogRoot             string        `json:"log_root"`
	LogRetentionDays    int           `json:"log_retention_days"`
	SkillsDir           string        `json:"skills_dir"`
	Workers             int           `json:"workers"`
	PollIntervalSeconds int           `json:"poll_interval_seconds"`
	ControlAPI          ControlConfig `json:"control_api"`
	Repos               []Repo        `json:"repos"`
}

// defaultsDoc mirrors the top-level "defaults" block in JSON. Pointer and
// slice members distinguish omission from false, zero, and an explicitly
// empty array: a nil slice means "not set" (inherit), while a non-nil slice
// (including empty) replaces the inherited value.
type defaultsDoc struct {
	GHConfigDir              string        `json:"gh_config_dir,omitempty"`
	BaseBranch               string        `json:"base_branch,omitempty"`
	MergePolicy              string        `json:"merge_policy,omitempty"`
	Enabled                  *bool         `json:"enabled,omitempty"`
	MaxConcurrencyPerRepo    *int          `json:"max_concurrency_per_repo,omitempty"`
	MaxWorkersPerTask        *int          `json:"max_workers_per_task,omitempty"`
	MaxTaskDurationMinutes   *int          `json:"max_task_duration_minutes,omitempty"`
	MaxTaskTurns             *int          `json:"max_task_turns,omitempty"`
	WorkerIdleTimeoutMinutes *int          `json:"worker_idle_timeout_minutes,omitempty"`
	WorkerTurnTimeoutMinutes *int          `json:"worker_turn_timeout_minutes,omitempty"`
	WorktreeSetupCmd         *string       `json:"worktree_setup_cmd,omitempty"`
	MaxReviewRounds          *int          `json:"max_review_rounds,omitempty"`
	Admission                *admissionDoc `json:"admission,omitempty"`
	FeedbackChannels         []string      `json:"feedback_channels,omitempty"`
	AuthorizedResponders     []string      `json:"authorized_responders,omitempty"`
	Roles                    *rolesDoc     `json:"roles,omitempty"`

	// Repo is parsed only so we can reject it: the defaults block must not
	// define a shared default repo identifier.
	Repo string `json:"repo,omitempty"`
}

// hotOverrideDoc is the only set of members accepted in an HTTP override
// payload (sections 3.2 and 8): merge_policy, roles, admission,
// feedback_channels, max_concurrency_per_repo, max_workers_per_task, enabled. All other members,
// including gh_config_dir, repo, base_branch, authorized_responders and
// max_review_rounds, are rejected.
type hotOverrideDoc struct {
	Enabled                  *bool         `json:"enabled,omitempty"`
	MergePolicy              *string       `json:"merge_policy,omitempty"`
	MaxConcurrencyPerRepo    *int          `json:"max_concurrency_per_repo,omitempty"`
	MaxWorkersPerTask        *int          `json:"max_workers_per_task,omitempty"`
	MaxTaskDurationMinutes   *int          `json:"max_task_duration_minutes,omitempty"`
	MaxTaskTurns             *int          `json:"max_task_turns,omitempty"`
	WorkerIdleTimeoutMinutes *int          `json:"worker_idle_timeout_minutes,omitempty"`
	WorkerTurnTimeoutMinutes *int          `json:"worker_turn_timeout_minutes,omitempty"`
	Admission                *admissionDoc `json:"admission,omitempty"`
	FeedbackChannels         []string      `json:"feedback_channels,omitempty"`
	Roles                    *rolesDoc     `json:"roles,omitempty"`
}

// admissionDoc distinguishes a missing field from an explicit empty override.
type admissionDoc struct {
	Mode                *string  `json:"mode"`
	RequiredLabel       *string  `json:"required_label"`
	IgnoreLabels        []string `json:"ignore_labels"`
	IgnoreTitlePrefixes []string `json:"ignore_title_prefixes"`
	IgnoreBodyMarker    *string  `json:"ignore_body_marker"`
}

// rawDoc is the raw JSON document shape used during parsing.
type rawDoc struct {
	NodeID              string            `json:"node_id"`
	Database            string            `json:"database"`
	WorkRoot            string            `json:"work_root"`
	LogRoot             string            `json:"log_root"`
	LogRetentionDays    *int              `json:"log_retention_days"`
	SkillsDir           string            `json:"skills_dir"`
	Workers             *int              `json:"workers"`
	PollIntervalSeconds *int              `json:"poll_interval_seconds"`
	ControlAPI          *controlDoc       `json:"control_api"`
	Defaults            *defaultsDoc      `json:"defaults"`
	Repos               []json.RawMessage `json:"repos"`
}

// controlDoc mirrors ControlConfig for parsing (Token resolved separately).
type controlDoc struct {
	Enabled        *bool  `json:"enabled,omitempty"`
	Host           string `json:"host,omitempty"`
	Port           *int   `json:"port,omitempty"`
	TokenEnv       string `json:"token_env,omitempty"`
	EventRetention *int   `json:"event_retention,omitempty"`
}

// Load reads the config file at path and parses it.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	return Parse(data)
}

// Parse parses JSON configuration, applies defaults, resolves repo overrides
// and the control token from its named environment variable. The token may
// legitimately be absent here; ControlConfig.ValidateStartup enforces its
// presence for the daemon entry point.
func Parse(data []byte) (Config, error) {
	var raw rawDoc
	if err := json.Unmarshal(data, &raw); err != nil {
		return Config{}, fmt.Errorf("config: parse json: %w", err)
	}

	cfg := Config{
		NodeID:    strings.TrimSpace(raw.NodeID),
		Database:  strings.TrimSpace(raw.Database),
		WorkRoot:  strings.TrimSpace(raw.WorkRoot),
		LogRoot:   strings.TrimSpace(raw.LogRoot),
		SkillsDir: strings.TrimSpace(raw.SkillsDir),
	}
	if cfg.NodeID == "" {
		return Config{}, fmt.Errorf("config: node_id is required")
	}
	if cfg.Database == "" {
		return Config{}, fmt.Errorf("config: database is required")
	}
	if cfg.WorkRoot == "" {
		return Config{}, fmt.Errorf("config: work_root is required")
	}
	if cfg.LogRoot == "" {
		cfg.LogRoot = filepath.Join(filepath.Dir(cfg.Database), "logs")
	}
	cfg.LogRetentionDays = 30
	if raw.LogRetentionDays != nil {
		if *raw.LogRetentionDays <= 0 || int64(*raw.LogRetentionDays) > math.MaxInt64/int64(24*time.Hour) {
			return Config{}, fmt.Errorf("config: log_retention_days is outside the supported positive range")
		}
		cfg.LogRetentionDays = *raw.LogRetentionDays
	}
	if cfg.SkillsDir == "" {
		return Config{}, fmt.Errorf("config: skills_dir is required")
	}
	cfg.Workers = 3
	if raw.Workers != nil {
		if *raw.Workers <= 0 {
			return Config{}, fmt.Errorf("config: workers must be > 0")
		}
		cfg.Workers = *raw.Workers
	}
	cfg.PollIntervalSeconds = 60
	if raw.PollIntervalSeconds != nil {
		if *raw.PollIntervalSeconds <= 0 {
			return Config{}, fmt.Errorf("config: poll_interval_seconds must be > 0")
		}
		cfg.PollIntervalSeconds = *raw.PollIntervalSeconds
	}

	var err error
	cfg.ControlAPI, err = parseControl(raw.ControlAPI)
	if err != nil {
		return Config{}, err
	}
	if cfg.ControlAPI.TokenEnv != "" {
		cfg.ControlAPI.Token = strings.TrimSpace(os.Getenv(cfg.ControlAPI.TokenEnv))
	}

	if raw.Defaults != nil && strings.TrimSpace(raw.Defaults.Repo) != "" {
		return Config{}, fmt.Errorf("config: defaults must not set repo; declare each repo in repos[]")
	}

	def := resolveDefaults(raw.Defaults)

	for i, r := range raw.Repos {
		repo, err := buildRepo(def, r)
		if err != nil {
			return Config{}, fmt.Errorf("config: repos[%d]: %w", i, err)
		}
		cfg.Repos = append(cfg.Repos, repo)
	}

	// Use case-insensitive identity while retaining configured names for display.
	seen := map[string]bool{}
	for i := range cfg.Repos {
		key := canonicalRepoKey(cfg.Repos[i].Repo)
		if seen[key] {
			return Config{}, fmt.Errorf("config: duplicate repo %q (case-insensitive)", cfg.Repos[i].Repo)
		}
		seen[key] = true
	}

	return cfg, nil
}

// parseControl applies control_api defaults for unset fields. When the whole
// section is omitted the control API defaults to enabled on localhost with
// the documented token environment name and event retention.
func parseControl(raw *controlDoc) (ControlConfig, error) {
	c := ControlConfig{
		Enabled:        true,
		Host:           DefaultControlHost,
		Port:           DefaultControlPort,
		TokenEnv:       DefaultTokenEnv,
		EventRetention: DefaultEventRetention,
	}
	if raw == nil {
		return validateControl(c)
	}
	if raw.Enabled != nil {
		c.Enabled = *raw.Enabled
	}
	if strings.TrimSpace(raw.Host) != "" {
		c.Host = strings.TrimSpace(raw.Host)
	}
	if raw.Port != nil {
		c.Port = *raw.Port
	}
	if strings.TrimSpace(raw.TokenEnv) != "" {
		c.TokenEnv = strings.TrimSpace(raw.TokenEnv)
	}
	if raw.EventRetention != nil {
		c.EventRetention = *raw.EventRetention
	}
	return validateControl(c)
}

// validateControl checks port and retention bounds.
func validateControl(c ControlConfig) (ControlConfig, error) {
	if c.Port < 1 || c.Port > 65535 {
		return ControlConfig{}, fmt.Errorf("config: control_api.port must be in [1, 65535], got %d", c.Port)
	}
	if c.EventRetention <= 0 {
		return ControlConfig{}, fmt.Errorf("config: control_api.event_retention must be > 0")
	}
	return c, nil
}

// resolveDefaults turns the optional top-level defaults block into a fully
// populated Repo template.
func resolveDefaults(raw *defaultsDoc) Repo {
	def := Repo{
		BaseBranch:               "main",
		MergePolicy:              "manual",
		Enabled:                  true,
		MaxConcurrencyPerRepo:    2,
		MaxWorkersPerTask:        3,
		MaxTaskDurationMinutes:   45,
		MaxTaskTurns:             60,
		WorkerIdleTimeoutMinutes: 10,
		WorkerTurnTimeoutMinutes: 20,
		MaxReviewRounds:          3,
		Admission: Admission{
			Mode:                "all_open",
			IgnoreLabels:        []string{"clickvibe:ignore", "draft", "wontfix", "question"},
			IgnoreTitlePrefixes: []string{"[WIP]", "[Draft]"},
			IgnoreBodyMarker:    "<!-- clickvibe:ignore -->",
		},
		FeedbackChannels:     []string{"control_api", "github_comment"},
		AuthorizedResponders: []string{},
		Roles: Roles{
			Lead:     Role{Backend: BackendCodex, Model: "default"},
			Worker:   Role{Backend: BackendPi, Model: "zai/glm-5.3-flash"},
			Reviewer: Role{Backend: BackendCodex, Model: "default"},
		},
	}
	if raw == nil {
		return def
	}
	applyDefaultsOverlay(&def, raw)
	return def
}

// applyDefaultsOverlay applies a sparse defaultsDoc onto a Repo template,
// preserving unset members. Credential-bearing config (GHConfigDir) is only
// overwritten when explicitly present.
func applyDefaultsOverlay(dst *Repo, ov *defaultsDoc) {
	if ov.GHConfigDir != "" {
		dst.GHConfigDir = strings.TrimSpace(ov.GHConfigDir)
	}
	if ov.BaseBranch != "" {
		dst.BaseBranch = strings.TrimSpace(ov.BaseBranch)
	}
	if ov.MergePolicy != "" {
		dst.MergePolicy = strings.TrimSpace(ov.MergePolicy)
	}
	if ov.Enabled != nil {
		dst.Enabled = *ov.Enabled
	}
	if ov.MaxConcurrencyPerRepo != nil {
		dst.MaxConcurrencyPerRepo = *ov.MaxConcurrencyPerRepo
	}
	if ov.MaxWorkersPerTask != nil {
		dst.MaxWorkersPerTask = *ov.MaxWorkersPerTask
	}
	if ov.MaxTaskDurationMinutes != nil {
		dst.MaxTaskDurationMinutes = *ov.MaxTaskDurationMinutes
	}
	if ov.MaxTaskTurns != nil {
		dst.MaxTaskTurns = *ov.MaxTaskTurns
	}
	if ov.WorkerIdleTimeoutMinutes != nil {
		dst.WorkerIdleTimeoutMinutes = *ov.WorkerIdleTimeoutMinutes
	}
	if ov.WorkerTurnTimeoutMinutes != nil {
		dst.WorkerTurnTimeoutMinutes = *ov.WorkerTurnTimeoutMinutes
	}
	if ov.WorktreeSetupCmd != nil {
		dst.WorktreeSetupCmd = strings.TrimSpace(*ov.WorktreeSetupCmd)
	}
	if ov.MaxReviewRounds != nil {
		dst.MaxReviewRounds = *ov.MaxReviewRounds
	}
	if ov.Admission != nil {
		applyAdmissionOverlay(&dst.Admission, ov.Admission)
	}
	if ov.FeedbackChannels != nil {
		dst.FeedbackChannels = ov.FeedbackChannels
	}
	if ov.AuthorizedResponders != nil {
		dst.AuthorizedResponders = ov.AuthorizedResponders
	}
	if ov.Roles != nil {
		applyRolesOverlay(&dst.Roles, ov.Roles)
	}
}

// applyAdmissionOverlay sparsely merges admission settings.
func applyAdmissionOverlay(dst *Admission, ov *admissionDoc) {
	if ov.Mode != nil {
		dst.Mode = strings.TrimSpace(*ov.Mode)
	}
	if ov.RequiredLabel != nil {
		dst.RequiredLabel = strings.TrimSpace(*ov.RequiredLabel)
	}
	if ov.IgnoreLabels != nil {
		dst.IgnoreLabels = ov.IgnoreLabels
	}
	if ov.IgnoreTitlePrefixes != nil {
		dst.IgnoreTitlePrefixes = ov.IgnoreTitlePrefixes
	}
	if ov.IgnoreBodyMarker != nil {
		dst.IgnoreBodyMarker = *ov.IgnoreBodyMarker
	}
}

// applyRolesOverlay sparsely merges role settings.
func applyRolesOverlay(dst *Roles, ov *rolesDoc) {
	applyRoleOverlay(&dst.Lead, ov.Orchestrator)
	applyRoleOverlay(&dst.Lead, ov.Lead)
	applyRoleOverlay(&dst.Worker, ov.Worker)
	applyRoleOverlay(&dst.Reviewer, ov.Reviewer)
}

// applyRoleOverlay sparsely merges one role.
func applyRoleOverlay(dst *Role, ov Role) {
	if strings.TrimSpace(ov.Backend) != "" {
		dst.Backend = strings.TrimSpace(ov.Backend)
	}
	if strings.TrimSpace(ov.Model) != "" {
		dst.Model = strings.TrimSpace(ov.Model)
	}
}

// validRepoComponent checks the GitHub "owner" component: alphanumeric with
// internal hyphens only.
func validOwnerComponent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-':
			if i == 0 || i == len(s)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// validRepoNameComponent checks the GitHub "repo" component: ASCII URL-safe
// letters, digits, underscore, dot and hyphen; "." and ".." are rejected.
func validRepoNameComponent(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_', r == '.', r == '-':
		default:
			return false
		}
	}
	return true
}

// validateRepoComponents validates owner/name of a repo identifier.
func validateRepoComponents(repo string) error {
	owner, name, ok := splitRepo(repo)
	if !ok {
		return fmt.Errorf("repo must be owner/name, got %q", repo)
	}
	if !validOwnerComponent(owner) {
		return fmt.Errorf("repo owner %q must be alphanumeric with internal hyphens", owner)
	}
	if !validRepoNameComponent(name) {
		return fmt.Errorf("repo name %q must be ASCII letters, digits, '_', '.', '-' and not '.' or '..'", name)
	}
	return nil
}

// splitRepo splits "owner/name" on the first slash.
func splitRepo(repo string) (string, string, bool) {
	s := strings.TrimSpace(repo)
	i := strings.Index(s, "/")
	if i <= 0 || i == len(s)-1 || strings.Contains(s[i+1:], "/") {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// validateRepo validates a fully-resolved Repo configuration.
func validateRepo(r Repo) error {
	if err := validateRepoComponents(r.Repo); err != nil {
		return err
	}
	if strings.TrimSpace(r.BaseBranch) == "" {
		return fmt.Errorf("base_branch is required")
	}
	if !validMergePolicies[strings.TrimSpace(r.MergePolicy)] {
		return fmt.Errorf("merge_policy %q must be one of manual, auto-if-green", r.MergePolicy)
	}
	if r.MaxConcurrencyPerRepo <= 0 {
		return fmt.Errorf("max_concurrency_per_repo must be > 0")
	}
	if r.MaxWorkersPerTask <= 0 {
		return fmt.Errorf("max_workers_per_task must be > 0")
	}
	if r.MaxTaskDurationMinutes <= 0 || int64(r.MaxTaskDurationMinutes) > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("max_task_duration_minutes is outside the supported positive range")
	}
	if r.MaxTaskTurns <= 0 {
		return fmt.Errorf("max_task_turns must be > 0")
	}
	if r.WorkerIdleTimeoutMinutes <= 0 || int64(r.WorkerIdleTimeoutMinutes) > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("worker_idle_timeout_minutes is outside the supported positive range")
	}
	if r.WorkerTurnTimeoutMinutes <= 0 || int64(r.WorkerTurnTimeoutMinutes) > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("worker_turn_timeout_minutes is outside the supported positive range")
	}
	if r.MaxReviewRounds <= 0 {
		return fmt.Errorf("max_review_rounds must be > 0")
	}
	mode := strings.TrimSpace(r.Admission.Mode)
	if !validAdmissionModes[mode] {
		return fmt.Errorf("admission.mode %q must be one of all_open, label", r.Admission.Mode)
	}
	if mode == "label" && strings.TrimSpace(r.Admission.RequiredLabel) == "" {
		return fmt.Errorf("admission.required_label is required when mode is label")
	}
	for _, ch := range r.FeedbackChannels {
		if !validFeedbackChannels[ch] {
			return fmt.Errorf("feedback channel %q must be one of control_api, github_comment", ch)
		}
	}
	for _, entry := range []struct {
		name string
		role Role
	}{
		{"lead", r.Roles.Lead},
		{"worker", r.Roles.Worker},
		{"reviewer", r.Roles.Reviewer},
	} {
		if !validBackends[entry.role.Backend] {
			return fmt.Errorf("roles.%s.backend %q must be one of pi/codex/claude/acp", entry.name, entry.role.Backend)
		}
	}
	return nil
}

// buildRepo produces a fully-resolved Repo from the defaults template plus a
// sparse per-repo JSON override.
func buildRepo(def Repo, data []byte) (Repo, error) {
	repo := def
	if len(data) > 0 {
		var ov defaultsDoc
		if err := json.Unmarshal(data, &ov); err != nil {
			return Repo{}, fmt.Errorf("parse override: %w", err)
		}
		applyDefaultsOverlay(&repo, &ov)
		repo.Repo = strings.TrimSpace(ov.Repo)
	}
	if err := validateRepo(repo); err != nil {
		return Repo{}, err
	}
	return repo, nil
}

// WithOverride returns a copy of the repo with a sparse JSON overlay applied
// (persisted HTTP overrides, sections 3.2 and 8). Only hot settings are
// accepted: merge_policy, roles, admission, feedback_channels,
// max_concurrency_per_repo, max_workers_per_task, enabled. Payloads containing gh_config_dir,
// repo, base_branch, authorized_responders or max_review_rounds (or any
// other unknown key), and non-object payloads, are rejected rather than
// silently applied. Identity (repo key) and credential config cannot change.
func (r Repo) WithOverride(data []byte) (Repo, error) {
	if len(data) == 0 {
		return r, nil
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !json.Valid(data) {
		return r, fmt.Errorf("config: repo override must be a JSON object")
	}
	var ov hotOverrideDoc
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ov); err != nil {
		return r, fmt.Errorf("config: parse repo override: %w", err)
	}
	out := r
	if ov.Enabled != nil {
		out.Enabled = *ov.Enabled
	}
	if ov.MergePolicy != nil {
		out.MergePolicy = strings.TrimSpace(*ov.MergePolicy)
	}
	if ov.MaxConcurrencyPerRepo != nil {
		out.MaxConcurrencyPerRepo = *ov.MaxConcurrencyPerRepo
	}
	if ov.MaxWorkersPerTask != nil {
		out.MaxWorkersPerTask = *ov.MaxWorkersPerTask
	}
	if ov.MaxTaskDurationMinutes != nil {
		out.MaxTaskDurationMinutes = *ov.MaxTaskDurationMinutes
	}
	if ov.MaxTaskTurns != nil {
		out.MaxTaskTurns = *ov.MaxTaskTurns
	}
	if ov.WorkerIdleTimeoutMinutes != nil {
		out.WorkerIdleTimeoutMinutes = *ov.WorkerIdleTimeoutMinutes
	}
	if ov.WorkerTurnTimeoutMinutes != nil {
		out.WorkerTurnTimeoutMinutes = *ov.WorkerTurnTimeoutMinutes
	}
	if ov.Admission != nil {
		applyAdmissionOverlay(&out.Admission, ov.Admission)
	}
	if ov.FeedbackChannels != nil {
		out.FeedbackChannels = ov.FeedbackChannels
	}
	if ov.Roles != nil {
		applyRolesOverlay(&out.Roles, ov.Roles)
	}
	if err := validateRepo(out); err != nil {
		return r, fmt.Errorf("config: %w", err)
	}
	return out, nil
}

// FindRepo looks up a repo by name, case-insensitively on "owner/name".
func (c Config) FindRepo(name string) (Repo, bool) {
	key := canonicalRepoKey(name)
	for _, r := range c.Repos {
		if canonicalRepoKey(r.Repo) == key {
			return r, true
		}
	}
	return Repo{}, false
}

// canonicalRepoKey normalizes "Owner/Name" to lowercase "owner/name" with
// trimmed whitespace, for case-insensitive identity comparison.
func canonicalRepoKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// ValidateSkills checks that the canonical reviewer skill directory exists
// under SkillsDir. Called at service startup, not during config parsing.
func (c Config) ValidateSkills() error {
	dir := filepath.Join(c.SkillsDir, ReviewerSkillDir)
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("config: reviewer skill %s not found under skills_dir: %w", ReviewerSkillDir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("config: reviewer skill path %s is not a directory", dir)
	}
	return nil
}
