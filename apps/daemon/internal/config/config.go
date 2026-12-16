// Package config implements JSON configuration loading for the ClickVibe
// daemon: top-level defaults, per-repo member-level overrides, named
// environment secret resolution, and startup skill validation.
//
// Configuration parsing is deliberately separated from filesystem startup
// validation: Parse/Load only interpret JSON; ValidateSkills checks that the
// reviewer protocol is readable when the service starts, and
// Config.ValidateStartup enforces that the control API token is present and
// that the optional login_proxy block is well-formed.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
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

const ReviewerSkillDir = review.SkillDir

var validMergePolicies = map[string]bool{
	"manual":        true,
	"auto-if-green": true,
}

const (
	DefaultListen   = "127.0.0.1:7857"
	ControlTokenEnv = "CLICKVIBE_DAEMON_TOKEN"

	defaultMaxConcurrentTasks   = 3
	defaultMaxConcurrentPiTurns = 4

	// DefaultLeadSessionResetTokens is the context-size threshold (input
	// tokens of the last model call in the prior completed Lead turn) above
	// which a new Lead control round starts a fresh session instead of
	// resuming the previous one. Zero disables token-based rotation.
	DefaultLeadSessionResetTokens = 200000

	SandboxWorkspaceWrite   = "workspace-write"
	SandboxDangerFullAccess = "danger-full-access"
	SandboxReadOnly         = "read-only"
)

var validSandboxes = map[string]bool{
	SandboxWorkspaceWrite:   true,
	SandboxDangerFullAccess: true,
	SandboxReadOnly:         true,
}

// Provider names accepted for the login_proxy block. Comparison is exact
// (case- and whitespace-sensitive).
const (
	LoginProxyCaddy      = "caddy"
	LoginProxyCloudflare = "cloudflare"
)

// LoginProxy configures the startup-only Unix control listener and selects
// which proxy-supplied header to use for login rate limiting.
type LoginProxy struct {
	Socket   string `json:"socket"`
	Provider string `json:"provider"`
}

// PiDelegate configures a Codex worker to act as a local supervisor that
// invokes the Pi CLI inside its worktree for substantive edits and iterative
// follow-up before reporting back to the Lead.
type PiDelegate struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// Role selects a backend/model pair for one agent role. Provider optionally
// names a model_connections entry; it is only valid with a native backend
// (pi/codex/claude) and requires a concrete model.
type Role struct {
	Backend    string      `json:"backend"`
	Provider   string      `json:"provider,omitempty"`
	Model      string      `json:"model"`
	Sandbox    string      `json:"sandbox,omitempty"`
	DelegatePi *PiDelegate `json:"delegate_pi,omitempty"`
	// FallbackModel optionally names a provider-qualified Pi backup model
	// (for example "deepseek/deepseek-flash") that serves one failed
	// inference when the primary is definitively rate limited. Only the
	// worker role on the pi backend may configure it; omitted keeps the
	// legacy single-model retry behavior.
	FallbackModel string `json:"fallback_model,omitempty"`
	// TimeoutSeconds and FetchMinIntervalSeconds are optional Lead timing
	// overrides in seconds. Nil inherits, while an explicit 0 clears back to
	// the runtime default. Only the lead role may configure them.
	TimeoutSeconds          *int `json:"timeout_seconds,omitempty"`
	FetchMinIntervalSeconds *int `json:"fetch_min_interval_seconds,omitempty"`
}

// Roles assigns backends to the three agent roles.
type Roles struct {
	Lead     Role `json:"lead"`
	Worker   Role `json:"worker"`
	Reviewer Role `json:"reviewer"`
}

// gitQueueFetchTimeout is an optional positive Go duration string (e.g.
// "90m") for queue tuning fields. Its zero value means "unset": the consumer
// applies its own default. UnmarshalJSON rejects null, non-strings, empty,
// zero, negative, and malformed values with a bounded, single-line error
// that names the field without echoing the input.
type gitQueueFetchTimeout time.Duration

func (d *gitQueueFetchTimeout) UnmarshalJSON(b []byte) error {
	const field = "git_merge_queue.fetch_timeout"
	var text string
	if err := json.Unmarshal(b, &text); err != nil {
		return fmt.Errorf("config: %s must be a JSON string holding a positive Go duration like \"90m\"", field)
	}
	v, err := time.ParseDuration(text)
	if err != nil || v <= 0 {
		return fmt.Errorf("config: %s must be a positive duration string like \"90m\"", field)
	}
	*d = gitQueueFetchTimeout(v)
	return nil
}

// MarshalJSON serializes an explicit duration as its canonical Go duration
// string. No zero branch is needed: the containing field is omitempty, and
// the zero value has numeric kind, so it never reaches the marshaller.
func (d gitQueueFetchTimeout) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// GitMergeQueue opts a repository into ClickVibe's Git-native delivery.
type GitMergeQueue struct {
	Remote         string               `json:"remote"`
	CheckCommand   string               `json:"check_command"`
	BatchSize      int                  `json:"batch_size,omitempty"`
	ParallelChecks int                  `json:"parallel_checks,omitempty"`
	FetchTimeout   gitQueueFetchTimeout `json:"fetch_timeout,omitempty"`
}

// FetchTimeoutDuration exposes the resolved fetch timeout; the zero value
// conveys "unset" so the queue applies its own default.
func (q *GitMergeQueue) FetchTimeoutDuration() time.Duration {
	if q == nil || q.FetchTimeout <= 0 {
		return 0
	}
	return time.Duration(q.FetchTimeout)
}

// Startup defaults that a git_merge_queue block applies to zero or omitted
// tuning members. Hot reloads reuse them for a full queue block that
// re-specifies the check command.
const (
	DefaultGitMergeQueueBatch          = 4
	DefaultGitMergeQueueParallelChecks = 2
)

// DefaultExternalRetryBackoff is the wait schedule applied when the daemon
// configuration omits external_retry_backoff: one, five, fifteen and thirty
// minutes between consecutive attempts, capped at the last interval.
var DefaultExternalRetryBackoff = ExternalRetryBackoff{
	time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
}

// ExternalRetryBackoff is the daemon-wide schedule of waits between
// consecutive attempts on one waitable external failure (issue #454). The
// same accessor serves every consumer so scheduler parking and audit
// redelivery never drift apart.
type ExternalRetryBackoff []time.Duration

// Delay returns the wait before the attempt numbered attempt (1-based: the
// first retry after the initial failure is attempt 1). Sub-attempt numbers
// use the first interval and consecutive failures beyond the configured
// schedule keep the last configured interval, so the schedule always caps.
// An empty schedule falls back to the built-in default.
func (b ExternalRetryBackoff) Delay(attempt int) time.Duration {
	if len(b) == 0 {
		b = DefaultExternalRetryBackoff
	}
	if attempt < 1 {
		attempt = 1
	}
	if index := attempt - 1; index < len(b) {
		return b[index]
	}
	return b[len(b)-1]
}

// parseExternalRetryBackoff resolves the optional top-level
// external_retry_backoff member: an omitted or null member applies the
// startup default, and a present value must be a nonempty array of positive
// duration strings. Rejections are bounded, single-line, and name the field
// without echoing the raw input.
func parseExternalRetryBackoff(raw json.RawMessage) (ExternalRetryBackoff, error) {
	if !jsonMemberPresent(raw) {
		return append(ExternalRetryBackoff(nil), DefaultExternalRetryBackoff...), nil
	}
	var entries []string
	if err := json.Unmarshal(bytes.TrimSpace(raw), &entries); err != nil {
		return nil, fmt.Errorf("config: external_retry_backoff must be an array of positive duration strings like \"1m\"")
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("config: external_retry_backoff must contain at least one positive duration")
	}
	schedule := make(ExternalRetryBackoff, 0, len(entries))
	for i, entry := range entries {
		d, err := time.ParseDuration(strings.TrimSpace(entry))
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("config: external_retry_backoff[%d] must be a positive duration like \"1m\"", i)
		}
		schedule = append(schedule, d)
	}
	return schedule, nil
}

// DefaultGitMergeQueueMaxChecks is the startup default for the node-level
// merge-queue check budget. A reload file that omits or nulls the member
// resets to it instead of keeping the prior value.
const DefaultGitMergeQueueMaxChecks = 4

// Repo is the fully-resolved per-repository configuration. Defaults are
// applied on top of the top-level "defaults" block; repo entries may
// sparsely override any member.
type Repo struct {
	Repo                      string   `json:"repo"`
	GHConfigDir               string   `json:"gh_config_dir,omitempty"`
	BaseBranch                string   `json:"base_branch"`
	MergePolicy               string   `json:"merge_policy"`
	ProtectedPaths            []string `json:"protected_paths,omitempty"`
	ProtectedBranches         []string `json:"protected_branches,omitempty"`
	Enabled                   bool     `json:"enabled"`
	MaxWorkersPerTask         int      `json:"max_workers_per_task"`
	MaxActiveTasks            int      `json:"max_active_tasks,omitempty"`
	WorkerTurnTimeoutMinutes  int      `json:"worker_turn_timeout_minutes"`
	WorktreeSetupCmd          string   `json:"worktree_setup_cmd,omitempty"`
	MaxReviewRounds           int      `json:"max_review_rounds"`
	MaxCIRepairRounds         int      `json:"max_ci_repair_rounds"`
	MaxConsecutiveDesignTrips int      `json:"max_consecutive_design_trips"`
	LeadSessionResetTokens    int      `json:"lead_session_reset_tokens"`
	RequiredLabel             string   `json:"required_label,omitempty"`
	RequireSpec               bool     `json:"require_spec,omitempty"`
	GitHubCommentFeedback     bool     `json:"github_comment_feedback"`
	AuthorizedResponders      []string `json:"authorized_responders"`
	Roles                     Roles    `json:"roles"`

	// ModelConnections carries the daemon-wide named provider profiles
	// (top-level "model_connections") into per-repo role validation. It is
	// resolved once at parse time and never serialized.
	ModelConnections map[string]ModelConnection `json:"-"`

	GitMergeQueue *GitMergeQueue `json:"git_merge_queue,omitempty"`

	// CIRerun carries the trusted operator opt-in for bounded GitHub Actions
	// reruns (#517). Nil or disabled everywhere is the default: no reruns.
	CIRerun *CIRerunPolicy `json:"ci_rerun,omitempty"`
}

// ValidateStartup requires the API token for serving and validates login_proxy.
// Offline commands can still load the configuration without a token.
func (c Config) ValidateStartup() error {
	if c.ControlToken == "" {
		return fmt.Errorf("config: environment variable %s is not set or empty", ControlTokenEnv)
	}
	return validateLoginProxy(c.LoginProxy)
}

// Config is the top-level daemon configuration.
type Config struct {
	NodeID               string                     `json:"node_id"`
	StateDir             string                     `json:"state_dir"`
	Database             string                     `json:"-"`
	WorkRoot             string                     `json:"-"`
	LogRoot              string                     `json:"-"`
	SkillsDir            string                     `json:"skills_dir,omitempty"`
	Listen               string                     `json:"listen"`
	BoardEnabled         bool                       `json:"board_enabled"`
	ControlToken         string                     `json:"-"`
	Proxy                Proxy                      `json:"-"`
	ModelConnections     map[string]ModelConnection `json:"model_connections,omitempty"`
	LoginProxy           *LoginProxy                `json:"-"`
	MaxConcurrentTasks   int                        `json:"max_concurrent_tasks"`
	MaxConcurrentPiTurns int                        `json:"max_concurrent_pi_turns"`
	Repos                []Repo                     `json:"repos"`

	GitMergeQueueMaxChecks int `json:"git_merge_queue_max_checks"`

	// ExternalRetryBackoff spaces consecutive attempts on one waitable
	// external failure. Resolve the effective schedule through
	// ExternalBackoffDelay so an omitted member applies the default.
	ExternalRetryBackoff ExternalRetryBackoff `json:"external_retry_backoff,omitempty"`
}

// ExternalBackoffDelay is the common accessor for the wait before the
// attempt numbered attempt on a waitable external failure: scheduler
// parking, due-gate admission spacing and audit redelivery all read the
// same schedule through it.
func (c Config) ExternalBackoffDelay(attempt int) time.Duration {
	return c.ExternalRetryBackoff.Delay(attempt)
}

// defaultsDoc mirrors the top-level "defaults" block in JSON. Pointer and
// slice members distinguish omission from false, zero, and an explicitly
// empty array: a nil slice means "not set" (inherit), while a non-nil slice
// (including empty) replaces the inherited value.
type defaultsDoc struct {
	GHConfigDir               string   `json:"gh_config_dir,omitempty"`
	BaseBranch                string   `json:"base_branch,omitempty"`
	MergePolicy               string   `json:"merge_policy,omitempty"`
	ProtectedPaths            []string `json:"protected_paths,omitempty"`
	ProtectedBranches         []string `json:"protected_branches,omitempty"`
	Enabled                   *bool    `json:"enabled,omitempty"`
	MaxWorkersPerTask         *int     `json:"max_workers_per_task,omitempty"`
	WorkerTurnTimeoutMinutes  *int     `json:"worker_turn_timeout_minutes,omitempty"`
	WorktreeSetupCmd          *string  `json:"worktree_setup_cmd,omitempty"`
	MaxReviewRounds           *int     `json:"max_review_rounds,omitempty"`
	MaxCIRepairRounds         *int     `json:"max_ci_repair_rounds,omitempty"`
	MaxConsecutiveDesignTrips *int     `json:"max_consecutive_design_trips,omitempty"`
	LeadSessionResetTokens    *int     `json:"lead_session_reset_tokens,omitempty"`
	RequiredLabel             *string  `json:"required_label,omitempty"`
	RequireSpec               *bool    `json:"require_spec,omitempty"`
	GitHubCommentFeedback     *bool    `json:"github_comment_feedback,omitempty"`
	AuthorizedResponders      []string `json:"authorized_responders,omitempty"`
	Roles                     *Roles   `json:"roles,omitempty"`

	// Repo is parsed only so we can reject it: the defaults block must not
	// define a shared default repo identifier.
	Repo string `json:"repo,omitempty"`

	GitMergeQueue *GitMergeQueue `json:"git_merge_queue,omitempty"`

	CIRerun *CIRerunPolicy `json:"ci_rerun,omitempty"`
}

// ErrInvalidMaxActiveTasks identifies a safe, field-specific validation error.
var ErrInvalidMaxActiveTasks = errors.New("max_active_tasks must be a nonnegative integer")

// Presence matters for persisted overrides, where an explicit zero masks
// the file baseline. A value field ensures UnmarshalJSON also sees null.
type activeTasksCap struct {
	value *int
}

func (c *activeTasksCap) UnmarshalJSON(data []byte) error {
	var value int
	if bytes.Equal(data, []byte("null")) || json.Unmarshal(data, &value) != nil || value < 0 {
		return ErrInvalidMaxActiveTasks
	}
	c.value = &value
	return nil
}

type repoDoc struct {
	defaultsDoc
	MaxActiveTasks activeTasksCap `json:"max_active_tasks"`
}

// hotOverrideDoc is the only set of members accepted in an HTTP override
// payload. Identity, credentials, and other startup-only settings are excluded.
type hotOverrideDoc struct {
	BaseBranch                json.RawMessage `json:"base_branch,omitempty"`
	Enabled                   *bool           `json:"enabled,omitempty"`
	MergePolicy               *string         `json:"merge_policy,omitempty"`
	MaxWorkersPerTask         *int            `json:"max_workers_per_task,omitempty"`
	MaxActiveTasks            activeTasksCap  `json:"max_active_tasks"`
	WorkerTurnTimeoutMinutes  *int            `json:"worker_turn_timeout_minutes,omitempty"`
	MaxConsecutiveDesignTrips *int            `json:"max_consecutive_design_trips,omitempty"`
	RequiredLabel             *string         `json:"required_label,omitempty"`
	GitHubCommentFeedback     *bool           `json:"github_comment_feedback,omitempty"`
	Roles                     *Roles          `json:"roles,omitempty"`
}

// legacyIntake is the private input shape for the retired top-level
// intake_agent block. Only its two timing fields survive as Lead fallbacks;
// backend/provider/model remain raw so obsolete values or types never enter
// runtime configuration or trigger legacy validation.
type legacyIntake struct {
	Backend                 json.RawMessage `json:"backend,omitempty"`
	Provider                json.RawMessage `json:"provider,omitempty"`
	Model                   json.RawMessage `json:"model,omitempty"`
	TimeoutSeconds          *int            `json:"timeout_seconds,omitempty"`
	FetchMinIntervalSeconds *int            `json:"fetch_min_interval_seconds,omitempty"`
}

// rawDoc is the raw JSON document shape used during parsing.
type rawDoc struct {
	NodeID               string                     `json:"node_id"`
	StateDir             string                     `json:"state_dir"`
	SkillsDir            string                     `json:"skills_dir"`
	Listen               string                     `json:"listen"`
	BoardEnabled         bool                       `json:"board_enabled"`
	Proxy                json.RawMessage            `json:"proxy,omitempty"`
	LegacyIntake         legacyIntake               `json:"intake_agent,omitempty"`
	ModelConnections     map[string]ModelConnection `json:"model_connections,omitempty"`
	LoginProxy           *LoginProxy                `json:"login_proxy,omitempty"`
	MaxConcurrentTasks   *int                       `json:"max_concurrent_tasks"`
	MaxConcurrentPiTurns json.RawMessage            `json:"max_concurrent_pi_turns"`
	Defaults             *defaultsDoc               `json:"defaults"`
	Repos                []json.RawMessage          `json:"repos"`

	GitMergeQueueMaxChecks *int            `json:"git_merge_queue_max_checks,omitempty"`
	ExternalRetryBackoff   json.RawMessage `json:"external_retry_backoff,omitempty"`
}

type reloadDoc struct {
	Defaults               json.RawMessage `json:"defaults"`
	MaxConcurrentTasks     json.RawMessage `json:"max_concurrent_tasks"`
	MaxConcurrentPiTurns   json.RawMessage `json:"max_concurrent_pi_turns"`
	Repos                  json.RawMessage `json:"repos"`
	GitMergeQueueMaxChecks json.RawMessage `json:"git_merge_queue_max_checks,omitempty"`
	ExternalRetryBackoff   json.RawMessage `json:"external_retry_backoff,omitempty"`
}

func readReloadDoc(path string) (reloadDoc, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return reloadDoc{}, 0, fmt.Errorf("config: read reload file: %w", err)
	}
	var doc *reloadDoc
	if err := json.Unmarshal(data, &doc); err != nil || doc == nil {
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			return reloadDoc{}, 0, fmt.Errorf("config: invalid JSON syntax at byte offset %d", syntaxErr.Offset)
		}
		return reloadDoc{}, 0, fmt.Errorf("config: expected a valid JSON object (%d bytes)", len(data))
	}
	capacity := defaultMaxConcurrentTasks
	if len(doc.MaxConcurrentTasks) != 0 {
		if err := json.Unmarshal(doc.MaxConcurrentTasks, &capacity); err != nil || capacity <= 0 {
			return reloadDoc{}, 0, fmt.Errorf("config: max_concurrent_tasks must be a positive integer")
		}
	}
	if err := validateReloadProtectedGlobs(doc.Defaults, doc.Repos); err != nil {
		return reloadDoc{}, 0, err
	}
	return *doc, capacity, nil
}

// ReloadCapacity reads the node capacity, applying the startup default if omitted.
func ReloadCapacity(path string) (int, error) {
	_, capacity, err := readReloadDoc(path)
	return capacity, err
}

// HotSettings holds the complete result of reading a reload file.
type HotSettings struct {
	Capacity             int
	RepoCaps             map[string]int
	MaxConcurrentPiTurns int
	// ExternalRetryBackoff is the resolved waitable-failure retry schedule:
	// an omitted or null member resolves to the startup default so removing
	// it from the file resets a customized schedule.
	ExternalRetryBackoff ExternalRetryBackoff
	// Baseline carries the fully-resolved immutable configuration that
	// ReloadSnapshot produced against a startup baseline. ApplyHotSettings
	// publishes it atomically; a nil Baseline keeps the narrow file-caps-only
	// publication. Ownership transfers with the value: the published state
	// must never be mutated after the call.
	Baseline *Config
}

// parseMaxConcurrentPiTurns is the single validation rule for
// max_concurrent_pi_turns shared by startup Parse and hot reload: an omitted
// field uses the shared default, and any present value must be a positive
// integer. Rejections name the field with a static, bounded diagnostic and
// never echo the raw input.
func parseMaxConcurrentPiTurns(raw json.RawMessage) (int, error) {
	if len(raw) == 0 {
		return defaultMaxConcurrentPiTurns, nil
	}
	var limit int
	if err := json.Unmarshal(raw, &limit); err != nil || limit <= 0 {
		return 0, fmt.Errorf("config: max_concurrent_pi_turns must be a positive integer")
	}
	return limit, nil
}

// ReloadSettings reads and validates the hot settings from a single copy of the
// file. The caller applies file caps only to repos it already manages.
func ReloadSettings(path string) (HotSettings, error) {
	doc, capacity, err := readReloadDoc(path)
	if err != nil {
		return HotSettings{}, err
	}
	piTurns, err := parseMaxConcurrentPiTurns(doc.MaxConcurrentPiTurns)
	if err != nil {
		return HotSettings{}, err
	}
	var repos []json.RawMessage
	if len(doc.Repos) != 0 {
		if err := json.Unmarshal(doc.Repos, &repos); err != nil {
			return HotSettings{}, fmt.Errorf("config: repos must be an array")
		}
	}
	caps := make(map[string]int, len(repos))
	for i, data := range repos {
		var entry struct {
			Repo           string         `json:"repo"`
			MaxActiveTasks activeTasksCap `json:"max_active_tasks"`
		}
		if err := json.Unmarshal(data, &entry); err != nil {
			if errors.Is(err, ErrInvalidMaxActiveTasks) {
				return HotSettings{}, fmt.Errorf("config: repos[%d]: %w", i, err)
			}
			return HotSettings{}, fmt.Errorf("config: repos[%d] must identify a repo", i)
		}
		key := canonicalRepoKey(entry.Repo)
		if err := validateRepoComponents(key); err != nil {
			return HotSettings{}, fmt.Errorf("config: repos[%d].repo must be a valid owner/name", i)
		}
		if _, exists := caps[key]; exists {
			return HotSettings{}, fmt.Errorf("config: repos[%d].repo duplicates an earlier entry", i)
		}
		var capacity int
		if entry.MaxActiveTasks.value != nil {
			capacity = *entry.MaxActiveTasks.value
		}
		caps[key] = capacity
	}
	backoff, err := parseExternalRetryBackoff(doc.ExternalRetryBackoff)
	if err != nil {
		return HotSettings{}, err
	}
	return HotSettings{Capacity: capacity, RepoCaps: caps, MaxConcurrentPiTurns: piTurns, ExternalRetryBackoff: backoff}, nil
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
// and resolves the control token from the fixed environment variable. The token
// may be absent here; ValidateStartup enforces its
// presence for the daemon entry point.
func Parse(data []byte) (Config, error) {
	var raw rawDoc
	if err := decodeConfig(data, &raw); err != nil {
		return Config{}, fmt.Errorf("config: parse json: %w", err)
	}

	cfg := Config{
		NodeID:       strings.TrimSpace(raw.NodeID),
		StateDir:     strings.TrimSpace(raw.StateDir),
		SkillsDir:    strings.TrimSpace(raw.SkillsDir),
		BoardEnabled: raw.BoardEnabled,
	}
	if cfg.NodeID == "" {
		return Config{}, fmt.Errorf("config: node_id is required")
	}
	if cfg.StateDir == "" {
		return Config{}, fmt.Errorf("config: state_dir is required")
	}
	cfg.Database = filepath.Join(cfg.StateDir, "daemon.sqlite")
	cfg.WorkRoot = filepath.Join(cfg.StateDir, "worktrees")
	cfg.LogRoot = filepath.Join(cfg.StateDir, "logs")
	cfg.MaxConcurrentTasks = defaultMaxConcurrentTasks
	if raw.MaxConcurrentTasks != nil {
		if *raw.MaxConcurrentTasks <= 0 {
			return Config{}, fmt.Errorf("config: max_concurrent_tasks must be > 0")
		}
		cfg.MaxConcurrentTasks = *raw.MaxConcurrentTasks
	}
	limit, err := parseMaxConcurrentPiTurns(raw.MaxConcurrentPiTurns)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxConcurrentPiTurns = limit
	cfg.GitMergeQueueMaxChecks = DefaultGitMergeQueueMaxChecks
	if raw.GitMergeQueueMaxChecks != nil {
		if *raw.GitMergeQueueMaxChecks < 1 || *raw.GitMergeQueueMaxChecks > 256 {
			return Config{}, fmt.Errorf("config: git_merge_queue_max_checks must be between 1 and 256")
		}
		cfg.GitMergeQueueMaxChecks = *raw.GitMergeQueueMaxChecks
	}
	backoff, err := parseExternalRetryBackoff(raw.ExternalRetryBackoff)
	if err != nil {
		return Config{}, err
	}
	cfg.ExternalRetryBackoff = backoff
	cfg.Listen = strings.TrimSpace(raw.Listen)
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	_, port, err := net.SplitHostPort(cfg.Listen)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || number < 1 || number > 65535 {
		return Config{}, fmt.Errorf("config: listen must be a host:port address with a port in [1, 65535]")
	}
	cfg.ControlToken = strings.TrimSpace(os.Getenv(ControlTokenEnv))
	cfg.Proxy, err = parseProxy(raw.Proxy)
	if err != nil {
		return Config{}, err
	}
	conns, err := parseModelConnections(raw.ModelConnections)
	if err != nil {
		return Config{}, err
	}
	cfg.ModelConnections = conns
	if err := validateSecondsPointer("intake_agent.timeout_seconds", raw.LegacyIntake.TimeoutSeconds); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := validateSecondsPointer("intake_agent.fetch_min_interval_seconds", raw.LegacyIntake.FetchMinIntervalSeconds); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	cfg.LoginProxy = raw.LoginProxy
	if err := validateLoginProxy(cfg.LoginProxy); err != nil {
		return Config{}, err
	}

	if raw.Defaults != nil && strings.TrimSpace(raw.Defaults.Repo) != "" {
		return Config{}, fmt.Errorf("config: defaults must not set repo; declare each repo in repos[]")
	}

	if raw.Defaults != nil && raw.Defaults.GitMergeQueue != nil {
		return Config{}, fmt.Errorf("config: declare git_merge_queue separately for each repository")
	}
	def := resolveDefaults(raw.Defaults)
	// Per-repo copies share the read-only connection map so role validation
	// can resolve named providers without a second lookup path.
	def.ModelConnections = cfg.ModelConnections

	// Legacy intake timings are per-field lowest-priority Lead fallbacks:
	// only inherit when neither defaults nor a repo override supplied a value.
	if def.Roles.Lead.TimeoutSeconds == nil {
		def.Roles.Lead.TimeoutSeconds = raw.LegacyIntake.TimeoutSeconds
	}
	if def.Roles.Lead.FetchMinIntervalSeconds == nil {
		def.Roles.Lead.FetchMinIntervalSeconds = raw.LegacyIntake.FetchMinIntervalSeconds
	}

	// Validate defaults even if every repo supplies an override.
	if err := validateRoleTimings(def.Roles); err != nil {
		return Config{}, fmt.Errorf("config: defaults.%w", err)
	}
	if err := validateProtectedPaths(def.ProtectedPaths); err != nil {
		return Config{}, fmt.Errorf("config: defaults.%w", err)
	}
	if err := validateProtectedBranches(def.ProtectedBranches); err != nil {
		return Config{}, fmt.Errorf("config: defaults.%w", err)
	}
	if def.MaxConsecutiveDesignTrips < 0 {
		return Config{}, fmt.Errorf("config: defaults.max_consecutive_design_trips must be >= 0")
	}
	if def.MaxCIRepairRounds < 0 {
		return Config{}, fmt.Errorf("config: defaults.max_ci_repair_rounds must be >= 0")
	}
	if def.LeadSessionResetTokens < 0 {
		return Config{}, fmt.Errorf("config: defaults.lead_session_reset_tokens must be >= 0")
	}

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

// Reject unknown settings so a retired admission policy cannot silently
// turn into the default policy of accepting every open issue.
func decodeConfig(data []byte, dst any) error {
	if !json.Valid(data) {
		return fmt.Errorf("invalid JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func validateLoginProxy(p *LoginProxy) error {
	if p == nil {
		return nil
	}
	if p.Socket == "" {
		return fmt.Errorf("config: login_proxy.socket is required")
	}
	if strings.ContainsFunc(p.Socket, unicode.IsControl) {
		return fmt.Errorf("config: login_proxy.socket must not contain control characters")
	}
	if strings.TrimSpace(p.Socket) != p.Socket {
		return fmt.Errorf("config: login_proxy.socket must not have surrounding whitespace")
	}
	if !filepath.IsAbs(p.Socket) {
		return fmt.Errorf("config: login_proxy.socket must be an absolute filesystem path")
	}
	if p.Socket == string(filepath.Separator) || filepath.Clean(p.Socket) != p.Socket {
		return fmt.Errorf("config: login_proxy.socket must be a clean path to a socket file")
	}
	switch p.Provider {
	case LoginProxyCaddy, LoginProxyCloudflare:
		return nil
	default:
		return fmt.Errorf("config: login_proxy.provider must be %q or %q", LoginProxyCaddy, LoginProxyCloudflare)
	}
}

// resolveDefaults turns the optional top-level defaults block into a fully
// populated Repo template.
func resolveDefaults(raw *defaultsDoc) Repo {
	def := Repo{
		BaseBranch:                "main",
		MergePolicy:               "manual",
		Enabled:                   true,
		MaxWorkersPerTask:         3,
		WorkerTurnTimeoutMinutes:  20,
		MaxReviewRounds:           3,
		MaxCIRepairRounds:         3,
		MaxConsecutiveDesignTrips: 2,
		LeadSessionResetTokens:    DefaultLeadSessionResetTokens,
		AuthorizedResponders:      []string{},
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
	if ov.ProtectedPaths != nil {
		dst.ProtectedPaths = ov.ProtectedPaths
	}
	if ov.ProtectedBranches != nil {
		dst.ProtectedBranches = ov.ProtectedBranches
	}
	if ov.Enabled != nil {
		dst.Enabled = *ov.Enabled
	}
	if ov.MaxWorkersPerTask != nil {
		dst.MaxWorkersPerTask = *ov.MaxWorkersPerTask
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
	if ov.MaxCIRepairRounds != nil {
		dst.MaxCIRepairRounds = *ov.MaxCIRepairRounds
	}
	if ov.MaxConsecutiveDesignTrips != nil {
		dst.MaxConsecutiveDesignTrips = *ov.MaxConsecutiveDesignTrips
	}
	if ov.LeadSessionResetTokens != nil {
		dst.LeadSessionResetTokens = *ov.LeadSessionResetTokens
	}
	if ov.RequiredLabel != nil {
		dst.RequiredLabel = strings.TrimSpace(*ov.RequiredLabel)
	}
	if ov.RequireSpec != nil {
		dst.RequireSpec = *ov.RequireSpec
	}
	if ov.GitHubCommentFeedback != nil {
		dst.GitHubCommentFeedback = *ov.GitHubCommentFeedback
	}
	if ov.AuthorizedResponders != nil {
		dst.AuthorizedResponders = ov.AuthorizedResponders
	}
	if ov.CIRerun != nil {
		dst.CIRerun = ov.CIRerun
	}
	if ov.Roles != nil {
		applyRolesOverlay(&dst.Roles, ov.Roles)
	}
}

// applyRolesOverlay sparsely merges role settings.
func applyRolesOverlay(dst *Roles, ov *Roles) {
	applyRoleOverlay(&dst.Lead, ov.Lead)
	applyRoleOverlay(&dst.Worker, ov.Worker)
	applyRoleOverlay(&dst.Reviewer, ov.Reviewer)
}

// applyRoleOverlay sparsely merges one role. A tool (backend) change clears
// a stale inherited provider and model unless the override carries its own,
// and a provider change clears a stale inherited model: a model selected for
// one tool or provider must never silently serve the next combination.
func applyRoleOverlay(dst *Role, ov Role) {
	backendChanged := false
	if strings.TrimSpace(ov.Backend) != "" {
		next := strings.TrimSpace(ov.Backend)
		backendChanged = next != dst.Backend
		dst.Backend = next
	}
	providerChanged := false
	if strings.TrimSpace(ov.Provider) != "" {
		next := strings.TrimSpace(ov.Provider)
		providerChanged = next != dst.Provider
		dst.Provider = next
	}
	if backendChanged {
		if strings.TrimSpace(ov.Provider) == "" {
			dst.Provider = ""
		}
		if strings.TrimSpace(ov.Model) == "" {
			dst.Model = ""
		}
	} else if providerChanged && strings.TrimSpace(ov.Model) == "" {
		dst.Model = ""
	}
	if strings.TrimSpace(ov.Model) != "" {
		dst.Model = strings.TrimSpace(ov.Model)
	}
	if strings.TrimSpace(ov.FallbackModel) != "" {
		dst.FallbackModel = strings.TrimSpace(ov.FallbackModel)
	}
	if strings.TrimSpace(ov.Sandbox) != "" {
		dst.Sandbox = strings.TrimSpace(ov.Sandbox)
	}
	if ov.TimeoutSeconds != nil {
		dst.TimeoutSeconds = ov.TimeoutSeconds
	}
	if ov.FetchMinIntervalSeconds != nil {
		dst.FetchMinIntervalSeconds = ov.FetchMinIntervalSeconds
	}
	if ov.DelegatePi != nil {
		provider := strings.TrimSpace(ov.DelegatePi.Provider)
		model := strings.TrimSpace(ov.DelegatePi.Model)
		if provider == "" && model == "" {
			// An explicit empty object opts out of a defaulted delegate_pi.
			dst.DelegatePi = nil
		} else {
			merged := &PiDelegate{}
			if dst.DelegatePi != nil {
				*merged = *dst.DelegatePi
			}
			if provider != "" {
				merged.Provider = provider
			}
			if model != "" {
				merged.Model = model
			}
			dst.DelegatePi = merged
		}
	} else if backendChanged && dst.Backend != BackendCodex {
		// Switching a repo's backend away from codex clears an inherited default
		// delegate_pi unless the override explicitly specifies one.
		dst.DelegatePi = nil
	} else if dst.DelegatePi != nil {
		// Clone inherited pointer so per-repo copies never alias defaults.
		copied := *dst.DelegatePi
		dst.DelegatePi = &copied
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

const maxRoleTimeSeconds = int64((1<<63 - 1) / time.Second)

func validateSecondsPointer(field string, value *int) error {
	if value == nil {
		return nil
	}
	if *value < 0 || int64(*value) > maxRoleTimeSeconds {
		return fmt.Errorf("%s is outside the supported range", field)
	}
	return nil
}

func validateRoleTimings(roles Roles) error {
	for _, entry := range []struct {
		name string
		role Role
	}{
		{"lead", roles.Lead},
		{"worker", roles.Worker},
		{"reviewer", roles.Reviewer},
	} {
		if entry.name != "lead" {
			if entry.role.TimeoutSeconds != nil {
				return fmt.Errorf("roles.%s.timeout_seconds is only supported on the lead role", entry.name)
			}
			if entry.role.FetchMinIntervalSeconds != nil {
				return fmt.Errorf("roles.%s.fetch_min_interval_seconds is only supported on the lead role", entry.name)
			}
			continue
		}
		if err := validateSecondsPointer("roles.lead.timeout_seconds", entry.role.TimeoutSeconds); err != nil {
			return err
		}
		if err := validateSecondsPointer("roles.lead.fetch_min_interval_seconds", entry.role.FetchMinIntervalSeconds); err != nil {
			return err
		}
	}
	return nil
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
	if queue := r.GitMergeQueue; queue != nil {
		if strings.TrimSpace(queue.Remote) == "" || strings.HasPrefix(queue.Remote, "-") ||
			queue.Remote != strings.TrimSpace(queue.Remote) || strings.ContainsFunc(queue.Remote, unicode.IsControl) ||
			strings.TrimSpace(queue.CheckCommand) == "" {
			return fmt.Errorf("git_merge_queue requires a Git remote and a check_command")
		}
		if queue.BatchSize < 1 || queue.BatchSize > 128 || queue.ParallelChecks < 1 || queue.ParallelChecks > 32 {
			return fmt.Errorf("git_merge_queue batch_size must be 1–128 and parallel_checks 1–32")
		}
	}
	if err := validateProtectedPaths(r.ProtectedPaths); err != nil {
		return err
	}
	if err := validateProtectedBranches(r.ProtectedBranches); err != nil {
		return err
	}
	if err := ValidateCIRerunPolicy(r.CIRerun); err != nil {
		return err
	}
	if r.MaxWorkersPerTask <= 0 {
		return fmt.Errorf("max_workers_per_task must be > 0")
	}
	if r.MaxActiveTasks < 0 {
		return ErrInvalidMaxActiveTasks
	}
	if r.WorkerTurnTimeoutMinutes <= 0 || int64(r.WorkerTurnTimeoutMinutes) > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("worker_turn_timeout_minutes is outside the supported positive range")
	}
	if r.MaxReviewRounds <= 0 {
		return fmt.Errorf("max_review_rounds must be > 0")
	}
	if r.MaxCIRepairRounds < 0 {
		return fmt.Errorf("max_ci_repair_rounds must be >= 0")
	}
	// Zero is a valid opt-out: it disables the design-trip early escalation.
	if r.MaxConsecutiveDesignTrips < 0 {
		return fmt.Errorf("max_consecutive_design_trips must be >= 0")
	}
	// Zero is a valid opt-out: it disables token-based Lead session rotation;
	// DESIGN_TRIPPED session resets are unaffected.
	if r.LeadSessionResetTokens < 0 {
		return fmt.Errorf("lead_session_reset_tokens must be >= 0")
	}
	if err := validateRoleTimings(r.Roles); err != nil {
		return err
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
		if entry.role.Provider != "" {
			if entry.role.Backend == BackendACP {
				return fmt.Errorf("roles.%s.provider is not supported with the acp backend", entry.name)
			}
			conn, ok := r.ModelConnections[entry.role.Provider]
			if !ok {
				return fmt.Errorf("roles.%s.provider %q does not match any model_connections entry", entry.name, entry.role.Provider)
			}
			if err := validateConnectionProtocol(fmt.Sprintf("roles.%s.provider %q", entry.name, entry.role.Provider), entry.role.Backend, conn.Protocol); err != nil {
				return err
			}
			if !validConcreteModel(entry.role.Model) {
				return fmt.Errorf("roles.%s.model must name a concrete model when provider %q is selected", entry.name, entry.role.Provider)
			}
		}
		if entry.role.Sandbox != "" && !validSandboxes[entry.role.Sandbox] {
			return fmt.Errorf("roles.%s.sandbox %q must be one of workspace-write/danger-full-access/read-only", entry.name, entry.role.Sandbox)
		}
		if ref := strings.TrimSpace(entry.role.FallbackModel); ref != "" {
			if entry.name != "worker" {
				return fmt.Errorf("roles.%s.fallback_model is only supported on the worker role", entry.name)
			}
			if entry.role.Backend != BackendPi {
				return fmt.Errorf("roles.worker.fallback_model requires the %s backend, got %q", BackendPi, entry.role.Backend)
			}
			if err := validateQualifiedModel("roles.worker.fallback_model", ref); err != nil {
				return err
			}
			if primary := strings.TrimSpace(entry.role.Model); primary != "" && primary != "default" && primary == ref {
				return fmt.Errorf("roles.worker.fallback_model %q must differ from roles.worker.model", ref)
			}
		}
		if entry.role.DelegatePi != nil {
			if entry.name != "worker" {
				return fmt.Errorf("roles.%s.delegate_pi is only supported on the worker role", entry.name)
			}
			if entry.role.Backend != BackendCodex {
				return fmt.Errorf("roles.worker.delegate_pi requires backend %q, got %q", BackendCodex, entry.role.Backend)
			}
			if err := validatePiDelegateToken("provider", entry.role.DelegatePi.Provider); err != nil {
				return err
			}
			if err := validatePiDelegateToken("model", entry.role.DelegatePi.Model); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateQualifiedModel requires a non-empty provider-qualified model
// reference such as "deepseek/deepseek-flash" with no control characters.
func validateQualifiedModel(field, ref string) error {
	provider, model, ok := strings.Cut(ref, "/")
	if !ok || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" || model != strings.Trim(model, "/") {
		return fmt.Errorf("%s %q must be provider-qualified as provider/model", field, ref)
	}
	for _, part := range []string{provider, model} {
		if strings.ContainsFunc(part, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
			return fmt.Errorf("%s %q contains unsupported whitespace or control characters", field, ref)
		}
	}
	return nil
}

func validatePiDelegateToken(field, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("roles.worker.delegate_pi.%s is required", field)
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == '/', r == ':':
		default:
			return fmt.Errorf("roles.worker.delegate_pi.%s %q contains unsupported character %q", field, value, r)
		}
	}
	return nil
}

// buildRepo produces a fully-resolved Repo from the defaults template plus a
// sparse per-repo JSON override.
func buildRepo(def Repo, data []byte) (Repo, error) {
	repo := def
	if len(data) > 0 {
		var ov repoDoc
		if err := decodeConfig(data, &ov); err != nil {
			return Repo{}, fmt.Errorf("parse override: %w", err)
		}
		applyDefaultsOverlay(&repo, &ov.defaultsDoc)
		repo.Repo = strings.TrimSpace(ov.Repo)
		if ov.MaxActiveTasks.value != nil {
			repo.MaxActiveTasks = *ov.MaxActiveTasks.value
		}
		if ov.GitMergeQueue != nil {
			queue := *ov.GitMergeQueue
			if queue.BatchSize == 0 {
				queue.BatchSize = DefaultGitMergeQueueBatch
			}
			if queue.ParallelChecks == 0 {
				queue.ParallelChecks = DefaultGitMergeQueueParallelChecks
			}
			repo.GitMergeQueue = &queue
		}
	}
	if err := validateRepo(repo); err != nil {
		return Repo{}, err
	}
	return repo, nil
}

// WithOverride returns a copy of the repo with a sparse JSON overlay applied
// (persisted HTTP overrides, sections 3.2 and 8). Only settings in
// hotOverrideDoc are accepted. Non-object payloads and unknown keys are rejected.
func (r Repo) WithOverride(data []byte) (Repo, error) {
	repo, _, err := r.WithOverrideFields(data)
	return repo, err
}

// RepoOverrideFields tracks explicitly supplied values for settings that
// continue to inherit from the file when omitted from storage.
type RepoOverrideFields struct {
	BaseBranch     string
	MaxActiveTasks *int
}

// WithOverrideFields also reports the values that must be persisted sparsely.
// Persisted rows keep the legacy branch syntax so overrides written before the
// stricter update rules still load.
func (r Repo) WithOverrideFields(data []byte) (Repo, RepoOverrideFields, error) {
	return r.applyOverride(data, false)
}

// WithOverrideUpdate applies an incoming sparse override and screens supplied
// branch names for compatibility with Intake and Bridge.
func (r Repo) WithOverrideUpdate(data []byte) (Repo, RepoOverrideFields, error) {
	return r.applyOverride(data, true)
}

func (r Repo) applyOverride(data []byte, updating bool) (Repo, RepoOverrideFields, error) {
	var supplied RepoOverrideFields
	if len(data) == 0 {
		return r, supplied, nil
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return r, supplied, fmt.Errorf("config: repo override must be a JSON object")
	}
	var ov hotOverrideDoc
	if err := decodeConfig(data, &ov); err != nil {
		return r, supplied, fmt.Errorf("config: parse repo override: %w", err)
	}
	out := r
	var branch string
	if ov.BaseBranch != nil {
		// JSON decoding replaces invalid UTF-8, so inspect the raw field as well.
		if err := json.Unmarshal(ov.BaseBranch, &branch); err != nil || !validShortGitBranch(branch) ||
			(updating && (!utf8.Valid(ov.BaseBranch) || !safeOverrideTarget(branch))) {
			return r, supplied, fmt.Errorf("config: repo override base_branch must be a nonempty short Git branch name")
		}
		out.BaseBranch = branch
	}
	if ov.Enabled != nil {
		out.Enabled = *ov.Enabled
	}
	if ov.MergePolicy != nil {
		out.MergePolicy = strings.TrimSpace(*ov.MergePolicy)
	}
	if ov.MaxWorkersPerTask != nil {
		out.MaxWorkersPerTask = *ov.MaxWorkersPerTask
	}
	if ov.MaxActiveTasks.value != nil {
		out.MaxActiveTasks = *ov.MaxActiveTasks.value
	}
	if ov.WorkerTurnTimeoutMinutes != nil {
		out.WorkerTurnTimeoutMinutes = *ov.WorkerTurnTimeoutMinutes
	}
	if ov.MaxConsecutiveDesignTrips != nil {
		out.MaxConsecutiveDesignTrips = *ov.MaxConsecutiveDesignTrips
	}
	if ov.RequiredLabel != nil {
		out.RequiredLabel = strings.TrimSpace(*ov.RequiredLabel)
	}
	if ov.GitHubCommentFeedback != nil {
		out.GitHubCommentFeedback = *ov.GitHubCommentFeedback
	}
	if ov.Roles != nil {
		applyRolesOverlay(&out.Roles, ov.Roles)
	}
	if err := validateRepo(out); err != nil {
		return r, supplied, fmt.Errorf("config: %w", err)
	}
	return out, RepoOverrideFields{BaseBranch: branch, MaxActiveTasks: ov.MaxActiveTasks.value}, nil
}

// safeOverrideTarget adds the consumer restrictions to the legacy refname rules.
func safeOverrideTarget(branch string) bool {
	return branch != "@" && !strings.HasPrefix(strings.ToLower(branch), "refs/") &&
		!strings.ContainsFunc(branch, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		})
}

// Apply Git's refname rules for refs/heads/<branch> and require a short
// target name. Keep validation in-process for persisted override reads.
func validShortGitBranch(branch string) bool {
	if branch == "" || branch == "HEAD" || strings.HasPrefix(branch, "-") ||
		strings.HasPrefix(branch, "refs/") || strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, "~^:?*[\\") ||
		strings.ContainsFunc(branch, func(r rune) bool { return r < ' ' || r == 0x7f || unicode.IsSpace(r) }) {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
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

// ValidateSkills checks the selected reviewer protocol at service startup.
func (c Config) ValidateSkills() error {
	if _, err := review.LoadSkill(c.SkillsDir); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}
