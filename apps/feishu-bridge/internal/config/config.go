// Package config loads, validates and resolves the feishu-bridge
// configuration file. Secrets are never serialized and are only filled in
// by ResolveSecrets from the environment named by the *_env fields.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	// Embed the IANA timezone database so attention_reminder.timezone
	// validation and scheduling work in static (CGO_ENABLED=0) single-binary
	// deployments whose runtime image has no /usr/share/zoneinfo. The
	// embedded database is only consulted when the system copy is missing.
	_ "time/tzdata"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/protocol"
)

// Notification modes supported by Route.NotifyMode.
const (
	NotifyQuiet   = "quiet"
	NotifyCompact = "compact"
	NotifyVerbose = "verbose"
)

// Intake backends accepted by IntakeAgent.Backend (issue #358 adds codex
// alongside the original Pi backend). The backend key may be omitted, which
// selects DefaultIntakeBackend.
const (
	IntakeBackendPi    = "pi"
	IntakeBackendCodex = "codex"
)

// DefaultCodexIntakeModel is the model used when the codex backend is
// explicitly selected and model is omitted: the sentinel "default" lets the
// Codex CLI pick its own default model, mirroring the Daemon Lead role
// default.
const DefaultCodexIntakeModel = "default"

// Defaults applied by Load when optional fields are omitted.
const (
	DefaultMaxAttachmentMB         = 20
	DefaultIntakeDebounceMS        = 2500
	DefaultIntakeTimeoutSeconds    = 1200
	DefaultFetchMinIntervalSeconds = 60
	DefaultIntakeBackend           = IntakeBackendPi
	DefaultIntakeModel             = "zai/glm-5.3-flash"
	DefaultFeishuDomain            = "https://open.feishu.cn"
	DefaultNotifyMode              = NotifyCompact
)

// Daemon describes one apps/daemon node the bridge consumes events from.
type Daemon struct {
	NodeID   string `json:"node_id"`
	BaseURL  string `json:"base_url"`
	TokenEnv string `json:"token_env"`
	// Token is resolved from TokenEnv by ResolveSecrets and is never serialized.
	Token string `json:"-"`
}

// Bot describes one Feishu app identity.
type Bot struct {
	AppID        string `json:"app_id"`
	AppSecretEnv string `json:"app_secret_env"`
	// AppSecret is resolved from AppSecretEnv by ResolveSecrets and is never serialized.
	AppSecret string `json:"-"`
	OpenID    string `json:"open_id"`
	Domain    string `json:"domain"`
}

// Route maps one Feishu chat to one GitHub repository.
type Route struct {
	Bot         string `json:"bot"`
	ChatID      string `json:"chat_id"`
	Repo        string `json:"repo"`
	GHConfigDir string `json:"gh_config_dir"`
	NotifyMode  string `json:"notify_mode"`
	AllowIntake bool   `json:"allow_intake"`
	// AttentionDashboard enables the durable group attention dashboard card
	// (issue #243): one Schema 2.0 card per enabled bot/chat that lists the
	// route's open needs_input / ready_to_merge / reconcile tasks and is
	// updated in place. Default false: the key may be omitted entirely.
	AttentionDashboard bool `json:"attention_dashboard"`
	// MergeApprovers lists the Feishu open ids allowed to approve merges.
	// Parsing drops whitespace-only entries (they carry no recipient) and
	// keeps every other value verbatim, including malformed ones: the
	// shared Feishu mention validation gates actual native mentions at
	// render time, so config never silently rewrites what operators wrote.
	MergeApprovers []string `json:"merge_approvers"`
}

// AttentionReminder is the optional top-level scheduled attention digest
// policy (issue #242). The whole object is optional and the digest is off by
// default: when the key is absent, or when enabled is false, every other
// field is ignored and no digest is ever scheduled. All fields are JSON
// optional; exact defaults and the scheduling semantics live in
// apps/feishu-bridge/README.md §工作时段注意力汇总.
type AttentionReminder struct {
	// Enabled turns the digest on. Default false.
	Enabled bool `json:"enabled"`
	// Timezone is a required IANA timezone name (e.g. "Asia/Shanghai")
	// resolved with time.LoadLocation; every wall-clock field below is
	// interpreted in this zone.
	Timezone string `json:"timezone"`
	// Workdays are ISO weekday numbers, 1 (Monday) … 7 (Sunday). Empty
	// defaults to Monday–Friday.
	Workdays []int `json:"workdays"`
	// WindowStart/WindowEnd are strict local "HH:MM" bounds of the working
	// window on each working day (start < end, same local day; no overnight
	// windows). Defaults "09:00"…"19:00".
	WindowStart string `json:"window_start"`
	WindowEnd   string `json:"window_end"`
	// TriggerTimes are local "HH:MM" dispatch points inside the window;
	// each trigger opens one digest window that ends at the next trigger or
	// at window_end. Empty defaults to ["10:00", "16:00"].
	TriggerTimes []string `json:"trigger_times"`
	// MinAgeMinutes is the minimum open-attention age for a task to be
	// listed. Zero defaults to 60. The cap is a pure overflow guard (10
	// years in minutes, far below any time.Duration limit), not a policy.
	MinAgeMinutes int `json:"min_age_minutes"`
}

// Defaults for an enabled AttentionReminder whose optional fields are empty.
const (
	DefaultReminderWindowStart = "09:00"
	DefaultReminderWindowEnd   = "19:00"
	DefaultReminderMinAge      = 60
)

// varReminderTriggers is the default trigger schedule.
var defaultReminderTriggers = []string{"10:00", "16:00"}

// defaultReminderWorkdays is Monday–Friday in ISO numbering.
var defaultReminderWorkdays = []int{1, 2, 3, 4, 5}

// maxReminderMinAge caps min_age_minutes at a value no time.Duration can
// overflow (10 years of minutes); it is not a policy choice.
const maxReminderMinAge = 10 * 365 * 24 * 60

// IntakeAgent configures the read-only research agent used while collecting
// a request before an issue is filed.
type IntakeAgent struct {
	// Backend selects the coding agent: "pi" (also the default when the key
	// is omitted) or "codex" (issue #358). Unknown values are rejected.
	Backend string `json:"backend"`
	// Model is backend-specific: a provider-qualified model id for "pi",
	// an explicit Codex model name or "default" for "codex". Omitted under
	// the codex backend resolves to DefaultCodexIntakeModel; omitted
	// otherwise resolves to DefaultIntakeModel.
	Model                   string `json:"model"`
	WorkCacheDir            string `json:"work_cache_dir"`
	TimeoutSeconds          int    `json:"timeout_seconds"`
	FetchMinIntervalSeconds int    `json:"fetch_min_interval_seconds"`
}

// Config is the parsed feishu-bridge configuration.
type Config struct {
	Database          string         `json:"database"`
	AttachmentDir     string         `json:"attachment_dir"`
	SkillsDir         string         `json:"skills_dir,omitempty"`
	WebConsoleBaseURL string         `json:"web_console_base_url,omitempty"`
	MaxAttachmentMB   int            `json:"max_attachment_mb"`
	IntakeDebounceMS  int            `json:"intake_debounce_ms"`
	Daemons           []Daemon       `json:"daemons"`
	Bots              map[string]Bot `json:"bots"`
	Routes            []Route        `json:"routes"`
	IntakeAgent       IntakeAgent    `json:"intake_agent"`
	// FrontDeskReportDirs is retained for strict decoding of legacy JSON.
	//
	// Deprecated: This field is ignored.
	FrontDeskReportDirs []string `json:"front_desk_report_dirs,omitempty"`
	// AttentionReminder is the optional scheduled attention digest policy;
	// nil (key absent) means the digest is off. The pointer preserves the
	// absent/present distinction under strict JSON decoding.
	AttentionReminder *AttentionReminder `json:"attention_reminder"`
}

// Reasonable upper bounds so downstream byte/time multiplications
// (max_attachment_mb<<20, debounce/timeout durations) cannot overflow.
const (
	maxAttachmentMBLimit = 4096
	durationMSLimit      = 24 * 60 * 60 * 1000
	durationSecondsLimit = 24 * 60 * 60
)

var (
	identifierRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	ownerRe      = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	// GitHub repository names may legitimately lead with punctuation, e.g.
	// the .github meta repository.
	repoNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	chatIDRe   = regexp.MustCompile(`^\S{1,128}$`)
)

// Load reads and parses the JSON configuration at path, applies defaults and
// validates it. Parsing is strict: unknown fields and trailing values are
// rejected. Secrets are not resolved by Load; call ResolveSecrets on the
// returned value.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if _, err := protocol.LoadIntake(cfg.SkillsDir); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes strict JSON into a Config and applies defaults and validation.
func Parse(data []byte) (Config, error) {
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, errors.New("empty configuration document")
		}
		return Config{}, err
	}
	// dec.More() accepts a raw trailing delimiter at the top level, so a
	// second decode must observe exactly io.EOF.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Config{}, errors.New("trailing values after the JSON document")
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ResolveSecrets returns a deep copy of the configuration with daemon tokens
// and bot app secrets read from the environment. The receiver is not
// mutated, and error messages name the environment variable but never the
// resolved secret value.
func (c Config) ResolveSecrets() (Config, error) {
	resolved := c.clone()
	resolved.applyDefaults()
	if err := resolved.Validate(); err != nil {
		return Config{}, err
	}
	for i := range resolved.Daemons {
		token, err := readSecret(fmt.Sprintf("daemons[%d].token_env", i), resolved.Daemons[i].TokenEnv)
		if err != nil {
			return Config{}, err
		}
		resolved.Daemons[i].Token = token
	}
	for _, name := range sortedBotNames(resolved.Bots) {
		secret, err := readSecret("bots["+name+"].app_secret_env", resolved.Bots[name].AppSecretEnv)
		if err != nil {
			return Config{}, err
		}
		bot := resolved.Bots[name]
		bot.AppSecret = secret
		resolved.Bots[name] = bot
	}
	return resolved, nil
}

// Route returns the route configured for a bot and chat pair.
func (c Config) Route(bot, chatID string) (Route, bool) {
	for _, r := range c.Routes {
		if r.Bot == bot && r.ChatID == chatID {
			return r, true
		}
	}
	return Route{}, false
}

// RepoRoute returns the route configured for a repository, comparing the
// owner/name canonical lower-case form.
func (c Config) RepoRoute(repo string) (Route, bool) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	for _, r := range c.Routes {
		if strings.ToLower(strings.TrimSpace(r.Repo)) == repo {
			return r, true
		}
	}
	return Route{}, false
}

func (c *Config) applyDefaults() {
	c.SkillsDir = strings.TrimSpace(c.SkillsDir)
	dbDir := ""
	if c.Database != "" {
		dbDir = filepath.Dir(c.Database)
	}
	if c.AttachmentDir == "" && dbDir != "" {
		c.AttachmentDir = filepath.Join(dbDir, "attachments")
	}
	if c.MaxAttachmentMB == 0 {
		c.MaxAttachmentMB = DefaultMaxAttachmentMB
	}
	if c.IntakeDebounceMS == 0 {
		c.IntakeDebounceMS = DefaultIntakeDebounceMS
	}
	agent := &c.IntakeAgent
	if agent.Backend == "" {
		agent.Backend = DefaultIntakeBackend
	}
	if agent.Model == "" {
		// Pi keeps the provider-qualified default; an explicitly selected
		// codex backend (issue #358) delegates model choice to the Codex CLI
		// default instead of inheriting the Pi model.
		if agent.Backend == IntakeBackendCodex {
			agent.Model = DefaultCodexIntakeModel
		} else {
			agent.Model = DefaultIntakeModel
		}
	}
	if agent.WorkCacheDir == "" && dbDir != "" {
		agent.WorkCacheDir = filepath.Join(dbDir, "intake-repos")
	}
	if agent.TimeoutSeconds == 0 {
		agent.TimeoutSeconds = DefaultIntakeTimeoutSeconds
	}
	if agent.FetchMinIntervalSeconds == 0 {
		agent.FetchMinIntervalSeconds = DefaultFetchMinIntervalSeconds
	}
	for i := range c.Routes {
		if c.Routes[i].NotifyMode == "" {
			c.Routes[i].NotifyMode = DefaultNotifyMode
		}
		// Whitespace-only entries are dropped in place (ResolveSecrets has
		// already cloned the slice); nonblank values are preserved exactly,
		// malformed ones included, for the render-time mention filter.
		c.Routes[i].MergeApprovers = slices.DeleteFunc(c.Routes[i].MergeApprovers, func(approver string) bool {
			return strings.TrimSpace(approver) == ""
		})
	}
	for name, bot := range c.Bots {
		if bot.Domain == "" {
			bot.Domain = DefaultFeishuDomain
			c.Bots[name] = bot
		}
	}
	if c.AttentionReminder != nil && c.AttentionReminder.Enabled {
		c.AttentionReminder.applyDefaults()
	}
}

// reminderClockRe matches a strict local "HH:MM" wall-clock string.
var reminderClockRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

func (r *AttentionReminder) applyDefaults() {
	if len(r.Workdays) == 0 {
		r.Workdays = append([]int(nil), defaultReminderWorkdays...)
	}
	if r.WindowStart == "" {
		r.WindowStart = DefaultReminderWindowStart
	}
	if r.WindowEnd == "" {
		r.WindowEnd = DefaultReminderWindowEnd
	}
	if len(r.TriggerTimes) == 0 {
		r.TriggerTimes = append([]string(nil), defaultReminderTriggers...)
	}
	if r.MinAgeMinutes == 0 {
		r.MinAgeMinutes = DefaultReminderMinAge
	}
}

// ReminderClock parses a strict "HH:MM" local wall-clock string into minutes
// since local midnight. Exported so the scheduler and validators share one
// exact grammar (no "9:30", no seconds, no 24:00).
func ReminderClock(s string) (int, bool) {
	if !reminderClockRe.MatchString(s) {
		return 0, false
	}
	return int(s[0]-'0')*600 + int(s[1]-'0')*60 + int(s[3]-'0')*10 + int(s[4]-'0'), true
}

// ValidateReminder checks one attention reminder policy. Only meaningful for
// an enabled policy; a disabled one is inert and its fields are ignored.
func ValidateReminder(r AttentionReminder) error {
	if !r.Enabled {
		return nil
	}
	if strings.TrimSpace(r.Timezone) == "" {
		return errors.New("attention_reminder.timezone is required when enabled")
	}
	// "Local" names the process's ambient zone, which is environment-dependent
	// and would silently change schedules between hosts: refuse it.
	if strings.EqualFold(strings.TrimSpace(r.Timezone), "Local") {
		return errors.New("attention_reminder.timezone must name a fixed IANA zone, not Local")
	}
	if _, err := time.LoadLocation(strings.TrimSpace(r.Timezone)); err != nil {
		return fmt.Errorf("attention_reminder.timezone %q is not a valid IANA timezone", r.Timezone)
	}
	if len(r.Workdays) > 7 {
		return errors.New("attention_reminder.workdays carries more than 7 entries")
	}
	seenDay := make(map[int]bool, len(r.Workdays))
	for _, day := range r.Workdays {
		if day < 1 || day > 7 {
			return fmt.Errorf("attention_reminder.workdays entry %d must be an ISO weekday 1 (Monday) … 7 (Sunday)", day)
		}
		if seenDay[day] {
			return fmt.Errorf("attention_reminder.workdays entry %d is duplicated", day)
		}
		seenDay[day] = true
	}
	start, okStart := ReminderClock(r.WindowStart)
	end, okEnd := ReminderClock(r.WindowEnd)
	if !okStart {
		return fmt.Errorf("attention_reminder.window_start %q must be a strict HH:MM time", r.WindowStart)
	}
	if !okEnd {
		return fmt.Errorf("attention_reminder.window_end %q must be a strict HH:MM time", r.WindowEnd)
	}
	if start >= end {
		return fmt.Errorf("attention_reminder.window_start %s must be strictly before window_end %s (same local day, no overnight windows)", r.WindowStart, r.WindowEnd)
	}
	if len(r.TriggerTimes) == 0 || len(r.TriggerTimes) > 48 {
		return fmt.Errorf("attention_reminder.trigger_times must carry 1–48 entries")
	}
	for i, raw := range r.TriggerTimes {
		trigger, ok := ReminderClock(raw)
		if !ok {
			return fmt.Errorf("attention_reminder.trigger_times[%d] %q must be a strict HH:MM time", i, raw)
		}
		if trigger < start || trigger >= end {
			return fmt.Errorf("attention_reminder.trigger_times[%d] %s must lie inside the working window [%s, %s)", i, raw, r.WindowStart, r.WindowEnd)
		}
	}
	if r.MinAgeMinutes < 0 {
		return errors.New("attention_reminder.min_age_minutes must not be negative")
	}
	if r.MinAgeMinutes > maxReminderMinAge {
		return fmt.Errorf("attention_reminder.min_age_minutes must not exceed %d", maxReminderMinAge)
	}
	return nil
}

// Validate checks identifiers, references, uniqueness and URL forms.
func (c Config) Validate() error {
	if c.WebConsoleBaseURL != "" && webConsoleBase(c.WebConsoleBaseURL) == nil {
		return errors.New("web_console_base_url must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	if strings.TrimSpace(c.Database) == "" {
		return errors.New("database path is required")
	}
	if strings.TrimSpace(c.AttachmentDir) == "" {
		return errors.New("attachment_dir is required (set database so it can be derived)")
	}
	if c.MaxAttachmentMB < 0 {
		return errors.New("max_attachment_mb must not be negative")
	}
	if c.MaxAttachmentMB > maxAttachmentMBLimit {
		return fmt.Errorf("max_attachment_mb must not exceed %d", maxAttachmentMBLimit)
	}
	if c.IntakeDebounceMS < 0 {
		return errors.New("intake_debounce_ms must not be negative")
	}
	if c.IntakeDebounceMS > durationMSLimit {
		return fmt.Errorf("intake_debounce_ms must not exceed %d", durationMSLimit)
	}
	agent := c.IntakeAgent
	switch agent.Backend {
	case IntakeBackendPi, IntakeBackendCodex:
	default:
		// The empty backend (Validate called without applyDefaults) also
		// lands here and is rejected as unsupported.
		return fmt.Errorf("intake_agent.backend %q is not supported; only %q or %q", agent.Backend, IntakeBackendPi, IntakeBackendCodex)
	}
	if agent.Model == "" {
		return errors.New("intake_agent.model is required")
	}
	if agent.WorkCacheDir == "" {
		return errors.New("intake_agent.work_cache_dir is required (set database so it can be derived)")
	}
	if agent.TimeoutSeconds <= 0 {
		return errors.New("intake_agent.timeout_seconds must be positive")
	}
	if agent.TimeoutSeconds > durationSecondsLimit {
		return fmt.Errorf("intake_agent.timeout_seconds must not exceed %d", durationSecondsLimit)
	}
	if agent.FetchMinIntervalSeconds < 0 {
		return errors.New("intake_agent.fetch_min_interval_seconds must not be negative")
	}
	if agent.FetchMinIntervalSeconds > durationSecondsLimit {
		return fmt.Errorf("intake_agent.fetch_min_interval_seconds must not exceed %d", durationSecondsLimit)
	}
	if c.AttentionReminder != nil {
		if err := ValidateReminder(*c.AttentionReminder); err != nil {
			return err
		}
	}
	if len(c.Bots) == 0 {
		return errors.New("at least one bot must be configured")
	}
	seenAppID := make(map[string]string, len(c.Bots))
	seenOpenID := make(map[string]string, len(c.Bots))
	for _, name := range sortedBotNames(c.Bots) {
		bot := c.Bots[name]
		if !identifierRe.MatchString(name) {
			return fmt.Errorf("bot name %q is not a valid identifier", name)
		}
		if bot.AppID == "" {
			return fmt.Errorf("bots[%s].app_id is required", name)
		}
		if !envNameRe.MatchString(bot.AppSecretEnv) {
			return fmt.Errorf("bots[%s].app_secret_env %q is not a valid environment variable name", name, bot.AppSecretEnv)
		}
		if bot.OpenID == "" {
			return fmt.Errorf("bots[%s].open_id is required", name)
		}
		if err := validateBaseURL("bots["+name+"].domain", bot.Domain); err != nil {
			return err
		}
		if prev, ok := seenAppID[bot.AppID]; ok {
			return fmt.Errorf("bots[%s].app_id is already configured on bot %s", name, prev)
		}
		seenAppID[bot.AppID] = name
		if prev, ok := seenOpenID[bot.OpenID]; ok {
			return fmt.Errorf("bots[%s].open_id is already configured on bot %s", name, prev)
		}
		seenOpenID[bot.OpenID] = name
	}
	seenNode := make(map[string]string, len(c.Daemons))
	seenBaseURL := make(map[string]string, len(c.Daemons))
	for i, daemon := range c.Daemons {
		if !identifierRe.MatchString(daemon.NodeID) {
			return fmt.Errorf("daemons[%d].node_id %q is not a valid identifier", i, daemon.NodeID)
		}
		if err := validateBaseURL(fmt.Sprintf("daemons[%d].base_url", i), daemon.BaseURL); err != nil {
			return err
		}
		if !envNameRe.MatchString(daemon.TokenEnv) {
			return fmt.Errorf("daemons[%d].token_env %q is not a valid environment variable name", i, daemon.TokenEnv)
		}
		if prev, ok := seenNode[daemon.NodeID]; ok {
			return fmt.Errorf("daemons[%d].node_id %q is already configured on daemon %s", i, daemon.NodeID, prev)
		}
		seenNode[daemon.NodeID] = daemon.NodeID
		if prev, ok := seenBaseURL[daemon.BaseURL]; ok {
			return fmt.Errorf("daemons[%d].base_url %q is already configured for node %s", i, daemon.BaseURL, prev)
		}
		seenBaseURL[daemon.BaseURL] = daemon.NodeID
	}
	seenBotChat := make(map[string]string, len(c.Routes))
	seenRepo := make(map[string]string, len(c.Routes))
	for i, route := range c.Routes {
		if !identifierRe.MatchString(route.Bot) {
			return fmt.Errorf("routes[%d].bot %q is not a valid identifier", i, route.Bot)
		}
		if _, ok := c.Bots[route.Bot]; !ok {
			return fmt.Errorf("routes[%d] references unknown bot %q", i, route.Bot)
		}
		if !chatIDRe.MatchString(route.ChatID) {
			return fmt.Errorf("routes[%d].chat_id %q is not a valid chat id", i, route.ChatID)
		}
		if err := validateRepo(route.Repo); err != nil {
			return fmt.Errorf("routes[%d]: %v", i, err)
		}
		switch route.NotifyMode {
		case NotifyQuiet, NotifyCompact, NotifyVerbose:
		default:
			return fmt.Errorf("routes[%d].notify_mode %q must be quiet, compact or verbose", i, route.NotifyMode)
		}
		chatKey := route.Bot + "\x00" + route.ChatID
		if prev, ok := seenBotChat[chatKey]; ok {
			return fmt.Errorf("routes[%d] duplicates bot/chat of route %s", i, prev)
		}
		seenBotChat[chatKey] = fmt.Sprintf("%d", i)
		canonical := canonicalRepoName(route.Repo)
		if prev, ok := seenRepo[canonical]; ok {
			return fmt.Errorf("routes[%d] repo %q duplicates route %s", i, route.Repo, prev)
		}
		seenRepo[canonical] = fmt.Sprintf("%d", i)
	}
	return nil
}

// canonicalRepoName normalizes a repo to the lower-case owner/name form
// used both for duplicate-route detection and lookup.
func canonicalRepoName(repo string) string {
	return strings.ToLower(strings.TrimSpace(repo))
}

func validateRepo(repo string) error {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("repo %q must be owner/name", repo)
	}
	if !ownerRe.MatchString(owner) {
		return fmt.Errorf("repo owner %q is not a valid GitHub owner", owner)
	}
	if !repoNameRe.MatchString(name) {
		return fmt.Errorf("repo name %q is not a valid GitHub repository name", name)
	}
	return nil
}

// TaskLogsURL returns the configured task detail link. Task IDs are a single
// identifier segment, so persisted data cannot change the configured route.
func (c Config) TaskLogsURL(taskID string) string {
	base := webConsoleBase(c.WebConsoleBaseURL)
	if base == nil || !identifierRe.MatchString(taskID) {
		return ""
	}
	target := base.JoinPath("tasks", taskID)
	target.RawQuery = "tab=logs"
	return target.String()
}

var webConsoleHost = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?\.?$`)

func webConsoleBase(raw string) *url.URL {
	if raw == "" || len(raw) > 1024 || strings.ContainsAny(raw, "\\?#") ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil
	}
	base, err := url.Parse(raw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil ||
		base.RawPath != "" || strings.ContainsAny(base.Path, "\\?#") ||
		strings.ContainsFunc(base.Path, unicode.IsControl) {
		return nil
	}
	host := base.Hostname()
	if strings.HasPrefix(base.Host, "[") {
		if !strings.Contains(host, ":") || net.ParseIP(host) == nil {
			return nil
		}
	} else if !webConsoleHost.MatchString(host) || strings.Contains(host, "..") {
		return nil
	}
	if strings.HasSuffix(base.Host, ":") {
		return nil
	}
	if port := base.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil
		}
	}
	return base
}

func validateBaseURL(field, raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid URL: %v", field, raw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s %q must use http or https", field, raw)
	}
	if parsed.Host == "" {
		return fmt.Errorf("%s %q must be an absolute URL", field, raw)
	}
	if parsed.User != nil {
		// Never echo the raw URL: it may carry embedded credentials.
		return fmt.Errorf("%s must not contain userinfo credentials", field)
	}
	if parsed.RawQuery != "" {
		return fmt.Errorf("%s must not contain a query string", field)
	}
	if parsed.Fragment != "" {
		return fmt.Errorf("%s must not contain a fragment", field)
	}
	return nil
}

func readSecret(field, env string) (string, error) {
	value, ok := os.LookupEnv(env)
	if !ok || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("environment variable %s (from %s) is not set", env, field)
	}
	return value, nil
}

func sortedBotNames(bots map[string]Bot) []string {
	names := make([]string, 0, len(bots))
	for name := range bots {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (c Config) clone() Config {
	out := c
	out.Daemons = append([]Daemon(nil), c.Daemons...)
	out.FrontDeskReportDirs = append([]string(nil), c.FrontDeskReportDirs...)
	if c.AttentionReminder != nil {
		reminder := *c.AttentionReminder
		reminder.Workdays = append([]int(nil), c.AttentionReminder.Workdays...)
		reminder.TriggerTimes = append([]string(nil), c.AttentionReminder.TriggerTimes...)
		out.AttentionReminder = &reminder
	}
	out.Routes = make([]Route, len(c.Routes))
	for i, route := range c.Routes {
		route.MergeApprovers = append([]string(nil), route.MergeApprovers...)
		out.Routes[i] = route
	}
	out.Bots = make(map[string]Bot, len(c.Bots))
	for name, bot := range c.Bots {
		out.Bots[name] = bot
	}
	return out
}
