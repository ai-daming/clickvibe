package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

const baseConfigJSON = `{
	"database": "` + "`DB`" + `",
	"daemons": [
		{"node_id": "daming-ubuntu", "base_url": "http://127.0.0.1:7857", "token_env": "TEST_DAEMON_TOKEN"}
	],
	"bots": {
		"main-bot": {"app_id": "cli_a", "app_secret_env": "TEST_BOT_SECRET", "open_id": "ou_bot"}
	},
	"routes": [
		{
			"bot": "main-bot",
			"chat_id": "oc_mr1b",
			"repo": "1b-Coach/MR-1b",
			"gh_config_dir": "/etc/clickvibe/gh-1b",
			"allow_intake": true,
			"merge_approvers": ["ou_admin"]
		}
	]
}`

func loadBase(t *testing.T) Config {
	t.Helper()
	cfg, err := Load(writeTempConfig(t, strings.ReplaceAll(baseConfigJSON, "`DB`", filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.sqlite")))))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLoadAppliesDefaults(t *testing.T) {
	cfg := loadBase(t)
	dbDir := filepath.Dir(cfg.Database)
	if cfg.AttachmentDir != filepath.Join(dbDir, "attachments") {
		t.Errorf("attachment dir default: got %q", cfg.AttachmentDir)
	}
	if cfg.MaxAttachmentMB != 20 {
		t.Errorf("max attachment MB: got %d", cfg.MaxAttachmentMB)
	}
	if cfg.IntakeDebounceMS != 2500 {
		t.Errorf("debounce ms: got %d", cfg.IntakeDebounceMS)
	}
	agent := cfg.IntakeAgent
	if agent.Backend != DefaultIntakeBackend || agent.Model != DefaultIntakeModel {
		t.Errorf("agent defaults: got backend=%q model=%q", agent.Backend, agent.Model)
	}
	if agent.TimeoutSeconds != 1200 || agent.FetchMinIntervalSeconds != 60 {
		t.Errorf("agent numbers: got timeout=%d fetch=%d", agent.TimeoutSeconds, agent.FetchMinIntervalSeconds)
	}
	if agent.WorkCacheDir != filepath.Join(dbDir, "intake-repos") {
		t.Errorf("work cache dir: got %q", agent.WorkCacheDir)
	}
	bot := cfg.Bots["main-bot"]
	if bot.Domain != DefaultFeishuDomain {
		t.Errorf("domain default: got %q", bot.Domain)
	}
	route := cfg.Routes[0]
	if route.NotifyMode != NotifyCompact {
		t.Errorf("notify mode default: got %q", route.NotifyMode)
	}
}

func TestLoadReportsInvalidSkillsOverride(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	source := strings.Replace(baseConfigJSON, "{", "{\n  \"skills_dir\": "+strconv.Quote(missing)+",", 1)
	path := writeTempConfig(t, strings.ReplaceAll(source, "`DB`", "bridge.sqlite"))
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), missing) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid skills_dir did not report its cause: %v", err)
	}
}

func TestLoadRejectsUnknownFieldAndTrailingValues(t *testing.T) {
	withUnknown := strings.Replace(baseConfigJSON, "`DB`", "/tmp/x.sqlite", 1)
	withUnknown = strings.Replace(withUnknown, "\"daemons\"", "\"wat\": 1,\n\t\"daemons\"", 1)
	if _, err := Load(writeTempConfig(t, withUnknown)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field: got %v", err)
	}
	withTrailing := strings.Replace(baseConfigJSON, "`DB`", "/tmp/x.sqlite", 1) + "\n{}"
	if _, err := Load(writeTempConfig(t, withTrailing)); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("trailing values: got %v", err)
	}
	if _, err := Load(writeTempConfig(t, "")); err == nil {
		t.Fatal("empty document must fail")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	fill := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite")
	cases := map[string]string{
		"bad repo":        strings.Replace(fill, `"repo": "1b-Coach/MR-1b"`, `"repo": "just-a-name"`, 1),
		"unknown bot":     strings.Replace(fill, `"bot": "main-bot"`, `"bot": "ghost"`, 1),
		"bad notify mode": strings.Replace(fill, `"allow_intake": true`, `"allow_intake": true, "notify_mode": "loud"`, 1),
		"bad daemon url":  strings.Replace(fill, `"base_url": "http://127.0.0.1:7857"`, `"base_url": "127.0.0.1:7857"`, 1),
		"bad env name":    strings.Replace(fill, `"token_env": "TEST_DAEMON_TOKEN"`, `"token_env": "9BAD ENV"`, 1),
		"negative number": strings.Replace(fill, `"gh_config_dir": "/etc/clickvibe/gh-1b"`, `"gh_config_dir": "/etc/clickvibe/gh-1b", "max_attachment_mb": -1`, 1),
		"duplicate bot/chat": strings.Replace(fill,
			`"merge_approvers": ["ou_admin"]`,
			`"merge_approvers": ["ou_admin"]}, {"bot": "main-bot", "chat_id": "oc_mr1b", "repo": "ai-daming/other"`, 1),
		"duplicate repo": strings.Replace(fill,
			`"merge_approvers": ["ou_admin"]`,
			`"merge_approvers": ["ou_admin"]}, {"bot": "main-bot", "chat_id": "oc_other", "repo": "1b-coach/mr-1b"`, 1),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeTempConfig(t, body)); err == nil {
				t.Fatalf("%s: expected validation error", name)
			}
		})
	}
}

func TestDaemonAndBotIdentityUniqueness(t *testing.T) {
	cfg := loadBase(t)
	cfg.Daemons = append(cfg.Daemons, Daemon{NodeID: "daming-ubuntu", BaseURL: "http://127.0.0.1:9999", TokenEnv: "TEST_DAEMON_TOKEN"})
	if err := cfg.Validate(); err == nil {
		t.Fatal("duplicate node id must fail")
	}
	cfg2 := loadBase(t)
	cfg2.Daemons = append(cfg2.Daemons, Daemon{NodeID: "second-node", BaseURL: "http://127.0.0.1:7857", TokenEnv: "TEST_DAEMON_TOKEN"})
	if err := cfg2.Validate(); err == nil {
		t.Fatal("duplicate base url must fail")
	}
	cfg3 := loadBase(t)
	bot := cfg3.Bots["main-bot"]
	bot.OpenID = "ou_dup"
	cfg3.Bots["second"] = Bot{AppID: "cli_a", AppSecretEnv: "TEST_BOT_SECRET", OpenID: "ou_bot"}
	if err := cfg3.Validate(); err == nil {
		t.Fatal("duplicate bot identities must fail")
	}
	_ = bot
}

// ---------- merge_approvers normalization ----------

// Fixture open ids: validApprover is genuinely Feishu-valid (ou_ plus 32
// alphanumerics); paddedApprover is a different otherwise-valid id wrapped
// in whitespace — malformed for the mention filter, yet retained exactly.
var (
	validApprover     = "ou_" + strings.Repeat("a", 32)
	paddedApprover    = " " + "ou_" + strings.Repeat("b", 32) + "\t"
	malformedApprover = "not-an-open-id"
)

// TestMergeApproversDropBlankKeepExactValues covers Parse: whitespace-only
// merge_approvers values (empty, spaces, newline/tab, fullwidth space) are
// ignored, while every nonblank string is retained verbatim — including the
// malformed id and the padded otherwise-valid id, which the shared Feishu
// mention validation gates at render time instead of at config load.
func TestMergeApproversDropBlankKeepExactValues(t *testing.T) {
	fill := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite")
	withValues := strings.Replace(fill, `"merge_approvers": ["ou_admin"]`,
		`"merge_approvers": [`+strconv.Quote(validApprover)+`, "", "   ", "\n\t\u3000", `+
			strconv.Quote(malformedApprover)+`, `+strconv.Quote(paddedApprover)+`]`, 1)
	cfg, err := Parse([]byte(withValues))
	if err != nil {
		t.Fatalf("blank and malformed approvers must parse: %v", err)
	}
	want := []string{validApprover, malformedApprover, paddedApprover}
	if got := cfg.Routes[0].MergeApprovers; !slices.Equal(got, want) {
		t.Fatalf("merge_approvers = %q, want exact nonblank values %q", got, want)
	}
}

// TestMergeApproversAllBlankKeepsRouteUsable covers Parse with no usable
// approver at all: every whitespace-only value is dropped, the route stays
// valid, and no entry survives.
func TestMergeApproversAllBlankKeepsRouteUsable(t *testing.T) {
	fill := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite")
	for name, raw := range map[string]string{
		"empty only":     `"merge_approvers": [""]`,
		"all whitespace": `"merge_approvers": ["", " ", "\t\n\u3000"]`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse([]byte(strings.Replace(fill, `"merge_approvers": ["ou_admin"]`, raw, 1)))
			if err != nil {
				t.Fatalf("%s must parse without a usable approver: %v", name, err)
			}
			if got := cfg.Routes[0].MergeApprovers; len(got) != 0 {
				t.Fatalf("merge_approvers = %q, want no entries", got)
			}
		})
	}
}

// TestLoadIgnoresBlankMergeApprovers covers the Load path end to end:
// blank values are dropped, the Feishu-valid id survives, and the padded
// otherwise-valid id is retained exactly — spaces and all — so the mention
// filter stays the single gatekeeper.
func TestLoadIgnoresBlankMergeApprovers(t *testing.T) {
	source := strings.Replace(baseConfigJSON, `"merge_approvers": ["ou_admin"]`,
		`"merge_approvers": ["", `+strconv.Quote(validApprover)+`, "\t", `+strconv.Quote(paddedApprover)+`]`, 1)
	cfg, err := Load(writeTempConfig(t, strings.ReplaceAll(source, "`DB`", filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.sqlite")))))
	if err != nil {
		t.Fatalf("Load must ignore blank approvers: %v", err)
	}
	want := []string{validApprover, paddedApprover}
	if got := cfg.Routes[0].MergeApprovers; !slices.Equal(got, want) {
		t.Fatalf("merge_approvers = %q, want exact retention of %q", got, want)
	}
}

// TestAttentionDashboardRouteFlag pins the per-route dashboard switch
// (issue #243): absent keys default to false, an explicit false stays
// false, an explicit true enables the route, and the flag survives the
// ResolveSecrets deep copy.
func TestAttentionDashboardRouteFlag(t *testing.T) {
	cfg := loadBase(t)
	if cfg.Routes[0].AttentionDashboard {
		t.Fatal("attention_dashboard must default to false when the key is absent")
	}
	raw := strings.ReplaceAll(baseConfigJSON, "`DB`", filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.sqlite")))
	raw = strings.ReplaceAll(raw, "\"allow_intake\": true", "\"allow_intake\": true,\n\t\t\t\"attention_dashboard\": true")
	enabled, err := Load(writeTempConfig(t, raw))
	if err != nil {
		t.Fatalf("load with attention_dashboard: %v", err)
	}
	if !enabled.Routes[0].AttentionDashboard {
		t.Fatal("attention_dashboard=true must parse and enable the route")
	}
	t.Setenv("TEST_DAEMON_TOKEN", "t")
	t.Setenv("TEST_BOT_SECRET", "s")
	resolved, err := enabled.ResolveSecrets()
	if err != nil {
		t.Fatalf("resolve secrets: %v", err)
	}
	if !resolved.Routes[0].AttentionDashboard {
		t.Fatal("attention_dashboard flag lost across ResolveSecrets clone")
	}
}

func TestRouteLookup(t *testing.T) {
	cfg := loadBase(t)
	if _, ok := cfg.Route("main-bot", "oc_mr1b"); !ok {
		t.Fatal("route lookup by bot+chat failed")
	}
	if _, ok := cfg.Route("main-bot", "oc_missing"); ok {
		t.Fatal("route lookup must miss unknown chat")
	}
	route, ok := cfg.RepoRoute("1B-COACH/mr-1b")
	if !ok {
		t.Fatal("repo route lookup must be case-insensitive")
	}
	if route.ChatID != "oc_mr1b" {
		t.Fatalf("repo route: got %+v", route)
	}
	if _, ok := cfg.RepoRoute("ai-daming/clickvibe"); ok {
		t.Fatal("repo route must miss unknown repo")
	}
}

func TestResolveSecrets(t *testing.T) {
	t.Setenv("TEST_DAEMON_TOKEN", "daemon-token-value")
	t.Setenv("TEST_BOT_SECRET", "bot-secret-value")
	cfg := loadBase(t)
	resolved, err := cfg.ResolveSecrets()
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Daemons[0].Token != "daemon-token-value" {
		t.Fatalf("daemon token not resolved: %q", resolved.Daemons[0].Token)
	}
	if resolved.Bots["main-bot"].AppSecret != "bot-secret-value" {
		t.Fatalf("bot secret not resolved: %q", resolved.Bots["main-bot"].AppSecret)
	}
	// The original must not be mutated.
	if cfg.Daemons[0].Token != "" || cfg.Bots["main-bot"].AppSecret != "" {
		t.Fatal("ResolveSecrets mutated the original config")
	}
	bot := cfg.Bots["main-bot"]
	bot.AppSecret = "tampered"
	cfg.Bots["main-bot"] = bot
	if resolved.Bots["main-bot"].AppSecret == "tampered" {
		t.Fatal("ResolveSecrets returned a shallow copy of the bots map")
	}
	data, err := json.Marshal(resolved)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "bot-secret-value") || strings.Contains(string(data), "daemon-token-value") {
		t.Fatalf("secrets must never serialize: %s", data)
	}
}

func TestResolveSecretsMissingEnv(t *testing.T) {
	t.Setenv("TEST_DAEMON_TOKEN", "present")
	cfg := loadBase(t)
	os.Unsetenv("TEST_BOT_SECRET")
	if _, err := cfg.ResolveSecrets(); err == nil || !strings.Contains(err.Error(), "TEST_BOT_SECRET") {
		t.Fatalf("missing bot secret env: got %v", err)
	}
	os.Unsetenv("TEST_DAEMON_TOKEN")
	if _, err := cfg.ResolveSecrets(); err == nil || !strings.Contains(err.Error(), "TEST_DAEMON_TOKEN") {
		t.Fatalf("missing daemon token env: got %v", err)
	}
}

func TestConfigHardeningRegressions(t *testing.T) {
	fill := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite")

	// Punctuation-leading GitHub repository such as .github is legitimate.
	withGithub := strings.Replace(fill, `"repo": "1b-Coach/MR-1b"`, `"repo": "1b-Coach/.github"`, 1)
	cfg, err := Parse([]byte(withGithub))
	if err != nil {
		t.Fatalf(".github repo must parse: %v", err)
	}
	if cfg.Routes[0].Repo != "1b-Coach/.github" {
		t.Fatalf("repo preserved: %s", cfg.Routes[0].Repo)
	}

	// dec.More() alone accepts a raw trailing delimiter; Parse must reject.
	withComma := fill + ","
	if _, err := Parse([]byte(withComma)); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("raw trailing delimiter: %v", err)
	}

	// Unsupported intake backend.
	withBackend := strings.Replace(fill, `"daemons"`, `"intake_agent": {"backend": "claude"}, "daemons"`, 1)
	if _, err := Parse([]byte(withBackend)); err == nil || !strings.Contains(err.Error(), "backend") {
		t.Fatalf("unsupported backend must fail: %v", err)
	}

	// Overflow guards.
	withBigMB := strings.Replace(fill, `"daemons"`, `"max_attachment_mb": 100000, "daemons"`, 1)
	if _, err := Parse([]byte(withBigMB)); err == nil {
		t.Fatal("unreasonable max_attachment_mb must fail")
	}
	withBigMS := strings.Replace(fill, `"daemons"`, `"intake_debounce_ms": 990000000, "daemons"`, 1)
	if _, err := Parse([]byte(withBigMS)); err == nil {
		t.Fatal("unreasonable intake_debounce_ms must fail")
	}
	withBigTimeout := strings.Replace(fill, `"daemons"`, `"intake_agent": {"timeout_seconds": 990000000}, "daemons"`, 1)
	if _, err := Parse([]byte(withBigTimeout)); err == nil {
		t.Fatal("unreasonable timeout_seconds must fail")
	}
}

// ---------------------------------------------------------------------------
// intake_agent.backend (issue #358): codex joins pi. The omitted backend
// keeps the Pi defaults; an explicitly selected codex backend with an
// omitted model resolves to the Codex CLI default sentinel instead.
// ---------------------------------------------------------------------------

// withIntakeAgent injects an intake_agent object literal into the base
// config document, before the daemons section.
func withIntakeAgent(agent string) string {
	fill := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite")
	return strings.Replace(fill, `"daemons"`, agent+`, "daemons"`, 1)
}

// TestLoadIntakeBackendPiSemanticsRetained pins the Pi path: an explicit
// "pi" backend behaves exactly like the omitted key — model defaults to the
// provider-qualified Pi default, and an explicit model is kept verbatim.
func TestLoadIntakeBackendPiSemanticsRetained(t *testing.T) {
	cfg, err := Load(writeTempConfig(t, withIntakeAgent(`"intake_agent": {"backend": "pi"}`)))
	if err != nil {
		t.Fatalf("explicit pi backend must load: %v", err)
	}
	if cfg.IntakeAgent.Backend != IntakeBackendPi || cfg.IntakeAgent.Model != DefaultIntakeModel {
		t.Fatalf("pi defaults: got backend=%q model=%q", cfg.IntakeAgent.Backend, cfg.IntakeAgent.Model)
	}
	const explicit = "zai/glm-4.6"
	cfg, err = Load(writeTempConfig(t, withIntakeAgent(`"intake_agent": {"backend": "pi", "model": "`+explicit+`"}`)))
	if err != nil {
		t.Fatalf("pi with explicit model must load: %v", err)
	}
	if cfg.IntakeAgent.Model != explicit {
		t.Fatalf("pi explicit model must be kept verbatim, got %q", cfg.IntakeAgent.Model)
	}
}

// TestLoadIntakeBackendCodexExplicitAndDefault covers the codex backend
// (issue #358): an explicit model name is preserved verbatim, the literal
// "default" stays "default", and an omitted model resolves to the Codex
// default sentinel rather than the Pi default model.
func TestLoadIntakeBackendCodexExplicitAndDefault(t *testing.T) {
	const explicit = "gpt-5.2-codex"
	cfg, err := Load(writeTempConfig(t, withIntakeAgent(`"intake_agent": {"backend": "codex", "model": "`+explicit+`"}`)))
	if err != nil {
		t.Fatalf("codex with explicit model must load: %v", err)
	}
	if cfg.IntakeAgent.Backend != IntakeBackendCodex || cfg.IntakeAgent.Model != explicit {
		t.Fatalf("codex explicit model: got backend=%q model=%q", cfg.IntakeAgent.Backend, cfg.IntakeAgent.Model)
	}

	cfg, err = Load(writeTempConfig(t, withIntakeAgent(`"intake_agent": {"backend": "codex", "model": "default"}`)))
	if err != nil {
		t.Fatalf("codex with literal default model must load: %v", err)
	}
	if cfg.IntakeAgent.Model != DefaultCodexIntakeModel {
		t.Fatalf("codex literal default model: got %q", cfg.IntakeAgent.Model)
	}

	cfg, err = Load(writeTempConfig(t, withIntakeAgent(`"intake_agent": {"backend": "codex"}`)))
	if err != nil {
		t.Fatalf("codex with omitted model must load: %v", err)
	}
	if cfg.IntakeAgent.Model != DefaultCodexIntakeModel {
		t.Fatalf("codex omitted model must use %q, got %q", DefaultCodexIntakeModel, cfg.IntakeAgent.Model)
	}
}

// TestLoadRejectsUnknownIntakeBackendNamesSupported covers the rejection
// path: an unknown backend still fails through Load, and the bounded error
// names both supported backends.
func TestLoadRejectsUnknownIntakeBackendNamesSupported(t *testing.T) {
	_, err := Load(writeTempConfig(t, withIntakeAgent(`"intake_agent": {"backend": "claude"}`)))
	if err == nil {
		t.Fatal("unknown backend must be rejected")
	}
	for _, want := range []string{"intake_agent.backend", strconv.Quote(IntakeBackendPi), strconv.Quote(IntakeBackendCodex)} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q must mention %s", err, want)
		}
	}
}

func TestValidateBaseURLRejectsCredentialsQueryFragment(t *testing.T) {
	cases := map[string]string{
		"userinfo":   "https://user:secret@example.com",
		"query":      "https://example.com/?token=secret",
		"fragment":   "https://example.com/#secret",
		"bare":       "example.com",
		"bad scheme": "ftp://example.com",
	}
	for name, raw := range cases {
		err := validateBaseURL("base_url", raw)
		if err == nil {
			t.Fatalf("%s URL must fail", name)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s error must not leak credentials: %v", name, err)
		}
	}
	if err := validateBaseURL("base_url", "https://example.com"); err != nil {
		t.Fatalf("clean URL must pass: %v", err)
	}
}

// ---------- front_desk_report_dirs (deprecated, ignored — issue #330) ----------

func TestFrontDeskReportDirsDefaultEmptyKeepsOldConfigsCompatible(t *testing.T) {
	cfg := loadBase(t)
	if len(cfg.FrontDeskReportDirs) != 0 {
		t.Fatalf("front_desk_report_dirs must default to empty, got %v", cfg.FrontDeskReportDirs)
	}
	// Old config documents must keep parsing without the new key.
	if _, err := Parse([]byte(strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite"))); err != nil {
		t.Fatalf("config without front_desk_report_dirs must parse: %v", err)
	}
}

func TestFrontDeskReportDirsLegacyValueIgnored(t *testing.T) {
	fill := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/x.sqlite")
	// The deprecated key is ignored: legacy documents that carried values
	// the old path validation rejected must still parse without error.
	cases := map[string]string{
		"empty entry":     `"front_desk_report_dirs": [""], "daemons"`,
		"blank entry":     `"front_desk_report_dirs": ["   "], "daemons"`,
		"relative path":   `"front_desk_report_dirs": ["reports"], "daemons"`,
		"dot relative":    `"front_desk_report_dirs": ["./reports"], "daemons"`,
		"traversal abs":   `"front_desk_report_dirs": ["/var/reports/../secrets"], "daemons"`,
		"traversal home":  `"front_desk_report_dirs": ["~/../other"], "daemons"`,
		"traversal inner": `"front_desk_report_dirs": ["/var/reports/sub/../../secrets"], "daemons"`,
		"duplicates":      `"front_desk_report_dirs": ["/var/reports", "/var/reports"], "daemons"`,
	}
	for name, injection := range cases {
		raw := strings.Replace(fill, `"daemons"`, injection, 1)
		if _, err := Parse([]byte(raw)); err != nil {
			t.Fatalf("%s: deprecated front_desk_report_dirs must be ignored without validation, got error: %v", name, err)
		}
	}
	// Legacy values are preserved verbatim: no trimming normalization.
	spaced := strings.Replace(fill, `"daemons"`,
		`"front_desk_report_dirs": ["  /var/reports  "], "daemons"`, 1)
	cfg, err := Parse([]byte(spaced))
	if err != nil {
		t.Fatalf("legacy padded entry must parse: %v", err)
	}
	if len(cfg.FrontDeskReportDirs) != 1 || cfg.FrontDeskReportDirs[0] != "  /var/reports  " {
		t.Fatalf("deprecated entries must not be normalized, got %q", cfg.FrontDeskReportDirs)
	}
}

func TestFrontDeskReportDirsCloneIsDeep(t *testing.T) {
	t.Setenv("TEST_DAEMON_TOKEN", "tok")
	t.Setenv("TEST_BOT_SECRET", "sec")
	cfg := loadBase(t)
	cfg.FrontDeskReportDirs = []string{"/var/reports"}
	resolved, err := cfg.ResolveSecrets()
	if err != nil {
		t.Fatal(err)
	}
	resolved.FrontDeskReportDirs[0] = "/mutated"
	if cfg.FrontDeskReportDirs[0] != "/var/reports" {
		t.Fatal("ResolveSecrets must deep-copy front_desk_report_dirs")
	}
}

// ---------------------------------------------------------------------------
// attention_reminder (issue #242): optional top-level digest policy, off by
// default; strict validation of the IANA timezone, ISO workdays, working
// window and trigger times whenever the policy is enabled.
// ---------------------------------------------------------------------------

// reminderConfig injects an attention_reminder JSON object literal into the
// base config document (before the bots section).
func reminderConfig(reminder string) string {
	base := strings.ReplaceAll(baseConfigJSON, "`DB`", "/tmp/cfg/bridge.sqlite")
	if reminder == "" {
		return base
	}
	marker := "],\n\t\"bots\""
	if !strings.Contains(base, marker) {
		panic("baseConfigJSON marker moved; fix reminderConfig")
	}
	return strings.Replace(base, marker,
		"],\n\t\"attention_reminder\": "+reminder+",\n\t\"bots\"", 1)
}

func parseReminder(t *testing.T, reminder string) (Config, error) {
	t.Helper()
	return Parse([]byte(reminderConfig(reminder)))
}

func TestAttentionReminderAbsentIsOff(t *testing.T) {
	cfg, err := parseReminder(t, "")
	if err != nil {
		t.Fatalf("config without attention_reminder must load: %v", err)
	}
	if cfg.AttentionReminder != nil {
		t.Fatalf("absent reminder must stay nil, got %+v", cfg.AttentionReminder)
	}
}

func TestAttentionReminderDisabledInert(t *testing.T) {
	// A disabled policy is inert: its fields are ignored, no defaults are
	// invented, and the digest never schedules.
	cfg, err := parseReminder(t, `{"enabled": false}`)
	if err != nil {
		t.Fatalf("disabled reminder must load: %v", err)
	}
	if cfg.AttentionReminder == nil || cfg.AttentionReminder.Enabled {
		t.Fatalf("reminder=%+v", cfg.AttentionReminder)
	}
	if cfg.AttentionReminder.Workdays != nil || cfg.AttentionReminder.TriggerTimes != nil ||
		cfg.AttentionReminder.WindowStart != "" || cfg.AttentionReminder.MinAgeMinutes != 0 {
		t.Fatalf("disabled policy must stay untouched, got %+v", *cfg.AttentionReminder)
	}
}

func TestAttentionReminderDefaults(t *testing.T) {
	cfg, err := parseReminder(t, `{"enabled": true, "timezone": "Asia/Shanghai"}`)
	if err != nil {
		t.Fatalf("enabled minimal reminder must load: %v", err)
	}
	r := *cfg.AttentionReminder
	if !r.Enabled || r.Timezone != "Asia/Shanghai" {
		t.Fatalf("reminder=%+v", r)
	}
	if fmtWeekdays(r.Workdays) != "1,2,3,4,5" {
		t.Errorf("workdays default: %v", r.Workdays)
	}
	if r.WindowStart != DefaultReminderWindowStart || r.WindowEnd != DefaultReminderWindowEnd {
		t.Errorf("window default: %s…%s", r.WindowStart, r.WindowEnd)
	}
	if len(r.TriggerTimes) != 2 || r.TriggerTimes[0] != "10:00" || r.TriggerTimes[1] != "16:00" {
		t.Errorf("trigger default: %v", r.TriggerTimes)
	}
	if r.MinAgeMinutes != DefaultReminderMinAge {
		t.Errorf("min age default: %d", r.MinAgeMinutes)
	}
	// ResolveSecrets must not lose the reminder (deep copy preserved).
	t.Setenv("TEST_DAEMON_TOKEN", "tok")
	t.Setenv("TEST_BOT_SECRET", "sec")
	resolved, err := cfg.ResolveSecrets()
	if err != nil || resolved.AttentionReminder == nil || !resolved.AttentionReminder.Enabled {
		t.Fatalf("resolve secrets lost reminder: %+v err=%v", resolved.AttentionReminder, err)
	}
	resolved.AttentionReminder.Workdays[0] = 7
	if cfg.AttentionReminder.Workdays[0] != 1 {
		t.Fatal("reminder must be deep-copied by ResolveSecrets")
	}
}

func fmtWeekdays(days []int) string {
	out := make([]string, 0, len(days))
	for _, d := range days {
		out = append(out, strconv.Itoa(d))
	}
	return strings.Join(out, ",")
}

func TestAttentionReminderValidation(t *testing.T) {
	for _, tc := range []struct {
		name, reminder, want string
	}{
		{"missing timezone", `{"enabled": true}`, "timezone is required"},
		{"bad timezone", `{"enabled": true, "timezone": "Mars/Olympus"}`, "not a valid IANA timezone"},
		{"bad workday", `{"enabled": true, "timezone": "UTC", "workdays": [1, 8]}`, "ISO weekday"},
		{"dup workday", `{"enabled": true, "timezone": "UTC", "workdays": [3, 3]}`, "duplicated"},
		{"overnight window", `{"enabled": true, "timezone": "UTC", "window_start": "20:00", "window_end": "08:00"}`, "strictly before"},
		{"equal window", `{"enabled": true, "timezone": "UTC", "window_start": "09:00", "window_end": "09:00"}`, "strictly before"},
		{"loose clock", `{"enabled": true, "timezone": "UTC", "window_start": "9:00"}`, "strict HH:MM"},
		{"24h clock", `{"enabled": true, "timezone": "UTC", "window_end": "24:00"}`, "strict HH:MM"},
		{"trigger out of window", `{"enabled": true, "timezone": "UTC", "trigger_times": ["08:00"]}`, "inside the working window"},
		{"trigger at window end", `{"enabled": true, "timezone": "UTC", "trigger_times": ["19:00"]}`, "inside the working window"},
		{"trigger loose clock", `{"enabled": true, "timezone": "UTC", "trigger_times": ["10:00x"]}`, "strict HH:MM"},
		{"negative min age", `{"enabled": true, "timezone": "UTC", "min_age_minutes": -5}`, "must not be negative"},
		{"over cap min age", `{"enabled": true, "timezone": "UTC", "min_age_minutes": 5256001}`, "must not exceed"},
		{"local timezone", `{"enabled": true, "timezone": "Local"}`, "not Local"},
		{"local timezone mixed case", `{"enabled": true, "timezone": "LOCAL"}`, "not Local"},
		{"unknown field", `{"enabled": true, "timezone": "UTC", "trigger_delay": 1}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseReminder(t, tc.reminder)
			if err == nil {
				t.Fatalf("reminder %s must be rejected", tc.reminder)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q must mention %q", err, tc.want)
			}
		})
	}
}

func TestAttentionReminderAcceptsValidExplicitValues(t *testing.T) {
	cfg, err := parseReminder(t, `{
		"enabled": true, "timezone": "Australia/Sydney",
		"workdays": [2, 4, 6],
		"window_start": "09:30", "window_end": "18:00",
		"trigger_times": ["14:00", "09:45"],
		"min_age_minutes": 30
	}`)
	if err != nil {
		t.Fatalf("valid explicit reminder rejected: %v", err)
	}
	r := *cfg.AttentionReminder
	if fmtWeekdays(r.Workdays) != "2,4,6" || r.WindowStart != "09:30" || r.WindowEnd != "18:00" {
		t.Fatalf("explicit values not preserved: %+v", r)
	}
	if r.TriggerTimes[0] != "14:00" || r.TriggerTimes[1] != "09:45" {
		t.Fatalf("explicit triggers not preserved: %v", r.TriggerTimes)
	}
	if r.MinAgeMinutes != 30 {
		t.Fatalf("explicit min age not preserved: %d", r.MinAgeMinutes)
	}
}

func TestReminderClockGrammar(t *testing.T) {
	for _, tc := range []struct {
		in   string
		ok   bool
		want int
	}{
		{"00:00", true, 0}, {"09:30", true, 570}, {"23:59", true, 1439},
		{"24:00", false, 0}, {"9:30", false, 0}, {"09:60", false, 0},
		{"", false, 0}, {"09:30:00", false, 0}, {" 09:30", false, 0},
	} {
		got, ok := ReminderClock(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("ReminderClock(%q) = %d,%v want %d,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestWebConsoleTaskLogsURL(t *testing.T) {
	cfg := loadBase(t)
	if link := cfg.TaskLogsURL("t1"); link != "" {
		t.Errorf("absent configuration produced %q", link)
	}
	for _, base := range []string{
		"file://console.example", "https://user:secret@example.test", "https://example.test?token=secret",
		"https://example.test/#secret", "https://user:secret@bad host", "https://:80", "https://example.test:70000",
		"https://example..test", "https://[invalid]",
		"https://example.test/console", "https://example.test/console/",
		"https://example.test//tasks", "https://example.test/./console", "https://example.test/..",
		"https://example.test/console%2fprivate", "https://example.test/%2fconsole",
		"https://example.test/console\\private",
	} {
		cfg.WebConsoleBaseURL = base
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "web_console_base_url") ||
			!strings.Contains(err.Error(), "origin") || strings.Contains(err.Error(), base) ||
			strings.Contains(err.Error(), "secret") || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 200 {
			t.Errorf("invalid URL must give a safe configuration error, got %v", err)
		}
		if link := cfg.TaskLogsURL("a-b_1"); link != "" {
			t.Error("unvalidated base produced a task link")
		}
	}

	for _, tc := range []struct{ base, want string }{
		{"https://example.test:8443", "https://example.test:8443/tasks/a-b_1?tab=logs"},
		{"https://example.test:8443/", "https://example.test:8443/tasks/a-b_1?tab=logs"},
		{"http://console.example.test", "http://console.example.test/tasks/a-b_1?tab=logs"},
		{"http://console.example.test/", "http://console.example.test/tasks/a-b_1?tab=logs"},
	} {
		cfg.WebConsoleBaseURL = tc.base
		if err := cfg.Validate(); err != nil {
			t.Fatalf("origin root %q must validate on the baseline config, got %v", tc.base, err)
		}
		if link := cfg.TaskLogsURL("a-b_1"); link != tc.want {
			t.Fatalf("base %q: unexpected task link %q, want %q", tc.base, link, tc.want)
		}
	}

	cfg.WebConsoleBaseURL = "https://example.test:8443"
	for _, taskID := range []string{"", "..", "a/b", "a%2fb", "a?token=secret", "//external.test"} {
		if link := cfg.TaskLogsURL(taskID); link != "" {
			t.Errorf("unsafe task ID produced %q", link)
		}
	}
}
